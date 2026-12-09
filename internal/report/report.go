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
	Phase    string        `json:"phase"` // setup | steps | teardown
	Name     string        `json:"name"`
	Status   Status        `json:"status"`
	Attempts int           `json:"attempts"`
	Duration time.Duration `json:"duration_ns"`
	Error    string        `json:"error,omitempty"`
}

type CaseReport struct {
	Name     string        `json:"name"`
	File     string        `json:"file"`
	Status   Status        `json:"status"`
	Reason   string        `json:"reason,omitempty"` // why skipped / failure summary
	Steps    []StepResult  `json:"steps"`
	Duration time.Duration `json:"duration_ns"`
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

type Summary struct {
	Total   int `json:"total"`
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Skipped int `json:"skipped"`
}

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
