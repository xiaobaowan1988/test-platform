// Package notify posts run results to chat webhooks (Feishu, Slack, WeCom, generic).
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

var client = &http.Client{Timeout: 10 * time.Second}

// Validate checks a destination without sending anything.
func Validate(typ, rawURL string) error {
	switch typ {
	case "feishu", "slack", "wecom", "generic":
	default:
		return fmt.Errorf("unknown notify type %q (feishu|slack|wecom|generic)", typ)
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("notify url must be http(s): %q", rawURL)
	}
	return nil
}

// Payload builds the provider-specific JSON body for a text message.
func Payload(typ, text string) any {
	switch typ {
	case "feishu":
		return map[string]any{"msg_type": "text", "content": map[string]any{"text": text}}
	case "wecom":
		return map[string]any{"msgtype": "text", "text": map[string]any{"content": text}}
	case "slack":
		return map[string]any{"text": text}
	default:
		return map[string]any{"text": text}
	}
}

// Send posts text to the webhook.
func Send(ctx context.Context, typ, rawURL, text string) error {
	if err := Validate(typ, rawURL); err != nil {
		return err
	}
	body, _ := json.Marshal(Payload(typ, text))
	req, err := http.NewRequestWithContext(ctx, "POST", rawURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned %d: %s", resp.StatusCode, b)
	}
	return nil
}
