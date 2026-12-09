package engine

import (
	"context"
	"fmt"
	"time"

	"test-platform/internal/dsl"
	"test-platform/internal/executor"
	"test-platform/internal/report"
)

type Runner struct {
	registry        *executor.Registry
	envName         string
	envVars         map[string]string
	TeardownTimeout time.Duration
}

func NewRunner(reg *executor.Registry, envName string, envVars map[string]string) *Runner {
	return &Runner{registry: reg, envName: envName, envVars: envVars, TeardownTimeout: 15 * time.Second}
}

// RunCase executes setup -> steps, and ALWAYS runs teardown afterwards,
// on its own context so an expired case timeout cannot cancel cleanup.
func (r *Runner) RunCase(ctx context.Context, tc *dsl.TestCase) *report.CaseReport {
	rep := report.NewCaseReport(tc.Name, tc.File)
	start := time.Now()
	defer func() { rep.Duration = time.Since(start) }()

	if tc.Env != "" && tc.Env != r.envName {
		rep.Status, rep.Reason = report.Skipped, fmt.Sprintf("case targets env %q, running %q", tc.Env, r.envName)
		return rep
	}
	runCtx, err := NewRuntimeContext(r.envVars, tc.Vars)
	if err != nil {
		rep.Status, rep.Reason = report.Failed, "vars: "+err.Error()
		return rep
	}

	defer func() { // runs even if a step panics past runStep's recover
		cleanCtx, cancel := context.WithTimeout(context.Background(), r.TeardownTimeout)
		defer cancel()
		for _, st := range tc.Teardown {
			r.record(rep, "teardown", st, func() (int, error) { return 1, r.runStep(cleanCtx, runCtx, st, false) })
		}
	}()

	if tc.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, tc.Timeout)
		defer cancel()
	}

	rep.Status = report.Failed
	for _, st := range tc.Setup {
		if !r.record(rep, "setup", st, func() (int, error) { return 1, r.runStep(ctx, runCtx, st, false) }) {
			return rep
		}
	}
	for _, st := range tc.Steps {
		if !r.record(rep, "steps", st, func() (int, error) { return r.runStepWithRetry(ctx, runCtx, st) }) {
			return rep
		}
	}
	rep.Status = report.Passed
	return rep
}

// record runs fn, appends a StepResult, and reports success.
func (r *Runner) record(rep *report.CaseReport, phase string, st dsl.Step, fn func() (int, error)) bool {
	t := time.Now()
	attempts, err := fn()
	res := report.StepResult{Phase: phase, Name: st.Name, Status: report.Passed, Attempts: attempts, Duration: time.Since(t)}
	if err != nil {
		res.Status, res.Error = report.Failed, err.Error()
	}
	rep.Steps = append(rep.Steps, res)
	return err == nil
}

func (r *Runner) runStepWithRetry(ctx context.Context, runCtx *RuntimeContext, st dsl.Step) (int, error) {
	attempts, interval := 1, time.Duration(0)
	if st.Retry != nil && st.Retry.MaxAttempts > 1 {
		attempts, interval = st.Retry.MaxAttempts, st.Retry.Interval
	}
	var lastErr error
	for i := 1; i <= attempts; i++ {
		if lastErr = r.runStep(ctx, runCtx, st, true); lastErr == nil {
			return i, nil
		}
		if i < attempts {
			select {
			case <-ctx.Done():
				return i, fmt.Errorf("%w (last error: %v)", ctx.Err(), lastErr)
			case <-time.After(interval):
			}
		}
	}
	if attempts > 1 {
		return attempts, fmt.Errorf("failed after %d attempts: %w", attempts, lastErr)
	}
	return attempts, lastErr
}

func (r *Runner) runStep(ctx context.Context, runCtx *RuntimeContext, st dsl.Step, enableAssert bool) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic in %s executor: %v", st.Type, p)
		}
	}()
	exec, ok := r.registry.Get(st.Type)
	if !ok {
		return fmt.Errorf("unknown executor type: %s", st.Type)
	}
	params, err := runCtx.RenderParams(st.Params)
	if err != nil {
		return fmt.Errorf("render params: %w", err)
	}
	t := time.Now()
	res, err := exec.Execute(ctx, st.Datasource, params)
	if err != nil {
		return err
	}
	res.Duration = time.Since(t).Milliseconds()

	if err := runCtx.ExtractVars(st.Extract, res.Data); err != nil {
		return fmt.Errorf("extract: %w", err)
	}
	if enableAssert && len(st.Assert) > 0 {
		if err := EvaluateAsserts(st.Assert, res.Data, runCtx.Vars()); err != nil {
			return fmt.Errorf("%w\n      response: %s", err, truncate(res.Raw, 500))
		}
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
