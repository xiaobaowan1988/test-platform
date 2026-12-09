package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"test-platform/internal/config"
)

// HTTP performs a request. params: method, url, headers, body.
// A relative url (starting with "/") is joined with the datasource addr.
// Non-2xx statuses are NOT errors: assert on status_code instead.
type HTTP struct {
	env    *config.Environment
	client *http.Client
}

func NewHTTP(env *config.Environment) *HTTP {
	return &HTTP{env: env, client: &http.Client{Timeout: 30 * time.Second}}
}

func (h *HTTP) Type() string { return "http" }

func (h *HTTP) Execute(ctx context.Context, dsName string, params map[string]any) (*Result, error) {
	method, _ := strParam(params, "method")
	if method == "" {
		method = "GET"
	}
	target, ok := strParam(params, "url")
	if !ok {
		return nil, fmt.Errorf("http: params.url is required")
	}
	if strings.HasPrefix(target, "/") {
		if dsName == "" {
			return nil, fmt.Errorf("http: relative url %q needs a datasource", target)
		}
		ds, err := h.env.Datasource(dsName, "http")
		if err != nil {
			return nil, err
		}
		target = strings.TrimRight(ds.Addr, "/") + target
	}

	body, ctype, err := encodeBody(params["body"])
	if err != nil {
		return nil, err
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, strings.ToUpper(method), target, rdr)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if hdrs, ok := params["headers"].(map[string]any); ok {
		for k, v := range hdrs {
			req.Header.Set(k, fmt.Sprint(v))
		}
	}

	if err := applyAuth(req, body, params["auth"]); err != nil {
		return nil, err
	}

	resp, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, fmt.Errorf("http: read body: %w", err)
	}

	headers := map[string]any{}
	for k, v := range resp.Header {
		headers[strings.ToLower(k)] = strings.Join(v, ",")
	}
	var parsed any = string(raw)
	if j, ok := parseJSON(raw); ok {
		parsed = j
	}
	return &Result{
		Data: map[string]any{"status_code": int64(resp.StatusCode), "headers": headers, "body": parsed},
		Raw:  string(raw),
	}, nil
}

// encodeBody turns a YAML body into request bytes: strings are sent as-is,
// maps/lists as JSON.
func encodeBody(b any) ([]byte, string, error) {
	switch v := b.(type) {
	case nil:
		return nil, "", nil
	case string:
		return []byte(v), "", nil
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return nil, "", fmt.Errorf("body: %w", err)
		}
		return data, "application/json", nil
	}
}
