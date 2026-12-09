package report

import (
	"encoding/xml"
	"fmt"
	"os"
	"strings"
)

type jSuites struct {
	XMLName xml.Name `xml:"testsuites"`
	Suite   jSuite   `xml:"testsuite"`
}

type jSuite struct {
	Name     string  `xml:"name,attr"`
	Tests    int     `xml:"tests,attr"`
	Failures int     `xml:"failures,attr"`
	Skipped  int     `xml:"skipped,attr"`
	Time     float64 `xml:"time,attr"`
	Cases    []jCase `xml:"testcase"`
}

type jCase struct {
	Name      string    `xml:"name,attr"`
	ClassName string    `xml:"classname,attr"`
	Time      float64   `xml:"time,attr"`
	Failure   *jFailure `xml:"failure,omitempty"`
	Skipped   *jSkipped `xml:"skipped,omitempty"`
	SystemOut string    `xml:"system-out,omitempty"`
}

type jFailure struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

type jSkipped struct {
	Message string `xml:"message,attr"`
}

// WriteJUnit writes a JUnit XML report. Teardown failures appear in system-out.
func WriteJUnit(path string, rs []*CaseReport) error {
	s := Summarize(rs)
	suite := jSuite{Name: "test-platform", Tests: s.Total, Failures: s.Failed, Skipped: s.Skipped}
	for _, r := range rs {
		c := jCase{Name: r.Name, ClassName: r.File, Time: r.Duration.Seconds()}
		suite.Time += c.Time
		switch r.Status {
		case Failed:
			msg, text := r.Reason, ""
			if f := r.Failure(); f != nil {
				msg = fmt.Sprintf("[%s] %s: %s", f.Phase, f.Name, f.Error)
				text = msg
			}
			c.Failure = &jFailure{Message: msg, Text: text}
		case Skipped:
			c.Skipped = &jSkipped{Message: r.Reason}
		}
		var warns []string
		for _, t := range r.TeardownErrors() {
			warns = append(warns, fmt.Sprintf("teardown %q failed: %s", t.Name, t.Error))
		}
		c.SystemOut = strings.Join(warns, "\n")
		suite.Cases = append(suite.Cases, c)
	}
	out, err := xml.MarshalIndent(jSuites{Suite: suite}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append([]byte(xml.Header), out...), 0o644)
}
