package executor

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/chromedp"

	"test-platform/internal/config"
)

// Browser drives a headless Chrome through a list of UI actions.
//
//	datasource: type web (addr = the site under test; allow_hosts = extra hosts it may load from)
//	params:
//	  actions: ordered list, each item a single-key map:
//	    - goto: /login                                  (path on the datasource, or a URL on an allowed host)
//	    - fill: {selector: "[data-testid=user]", value: alice}
//	    - click: "[data-testid=submit]"
//	    - press: {selector: "#q", key: Enter}
//	    - wait_visible: "[data-testid=order-ok]"
//	    - wait_hidden: ".spinner"
//	    - wait_text: {selector: "#status", contains: "PAID"}
//	    - text: {selector: "#order-no", as: order_no}   (read into texts.order_no)
//	    - count: {selector: ".row", as: rows}           (read into counts.rows)
//	  timeout: 30s   (whole step)
//
// Data: url, title, texts, counts, console_errors ([]string; uncaught exceptions and console.error).
//
// All actions of one step share one fresh, isolated browser context (cookies and storage are
// not shared with other steps or cases), so put a complete UI flow into one step. Requests to
// hosts outside the datasource / allow_hosts are blocked, whatever the page does.
// On failure a screenshot and the page HTML are written to $TP_ARTIFACT_DIR (default
// ./test-artifacts) and their paths are part of the error. No JavaScript can be injected.
// Env: TP_CHROME_BIN (browser binary), TP_CHROME_NO_SANDBOX=1 (implied when running as root).
type Browser struct {
	env *config.Environment

	mu     sync.Mutex
	alloc  context.Context
	cancel context.CancelFunc
}

func NewBrowser(env *config.Environment) *Browser { return &Browser{env: env} }

func (b *Browser) Type() string { return "browser" }

func (b *Browser) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cancel != nil {
		b.cancel()
		b.cancel = nil
		b.alloc = nil
	}
}

func (b *Browser) allocator() (context.Context, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.alloc != nil {
		return b.alloc, nil
	}
	opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	if bin := os.Getenv("TP_CHROME_BIN"); bin != "" {
		opts = append(opts, chromedp.ExecPath(bin))
	}
	if os.Geteuid() == 0 || os.Getenv("TP_CHROME_NO_SANDBOX") == "1" {
		opts = append(opts, chromedp.NoSandbox)
	}
	actx, acancel := chromedp.NewExecAllocator(context.Background(), opts...)
	// one shared browser process; every step gets its own isolated context inside it
	bctx, bcancel := chromedp.NewContext(actx, quiet)
	if err := chromedp.Run(bctx); err != nil {
		bcancel()
		acancel()
		return nil, fmt.Errorf("browser: cannot start Chrome (set TP_CHROME_BIN?): %w", err)
	}
	b.alloc, b.cancel = bctx, func() { bcancel(); acancel() }
	return bctx, nil
}

// quiet drops chromedp's own log lines: newer Chrome versions emit protocol values this cdproto
// does not know ("unknown IPAddressSpace ..."), which is harmless noise for the actions we use.
var quiet = chromedp.WithErrorf(func(string, ...any) {})

type uiAction struct {
	kind string
	args map[string]any
	arg  string
}

func parseActions(params map[string]any) ([]uiAction, error) {
	list, ok := params["actions"].([]any)
	if !ok || len(list) == 0 {
		return nil, fmt.Errorf("browser: params.actions must be a non-empty list")
	}
	var out []uiAction
	for i, it := range list {
		m, ok := it.(map[string]any)
		if !ok || len(m) != 1 {
			return nil, fmt.Errorf("browser: action %d must be a map with exactly one key", i+1)
		}
		for k, v := range m {
			a := uiAction{kind: k}
			switch k {
			case "goto", "click", "wait_visible", "wait_hidden":
				s, ok := v.(string)
				if !ok || s == "" {
					return nil, fmt.Errorf("browser: action %d (%s) needs a non-empty string", i+1, k)
				}
				a.arg = s
			case "fill", "press", "wait_text", "text", "count":
				mm, ok := v.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("browser: action %d (%s) needs a map", i+1, k)
				}
				a.args = mm
				if sel, _ := mm["selector"].(string); sel == "" {
					return nil, fmt.Errorf("browser: action %d (%s) needs selector", i+1, k)
				}
				need := map[string]string{"fill": "value", "press": "key", "wait_text": "contains", "text": "as", "count": "as"}[k]
				if _, ok := mm[need]; !ok {
					return nil, fmt.Errorf("browser: action %d (%s) needs %s", i+1, k, need)
				}
			default:
				return nil, fmt.Errorf("browser: action %d: unknown action %q", i+1, k)
			}
			out = append(out, a)
		}
	}
	return out, nil
}

func (b *Browser) Execute(ctx context.Context, dsName string, params map[string]any) (*Result, error) {
	ds, err := b.env.Datasource(dsName, "web")
	if err != nil {
		return nil, err
	}
	actions, err := parseActions(params)
	if err != nil {
		return nil, err
	}
	timeout := 30 * time.Second
	if s, ok := strParam(params, "timeout"); ok {
		if timeout, err = time.ParseDuration(s); err != nil {
			return nil, fmt.Errorf("browser: bad timeout: %w", err)
		}
	}
	base, err := url.Parse(ds.Addr)
	if err != nil || base.Host == "" {
		return nil, fmt.Errorf("browser: datasource %q has an invalid addr", dsName)
	}
	allowed := map[string]bool{strings.ToLower(base.Hostname()): true}
	for _, h := range ds.AllowHosts {
		allowed[strings.ToLower(h)] = true
	}

	alloc, err := b.allocator()
	if err != nil {
		return nil, err
	}
	// Isolated browser context per step; ends when the step ends.
	tabCtx, cancelTab := chromedp.NewContext(alloc, chromedp.WithNewBrowserContext())
	defer cancelTab()
	// create the tab on tabCtx: its lifetime must not end with the step timeout, or the
	// failure screenshot could no longer be taken
	if err := chromedp.Run(tabCtx); err != nil {
		return nil, fmt.Errorf("browser: cannot open a tab: %w", err)
	}
	runCtx, cancelRun := context.WithTimeout(tabCtx, timeout)
	defer cancelRun()
	// the caller's cancellation (case timeout) also stops the browser work
	stop := context.AfterFunc(ctx, cancelRun)
	defer stop()

	var (
		cmu     sync.Mutex
		console []string
		blocked []string
	)
	chromedp.ListenTarget(runCtx, func(ev any) {
		switch e := ev.(type) {
		case *runtime.EventExceptionThrown:
			cmu.Lock()
			console = append(console, "exception: "+exceptionText(e))
			cmu.Unlock()
		case *runtime.EventConsoleAPICalled:
			if e.Type == runtime.APITypeError {
				var parts []string
				for _, a := range e.Args {
					parts = append(parts, strings.Trim(string(a.Value), `"`)+a.Description)
				}
				cmu.Lock()
				console = append(console, "console.error: "+strings.Join(parts, " "))
				cmu.Unlock()
			}
		case *fetch.EventRequestPaused:
			go func() { // must not block the event loop
				c := chromedp.FromContext(runCtx)
				if c == nil || c.Target == nil {
					return
				}
				exec := cdp.WithExecutor(runCtx, c.Target)
				if requestAllowed(e.Request.URL, allowed) {
					_ = fetch.ContinueRequest(e.RequestID).Do(exec)
					return
				}
				cmu.Lock()
				blocked = append(blocked, e.Request.URL)
				cmu.Unlock()
				_ = fetch.FailRequest(e.RequestID, network.ErrorReasonBlockedByClient).Do(exec)
			}()
		}
	})

	res := &Result{Data: map[string]any{
		"texts": map[string]any{}, "counts": map[string]any{}, "console_errors": []any{}, "url": "", "title": "",
	}}
	texts := res.Data["texts"].(map[string]any)
	counts := res.Data["counts"].(map[string]any)

	runErr := chromedp.Run(runCtx, fetch.Enable(), runtime.Enable())
	for i := 0; runErr == nil && i < len(actions); i++ {
		a := actions[i]
		if runErr = b.do(runCtx, base, allowed, a, texts, counts); runErr != nil {
			runErr = fmt.Errorf("action %d (%s): %w", i+1, a.kind, runErr)
		}
	}

	var loc, title string
	_ = chromedp.Run(runCtx, chromedp.Location(&loc), chromedp.Title(&title))
	res.Data["url"], res.Data["title"] = loc, title
	cmu.Lock()
	for _, c := range console {
		res.Data["console_errors"] = append(res.Data["console_errors"].([]any), c)
	}
	blockedCopy := append([]string(nil), blocked...)
	cmu.Unlock()
	res.Raw = fmt.Sprintf("url=%s title=%q texts=%v counts=%v console_errors=%d", loc, title, texts, counts, len(console))

	if runErr != nil {
		msg := runErr.Error()
		if runCtx.Err() == context.DeadlineExceeded {
			msg += fmt.Sprintf(" (step timeout %s)", timeout)
		}
		if len(blockedCopy) > 0 {
			msg += fmt.Sprintf(" [blocked requests to hosts outside the allowlist: %s]", strings.Join(blockedCopy, ", "))
		}
		if paths := saveArtifacts(tabCtx, dsName); paths != "" {
			msg += " [" + paths + "]"
		}
		return res, fmt.Errorf("browser: %s", msg)
	}
	return res, nil
}

func (b *Browser) do(ctx context.Context, base *url.URL, allowed map[string]bool, a uiAction, texts, counts map[string]any) error {
	sel, _ := a.args["selector"].(string)
	switch a.kind {
	case "goto":
		target := a.arg
		u, err := url.Parse(target)
		if err != nil {
			return err
		}
		if !u.IsAbs() {
			u = base.ResolveReference(u)
		}
		if !requestAllowed(u.String(), allowed) || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("refusing to open %s: host not allowed", u)
		}
		return chromedp.Run(ctx, chromedp.Navigate(u.String()))
	case "click":
		return chromedp.Run(ctx, chromedp.Click(a.arg, chromedp.ByQuery, chromedp.NodeVisible))
	case "fill":
		return chromedp.Run(ctx, chromedp.WaitVisible(sel, chromedp.ByQuery),
			chromedp.SetValue(sel, "", chromedp.ByQuery), chromedp.SendKeys(sel, fmt.Sprint(a.args["value"]), chromedp.ByQuery))
	case "press":
		return chromedp.Run(ctx, chromedp.SendKeys(sel, keyOf(fmt.Sprint(a.args["key"])), chromedp.ByQuery))
	case "wait_visible":
		return chromedp.Run(ctx, chromedp.WaitVisible(a.arg, chromedp.ByQuery))
	case "wait_hidden":
		return chromedp.Run(ctx, chromedp.WaitNotPresent(a.arg, chromedp.ByQuery))
	case "wait_text":
		want := fmt.Sprint(a.args["contains"])
		var last string
		for {
			if err := chromedp.Run(ctx, chromedp.Text(sel, &last, chromedp.ByQuery, chromedp.AtLeast(0))); err == nil && strings.Contains(last, want) {
				return nil
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("text of %q never contained %q (last: %q)", sel, want, truncate(last, 120))
			case <-time.After(100 * time.Millisecond):
			}
		}
	case "text":
		var t string
		if err := chromedp.Run(ctx, chromedp.Text(sel, &t, chromedp.ByQuery)); err != nil {
			return err
		}
		texts[fmt.Sprint(a.args["as"])] = strings.TrimSpace(t)
		return nil
	case "count":
		var n int
		if err := chromedp.Run(ctx, chromedp.Evaluate(fmt.Sprintf("document.querySelectorAll(%s).length", jsString(sel)), &n)); err != nil {
			return err
		}
		counts[fmt.Sprint(a.args["as"])] = int64(n)
		return nil
	}
	return fmt.Errorf("unknown action %q", a.kind)
}

func keyOf(k string) string {
	switch strings.ToLower(k) {
	case "enter":
		return "\r"
	case "tab":
		return "\t"
	case "escape", "esc":
		return "\x1b"
	}
	return k
}

// jsString quotes s as a JavaScript string literal. The only script the platform runs is built
// from this and a fixed template, so user input can never become code.
func jsString(s string) string {
	var sb strings.Builder
	sb.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			sb.WriteByte('\\')
			sb.WriteRune(r)
		case r < 0x20 || r == 0x2028 || r == 0x2029:
			fmt.Fprintf(&sb, `\u%04x`, r)
		default:
			sb.WriteRune(r)
		}
	}
	sb.WriteByte('"')
	return sb.String()
}

func requestAllowed(raw string, allowed map[string]bool) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch u.Scheme {
	case "data", "blob", "about":
		return true
	case "http", "https", "ws", "wss":
		return allowed[strings.ToLower(u.Hostname())]
	}
	return false
}

func exceptionText(e *runtime.EventExceptionThrown) string {
	d := e.ExceptionDetails
	if d == nil {
		return "unknown"
	}
	if d.Exception != nil && d.Exception.Description != "" {
		return d.Exception.Description
	}
	return d.Text
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

// saveArtifacts writes a screenshot and the page HTML for a failed step; best effort.
func saveArtifacts(tabCtx context.Context, label string) string {
	ctx, cancel := context.WithTimeout(tabCtx, 5*time.Second)
	defer cancel()
	dir := os.Getenv("TP_ARTIFACT_DIR")
	if dir == "" {
		dir = "test-artifacts"
	}
	if os.MkdirAll(dir, 0o755) != nil {
		return ""
	}
	base := filepath.Join(dir, fmt.Sprintf("%s-%d", unsafeName.ReplaceAllString(label, "_"), time.Now().UnixNano()))
	var png []byte
	var html string
	var out []string
	if chromedp.Run(ctx, chromedp.FullScreenshot(&png, 90)) == nil && os.WriteFile(base+".png", png, 0o644) == nil {
		out = append(out, "screenshot: "+base+".png")
	}
	if chromedp.Run(ctx, chromedp.OuterHTML("html", &html, chromedp.ByQuery)) == nil && os.WriteFile(base+".html", []byte(html), 0o644) == nil {
		out = append(out, "html: "+base+".html")
	}
	return strings.Join(out, ", ")
}
