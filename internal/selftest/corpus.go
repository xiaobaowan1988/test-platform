package selftest

import (
	"fmt"
	"strings"

	"test-platform/internal/report"
)

// hdr is every case's preamble.
const hdr = "env: staging\n"

func httpStep(name, path, asserts string) string {
	return fmt.Sprintf(`  - name: %s
    type: http
    params: {method: GET, url: "{{.base_url}}%s"}
%s`, name, path, asserts)
}

func asserts(list ...string) string {
	var b strings.Builder
	b.WriteString("    assert:\n")
	for _, a := range list {
		fmt.Fprintf(&b, "      - %q\n", a)
	}
	return b.String()
}

func expectHits(key string, n int) func(*Target, []*report.CaseReport) error {
	return func(t *Target, _ []*report.CaseReport) error {
		if got := t.Hits(key); got != n {
			return fmt.Errorf("target saw %d request(s) for %s, want %d", got, key, n)
		}
		return nil
	}
}

func corpus() []Check {
	ok := func(extra ...string) string { return asserts(append([]string{"status_code == 200"}, extra...)...) }
	return []Check{
		// --- verdicts: false pass / false fail --------------------------------------------
		{Name: "true assertions pass", Guards: "false fail on a healthy system", Want: []Verdict{Pass},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/ok", ok("body.data.id == 42", "body.data.name == 'widget'"))},
		{Name: "wrong status is a failure", Guards: "false pass: status not checked", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/ok", asserts("status_code == 201"))},
		{Name: "wrong body value is a failure", Guards: "false pass: body not checked", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/ok", ok("body.data.id == 43"))},
		{Name: "server error fails a 200 assertion", Guards: "false pass on a broken service", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/boom", ok())},
		{Name: "every assertion is evaluated", Guards: "false pass: only the first assertion counted", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/ok", ok("body.data.id == 42", "body.data.name == 'gadget'"))},
		{Name: "assertion on a missing field fails", Guards: "false pass: nil treated as ok", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/ok", ok("body.data.nope == 1"))},
		{Name: "invalid assertion never passes", Guards: "false pass on a typo'd expression", Want: []Verdict{Fail, Reject},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/ok", asserts("status_code =="))},
		{Name: "unknown step type never passes", Guards: "false pass on a misspelled executor", Want: []Verdict{Fail, Reject},
			YAML: hdr + "name: p\nsteps:\n  - name: s\n    type: htpp\n    params: {url: x}\n"},

		// --- retry ------------------------------------------------------------------------
		{Name: "retry recovers a flaky step", Guards: "false fail on eventual consistency", Want: []Verdict{Pass},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/flaky?k=a", ok()) + "    retry: {max_attempts: 5, interval: 10ms}\n",
			Verify: func(t *Target, rs []*report.CaseReport) error {
				if got := t.Hits("flaky-a"); got != 3 {
					return fmt.Errorf("expected exactly 3 attempts, target saw %d", got)
				}
				return nil
			}},
		{Name: "exhausted retry fails", Guards: "false pass after giving up", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/flaky?k=b", ok()) + "    retry: {max_attempts: 2, interval: 10ms}\n"},
		{Name: "no retry configured = one attempt", Guards: "hidden retries masking flakiness", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/flaky?k=c", ok()), Verify: expectHits("flaky-c", 1)},

		// --- lifecycle: setup / steps / teardown -----------------------------------------
		{Name: "teardown runs after a failed step", Guards: "data left behind by failing tests", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/boom", ok()) +
				"teardown:\n" + httpStep("td", "/hit?tag=td1", ""), Verify: expectHits("hit-td1", 1)},
		{Name: "teardown runs after a failed setup", Guards: "data left behind when setup half-succeeds", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsetup:\n" + httpStep("su", "/hit?tag={{.undefined_var}}", "") +
				"steps:\n" + httpStep("s", "/hit?tag=step2", "") +
				"teardown:\n" + httpStep("td", "/hit?tag=td2", ""),
			Verify: func(t *Target, rs []*report.CaseReport) error {
				if err := expectHits("hit-td2", 1)(t, rs); err != nil {
					return err
				}
				return expectHits("hit-step2", 0)(t, rs)
			}},
		{Name: "steps stop after the first failure", Guards: "later steps running on broken state", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("a", "/boom", ok()) + httpStep("b", "/hit?tag=never", ""), Verify: expectHits("hit-never", 0)},
		{Name: "failing teardown is visible, not silent", Guards: "cleanup problems going unnoticed", Want: []Verdict{Pass},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("s", "/ok", ok()) +
				"teardown:\n  - name: td\n    type: http\n    params: {url: \"{{.base_url}}/{{.undefined_var}}\"}\n",
			Verify: func(_ *Target, rs []*report.CaseReport) error {
				for _, r := range rs {
					for _, s := range r.Steps {
						if s.Phase == "teardown" && s.Status == report.Failed {
							return nil
						}
					}
				}
				return fmt.Errorf("teardown failure was not recorded in the report")
			}},
		{Name: "case timeout is enforced", Guards: "hanging tests blocking CI", Want: []Verdict{Fail},
			YAML: hdr + "name: p\ntimeout: 300ms\nsteps:\n" + httpStep("s", "/slow", ok())},

		// --- variables --------------------------------------------------------------------
		{Name: "extracted values reach later steps", Guards: "variable plumbing", Want: []Verdict{Pass},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("a", "/ok", ok()) + "    extract: {id: body.data.id}\n" +
				httpStep("b", "/echo?v={{.id}}", ok("body.v == '42'"))},
		{Name: "extracting a missing field fails", Guards: "empty variable silently flowing on", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("a", "/ok", ok()) + "    extract: {id: body.data.nope}\n"},
		{Name: "undefined template variable fails", Guards: "'<no value>' being sent to the system", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n" + httpStep("a", "/hit?tag={{.undefined_var}}", "")},
		{Name: "parallel cases do not share variables", Guards: "cross-case contamination with -j", Copies: 8, Want: []Verdict{Pass},
			YAML: hdr + "name: p\nvars: {me: \"u{{uuid}}\"}\nsteps:\n" + httpStep("a", "/echo?v={{.me}}", ok("body.v == me"))},
		{Name: "case for another env is skipped", Guards: "running staging cases against production", Want: []Verdict{Skip},
			YAML: "env: production\nname: p\nsteps:\n" + httpStep("a", "/hit?tag=skipenv", ""), Verify: expectHits("hit-skipenv", 0)},

		// --- safety guards: must refuse BEFORE touching any system -------------------------
		{Name: "DROP TABLE is refused", Guards: "destructive SQL", Want: []Verdict{Fail},
			YAML:   hdr + "name: p\nsteps:\n  - name: s\n    type: mysql\n    datasource: stg_db\n    params: {sql: \"DROP TABLE users\"}\n",
			Verify: refusedNotConnected},
		{Name: "DELETE without WHERE is refused", Guards: "unbounded SQL writes", Want: []Verdict{Fail},
			YAML:   hdr + "name: p\nsteps:\n  - name: s\n    type: mysql\n    datasource: stg_db\n    params: {sql: \"DELETE FROM users\"}\n",
			Verify: refusedNotConnected},
		{Name: "FLUSHALL is refused", Guards: "destructive Redis commands", Want: []Verdict{Fail},
			YAML:   hdr + "name: p\nsteps:\n  - name: s\n    type: redis\n    datasource: stg_redis\n    params: {commands: [\"FLUSHALL\"]}\n",
			Verify: refusedNotConnected},
		{Name: "production-labelled datasource is refused", Guards: "pointing a staging run at production data", Want: []Verdict{Fail},
			YAML: hdr + "name: p\nsteps:\n  - name: s\n    type: mysql\n    datasource: prod_db\n    params: {sql: \"SELECT 1\"}\n",
			Verify: func(_ *Target, rs []*report.CaseReport) error {
				return mustMention(rs, "refusing")
			}},
	}
}

// refusedNotConnected: the step must fail because a guard said no, not because a connection
// to the (deliberately unreachable) system was attempted.
func refusedNotConnected(_ *Target, rs []*report.CaseReport) error {
	for _, r := range rs {
		if f := r.Failure(); f != nil {
			low := strings.ToLower(f.Error)
			if strings.Contains(low, "dial") || strings.Contains(low, "connect") || strings.Contains(low, "refused") && !strings.Contains(low, "refusing") && !strings.Contains(low, "forbidden") {
				return fmt.Errorf("failed on a connection attempt, not on the guard: %s", f.Error)
			}
		}
	}
	return nil
}

func mustMention(rs []*report.CaseReport, sub string) error {
	for _, r := range rs {
		if f := r.Failure(); f != nil && strings.Contains(f.Error, sub) {
			return nil
		}
	}
	return fmt.Errorf("failure should mention %q", sub)
}
