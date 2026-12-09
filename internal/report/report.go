// Package report holds run results and their renderers.
package report

import "time"

type Status string

const (
	Passed  Status = "passed"
	Failed  Status = "failed"
	Skipped Status = "skipped"
)

type StepResult struct {
	Phase    string // setup | steps | teardown
	Name     string
	Status   Status
	Attempts int
	Duration time.Duration
	Error    string
}

type CaseReport struct {
	Name     string
	File     string
	Status   Status
	Reason   string // why skipped / failure summary
	Steps    []StepResult
	Duration time.Duration
}

func NewCaseReport(name, file string) *CaseReport {
	return &CaseReport{Name: name, File: file}
}

// Failure returns the first failed non-teardown step, if any.
func (r *CaseReport) Failure() *StepResult {
	for i := range r.Steps {
		if r.Steps[i].Status == Failed && r.Steps[i].Phase != "teardown" {
			return &r.Steps[i]
		}
	}
	return nil
}

// TeardownErrors lists failed teardown steps. They never fail the case but
// must be visible: they mean test data may have been left behind.
func (r *CaseReport) TeardownErrors() []StepResult {
	var out []StepResult
	for _, s := range r.Steps {
		if s.Phase == "teardown" && s.Status == Failed {
			out = append(out, s)
		}
	}
	return out
}

type Summary struct{ Total, Passed, Failed, Skipped int }

func Summarize(rs []*CaseReport) Summary {
	s := Summary{Total: len(rs)}
	for _, r := range rs {
		switch r.Status {
		case Passed:
			s.Passed++
		case Failed:
			s.Failed++
		case Skipped:
			s.Skipped++
		}
	}
	return s
}
