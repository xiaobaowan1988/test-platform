package generate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// Backend produces the structured result for one prompt. The only production
// implementation shells out to the Claude Code CLI; no HTTP API is called by
// this program.
type Backend interface {
	Complete(ctx context.Context, system, user string) (json.RawMessage, error)
}

// CLI runs `claude -p` headlessly. Hardening, because the prompt contains an
// untrusted diff: every built-in tool is disabled (the model can only answer),
// MCP servers/skills/settings are not loaded, nothing is persisted, the process
// starts in an empty temporary directory, and only an allowlist of environment
// variables is passed on (so datasource passwords never reach it).
type CLI struct {
	Bin       string        // default "claude"
	Model     string        // optional; empty = the CLI's default
	Timeout   time.Duration // default 5m
	PassEnv   []string      // extra env var names to pass through
	ExtraArgs []string
}

var envAllowPrefixes = []string{"ANTHROPIC_", "CLAUDE_", "AWS_", "GOOGLE_", "CLOUD_ML_", "VERTEX_", "AZURE_", "LC_", "XDG_", "SSL_CERT_", "NODE_"}
var envAllowNames = map[string]bool{
	"PATH": true, "HOME": true, "USER": true, "LOGNAME": true, "SHELL": true, "LANG": true, "TERM": true, "TMPDIR": true, "TZ": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "http_proxy": true, "https_proxy": true, "no_proxy": true,
	"REQUESTS_CA_BUNDLE": true, "CURL_CA_BUNDLE": true, "USERPROFILE": true, "APPDATA": true, "SYSTEMROOT": true,
}

func (c *CLI) env() []string {
	extra := map[string]bool{}
	for _, n := range c.PassEnv {
		extra[n] = true
	}
	var out []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		ok := envAllowNames[name] || extra[name]
		for _, p := range envAllowPrefixes {
			ok = ok || strings.HasPrefix(name, p)
		}
		if ok {
			out = append(out, kv)
		}
	}
	return out
}

// args builds the fixed, security-relevant part of the command line.
func (c *CLI) args(system string) []string {
	schema, _ := json.Marshal(resultSchema())
	a := []string{"-p", "--output-format", "json", "--json-schema", string(schema),
		"--tools", "", "--no-session-persistence", "--disable-slash-commands",
		"--strict-mcp-config", "--setting-sources", "", "--system-prompt", system}
	if c.Model != "" {
		a = append(a, "--model", c.Model)
	}
	return append(a, c.ExtraArgs...)
}

type cliOutput struct {
	IsError          bool            `json:"is_error"`
	Subtype          string          `json:"subtype"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
}

var fence = regexp.MustCompile("(?s)^\\s*```[a-zA-Z]*\\s*(.*?)\\s*```\\s*$")

func (c *CLI) Complete(ctx context.Context, system, user string) (json.RawMessage, error) {
	bin := c.Bin
	if bin == "" {
		bin = "claude"
	}
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	dir, err := os.MkdirTemp("", "tp-generate-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)

	cmd := exec.CommandContext(ctx, bin, c.args(system)...)
	cmd.Dir = dir
	cmd.Env = c.env()
	cmd.Stdin = strings.NewReader(user)
	killTree(cmd)
	cmd.WaitDelay = 2 * time.Second // never hang on pipes held by stray children
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("claude CLI: %w (timeout %s)", ctx.Err(), timeout)
		}
		return nil, fmt.Errorf("claude CLI failed: %v: %s", err, firstLines(stderr.String()+" "+stdout.String(), 400))
	}
	var out cliOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		return nil, fmt.Errorf("claude CLI: unexpected output (not JSON): %.300s", stdout.String())
	}
	if out.IsError {
		return nil, fmt.Errorf("claude CLI reported an error (%s): %.400s", out.Subtype, out.Result)
	}
	if len(out.StructuredOutput) > 0 && string(out.StructuredOutput) != "null" {
		return out.StructuredOutput, nil
	}
	// Fallback for CLI versions without structured_output: the reply text itself.
	text := strings.TrimSpace(out.Result)
	if m := fence.FindStringSubmatch(text); m != nil {
		text = m[1]
	}
	if !json.Valid([]byte(text)) {
		return nil, fmt.Errorf("claude CLI returned no structured result: %.300s", out.Result)
	}
	return json.RawMessage(text), nil
}

func firstLines(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
