package generate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"test-platform/internal/config"
	"test-platform/internal/dsl"
)

type Options struct {
	Env          *config.Environment
	MR           *MR
	Client       Client
	Model        string
	Examples     []string
	MaxCases     int // default 5
	MaxDiffBytes int // default 60000
	MaxAttempts  int // generation + repair rounds, default 3
}

// Case is an accepted, normalized test case ready to write.
type Case struct {
	Filename  string
	Rationale string
	TC        *dsl.TestCase
	YAML      []byte
}

type Rejected struct {
	Filename string
	Errors   []string
}

type Result struct {
	Cases         []Case
	Rejected      []Rejected // still invalid after all repair attempts
	SkippedReason string     // model's reason for producing nothing
	Note          string     // what was left out of the diff
	Attempts      int
}

type emitted struct {
	Cases []struct {
		Filename  string `json:"filename"`
		Rationale string `json:"rationale"`
		YAML      string `json:"yaml"`
	} `json:"cases"`
	SkippedReason string `json:"skipped_reason"`
}

// Run asks the model for cases, validates each against the Policy, and feeds
// validation errors back so the model can repair them.
func Run(ctx context.Context, o Options) (*Result, error) {
	if o.MaxCases < 1 {
		o.MaxCases = 5
	}
	if o.MaxDiffBytes < 1 {
		o.MaxDiffBytes = 60000
	}
	if o.MaxAttempts < 1 {
		o.MaxAttempts = 3
	}
	diff, note := PrepareDiff(o.MR.Diff, o.MaxDiffBytes)
	if strings.TrimSpace(diff) == "" {
		return &Result{SkippedReason: "the merge request has no source changes to test (empty diff after ignoring lockfiles/binaries)", Note: note}, nil
	}
	pol := NewPolicy(o.Env)
	view := &envView{Name: o.Env.Name, Vars: pol.AllowedVars()}
	for _, n := range pol.DatasourceNames() {
		view.Datasources = append(view.Datasources, dsView{n, o.Env.Datasources[n].Type})
	}

	res := &Result{Note: note}
	msgs := []Message{{Role: "user", Content: []Block{{Type: "text", Text: buildUser(o.MR, view, diff, note, o.Examples, o.MaxCases)}}}}
	accepted := map[string]Case{}
	var order []string

	for attempt := 1; attempt <= o.MaxAttempts; attempt++ {
		res.Attempts = attempt
		resp, err := o.Client.Messages(ctx, &Request{
			Model: o.Model, MaxTokens: 16000, System: systemPrompt, Messages: msgs,
			Tools: []Tool{toolDef()}, ToolChoice: map[string]any{"type": "tool", "name": toolName},
		})
		if err != nil {
			return nil, err
		}
		var use *Block
		for i := range resp.Content {
			if resp.Content[i].Type == "tool_use" && resp.Content[i].Name == toolName {
				use = &resp.Content[i]
			}
		}
		if use == nil {
			return nil, fmt.Errorf("model did not call %s (stop_reason=%s)", toolName, resp.StopReason)
		}
		var em emitted
		if err := json.Unmarshal(use.Input, &em); err != nil {
			return nil, fmt.Errorf("model returned malformed tool input: %w", err)
		}
		res.SkippedReason = em.SkippedReason

		var rejected []Rejected
		for _, c := range em.Cases {
			name := safeFilename(o.MR.ID, c.Filename)
			tc, errs := checkOne(pol, c.YAML)
			if len(errs) > 0 {
				rejected = append(rejected, Rejected{Filename: name, Errors: errs})
				continue
			}
			out, err := render(tc, o.MR, o.Env.Name)
			if err != nil {
				rejected = append(rejected, Rejected{Filename: name, Errors: []string{err.Error()}})
				continue
			}
			if _, ok := accepted[name]; !ok {
				order = append(order, name)
			}
			accepted[name] = Case{Filename: name, Rationale: c.Rationale, TC: tc, YAML: out}
		}
		res.Rejected = rejected
		if len(rejected) == 0 || attempt == o.MaxAttempts {
			break
		}
		// Feed errors back as a tool_result so the model can fix them.
		var fb strings.Builder
		fb.WriteString("These cases were REJECTED by the validator; fix them and call emit_testcases again with ONLY the corrected cases (same filenames):\n")
		for _, r := range rejected {
			fmt.Fprintf(&fb, "\n%s:\n", r.Filename)
			for _, e := range r.Errors {
				fmt.Fprintf(&fb, "  - %s\n", e)
			}
		}
		if len(accepted) > 0 {
			fmt.Fprintf(&fb, "\nAlready accepted (do not resend): %s\n", strings.Join(order, ", "))
		}
		msgs = append(msgs,
			Message{Role: "assistant", Content: resp.Content},
			Message{Role: "user", Content: []Block{{Type: "tool_result", ToolUseID: use.ID, Content: fb.String(), IsError: true}}})
	}

	for _, n := range order {
		if len(res.Cases) >= o.MaxCases {
			break
		}
		res.Cases = append(res.Cases, accepted[n])
	}
	return res, nil
}

func checkOne(pol *Policy, raw string) (*dsl.TestCase, []string) {
	tc, err := dsl.Parse([]byte(raw))
	if err != nil {
		return nil, []string{"invalid YAML/DSL: " + err.Error()}
	}
	if errs := pol.Check(tc); len(errs) > 0 {
		return nil, errs
	}
	return tc, nil
}

// render normalizes a validated case (env, tags, timeout) and serializes it
// with a header that says where it came from.
func render(tc *dsl.TestCase, mr *MR, envName string) ([]byte, error) {
	tc.Env = envName                           // pin to the environment it was validated against
	tags := map[string]bool{"generated": true} // always tagged so CI can select / purge them
	tags["mr-"+mr.ID] = true
	for _, t := range tc.Tags {
		tags[t] = true
	}
	tc.Tags = tc.Tags[:0]
	for t := range tags {
		tc.Tags = append(tc.Tags, t)
	}
	sort.Strings(tc.Tags)
	if tc.Timeout == 0 {
		tc.Timeout = 60 * time.Second
	}
	body, err := yaml.Marshal(tc)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "# GENERATED from merge request %s by `runner generate`. Review before merging.\n", mr.ID)
	if mr.Title != "" {
		fmt.Fprintf(&b, "# MR title: %s\n", oneLine(mr.Title))
	}
	b.Write(body)
	if _, err := dsl.Parse(b.Bytes()); err != nil { // round-trip safety net
		return nil, fmt.Errorf("internal: rendered case no longer parses: %w", err)
	}
	return b.Bytes(), nil
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

var unsafeName = regexp.MustCompile(`[^a-z0-9._-]+`)

func safeFilename(mrID, name string) string {
	name = strings.ToLower(filepath.Base(name))
	name = strings.TrimSuffix(strings.TrimSuffix(name, ".yaml"), ".yml")
	name = strings.Trim(unsafeName.ReplaceAllString(name, "-"), "-.")
	if name == "" {
		name = "case"
	}
	id := strings.Trim(unsafeName.ReplaceAllString(strings.ToLower(mrID), "-"), "-.")
	if id == "" {
		id = "local"
	}
	return "mr-" + id + "-" + name + ".yaml"
}

// WriteFiles writes accepted cases into dir and returns their paths.
func WriteFiles(dir string, cases []Case) ([]string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	var paths []string
	for _, c := range cases {
		p := filepath.Join(dir, c.Filename)
		if err := os.WriteFile(p, c.YAML, 0o644); err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, nil
}
