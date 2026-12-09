package suite

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"test-platform/internal/report"
)

func write(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func caseYAML(name, url string, tags string) string {
	return fmt.Sprintf(`name: %s
tags: [%s]
steps:
  - name: call
    type: http
    params: {url: "%s"}
    assert: ["status_code == 200"]
`, name, tags, url)
}

func TestTagsAndParallelism(t *testing.T) {
	var cur, peak int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&cur, 1)
		for {
			p := atomic.LoadInt32(&peak)
			if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
		atomic.AddInt32(&cur, -1)
	}))
	defer srv.Close()

	dir := t.TempDir()
	for i := 0; i < 4; i++ {
		write(t, dir, fmt.Sprintf("c%d.yaml", i), caseYAML(fmt.Sprintf("case%d", i), srv.URL, "smoke"))
	}
	write(t, dir, "slow.yaml", caseYAML("other", srv.URL, "nightly"))
	cfg := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(cfg, []byte("environments:\n  t: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var seen int32
	rs, err := Run(context.Background(), Options{ConfigPath: cfg, Env: "t", Paths: []string{dir}, Tags: []string{"smoke"}, Jobs: 4,
		OnResult: func(*report.CaseReport) { atomic.AddInt32(&seen, 1) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 4 || seen != 4 {
		t.Fatalf("tag filter: got %d cases, %d callbacks", len(rs), seen)
	}
	for i, r := range rs {
		if r.Status != report.Passed || r.Name != fmt.Sprintf("case%d", i) {
			t.Fatalf("order/status wrong at %d: %+v", i, r)
		}
	}
	if peak < 2 {
		t.Fatalf("expected parallel execution, peak concurrency=%d", peak)
	}

	// -j 1 is sequential
	atomic.StoreInt32(&peak, 0)
	if _, err := Run(context.Background(), Options{ConfigPath: cfg, Env: "t", Paths: []string{dir}, Tags: []string{"smoke"}, Jobs: 1}); err != nil {
		t.Fatal(err)
	}
	if peak != 1 {
		t.Fatalf("peak=%d", peak)
	}

	if _, err := LoadCases([]string{dir}, []string{"nope"}); err == nil {
		t.Fatal("no match should error")
	}
}

func TestCancelledRunSkipsRemaining(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.yaml", caseYAML("a", "http://127.0.0.1:1", "x"))
	cfg := filepath.Join(t.TempDir(), "cfg.yaml")
	_ = os.WriteFile(cfg, []byte("environments:\n  t: {}\n"), 0o600)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rs, err := Run(ctx, Options{ConfigPath: cfg, Env: "t", Paths: []string{dir}})
	if err != nil || rs[0].Status != report.Skipped {
		t.Fatalf("%v %+v", err, rs)
	}
}
