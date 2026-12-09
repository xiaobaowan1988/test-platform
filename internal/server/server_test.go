package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"test-platform/internal/store"
)

type env struct {
	srv   *Server
	ts    *httptest.Server
	hook  *captured
	whURL string
}

type captured struct {
	mu   sync.Mutex
	body []map[string]any
}

func (c *captured) all() []map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]map[string]any(nil), c.body...)
}

func setup(t *testing.T, token string) *env {
	t.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(500)
		}
	}))
	t.Cleanup(backend.Close)
	hook := &captured{}
	wh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		hook.mu.Lock()
		hook.body = append(hook.body, m)
		hook.mu.Unlock()
	}))
	t.Cleanup(wh.Close)

	dir := t.TempDir()
	cases := filepath.Join(dir, "cases")
	_ = os.MkdirAll(filepath.Join(cases, "sub"), 0o755)
	c := func(name, path string) string {
		return "name: " + name + "\nsteps:\n  - name: hit\n    type: http\n    params: {url: \"" + backend.URL + path + "\"}\n    assert: [\"status_code == 200\"]\n"
	}
	_ = os.WriteFile(filepath.Join(cases, "ok.yaml"), []byte(c("ok-case", "/ok")), 0o600)
	_ = os.WriteFile(filepath.Join(cases, "sub", "bad.yaml"), []byte(c("bad-case", "/bad")), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "secret.yaml"), []byte(c("secret", "/ok")), 0o600)
	cfg := filepath.Join(dir, "ds.yaml")
	_ = os.WriteFile(cfg, []byte("environments:\n  t: {}\n"), 0o600)

	s, err := New(Config{DBPath: filepath.Join(dir, "t.db"), CasesRoot: cases, ConfigPath: cfg, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Wait(); s.Close() })
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &env{srv: s, ts: ts, hook: hook, whURL: wh.URL}
}

func (e *env) do(t *testing.T, method, path, token string, body any) (int, map[string]any, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, raw
}

func TestAuth(t *testing.T) {
	e := setup(t, "sekret")
	if code, _, _ := e.do(t, "GET", "/api/runs", "", nil); code != 401 {
		t.Fatalf("no token: %d", code)
	}
	if code, _, _ := e.do(t, "GET", "/api/runs", "wrong", nil); code != 401 {
		t.Fatalf("wrong token: %d", code)
	}
	if code, _, _ := e.do(t, "GET", "/api/runs", "sekret", nil); code != 200 {
		t.Fatalf("good token: %d", code)
	}
	if code, _, raw := e.do(t, "GET", "/", "", nil); code != 200 || !strings.Contains(string(raw), "Test Platform") {
		t.Fatalf("ui: %d", code)
	}
	if code, _, _ := e.do(t, "GET", "/healthz", "", nil); code != 200 {
		t.Fatal("healthz must be open")
	}
}

func TestRunLifecycleHistoryAndAlerts(t *testing.T) {
	e := setup(t, "")
	spec := map[string]any{"env": "t", "paths": []string{"."}, "jobs": 2,
		"notify": []map[string]string{{"type": "feishu", "url": e.whURL}}}
	code, resp, _ := e.do(t, "POST", "/api/runs", "", spec)
	if code != 202 {
		t.Fatalf("%d %v", code, resp)
	}
	e.srv.Wait()
	id := int(resp["id"].(float64))
	_, run, _ := e.do(t, "GET", "/api/runs/"+strconv.Itoa(id), "", nil)
	if run["status"] != "failed" {
		t.Fatalf("want failed (one bad case): %v", run)
	}
	sum := run["summary"].(map[string]any)
	if sum["passed"] != float64(1) || sum["failed"] != float64(1) {
		t.Fatalf("%v", sum)
	}
	if len(run["report"].([]any)) != 2 {
		t.Fatalf("report missing: %v", run["report"])
	}
	// failure alert in Feishu format
	waitFor(t, func() bool { return len(e.hook.all()) == 1 })
	b := e.hook.all()[0]
	if b["msg_type"] != "text" || !strings.Contains(b["content"].(map[string]any)["text"].(string), "bad-case") {
		t.Fatalf("alert payload: %v", b)
	}

	// passing run with notify_on=failure sends nothing
	_, r2, _ := e.do(t, "POST", "/api/runs", "", map[string]any{"env": "t", "paths": []string{"ok.yaml"},
		"notify": []map[string]string{{"type": "slack", "url": e.whURL}}})
	e.srv.Wait()
	_, run2, _ := e.do(t, "GET", "/api/runs/"+strconv.Itoa(int(r2["id"].(float64))), "", nil)
	if run2["status"] != "passed" || len(e.hook.all()) != 1 {
		t.Fatalf("status=%v alerts=%d", run2["status"], len(e.hook.all()))
	}

	// tags filter yielding nothing -> error status, not a crash
	_, r3, _ := e.do(t, "POST", "/api/runs", "", map[string]any{"env": "t", "tags": []string{"nope"}})
	e.srv.Wait()
	_, run3, _ := e.do(t, "GET", "/api/runs/"+strconv.Itoa(int(r3["id"].(float64))), "", nil)
	if run3["status"] != "error" {
		t.Fatalf("%v", run3)
	}
	// unknown env -> error
	_, r4, _ := e.do(t, "POST", "/api/runs", "", map[string]any{"env": "ghost"})
	e.srv.Wait()
	_, run4, _ := e.do(t, "GET", "/api/runs/"+strconv.Itoa(int(r4["id"].(float64))), "", nil)
	if run4["status"] != "error" || !strings.Contains(run4["error"].(string), "ghost") {
		t.Fatalf("%v", run4)
	}

	_, _, raw := e.do(t, "GET", "/api/runs?limit=2", "", nil)
	var list []map[string]any
	_ = json.Unmarshal(raw, &list)
	if len(list) != 2 || list[0]["report"] != nil {
		t.Fatalf("list: %s", raw)
	}
	if code, _, _ := e.do(t, "GET", "/api/runs/9999", "", nil); code != 404 {
		t.Fatal("want 404")
	}
}

func TestValidationAndPathEscape(t *testing.T) {
	e := setup(t, "")
	bad := []map[string]any{
		{}, // env required
		{"env": "t", "paths": []string{"../secret.yaml"}}, // lexically clamped to root -> not found
		{"env": "t", "paths": []string{"/etc"}},
		{"env": "t", "jobs": 99},
		{"env": "t", "notify": []map[string]string{{"type": "x", "url": "http://a"}}},
		{"env": "t", "notify": []map[string]string{{"type": "slack", "url": "file:///etc/passwd"}}},
		{"env": "t", "bogus": 1}, // unknown field
	}
	for i, b := range bad {
		if code, _, raw := e.do(t, "POST", "/api/runs", "", b); code != 400 {
			t.Errorf("case %d: code %d %s", i, code, raw)
		}
	}
	// a symlink inside the root pointing outside must be refused
	link := filepath.Join(e.srv.cfg.CasesRoot, "escape")
	if err := os.Symlink(filepath.Dir(e.srv.cfg.CasesRoot), link); err == nil {
		if code, _, _ := e.do(t, "POST", "/api/runs", "", map[string]any{"env": "t", "paths": []string{"escape"}}); code != 400 {
			t.Errorf("symlink escape allowed: %d", code)
		}
	}
}

func TestSchedules(t *testing.T) {
	e := setup(t, "")
	if code, _, _ := e.do(t, "POST", "/api/schedules", "", map[string]any{"name": "n", "cron": "not cron", "spec": map[string]any{"env": "t"}}); code != 400 {
		t.Fatal("bad cron accepted")
	}
	code, sc, _ := e.do(t, "POST", "/api/schedules", "", map[string]any{"name": "nightly", "cron": "0 2 * * *",
		"spec": map[string]any{"env": "t", "paths": []string{"ok.yaml"}}})
	if code != 201 {
		t.Fatalf("%d %v", code, sc)
	}
	if n := len(e.srv.cron.Entries()); n != 1 {
		t.Fatalf("entries=%d", n)
	}
	// fire the cron job as the scheduler would
	e.srv.cron.Entries()[0].Job.Run()
	e.srv.Wait()
	runs, _ := e.srv.st.ListRuns(5)
	if len(runs) != 1 || runs[0].Trigger != "schedule:1" || runs[0].Status != "passed" {
		t.Fatalf("%+v", runs)
	}
	id := strconv.Itoa(int(sc["id"].(float64)))
	e.do(t, "PATCH", "/api/schedules/"+id, "", map[string]any{"enabled": false})
	if n := len(e.srv.cron.Entries()); n != 0 {
		t.Fatalf("disabled schedule still registered: %d", n)
	}
	if code, _, _ := e.do(t, "DELETE", "/api/schedules/"+id, "", nil); code != 204 {
		t.Fatal("delete")
	}
	if code, _, _ := e.do(t, "DELETE", "/api/schedules/"+id, "", nil); code != 404 {
		t.Fatal("second delete should 404")
	}
}

func TestInterruptedRunsRecovered(t *testing.T) {
	dir := t.TempDir()
	st, _ := store.Open(filepath.Join(dir, "x.db"))
	id, _ := st.CreateRun(store.Spec{Env: "t"}, "api")
	_ = st.StartRun(id)
	st.Close()
	_ = os.MkdirAll(filepath.Join(dir, "c"), 0o755)
	s, err := New(Config{DBPath: filepath.Join(dir, "x.db"), CasesRoot: filepath.Join(dir, "c"), ConfigPath: "x"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, _ := s.st.GetRun(id)
	if r.Status != "error" {
		t.Fatalf("%+v", r)
	}
}

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if f() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("condition not met")
}
