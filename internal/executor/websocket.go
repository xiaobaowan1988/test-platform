package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"test-platform/internal/config"
)

// WebSocket connects, sends messages, then collects replies.
//
//	params: url (or relative path + datasource addr), headers, auth,
//	        send: [string | map], receive: N (default 0), timeout: 5s
//
// Data: messages ([]any, JSON decoded when possible), count, last.
type WebSocket struct{ env *config.Environment }

func NewWebSocket(env *config.Environment) *WebSocket { return &WebSocket{env: env} }

func (w *WebSocket) Type() string { return "ws" }

func (w *WebSocket) Execute(ctx context.Context, dsName string, params map[string]any) (*Result, error) {
	target, ok := strParam(params, "url")
	if !ok {
		return nil, fmt.Errorf("ws: params.url is required")
	}
	if strings.HasPrefix(target, "/") {
		ds, err := w.env.Datasource(dsName, "ws")
		if err != nil {
			return nil, err
		}
		target = strings.TrimRight(ds.Addr, "/") + target
	} else if dsName != "" {
		if _, err := w.env.Datasource(dsName, "ws"); err != nil {
			return nil, err
		}
	}
	timeout := 5 * time.Second
	if s, ok := strParam(params, "timeout"); ok {
		d, err := time.ParseDuration(s)
		if err != nil {
			return nil, fmt.Errorf("ws: bad timeout: %w", err)
		}
		timeout = d
	}
	want := 0
	switch n := params["receive"].(type) {
	case nil:
	case int:
		want = n
	default:
		return nil, fmt.Errorf("ws: receive must be an integer")
	}

	hdr := http.Header{}
	if h, ok := params["headers"].(map[string]any); ok {
		for k, v := range h {
			hdr.Set(k, fmt.Sprint(v))
		}
	}
	if params["auth"] != nil {
		// Sign a stand-in request so signers share one implementation.
		probe, _ := http.NewRequest("GET", strings.Replace(strings.Replace(target, "wss://", "https://", 1), "ws://", "http://", 1), nil)
		if err := applyAuth(probe, nil, params["auth"]); err != nil {
			return nil, err
		}
		for k, v := range probe.Header {
			hdr[k] = v
		}
	}

	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	conn, _, err := websocket.DefaultDialer.DialContext(dialCtx, target, hdr)
	if err != nil {
		return nil, fmt.Errorf("ws: dial: %w", err)
	}
	defer conn.Close()
	deadline := time.Now().Add(timeout)
	_ = conn.SetWriteDeadline(deadline)

	if list, ok := params["send"].([]any); ok {
		for i, m := range list {
			var err error
			switch v := m.(type) {
			case string:
				err = conn.WriteMessage(websocket.TextMessage, []byte(v))
			default:
				var b []byte
				if b, err = json.Marshal(v); err == nil {
					err = conn.WriteMessage(websocket.TextMessage, b)
				}
			}
			if err != nil {
				return nil, fmt.Errorf("ws: send[%d]: %w", i, err)
			}
		}
	}

	msgs := make([]any, 0, want)
	_ = conn.SetReadDeadline(deadline)
	go func() { // unblock reads when the caller's ctx is cancelled
		select {
		case <-ctx.Done():
			conn.Close()
		case <-dialCtx.Done():
		}
	}()
	for len(msgs) < want {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return nil, fmt.Errorf("ws: received %d/%d messages: %w", len(msgs), want, err)
		}
		if j, ok := parseJSON(data); ok {
			msgs = append(msgs, j)
		} else {
			msgs = append(msgs, string(data))
		}
	}
	var last any
	if len(msgs) > 0 {
		last = msgs[len(msgs)-1]
	}
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	raw, _ := json.Marshal(msgs)
	return &Result{Data: map[string]any{"messages": msgs, "count": int64(len(msgs)), "last": last}, Raw: string(raw)}, nil
}
