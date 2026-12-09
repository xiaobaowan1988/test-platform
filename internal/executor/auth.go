package executor

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Signer mutates an outgoing request (auth headers, signatures). body is the
// exact payload that will be sent (nil for none). cfg is the step's `auth:` map.
// Custom signers can be added from Go with RegisterSigner and then used in YAML
// via `auth: {type: <name>, ...}`.
type Signer func(req *http.Request, body []byte, cfg map[string]any) error

var (
	signerMu sync.RWMutex
	signers  = map[string]Signer{
		"bearer":      signBearer,
		"basic":       signBasic,
		"api_key":     signAPIKey,
		"hmac_sha256": signHMAC,
	}
)

func RegisterSigner(name string, s Signer) {
	signerMu.Lock()
	defer signerMu.Unlock()
	signers[name] = s
}

func applyAuth(req *http.Request, body []byte, v any) error {
	if v == nil {
		return nil
	}
	cfg, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("auth must be a map")
	}
	typ, _ := cfg["type"].(string)
	signerMu.RLock()
	s, ok := signers[typ]
	signerMu.RUnlock()
	if !ok {
		return fmt.Errorf("auth: unknown type %q", typ)
	}
	return s(req, body, cfg)
}

func cfgStr(cfg map[string]any, key, def string) string {
	if s, ok := cfg[key].(string); ok && s != "" {
		return s
	}
	return def
}

func signBearer(req *http.Request, _ []byte, cfg map[string]any) error {
	t := cfgStr(cfg, "token", "")
	if t == "" {
		return fmt.Errorf("auth bearer: token is required")
	}
	req.Header.Set("Authorization", "Bearer "+t)
	return nil
}

func signBasic(req *http.Request, _ []byte, cfg map[string]any) error {
	req.SetBasicAuth(cfgStr(cfg, "username", ""), cfgStr(cfg, "password", ""))
	return nil
}

func signAPIKey(req *http.Request, _ []byte, cfg map[string]any) error {
	v := cfgStr(cfg, "value", "")
	if v == "" {
		return fmt.Errorf("auth api_key: value is required")
	}
	req.Header.Set(cfgStr(cfg, "header", "X-API-Key"), v)
	return nil
}

// signHMAC sets <timestamp_header> (unix seconds), optional <key_header>, and
// <header> = hex(HMAC-SHA256(secret, METHOD "\n" URI "\n" TIMESTAMP "\n" BODY)).
func signHMAC(req *http.Request, body []byte, cfg map[string]any) error {
	secret := cfgStr(cfg, "secret", "")
	if secret == "" {
		return fmt.Errorf("auth hmac_sha256: secret is required")
	}
	ts := cfgStr(cfg, "timestamp", strconv.FormatInt(time.Now().Unix(), 10))
	m := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(m, "%s\n%s\n%s\n", req.Method, req.URL.RequestURI(), ts)
	m.Write(body)
	req.Header.Set(cfgStr(cfg, "timestamp_header", "X-Timestamp"), ts)
	if k := cfgStr(cfg, "key", ""); k != "" {
		req.Header.Set(cfgStr(cfg, "key_header", "X-Key"), k)
	}
	req.Header.Set(cfgStr(cfg, "header", "X-Signature"), hex.EncodeToString(m.Sum(nil)))
	return nil
}
