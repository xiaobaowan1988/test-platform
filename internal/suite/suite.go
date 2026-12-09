// Package suite loads cases and runs them (shared by the CLI and the server).
package suite

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"test-platform/internal/config"
	"test-platform/internal/dsl"
	"test-platform/internal/engine"
	"test-platform/internal/executor"
	"test-platform/internal/report"
)

// LoadCases expands files/directories into parsed, validated cases and keeps
// only those carrying at least one of tags (all if tags is empty).
func LoadCases(paths, tags []string) ([]*dsl.TestCase, error) {
	if len(paths) == 0 {
		paths = []string{"testcases"}
	}
	var files []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			files = append(files, p)
			continue
		}
		err = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			ext := strings.ToLower(filepath.Ext(path))
			if !d.IsDir() && (ext == ".yaml" || ext == ".yml") {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(files)
	var cases []*dsl.TestCase
	var bad []string
	for _, f := range files {
		tc, err := dsl.Load(f)
		if err != nil {
			bad = append(bad, err.Error())
			continue
		}
		if matchTags(tc.Tags, tags) {
			cases = append(cases, tc)
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("invalid test case(s):\n  %s", strings.Join(bad, "\n  "))
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("no test cases found in %v (tags %v)", paths, tags)
	}
	return cases, nil
}

func matchTags(have, want []string) bool {
	if len(want) == 0 {
		return true
	}
	for _, w := range want {
		for _, h := range have {
			if h == w {
				return true
			}
		}
	}
	return false
}

// NewRegistry registers every built-in executor for env.
func NewRegistry(env *config.Environment) *executor.Registry {
	reg := executor.NewRegistry()
	reg.Register(executor.NewMySQL(env))
	reg.Register(executor.NewRedis(env))
	reg.Register(executor.NewES(env))
	reg.Register(executor.NewHTTP(env))
	reg.Register(executor.NewGRPC(env))
	reg.Register(executor.NewWebSocket(env))
	reg.Register(executor.NewKafka(env))
	reg.Register(executor.NewBrowser(env))
	return reg
}

type Options struct {
	ConfigPath string
	Env        string
	Paths      []string
	Tags       []string
	Jobs       int
	// OnResult is called (serialized) as each case finishes.
	OnResult func(*report.CaseReport)
}

// Run loads and executes cases with up to Jobs in parallel. Results keep the
// input order. Each case has isolated variables; data sources are shared pools.
func Run(ctx context.Context, o Options) ([]*report.CaseReport, error) {
	env, err := config.Load(o.ConfigPath, o.Env)
	if err != nil {
		return nil, err
	}
	cases, err := LoadCases(o.Paths, o.Tags)
	if err != nil {
		return nil, err
	}
	reg := NewRegistry(env)
	defer reg.Close()
	runner := engine.NewRunner(reg, o.Env, env.Vars)

	jobs := o.Jobs
	if jobs < 1 {
		jobs = 1
	}
	out := make([]*report.CaseReport, len(cases))
	idx := make(chan int)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for w := 0; w < jobs; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				var r *report.CaseReport
				if ctx.Err() != nil {
					r = report.NewCaseReport(cases[i].Name, cases[i].File)
					r.Status, r.Reason = report.Skipped, "run cancelled"
				} else {
					r = runner.RunCase(ctx, cases[i])
				}
				out[i] = r
				if o.OnResult != nil {
					mu.Lock()
					o.OnResult(r)
					mu.Unlock()
				}
			}
		}()
	}
	for i := range cases {
		idx <- i
	}
	close(idx)
	wg.Wait()
	return out, nil
}
