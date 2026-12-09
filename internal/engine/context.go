// Package engine runs test cases: templating, lifecycle, retry and asserts.
package engine

import (
	"crypto/rand"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"text/template"
	"time"

	"github.com/expr-lang/expr"
)

// RuntimeContext holds variables for one case run. Not safe for concurrent use.
type RuntimeContext struct {
	vars map[string]any
}

var funcs = template.FuncMap{
	"uuid": func() string {
		b := make([]byte, 16)
		_, _ = rand.Read(b)
		b[6] = b[6]&0x0f | 0x40
		b[8] = b[8]&0x3f | 0x80
		return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
	},
	"timestamp": uniqueTimestamp,
}

var lastTS atomic.Int64

// uniqueTimestamp returns unix milliseconds, but never the same value twice in
// one process, so ids like "SKU_{{timestamp}}" cannot collide between cases
// running in parallel (-j N) or between vars in the same millisecond.
func uniqueTimestamp() int64 {
	for {
		now := time.Now().UnixMilli()
		prev := lastTS.Load()
		if now <= prev {
			now = prev + 1
		}
		if lastTS.CompareAndSwap(prev, now) {
			return now
		}
	}
}

// NewRuntimeContext seeds the context with environment vars, then renders the
// case's own vars (which may reference built-ins and each other, in any order).
func NewRuntimeContext(envVars map[string]string, caseVars map[string]string) (*RuntimeContext, error) {
	c := &RuntimeContext{vars: map[string]any{}}
	for k, v := range envVars {
		c.vars[k] = v
	}
	pending := make([]string, 0, len(caseVars))
	for k := range caseVars {
		pending = append(pending, k)
	}
	sort.Strings(pending)

	for len(pending) > 0 {
		var next []string
		var lastErr error
		for _, k := range pending {
			s, err := c.Render(caseVars[k])
			if err != nil {
				next = append(next, k)
				lastErr = fmt.Errorf("var %q: %w", k, err)
				continue
			}
			c.vars[k] = s
		}
		if len(next) == len(pending) {
			return nil, lastErr // no progress: unresolved reference or cycle
		}
		pending = next
	}
	return c, nil
}

func (c *RuntimeContext) Vars() map[string]any { return c.vars }

// Render expands {{.var}} and {{uuid}} style templates. Missing vars are errors.
func (c *RuntimeContext) Render(s string) (string, error) {
	if !strings.Contains(s, "{{") {
		return s, nil
	}
	t, err := template.New("").Option("missingkey=error").Funcs(funcs).Parse(s)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	if err := t.Execute(&sb, c.vars); err != nil {
		return "", err
	}
	return sb.String(), nil
}

// RenderParams renders every string inside params, recursively.
func (c *RuntimeContext) RenderParams(p map[string]any) (map[string]any, error) {
	out, err := c.renderValue(p)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return map[string]any{}, nil
	}
	return out.(map[string]any), nil
}

func (c *RuntimeContext) renderValue(v any) (any, error) {
	switch t := v.(type) {
	case string:
		return c.Render(t)
	case map[string]any:
		m := make(map[string]any, len(t))
		for k, x := range t {
			r, err := c.renderValue(x)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", k, err)
			}
			m[k] = r
		}
		return m, nil
	case []any:
		l := make([]any, len(t))
		for i, x := range t {
			r, err := c.renderValue(x)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			l[i] = r
		}
		return l, nil
	default:
		return v, nil
	}
}

// ExtractVars evaluates each expression against the step result and stores
// the value. A nil result is an error so typos in paths fail loudly.
func (c *RuntimeContext) ExtractVars(m map[string]string, data map[string]any) error {
	env := exprEnv(c.vars, data)
	for name, path := range m {
		v, err := expr.Eval(path, env)
		if err != nil {
			return fmt.Errorf("%s = %q: %w", name, path, err)
		}
		if v == nil {
			return fmt.Errorf("%s = %q: no value found", name, path)
		}
		c.vars[name] = v
	}
	return nil
}

func exprEnv(vars, data map[string]any) map[string]any {
	env := make(map[string]any, len(vars)+len(data))
	for k, v := range vars {
		env[k] = v
	}
	for k, v := range data { // step result wins over same-named vars
		env[k] = v
	}
	return env
}
