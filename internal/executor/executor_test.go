package executor

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"test-platform/internal/config"
)

func envWith(name string, ds map[string]*config.DataSource) *config.Environment {
	return &config.Environment{Name: name, Datasources: ds}
}

func TestGRPCViaReflection(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	h := health.NewServer()
	h.SetServingStatus("svc", healthpb.HealthCheckResponse_NOT_SERVING)
	healthpb.RegisterHealthServer(srv, h)
	reflection.Register(srv)
	go srv.Serve(lis)
	defer srv.Stop()

	g := NewGRPC(envWith("t", map[string]*config.DataSource{"g": {Type: "grpc", Env: "t", Addr: lis.Addr().String()}}))
	defer g.Close()
	for i := 0; i < 2; i++ { // second call hits the descriptor cache
		res, err := g.Execute(context.Background(), "g", map[string]any{
			"method": "grpc.health.v1.Health/Check", "body": map[string]any{"service": "svc"}})
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Data["response"].(map[string]any)["status"]; got != "NOT_SERVING" {
			t.Fatalf("status=%v", got)
		}
	}
	if _, err := g.Execute(context.Background(), "g", map[string]any{"method": "grpc.health.v1.Health/Nope"}); err == nil {
		t.Fatal("unknown method should fail")
	}
	if _, err := g.Execute(context.Background(), "g", map[string]any{"method": "grpc.health.v1.Health/Watch"}); err == nil {
		t.Fatal("streaming should be rejected")
	}
}

func TestWebSocket(t *testing.T) {
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			_, m, err := c.ReadMessage()
			if err != nil {
				return
			}
			_ = c.WriteMessage(websocket.TextMessage, []byte(fmt.Sprintf(`{"echo":%s}`, m)))
		}
	}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	ws := NewWebSocket(envWith("t", nil))

	res, err := ws.Execute(context.Background(), "", map[string]any{
		"url": url, "auth": map[string]any{"type": "bearer", "token": "tok"},
		"send": []any{map[string]any{"a": 1}, "2"}, "receive": 2, "timeout": "2s"})
	if err != nil {
		t.Fatal(err)
	}
	last := res.Data["last"].(map[string]any)
	if res.Data["count"] != int64(2) || last["echo"] != int64(2) {
		t.Fatalf("%v", res.Data)
	}
	// receiving more than the server sends times out with a clear error
	if _, err := ws.Execute(context.Background(), "", map[string]any{
		"url": url, "auth": map[string]any{"type": "bearer", "token": "tok"},
		"send": []any{"1"}, "receive": 3, "timeout": "300ms"}); err == nil || !strings.Contains(err.Error(), "1/3") {
		t.Fatalf("want timeout error, got %v", err)
	}
	if _, err := ws.Execute(context.Background(), "", map[string]any{"url": url, "timeout": "1s"}); err == nil {
		t.Fatal("missing auth should be rejected by server")
	}
}

func TestHMACSigning(t *testing.T) {
	var gotSig, gotTS, gotKey string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSig, gotTS, gotKey = r.Header.Get("X-Signature"), r.Header.Get("X-Timestamp"), r.Header.Get("X-Key")
		buf := make([]byte, 1024)
		n, _ := r.Body.Read(buf)
		gotBody = buf[:n]
		fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	h := NewHTTP(envWith("t", nil))
	_, err := h.Execute(context.Background(), "", map[string]any{
		"method": "POST", "url": srv.URL + "/p?a=1", "body": map[string]any{"x": 1},
		"auth": map[string]any{"type": "hmac_sha256", "secret": "s3", "key": "k1"}})
	if err != nil {
		t.Fatal(err)
	}
	m := hmac.New(sha256.New, []byte("s3"))
	fmt.Fprintf(m, "POST\n/p?a=1\n%s\n%s", gotTS, gotBody)
	if gotSig != hex.EncodeToString(m.Sum(nil)) || gotKey != "k1" {
		t.Fatalf("bad signature %q", gotSig)
	}

	// custom signer registered from Go
	RegisterSigner("static", func(r *http.Request, _ []byte, c map[string]any) error {
		r.Header.Set("X-Custom", "yes")
		return nil
	})
	if _, err := h.Execute(context.Background(), "", map[string]any{"url": srv.URL, "auth": map[string]any{"type": "static"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Execute(context.Background(), "", map[string]any{"url": srv.URL, "auth": map[string]any{"type": "nope"}}); err == nil {
		t.Fatal("unknown auth type must error")
	}
}

func TestKafkaMessageBuildingAndValidation(t *testing.T) {
	msgs, err := buildMessages("t", []any{"plain", map[string]any{"a": 1}, map[string]any{"key": "k", "value": map[string]any{"b": 2}}})
	if err != nil || len(msgs) != 3 {
		t.Fatal(err)
	}
	if string(msgs[0].Value) != "plain" || string(msgs[1].Value) != `{"a":1}` || string(msgs[2].Key) != "k" || string(msgs[2].Value) != `{"b":2}` {
		t.Fatalf("%+v", msgs)
	}
	if _, err := buildMessages("t", nil); err == nil {
		t.Fatal("empty messages must error")
	}
	k := NewKafka(envWith("t", map[string]*config.DataSource{"k": {Type: "kafka", Env: "other", Addr: "127.0.0.1:1"}}))
	if _, err := k.Execute(context.Background(), "k", map[string]any{"topic": "x", "action": "produce"}); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("env label must be enforced, got %v", err)
	}
}
