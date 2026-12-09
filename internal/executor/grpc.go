package executor

import (
	"context"
	"crypto/tls"
	"fmt"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"test-platform/internal/config"
)

// GRPC calls unary methods using server reflection, so no .proto files or
// generated code are needed. The server must have reflection enabled.
//
//	params: method: "pkg.Service/Method", body: {json}, metadata: {k: v}, timeout: 5s
//
// Data: response (decoded JSON), code ("OK" or a gRPC status name is an error).
type GRPC struct {
	env   *config.Environment
	mu    sync.Mutex
	conns map[string]*grpc.ClientConn
	files map[string]*protoregistry.Files // per datasource descriptor cache
}

func NewGRPC(env *config.Environment) *GRPC {
	return &GRPC{env: env, conns: map[string]*grpc.ClientConn{}, files: map[string]*protoregistry.Files{}}
}

func (g *GRPC) Type() string { return "grpc" }

func (g *GRPC) Close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, c := range g.conns {
		c.Close()
	}
}

func (g *GRPC) conn(name string) (*grpc.ClientConn, error) {
	ds, err := g.env.Datasource(name, "grpc")
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if c, ok := g.conns[name]; ok {
		return c, nil
	}
	creds := credentials.TransportCredentials(insecure.NewCredentials())
	if ds.TLS {
		creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	c, err := grpc.NewClient(ds.Addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("grpc: %w", err)
	}
	g.conns[name] = c
	return c, nil
}

func (g *GRPC) Execute(ctx context.Context, dsName string, params map[string]any) (*Result, error) {
	full, ok := strParam(params, "method")
	if !ok || !strings.Contains(full, "/") {
		return nil, fmt.Errorf("grpc: params.method must look like pkg.Service/Method")
	}
	svcName, methName, _ := strings.Cut(strings.TrimPrefix(full, "/"), "/")
	timeout := 10 * time.Second
	if s, ok := strParam(params, "timeout"); ok {
		d, err := time.ParseDuration(s)
		if err != nil {
			return nil, fmt.Errorf("grpc: bad timeout: %w", err)
		}
		timeout = d
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cc, err := g.conn(dsName)
	if err != nil {
		return nil, err
	}
	md, err := g.method(ctx, dsName, cc, svcName, methName)
	if err != nil {
		return nil, err
	}
	if md.IsStreamingClient() || md.IsStreamingServer() {
		return nil, fmt.Errorf("grpc: only unary methods are supported (%s)", full)
	}

	req := dynamicpb.NewMessage(md.Input())
	body := "{}"
	if b := params["body"]; b != nil {
		data, err := jsonMarshal(b)
		if err != nil {
			return nil, err
		}
		body = string(data)
	}
	if err := protojson.Unmarshal([]byte(body), req); err != nil {
		return nil, fmt.Errorf("grpc: request body: %w", err)
	}
	if m, ok := params["metadata"].(map[string]any); ok {
		for k, v := range m {
			ctx = metadata.AppendToOutgoingContext(ctx, strings.ToLower(k), fmt.Sprint(v))
		}
	}
	resp := dynamicpb.NewMessage(md.Output())
	if err := cc.Invoke(ctx, "/"+svcName+"/"+methName, req, resp); err != nil {
		return nil, fmt.Errorf("grpc: %w", err)
	}
	out, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(resp)
	if err != nil {
		return nil, err
	}
	var parsed any = string(out)
	if j, ok := parseJSON(out); ok {
		parsed = j
	}
	return &Result{Data: map[string]any{"response": parsed, "code": "OK"}, Raw: string(out)}, nil
}

func (g *GRPC) method(ctx context.Context, ds string, cc *grpc.ClientConn, svc, meth string) (protoreflect.MethodDescriptor, error) {
	g.mu.Lock()
	files := g.files[ds]
	g.mu.Unlock()
	find := func(f *protoregistry.Files) (protoreflect.MethodDescriptor, error) {
		if f == nil {
			return nil, protoregistry.NotFound
		}
		d, err := f.FindDescriptorByName(protoreflect.FullName(svc))
		if err != nil {
			return nil, err
		}
		sd, ok := d.(protoreflect.ServiceDescriptor)
		if !ok {
			return nil, fmt.Errorf("%s is not a service", svc)
		}
		m := sd.Methods().ByName(protoreflect.Name(meth))
		if m == nil {
			return nil, fmt.Errorf("method %s not found on %s", meth, svc)
		}
		return m, nil
	}
	if m, err := find(files); err == nil {
		return m, nil
	}
	files, err := reflectFiles(ctx, cc, svc)
	if err != nil {
		return nil, fmt.Errorf("grpc: reflection on %s: %w", svc, err)
	}
	g.mu.Lock()
	g.files[ds] = files
	g.mu.Unlock()
	m, err := find(files)
	if err != nil {
		return nil, fmt.Errorf("grpc: %w", err)
	}
	return m, nil
}

// reflectFiles fetches the file defining symbol and all its transitive deps.
func reflectFiles(ctx context.Context, cc *grpc.ClientConn, symbol string) (*protoregistry.Files, error) {
	stream, err := grpc_reflection_v1.NewServerReflectionClient(cc).ServerReflectionInfo(ctx)
	if err != nil {
		return nil, err
	}
	defer stream.CloseSend()
	ask := func(req *grpc_reflection_v1.ServerReflectionRequest) ([]*descriptorpb.FileDescriptorProto, error) {
		if err := stream.Send(req); err != nil {
			return nil, err
		}
		resp, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if e := resp.GetErrorResponse(); e != nil {
			return nil, fmt.Errorf("%s", e.ErrorMessage)
		}
		var out []*descriptorpb.FileDescriptorProto
		for _, raw := range resp.GetFileDescriptorResponse().GetFileDescriptorProto() {
			fd := &descriptorpb.FileDescriptorProto{}
			if err := proto.Unmarshal(raw, fd); err != nil {
				return nil, err
			}
			out = append(out, fd)
		}
		return out, nil
	}

	have := map[string]*descriptorpb.FileDescriptorProto{}
	var queue []*descriptorpb.FileDescriptorProto
	first, err := ask(&grpc_reflection_v1.ServerReflectionRequest{
		MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: symbol}})
	if err != nil {
		return nil, err
	}
	queue = append(queue, first...)
	for len(queue) > 0 {
		fd := queue[0]
		queue = queue[1:]
		if _, ok := have[fd.GetName()]; ok {
			continue
		}
		have[fd.GetName()] = fd
		for _, dep := range fd.Dependency {
			if _, ok := have[dep]; ok {
				continue
			}
			more, err := ask(&grpc_reflection_v1.ServerReflectionRequest{
				MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_FileByFilename{FileByFilename: dep}})
			if err != nil {
				return nil, err
			}
			queue = append(queue, more...)
		}
	}
	set := &descriptorpb.FileDescriptorSet{}
	for _, fd := range have {
		set.File = append(set.File, fd)
	}
	return protodesc.NewFiles(set)
}
