// Package dsl defines the YAML test-case model and its validation.
package dsl

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// TestCase is one YAML file.
type TestCase struct {
	Name     string            `yaml:"name"`
	Env      string            `yaml:"env"`
	Tags     []string          `yaml:"tags"`
	Timeout  time.Duration     `yaml:"timeout"`
	Vars     map[string]string `yaml:"vars"`
	Setup    []Step            `yaml:"setup"`
	Steps    []Step            `yaml:"steps"`
	Teardown []Step            `yaml:"teardown"`

	File string `yaml:"-"`
}

// Step is a single action executed by an Executor plugin.
type Step struct {
	Name       string            `yaml:"name"`
	Type       string            `yaml:"type"`
	Datasource string            `yaml:"datasource"`
	Params     map[string]any    `yaml:"params"`
	Extract    map[string]string `yaml:"extract"`
	Assert     []string          `yaml:"assert"`
	Retry      *Retry            `yaml:"retry"`
}

// Retry polls a step until it (including its assertions) succeeds.
type Retry struct {
	MaxAttempts int           `yaml:"max_attempts"`
	Interval    time.Duration `yaml:"interval"`
}

// Load parses and validates a test case file. Unknown keys are rejected so
// typos in the DSL fail loudly instead of being silently ignored.
func Load(path string) (*TestCase, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var tc TestCase
	if err := dec.Decode(&tc); err != nil {
		if err == io.EOF {
			return nil, fmt.Errorf("%s: empty file", path)
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	tc.File = path
	if err := tc.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &tc, nil
}

// Validate checks structural rules that do not need a runtime.
func (tc *TestCase) Validate() error {
	if tc.Name == "" {
		return fmt.Errorf("name is required")
	}
	if len(tc.Steps) == 0 {
		return fmt.Errorf("at least one step is required")
	}
	check := func(phase string, steps []Step, allowAssert bool) error {
		for i, s := range steps {
			where := fmt.Sprintf("%s[%d] %q", phase, i, s.Name)
			if s.Name == "" {
				return fmt.Errorf("%s[%d]: name is required", phase, i)
			}
			if s.Type == "" {
				return fmt.Errorf("%s: type is required", where)
			}
			if s.Type != "http" && s.Datasource == "" {
				return fmt.Errorf("%s: datasource is required for type %q", where, s.Type)
			}
			if !allowAssert && (len(s.Assert) > 0 || s.Retry != nil) {
				return fmt.Errorf("%s: assert/retry are only supported in steps", where)
			}
			if s.Retry != nil && s.Retry.MaxAttempts < 1 {
				return fmt.Errorf("%s: retry.max_attempts must be >= 1", where)
			}
		}
		return nil
	}
	if err := check("setup", tc.Setup, false); err != nil {
		return err
	}
	if err := check("steps", tc.Steps, true); err != nil {
		return err
	}
	return check("teardown", tc.Teardown, false)
}
