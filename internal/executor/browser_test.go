package executor_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"test-platform/internal/report"
	"test-platform/internal/suite"
)

func chromeOrSkip(t *testing.T) {
	t.Helper()
	if os.Getenv("TP_CHROME_BIN") != "" {
		return
	}
	if m, _ := filepath.Glob("/opt/pw-browsers/chromium-*/chrome-linux64/chrome"); len(m) > 0 {
		t.Setenv("TP_CHROME_BIN", m[0])
		return
	}
	for _, n := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if _, err := exec.LookPath(n); err == nil {
			return // chromedp finds it on PATH
		}
	}
	t.Skip("no Chrome: set TP_CHROME_BIN")
}

const shopPage = `<!doctype html><title>Shop</title>
<input data-testid="sku"><button data-testid="submit" onclick="place()">Order</button>
<div id="msg" style="display:none" data-testid="order-ok"></div>
<ul><li class="row">a</li><li class="row">b</li><li class="row">c</li></ul>
<script>
async function place(){
  const r = await fetch('/api/orders',{method:'POST',body:document.querySelector('[data-testid=sku]').value});
  const j = await r.json();
  setTimeout(()=>{const m=document.getElementById('msg');m.textContent='order '+j.id;m.style.display='block'},300);
}
</script>`

const brokenPage = `<!doctype html><title>Broken</title><div id=x>hi</div>
<script>console.error("boom from page"); setTimeout(()=>{throw new Error("late failure")},50)</script>
<img src="http://203.0.113.9/tracker.png">`

func run(t *testing.T, base, caseYAML string) *report.CaseReport {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TP_ARTIFACT_DIR", filepath.Join(dir, "artifacts"))
	cfg := filepath.Join(dir, "ds.yaml")
	os.WriteFile(cfg, []byte(fmt.Sprintf("environments:\n  staging:\n    datasources:\n      site: {type: web, env: staging, addr: %q}\n", base)), 0o600)
	cf := filepath.Join(dir, "case.yaml")
	os.WriteFile(cf, []byte(caseYAML), 0o600)
	rs, err := suite.Run(context.Background(), suite.Options{ConfigPath: cfg, Env: "staging", Paths: []string{cf}})
	if err != nil || len(rs) != 1 {
		t.Fatalf("%v %+v", err, rs)
	}
	return rs[0]
}

func site(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, shopPage)
		case "/broken":
			fmt.Fprint(w, brokenPage)
		case "/set":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "secret", Path: "/"})
			fmt.Fprint(w, `<div id=r>set</div>`)
		case "/whoami":
			c, err := r.Cookie("sid")
			who := "anon"
			if err == nil {
				who = c.Value
			}
			fmt.Fprintf(w, `<div id=r>%s</div>`, who)
		case "/api/orders":
			fmt.Fprint(w, `{"id":"o-42"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestBrowserFlow(t *testing.T) {
	chromeOrSkip(t)
	r := run(t, site(t), `
name: ui order
env: staging
steps:
  - name: place order in the UI
    type: browser
    datasource: site
    params:
      actions:
        - goto: /
        - fill: {selector: "[data-testid=sku]", value: "sku-1"}
        - click: "[data-testid=submit]"
        - wait_visible: "[data-testid=order-ok]"
        - wait_text: {selector: "#msg", contains: "o-42"}
        - text: {selector: "#msg", as: msg}
        - count: {selector: ".row", as: rows}
    assert:
      - texts.msg == "order o-42"
      - counts.rows == 3
      - title == "Shop"
      - len(console_errors) == 0
`)
	if r.Status != report.Passed {
		t.Fatalf("%s: %+v", r.Reason, r.Steps)
	}
}

func TestBrowserFailureWritesArtifactsAndReportsWhy(t *testing.T) {
	chromeOrSkip(t)
	r := run(t, site(t), `
name: ui missing element
env: staging
steps:
  - name: wait for something that never shows
    type: browser
    datasource: site
    params:
      timeout: 3s
      actions:
        - goto: /
        - wait_visible: "#does-not-exist"
`)
	if r.Status != report.Failed {
		t.Fatalf("want failed, got %s", r.Status)
	}
	f := r.Failure()
	if f == nil || !strings.Contains(f.Error, "screenshot:") || !strings.Contains(f.Error, "step timeout") {
		t.Fatalf("error should mention timeout and artifacts: %+v", f)
	}
	i := strings.Index(f.Error, "screenshot: ")
	path := f.Error[i+len("screenshot: "):]
	path = path[:strings.Index(path, ".png")+4]
	if st, err := os.Stat(path); err != nil || st.Size() < 500 {
		t.Fatalf("screenshot missing: %v", err)
	}
}

func TestBrowserCollectsConsoleErrorsAndBlocksOtherHosts(t *testing.T) {
	chromeOrSkip(t)
	// the page loads an image from a host outside the allowlist; the request must be blocked and the
	// assertion on console errors must see what the page logged.
	r := run(t, site(t), `
name: ui console
env: staging
steps:
  - name: broken page
    type: browser
    datasource: site
    params:
      actions:
        - goto: /broken
        - wait_text: {selector: "#x", contains: hi}
        - wait_visible: "#x"
    assert:
      - len(console_errors) >= 1
      - any(console_errors, {# contains "boom from page"})
`)
	if r.Status != report.Passed {
		t.Fatalf("%s %+v", r.Reason, r.Steps)
	}
	r = run(t, site(t), `
name: ui offsite goto
env: staging
steps:
  - name: leave the allowlist
    type: browser
    datasource: site
    params:
      actions:
        - goto: "http://203.0.113.9/"
`)
	if r.Status != report.Failed || !strings.Contains(r.Failure().Error, "host not allowed") {
		t.Fatalf("offsite goto must be refused: %s %+v", r.Status, r.Failure())
	}
}

func TestBrowserRejectsBadActions(t *testing.T) {
	chromeOrSkip(t)
	for name, actions := range map[string]string{
		"unknown":     "- eval: alert(1)",
		"no selector": "- fill: {value: x}",
		"two keys":    "- {click: a, goto: /}",
	} {
		r := run(t, site(t), "name: bad\nenv: staging\nsteps:\n  - name: s\n    type: browser\n    datasource: site\n    params:\n      actions:\n        "+actions+"\n")
		if r.Status != report.Failed {
			t.Errorf("%s: want failed, got %s", name, r.Status)
		}
	}
}

func TestBrowserBlocksRequestsTheSitePlaysOutsideTheAllowlist(t *testing.T) {
	chromeOrSkip(t)
	var hits atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer other.Close()
	// same machine, different host name than the datasource (127.0.0.1 vs localhost)
	evil := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, evil+"/r", http.StatusFound)
		default:
			fmt.Fprintf(w, `<div id=ok>x</div><img src=%q><script>fetch(%q,{mode:'no-cors'}); fetch(%q)</script>`, evil+"/img", evil+"/fetch", evil+"/cors")
		}
	}))
	defer app.Close()
	r := run(t, app.URL, `
name: exfiltration attempts
env: staging
steps:
  - name: page tries to call out
    type: browser
    datasource: site
    params:
      actions:
        - goto: /
        - wait_visible: "#ok"
  - name: server redirects off-site
    type: browser
    datasource: site
    params:
      timeout: 5s
      actions:
        - goto: /redirect
`)
	// the redirect target is refused: the step ends in an error, never in a page from the other host
	if r.Status != report.Failed {
		t.Fatalf("redirect off-site should fail the step, got %s", r.Status)
	}
	time.Sleep(300 * time.Millisecond)
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d requests reached a host outside the allowlist", n)
	}
}

func TestBrowserStepsAreIsolatedAndParallelSafe(t *testing.T) {
	chromeOrSkip(t)
	base := site(t)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "ds.yaml")
	os.WriteFile(cfg, []byte(fmt.Sprintf("environments:\n  staging:\n    datasources:\n      site: {type: web, env: staging, addr: %q}\n", base)), 0o600)
	var paths []string
	for i := 0; i < 4; i++ {
		p := filepath.Join(dir, fmt.Sprintf("c%d.yaml", i))
		os.WriteFile(p, []byte(fmt.Sprintf(`
name: isolation %d
env: staging
steps:
  - name: log in (cookie set)
    type: browser
    datasource: site
    params: {actions: [{goto: /set}, {wait_visible: "#r"}]}
  - name: another step must not see the cookie
    type: browser
    datasource: site
    params: {actions: [{goto: /whoami}, {text: {selector: "#r", as: who}}]}
    assert: ["texts.who == 'anon'"]
`, i)), 0o600)
		paths = append(paths, p)
	}
	rs, err := suite.Run(context.Background(), suite.Options{ConfigPath: cfg, Env: "staging", Paths: paths, Jobs: 4})
	if err != nil || len(rs) != 4 {
		t.Fatalf("%v", err)
	}
	for _, r := range rs {
		if r.Status != report.Passed {
			t.Errorf("%s: %s %+v", r.Name, r.Status, r.Failure())
		}
	}
}
