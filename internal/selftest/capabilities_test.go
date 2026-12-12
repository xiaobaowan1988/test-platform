package selftest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"test-platform/internal/config"
	"test-platform/internal/suite"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	d, _ := os.Getwd()
	for i := 0; i < 6; i++ {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
		d = filepath.Dir(d)
	}
	t.Fatal("repo root not found")
	return ""
}

// Every claim of "covered" must point at a test or file that exists.
func TestCapabilityEvidenceExists(t *testing.T) {
	root := repoRoot(t)
	cs, err := Capabilities()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		switch c.Status {
		case "covered", "partial", "not_supported":
		default:
			t.Errorf("%q: bad status %q", c.Need, c.Status)
		}
		if c.Status == "covered" && len(c.Evidence) == 0 {
			t.Errorf("%q: covered but no evidence", c.Need)
		}
		if c.Status == "not_supported" && len(c.Evidence) > 0 {
			t.Errorf("%q: not supported but lists evidence", c.Need)
		}
		for _, ev := range c.Evidence {
			path, fn, _ := strings.Cut(ev, "::")
			src, err := os.ReadFile(filepath.Join(root, path))
			if err != nil {
				t.Errorf("%q: evidence file %s: %v", c.Need, path, err)
				continue
			}
			if fn != "" && !strings.Contains(string(src), "func "+fn+"(") {
				t.Errorf("%q: %s has no test %s", c.Need, path, fn)
			}
		}
	}
}

// A new executor cannot ship without a row in the matrix.
func TestEveryExecutorIsInTheMatrix(t *testing.T) {
	cs, err := Capabilities()
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, c := range cs {
		if c.Status == "covered" {
			for _, s := range c.Steps {
				listed[s] = true
			}
		}
	}
	for _, typ := range suite.NewRegistry(&config.Environment{}).Types() {
		if !listed[typ] {
			t.Errorf("step type %q is registered but no covered capability lists it", typ)
		}
	}
}
