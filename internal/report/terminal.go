package report

import (
	"fmt"
	"io"
	"time"
)

// PrintCase writes one case result in human-readable form.
func PrintCase(w io.Writer, r *CaseReport) {
	switch r.Status {
	case Passed:
		fmt.Fprintf(w, "PASS  %s (%s)\n", r.Name, r.Duration.Round(time.Millisecond))
	case Skipped:
		fmt.Fprintf(w, "SKIP  %s: %s\n", r.Name, r.Reason)
	default:
		fmt.Fprintf(w, "FAIL  %s (%s)\n", r.Name, r.Duration.Round(time.Millisecond))
		if f := r.Failure(); f != nil {
			fmt.Fprintf(w, "      [%s] %s: %s\n", f.Phase, f.Name, f.Error)
		} else if r.Reason != "" {
			fmt.Fprintf(w, "      %s\n", r.Reason)
		}
	}
	for _, t := range r.TeardownErrors() {
		fmt.Fprintf(w, "      WARN teardown %q failed, test data may remain: %s\n", t.Name, t.Error)
	}
}

func PrintSummary(w io.Writer, rs []*CaseReport) {
	s := Summarize(rs)
	fmt.Fprintf(w, "\n%d cases: %d passed, %d failed, %d skipped\n", s.Total, s.Passed, s.Failed, s.Skipped)
}
