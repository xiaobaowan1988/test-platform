package selftest

import (
	_ "embed"
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed capabilities.yaml
var capabilitiesYAML []byte

// Capability is one row of the capability matrix.
type Capability struct {
	Need     string   `yaml:"need"`
	Status   string   `yaml:"status"` // covered | partial | not_supported
	Steps    []string `yaml:"steps"`
	Evidence []string `yaml:"evidence"` // path::TestName (or just a path)
	Note     string   `yaml:"note"`
}

func Capabilities() ([]Capability, error) {
	var out []Capability
	dec := yaml.NewDecoder(strings.NewReader(string(capabilitiesYAML)))
	dec.KnownFields(true)
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("capabilities.yaml: %w", err)
	}
	return out, nil
}

// CapabilitiesText renders the matrix for humans.
func CapabilitiesText() (string, error) {
	cs, err := Capabilities()
	if err != nil {
		return "", err
	}
	var b strings.Builder
	label := map[string]string{"covered": "covered     ", "partial": "partial     ", "not_supported": "NOT SUPPORTED"}
	for _, c := range cs {
		fmt.Fprintf(&b, "%s %s", label[c.Status], c.Need)
		if len(c.Steps) > 0 {
			fmt.Fprintf(&b, "  [%s]", strings.Join(c.Steps, ","))
		}
		b.WriteString("\n")
		if c.Note != "" {
			fmt.Fprintf(&b, "              note: %s\n", c.Note)
		}
	}
	return b.String(), nil
}
