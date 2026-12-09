package executor

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"test-platform/internal/config"
	"test-platform/internal/guard"
)

// ES is a thin REST client. params: method, path, body, ignore_status (list).
// Responses with status >= 400 are errors unless listed in ignore_status.
type ES struct {
	env    *config.Environment
	client *http.Client
}

func NewES(env *config.Environment) *ES {
	return &ES{env: env, client: &http.Client{Timeout: 30 * time.Second}}
}

func (e *ES) Type() string { return "es" }

func (e *ES) Execute(ctx context.Context, dsName string, params map[string]any) (*Result, error) {
	method, _ := strParam(params, "method")
	if method == "" {
		method = "GET"
	}
	path, ok := strParam(params, "path")
	if !ok {
		return nil, fmt.Errorf("es: params.path is required")
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if err := guard.CheckES(method, path); err != nil {
		return nil, err
	}
	ds, err := e.env.Datasource(dsName, "es")
	if err != nil {
		return nil, err
	}
	body, ctype, err := encodeBody(params["body"])
	if err != nil {
		return nil, err
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, strings.ToUpper(method), strings.TrimRight(ds.Addr, "/")+path, rdr)
	if err != nil {
		return nil, fmt.Errorf("es: %w", err)
	}
	if body != nil && ctype == "" {
		ctype = "application/json" // raw string bodies (e.g. _bulk) are still JSON/NDJSON
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if ds.Username != "" {
		req.SetBasicAuth(ds.Username, ds.Password)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("es: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, fmt.Errorf("es: read body: %w", err)
	}

	if resp.StatusCode >= 400 && !ignored(params["ignore_status"], resp.StatusCode) {
		return nil, fmt.Errorf("es: %s %s -> %d: %s", method, path, resp.StatusCode, truncate(string(raw), 300))
	}
	var parsed any = string(raw)
	if j, ok := parseJSON(raw); ok {
		parsed = j
	}
	return &Result{
		Data: map[string]any{"status_code": int64(resp.StatusCode), "body": parsed},
		Raw:  string(raw),
	}, nil
}

func ignored(v any, code int) bool {
	list, _ := v.([]any)
	for _, x := range list {
		if n, ok := x.(int); ok && n == code {
			return true
		}
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
