package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"

	"test-platform/internal/config"
	"test-platform/internal/guard"
)

// Redis runs raw commands: params.commands is a list of command lines.
type Redis struct {
	env     *config.Environment
	mu      sync.Mutex
	clients map[string]*redis.Client
}

func NewRedis(env *config.Environment) *Redis {
	return &Redis{env: env, clients: map[string]*redis.Client{}}
}

func (r *Redis) Type() string { return "redis" }

func (r *Redis) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.clients {
		c.Close()
	}
}

func (r *Redis) client(name string) (*redis.Client, error) {
	ds, err := r.env.Datasource(name, "redis")
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.clients[name]; ok {
		return c, nil
	}
	c := redis.NewClient(&redis.Options{
		Addr: ds.Addr, Username: ds.Username, Password: ds.Password, DB: ds.DB,
		ReadTimeout: ds.Timeout, WriteTimeout: ds.Timeout,
	})
	r.clients[name] = c
	return c, nil
}

func (r *Redis) Execute(ctx context.Context, dsName string, params map[string]any) (*Result, error) {
	var lines []string
	switch v := params["commands"].(type) {
	case []any:
		for _, x := range v {
			s, ok := x.(string)
			if !ok {
				return nil, fmt.Errorf("redis: commands must be strings")
			}
			lines = append(lines, s)
		}
	case nil:
		if s, ok := strParam(params, "command"); ok {
			lines = []string{s}
		}
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("redis: params.commands is required")
	}

	cmds := make([][]string, len(lines))
	for i, l := range lines {
		args, err := splitArgs(l)
		if err != nil {
			return nil, fmt.Errorf("redis: %q: %w", l, err)
		}
		if err := guard.CheckRedis(args); err != nil {
			return nil, err
		}
		cmds[i] = args
	}
	cl, err := r.client(dsName)
	if err != nil {
		return nil, err
	}

	results := make([]any, 0, len(cmds))
	for i, args := range cmds {
		iargs := make([]any, len(args))
		for j, a := range args {
			iargs[j] = a
		}
		v, err := cl.Do(ctx, iargs...).Result()
		if err != nil && !errors.Is(err, redis.Nil) {
			return nil, fmt.Errorf("redis: %q: %w", lines[i], err)
		}
		results = append(results, v) // nil for redis.Nil
	}
	return &Result{
		Data: map[string]any{"results": results, "result": results[len(results)-1]},
		Raw:  fmt.Sprintf("%v", results),
	}, nil
}

// splitArgs splits a command line honoring single and double quotes.
func splitArgs(s string) ([]string, error) {
	var out []string
	var cur strings.Builder
	var quote rune
	has := false
	for _, ch := range s {
		switch {
		case quote != 0:
			if ch == quote {
				quote = 0
			} else {
				cur.WriteRune(ch)
			}
		case ch == '"' || ch == '\'':
			quote, has = ch, true
		case ch == ' ' || ch == '\t':
			if has || cur.Len() > 0 {
				out = append(out, cur.String())
				cur.Reset()
				has = false
			}
		default:
			cur.WriteRune(ch)
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated quote")
	}
	if has || cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out, nil
}
