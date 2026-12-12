package report

import (
	"encoding/json"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sample() []*CaseReport {
	hostile := `evil <script>alert(1)</script> & "quotes" ]]> ` + "\x01ctrl"
	return []*CaseReport{
		{Name: "ok", File: "a.yaml", Status: Passed, Steps: []StepResult{{Phase: "steps", Name: "s", Status: Passed, Attempts: 2}}},
		{Name: hostile, File: "b.yaml", Status: Failed, Steps: []StepResult{
			{Phase: "steps", Name: "s", Status: Failed, Error: "assertion failed: " + hostile},
			{Phase: "teardown", Name: "td", Status: Failed, Error: "cleanup broke"}}},
		{Name: "other env", File: "c.yaml", Status: Skipped, Reason: "case targets env production"},
	}
}

func TestJUnitIsWellFormedAndCountsAreRight(t *testing.T) {
	p := filepath.Join(t.TempDir(), "r.xml")
	if err := WriteJUnit(p, sample()); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	var got jSuites
	if err := xml.Unmarshal(raw, &got); err != nil {
		t.Fatalf("not well-formed XML despite hostile names: %v", err)
	}
	s := got.Suite
	if s.Tests != 3 || s.Failures != 1 || s.Skipped != 1 || len(s.Cases) != 3 {
		t.Fatalf("%+v", s)
	}
	if s.Cases[1].Failure == nil || !strings.Contains(s.Cases[1].SystemOut, "cleanup broke") {
		t.Fatalf("failure and teardown problem must both be reported: %+v", s.Cases[1])
	}
}

func TestJSONRoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "r.json")
	if err := WriteJSON(p, sample()); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	var back struct {
		Summary Summary       `json:"summary"`
		Cases   []*CaseReport `json:"cases"`
	}
	if err := json.Unmarshal(raw, &back); err != nil || len(back.Cases) != 3 || back.Summary.Failed != 1 ||
		back.Cases[1].Status != Failed || back.Cases[0].Steps[0].Attempts != 2 {
		t.Fatalf("%v %+v", err, back)
	}
}

func TestHTMLEscapesUntrustedText(t *testing.T) {
	p := filepath.Join(t.TempDir(), "r.html")
	if err := WriteHTML(p, sample()); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if strings.Contains(string(raw), "<script>alert(1)</script>") {
		t.Fatal("case names / errors reach the HTML report unescaped (XSS in the report)")
	}
}

func TestSummaryAndTeardownErrors(t *testing.T) {
	rs := sample()
	if s := Summarize(rs); s.Total != 3 || s.Passed != 1 || s.Failed != 1 || s.Skipped != 1 {
		t.Fatalf("%+v", s)
	}
	if len(rs[1].TeardownErrors()) != 1 || rs[1].Failure().Name != "s" {
		t.Fatal("teardown error must be listed apart from the real failure")
	}
}
