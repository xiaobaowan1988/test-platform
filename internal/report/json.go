package report

import (
	"encoding/json"
	"os"
)

// WriteJSON writes {summary, cases}.
func WriteJSON(path string, rs []*CaseReport) error {
	b, err := json.MarshalIndent(map[string]any{"summary": Summarize(rs), "cases": rs}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}
