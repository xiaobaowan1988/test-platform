package generate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Block is one content block of a Messages API message.
type Block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type Message struct {
	Role    string  `json:"role"`
	Content []Block `json:"content"`
}

type Tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type Request struct {
	Model      string         `json:"model"`
	MaxTokens  int            `json:"max_tokens"`
	System     string         `json:"system"`
	Messages   []Message      `json:"messages"`
	Tools      []Tool         `json:"tools"`
	ToolChoice map[string]any `json:"tool_choice"`
}

type Response struct {
	Content    []Block `json:"content"`
	StopReason string  `json:"stop_reason"`
}

// Client talks to something implementing the Anthropic Messages API.
type Client interface {
	Messages(ctx context.Context, req *Request) (*Response, error)
}

// HTTPClient is the real implementation. The API key is only sent to BaseURL.
type HTTPClient struct {
	BaseURL string // default https://api.anthropic.com
	APIKey  string
	HTTP    *http.Client
}

func (c *HTTPClient) Messages(ctx context.Context, req *Request) (*Response, error) {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		base = "https://api.anthropic.com"
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Minute}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt) * 2 * time.Second):
			}
		}
		hreq, err := http.NewRequestWithContext(ctx, "POST", base+"/v1/messages", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		hreq.Header.Set("content-type", "application/json")
		hreq.Header.Set("x-api-key", c.APIKey)
		hreq.Header.Set("anthropic-version", "2023-06-01")
		resp, err := hc.Do(hreq)
		if err != nil {
			lastErr = err
			continue
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		switch {
		case resp.StatusCode == 429 || resp.StatusCode >= 500:
			lastErr = fmt.Errorf("anthropic api: %d %.300s", resp.StatusCode, raw)
			continue
		case resp.StatusCode >= 300:
			return nil, fmt.Errorf("anthropic api: %d %.500s", resp.StatusCode, raw)
		}
		var out Response
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("anthropic api: bad response: %w", err)
		}
		return &out, nil
	}
	return nil, lastErr
}
