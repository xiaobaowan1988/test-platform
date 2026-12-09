package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"test-platform/internal/config"
	"test-platform/internal/dsl"
	"test-platform/internal/executor"
	"test-platform/internal/report"
)

// fake executor: records calls; fails when params.fail is true; "n" counts per-key calls.
type fake struct {
	calls []map[string]any
	data  func(n int) map[string]any
}

func (f *fake) Type() string { return "fake" }
func (f *fake) Execute(_ context.Context, _ string, p map[string]any) (*executor.Result, error) {
	f.calls = append(f.calls, p)
	if p["fail"] == true {
		return nil, fmt.Errorf("boom")
	}
	d := map[string]any{"echo": p["v"]}
	if f.data != nil {
		d = f.data(len(f.calls))
	}
	return &executor.Result{Data: d, Raw: fmt.Sprint(d)}, nil
}

func newRunner(f *fake) *Runner {
	reg := executor.NewRegistry()
	reg.Register(f)
	return NewRunner(reg, "test", map[string]string{"base": "B"})
}

func step(name string, params map[string]any) dsl.Step {
	return dsl.Step{Name: name, Type: "fake", Params: params}
}

func TestTeardownRunsOnSetupFailure(t *testing.T) {
	f := &fake{}
	tc := &dsl.TestCase{Name: "c",
		Setup:    []dsl.Step{step("s", map[string]any{"fail": true})},
		Steps:    []dsl.Step{step("never", nil)},
		Teardown: []dsl.Step{step("t1", map[string]any{"v": "one"}), step("t2", map[string]any{"v": "two"})},
	}
	r := newRunner(f).RunCase(context.Background(), tc)
	if r.Status != report.Failed || r.Failure().Phase != "setup" {
		t.Fatalf("want setup failure, got %+v", r)
	}
	if len(f.calls) != 3 { // failed setup + 2 teardown, steps skipped
		t.Fatalf("calls=%d", len(f.calls))
	}
}

func TestTeardownRunsOnAssertFailureAndSurvivesTimeout(t *testing.T) {
	f := &fake{}
	tc := &dsl.TestCase{Name: "c", Timeout: time.Millisecond,
		Steps: []dsl.Step{{Name: "a", Type: "fake", Assert: []string{"echo == 'nope'"},
			Params: map[string]any{"v": "x"}}},
		Teardown: []dsl.Step{step("t", nil), step("t-fails", map[string]any{"fail": true}), step("t-after", nil)},
	}
	r := newRunner(f).RunCase(context.Background(), tc)
	if r.Status != report.Failed {
		t.Fatal("want failed")
	}
	if len(f.calls) != 4 {
		t.Fatalf("a failing teardown step must not stop later ones; calls=%d", len(f.calls))
	}
	if n := len(r.TeardownErrors()); n != 1 {
		t.Fatalf("teardown errors=%d", n)
	}
}

func TestExtractRenderAndVarOrdering(t *testing.T) {
	f := &fake{data: func(int) map[string]any { return map[string]any{"id": int64(42)} }}
	tc := &dsl.TestCase{Name: "c",
		Vars: map[string]string{"b": "{{.a}}-2", "a": "x{{uuid}}"}, // b depends on a
		Steps: []dsl.Step{
			{Name: "s1", Type: "fake", Params: map[string]any{"v": "1"}, Extract: map[string]string{"got": "id"}},
			{Name: "s2", Type: "fake", Params: map[string]any{"v": "id={{.got}} base={{.base}} {{.b}}", "n": 7, "l": []any{"{{.got}}"}}},
		},
	}
	r := newRunner(f).RunCase(context.Background(), tc)
	if r.Status != report.Passed {
		t.Fatalf("%+v", r.Steps)
	}
	p := f.calls[1]
	v := p["v"].(string)
	if !strings.HasPrefix(v, "id=42 base=B x") || !strings.HasSuffix(v, "-2") || p["n"] != 7 || p["l"].([]any)[0] != "42" {
		t.Fatalf("bad render: %v", p)
	}
}

func TestMissingVarFails(t *testing.T) {
	f := &fake{}
	tc := &dsl.TestCase{Name: "c", Steps: []dsl.Step{step("s", map[string]any{"v": "{{.nope}}"})}}
	r := newRunner(f).RunCase(context.Background(), tc)
	if r.Status != report.Failed || !strings.Contains(r.Failure().Error, "render params") {
		t.Fatalf("%+v", r)
	}
}

func TestRetryUntilAssertPasses(t *testing.T) {
	f := &fake{data: func(n int) map[string]any {
		return map[string]any{"rows": []map[string]any{{"status": map[bool]string{true: "PAID", false: "NEW"}[n >= 3]}}}
	}}
	tc := &dsl.TestCase{Name: "c", Steps: []dsl.Step{{
		Name: "poll", Type: "fake", Retry: &dsl.Retry{MaxAttempts: 5, Interval: time.Millisecond},
		Assert: []string{"len(rows) == 1", "rows[0].status == 'PAID'"},
	}}}
	r := newRunner(f).RunCase(context.Background(), tc)
	if r.Status != report.Passed || r.Steps[0].Attempts != 3 {
		t.Fatalf("%+v", r.Steps)
	}

	// exhausts attempts
	f2 := &fake{data: func(int) map[string]any { return map[string]any{"rows": []map[string]any{}} }}
	r = newRunner(f2).RunCase(context.Background(), tc)
	if r.Status != report.Failed || !strings.Contains(r.Failure().Error, "failed after 5 attempts") {
		t.Fatalf("%+v", r.Steps)
	}
}

func TestEnvMismatchSkips(t *testing.T) {
	r := newRunner(&fake{}).RunCase(context.Background(), &dsl.TestCase{Name: "c", Env: "prod", Steps: []dsl.Step{step("s", nil)}})
	if r.Status != report.Skipped {
		t.Fatalf("%v", r.Status)
	}
}

func TestExecutorPanicIsContained(t *testing.T) {
	reg := executor.NewRegistry()
	reg.Register(panicky{})
	r := NewRunner(reg, "test", nil).RunCase(context.Background(),
		&dsl.TestCase{Name: "c", Steps: []dsl.Step{{Name: "s", Type: "panicky"}}})
	if r.Status != report.Failed || !strings.Contains(r.Failure().Error, "panic") {
		t.Fatalf("%+v", r)
	}
}

type panicky struct{}

func (panicky) Type() string { return "panicky" }
func (panicky) Execute(context.Context, string, map[string]any) (*executor.Result, error) {
	panic("x")
}

// End-to-end: the sample DSL shape against httptest servers for HTTP and ES.
func TestEndToEndHTTPAndES(t *testing.T) {
	var deleted []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["uid"] != "u1" || r.Header.Get("Content-Type") != "application/json" {
			w.WriteHeader(400)
			return
		}
		fmt.Fprint(w, `{"code":0,"data":{"order_id":1234567890123456789}}`)
	}))
	defer api.Close()
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			deleted = append(deleted, r.URL.Path)
		}
		fmt.Fprint(w, `{"result":"ok"}`)
	}))
	defer es.Close()

	env := &config.Environment{Name: "test", Datasources: map[string]*config.DataSource{
		"es": {Type: "es", Env: "test", Addr: es.URL},
	}}
	reg := executor.NewRegistry()
	reg.Register(executor.NewHTTP(env))
	reg.Register(executor.NewES(env))

	tc := &dsl.TestCase{Name: "e2e", Vars: map[string]string{"uid": "u1", "sku": "S1"},
		Setup: []dsl.Step{{Name: "es put", Type: "es", Datasource: "es",
			Params: map[string]any{"method": "PUT", "path": "/products/_doc/{{.sku}}?refresh=true", "body": map[string]any{"sku": "{{.sku}}"}}}},
		Steps: []dsl.Step{{Name: "order", Type: "http",
			Params:  map[string]any{"method": "POST", "url": api.URL + "/orders", "body": map[string]any{"uid": "{{.uid}}", "qty": 1}},
			Extract: map[string]string{"order_id": "body.data.order_id"},
			Assert:  []string{"status_code == 200", "body.code == 0"}},
			{Name: "echo order id", Type: "http", Params: map[string]any{"url": api.URL + "/x?id={{.order_id}}"},
				Assert: []string{"status_code == 400"}}, // handler rejects: proves non-2xx is assertable
		},
		Teardown: []dsl.Step{{Name: "es del", Type: "es", Datasource: "es",
			Params: map[string]any{"method": "DELETE", "path": "/products/_doc/{{.sku}}"}}},
	}
	r := NewRunner(reg, "test", nil).RunCase(context.Background(), tc)
	if r.Status != report.Passed {
		t.Fatalf("%+v", r.Steps)
	}
	if len(deleted) != 1 || deleted[0] != "/products/_doc/S1" {
		t.Fatalf("teardown not executed: %v", deleted)
	}

	// Guard blocks index deletion before any request is sent.
	_, err := executor.NewES(env).Execute(context.Background(), "es", map[string]any{"method": "DELETE", "path": "/products"})
	if err == nil || !strings.Contains(err.Error(), "es guard") {
		t.Fatalf("expected guard error, got %v", err)
	}
}

func TestDatasourceSafety(t *testing.T) {
	dir := t.TempDir()
	cfg := dir + "/c.yaml"
	writeFile(t, cfg, `
deny_cidrs: ["10.100.0.0/16"]
environments:
  staging:
    datasources:
      good: {type: redis, env: staging, addr: "127.0.0.1:6379"}
      mislabeled: {type: redis, env: production, addr: "127.0.0.1:6379"}
      prodnet: {type: redis, env: staging, addr: "10.100.1.5:6379"}
`)
	env, err := config.Load(cfg, "staging")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Datasource("good", "redis"); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"mislabeled", "prodnet", "missing"} {
		if _, err := env.Datasource(n, "redis"); err == nil {
			t.Errorf("%s should be refused", n)
		}
	}
	if _, err := env.Datasource("good", "mysql"); err == nil {
		t.Error("type mismatch should be refused")
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := osWriteFile(path, content); err != nil {
		t.Fatal(err)
	}
}

func TestTimestampUniqueUnderConcurrency(t *testing.T) {
	const n, workers = 2000, 8
	out := make(chan int64, n*workers)
	for w := 0; w < workers; w++ {
		go func() {
			for i := 0; i < n; i++ {
				out <- uniqueTimestamp()
			}
		}()
	}
	seen := map[int64]bool{}
	for i := 0; i < n*workers; i++ {
		v := <-out
		if seen[v] {
			t.Fatalf("duplicate timestamp %d", v)
		}
		seen[v] = true
	}
}
