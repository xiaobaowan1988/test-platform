// Package selftest answers one question about the platform itself: does it reach the RIGHT
// verdict? A test platform that reports "passed" for a broken system (false pass) or "failed"
// for a healthy one (false fail) is worse than none, so this runs a corpus of cases whose
// correct verdict is known in advance against a built-in target service, and compares.
//
// It needs no external services. It cannot prove the platform "does all testing" (nothing can);
// it proves the verdict logic, safety guards and lifecycle guarantees hold on this build.
package selftest

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"test-platform/internal/report"
	"test-platform/internal/suite"
)

// Verdict is what the platform decided about a case.
type Verdict string

const (
	Pass   Verdict = "pass"
	Fail   Verdict = "fail"
	Skip   Verdict = "skip"
	Reject Verdict = "reject" // case refused at load/validation time, never executed
)

// Check is one case with a known correct verdict.
type Check struct {
	Name   string
	Guards string    // the failure mode this check protects against
	YAML   string    // %BASE% is not needed: the target is reachable as {{.base_url}}
	Copies int       // run N copies in parallel (default 1)
	Want   []Verdict // acceptable verdicts (any of)
	// Verify inspects what the target saw and the produced reports; nil = nothing more to check.
	Verify func(t *Target, rs []*report.CaseReport) error
}

// Outcome is the result of one check.
type Outcome struct {
	Name   string    `json:"name"`
	Guards string    `json:"guards"`
	OK     bool      `json:"ok"`
	Got    Verdict   `json:"got"`
	Want   []Verdict `json:"want"`
	Detail string    `json:"detail,omitempty"`
}

// Target is the built-in service the corpus runs against; it counts what reaches it.
type Target struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func (t *Target) Hits(key string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.hits[key]
}

func (t *Target) hit(key string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.hits[key]++
	return t.hits[key]
}

func newTarget() *Target {
	t := &Target{hits: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"code":0,"data":{"id":42,"name":"widget"}}`)
	})
	mux.HandleFunc("/boom", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		fmt.Fprint(w, `{"code":500}`)
	})
	mux.HandleFunc("/flaky", func(w http.ResponseWriter, r *http.Request) { // 2 failures, then healthy
		if n := t.hit("flaky-" + r.URL.Query().Get("k")); n <= 2 {
			w.WriteHeader(503)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	})
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
		}
		fmt.Fprint(w, `{"ok":true}`)
	})
	mux.HandleFunc("/hit", func(w http.ResponseWriter, r *http.Request) {
		t.hit("hit-" + r.URL.Query().Get("tag"))
		fmt.Fprint(w, `{"ok":true}`)
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"v":%q}`, r.URL.Query().Get("v"))
	})
	t.srv = httptest.NewServer(mux)
	return t
}

// Run executes the whole corpus.
func Run(ctx context.Context) ([]Outcome, error) {
	t := newTarget()
	defer t.srv.Close()
	dir, err := os.MkdirTemp("", "tp-selftest-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	cfg := filepath.Join(dir, "ds.yaml")
	conf := fmt.Sprintf(`environments:
  staging:
    vars: {base_url: %q}
    datasources:
      stg_db:  {type: mysql, env: staging, dsn: "u:p@tcp(127.0.0.1:1)/x"}
      prod_db: {type: mysql, env: production, dsn: "u:p@tcp(127.0.0.1:1)/x"}
      stg_redis: {type: redis, env: staging, addr: "127.0.0.1:1"}
`, t.srv.URL)
	if err := os.WriteFile(cfg, []byte(conf), 0o600); err != nil {
		return nil, err
	}

	var out []Outcome
	for i, c := range corpus() {
		out = append(out, runCheck(ctx, t, dir, cfg, i, c))
	}
	return out, nil
}

func runCheck(ctx context.Context, t *Target, dir, cfg string, idx int, c Check) Outcome {
	o := Outcome{Name: c.Name, Guards: c.Guards, Want: c.Want}
	n := c.Copies
	if n < 1 {
		n = 1
	}
	cdir := filepath.Join(dir, fmt.Sprintf("c%02d", idx))
	_ = os.MkdirAll(cdir, 0o755)
	for i := 0; i < n; i++ {
		_ = os.WriteFile(filepath.Join(cdir, fmt.Sprintf("case%d.yaml", i)), []byte(c.YAML), 0o600)
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	rs, err := suite.Run(cctx, suite.Options{ConfigPath: cfg, Env: "staging", Paths: []string{cdir}, Jobs: n})

	switch {
	case err != nil:
		o.Got, o.Detail = Reject, err.Error()
	default:
		o.Got = Pass
		for _, r := range rs {
			switch r.Status {
			case report.Failed:
				o.Got = Fail
				if f := r.Failure(); f != nil {
					o.Detail = f.Error
				} else {
					o.Detail = r.Reason
				}
			case report.Skipped:
				if o.Got == Pass {
					o.Got = Skip
				}
			}
		}
	}
	o.OK = false
	for _, w := range c.Want {
		if o.Got == w {
			o.OK = true
		}
	}
	if !o.OK {
		o.Detail = fmt.Sprintf("wrong verdict %q (want %v). %s", o.Got, c.Want, o.Detail)
		return o
	}
	if c.Verify != nil {
		if err := c.Verify(t, rs); err != nil {
			o.OK = false
			o.Detail = err.Error()
		}
	}
	return o
}

// Summary renders outcomes as text; ok is true when every verdict was as expected.
func Summary(out []Outcome) (text string, ok bool) {
	var b strings.Builder
	bad := 0
	for _, o := range out {
		mark := "ok  "
		if !o.OK {
			mark, bad = "FAIL", bad+1
		}
		fmt.Fprintf(&b, "%s  %-34s %s\n", mark, o.Name, o.Guards)
		if !o.OK {
			fmt.Fprintf(&b, "      -> %s\n", strings.ReplaceAll(strings.TrimSpace(o.Detail), "\n", "\n         "))
		}
	}
	fmt.Fprintf(&b, "\n%d/%d checks gave the correct verdict\n", len(out)-bad, len(out))
	return b.String(), bad == 0
}
