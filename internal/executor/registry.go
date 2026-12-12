// Package executor holds the plugin interface and the built-in plugins.
package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
)

// Result is the uniform output consumed by extract and assert.
type Result struct {
	Data     map[string]any // http: status_code/headers/body; mysql: rows/last_insert_id; ...
	Raw      string         // raw response, for logs and reports
	Duration int64          // ms, filled in by the runner
}

// Executor is implemented by every protocol / data source plugin.
type Executor interface {
	Type() string
	Execute(ctx context.Context, dsName string, params map[string]any) (*Result, error)
}

type Registry struct {
	executors map[string]Executor
}

func NewRegistry() *Registry {
	return &Registry{executors: make(map[string]Executor)}
}

func (r *Registry) Register(e Executor) {
	r.executors[e.Type()] = e
}

func (r *Registry) Get(typ string) (Executor, bool) {
	e, ok := r.executors[typ]
	return e, ok
}

// Types lists the registered step types, sorted.
func (r *Registry) Types() []string {
	var out []string
	for k := range r.executors {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Close releases resources of executors that hold connections.
func (r *Registry) Close() {
	for _, e := range r.executors {
		if c, ok := e.(interface{ Close() }); ok {
			c.Close()
		}
	}
}

// parseJSON decodes data, turning integral numbers into int64 so large ids
// survive templating ("{{.order_id}}") instead of printing as 1.2e+15.
func parseJSON(data []byte) (any, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	return normalize(v), true
}

func normalize(v any) any {
	switch t := v.(type) {
	case json.Number:
		if i, err := t.Int64(); err == nil {
			return i
		}
		f, _ := t.Float64()
		return f
	case map[string]any:
		for k, x := range t {
			t[k] = normalize(x)
		}
	case []any:
		for i, x := range t {
			t[i] = normalize(x)
		}
	}
	return v
}

func strParam(params map[string]any, key string) (string, bool) {
	s, ok := params[key].(string)
	return s, ok && s != ""
}

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }
