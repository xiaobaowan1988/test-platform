package generate

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"

	"github.com/expr-lang/expr"

	"test-platform/internal/config"
	"test-platform/internal/dsl"
	"test-platform/internal/guard"
)

// Policy is the deterministic gate every generated case must pass. The MR diff
// is attacker-influenced, so we never rely on the model to behave: a case that
// could leak variables, reach arbitrary hosts, or run destructive statements is
// rejected here (and the executors re-check guards at run time as well).
type Policy struct {
	Env       *config.Environment
	MaxSteps  int
	stepTypes map[string]bool
}

func NewPolicy(env *config.Environment) *Policy {
	return &Policy{Env: env, MaxSteps: 20, stepTypes: map[string]bool{
		"mysql": true, "redis": true, "es": true, "http": true, "grpc": true, "ws": true, "kafka": true, "browser": true}}
}

// AllowedVars are the env-level variables a generated case may reference.
func (p *Policy) AllowedVars() []string {
	if len(p.Env.GenerateAllowedVars) > 0 {
		return p.Env.GenerateAllowedVars
	}
	return []string{"base_url"}
}

var (
	actionRe = regexp.MustCompile(`\{\{(.*?)\}\}`)
	refRe    = regexp.MustCompile(`^\s*\.([A-Za-z_][A-Za-z0-9_]*)\s*$`)
)

// Check returns every problem found (empty slice = acceptable).
func (p *Policy) Check(tc *dsl.TestCase) []string {
	var errs []string
	add := func(format string, a ...any) { errs = append(errs, fmt.Sprintf(format, a...)) }

	if err := tc.Validate(); err != nil {
		return []string{err.Error()}
	}
	if n := len(tc.Setup) + len(tc.Steps) + len(tc.Teardown); n > p.MaxSteps {
		add("too many steps (%d > %d)", n, p.MaxSteps)
	}
	if len(tc.Setup) > 0 && len(tc.Teardown) == 0 {
		add("setup creates test data but there is no teardown to remove it")
	}
	if tc.Env != "" && tc.Env != p.Env.Name {
		add("env must be %q (or omitted), got %q", p.Env.Name, tc.Env)
	}

	defined := map[string]bool{}
	for _, v := range p.AllowedVars() {
		defined[v] = true
	}
	for k := range tc.Vars {
		defined[k] = true
	}
	for k, v := range tc.Vars {
		p.checkTemplates("vars."+k, v, defined, &errs)
	}

	phase := func(name string, steps []dsl.Step, extractsLater bool) {
		if extractsLater { // teardown may use anything extracted earlier
			for _, ph := range [][]dsl.Step{tc.Setup, tc.Steps} {
				for _, s := range ph {
					for k := range s.Extract {
						defined[k] = true
					}
				}
			}
		}
		for i, s := range steps {
			where := fmt.Sprintf("%s[%d] %q", name, i, s.Name)
			if !p.stepTypes[s.Type] {
				add("%s: unknown step type %q", where, s.Type)
				continue
			}
			if s.Datasource != "" {
				ds, ok := p.Env.Datasources[s.Datasource]
				if !ok {
					add("%s: datasource %q does not exist (available: %s)", where, s.Datasource, strings.Join(p.DatasourceNames(), ", "))
				} else if want := datasourceTypeFor(s.Type); ds.Type != want {
					add("%s: datasource %q is type %q but a %q step needs a %q datasource", where, s.Datasource, ds.Type, s.Type, want)
				}
			}
			p.checkParams(where, s, defined, &errs)
			for _, a := range s.Assert {
				if strings.Contains(a, "{{") {
					add("%s: assert %q must not use {{ }} (assertions are expressions, not templates): reference variables by name, e.g. body.data.uid == uid", where, a)
					continue
				}
				if _, err := expr.Compile(a, expr.AsBool()); err != nil {
					add("%s: bad assert %q: %v", where, a, err)
				}
			}
			for k, e := range s.Extract {
				if strings.Contains(e, "{{") {
					add("%s: extract %s=%q must not use {{ }}: it is an expression over the step result", where, k, e)
					defined[k] = true
					continue
				}
				if _, err := expr.Compile(e); err != nil {
					add("%s: bad extract %s=%q: %v", where, k, e, err)
				}
				defined[k] = true
			}
		}
	}
	phase("setup", tc.Setup, false)
	phase("steps", tc.Steps, false)
	phase("teardown", tc.Teardown, true)
	return errs
}

func (p *Policy) DatasourceNames() []string {
	var out []string
	for n := range p.Env.Datasources {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// checkTemplates verifies every {{...}} in s is {{.known_var}}, {{uuid}} or {{timestamp}}.
func (p *Policy) checkTemplates(where, s string, defined map[string]bool, errs *[]string) {
	for _, m := range actionRe.FindAllStringSubmatch(s, -1) {
		body := strings.TrimSpace(m[1])
		switch {
		case body == "uuid" || body == "timestamp":
		case refRe.MatchString(body):
			name := refRe.FindStringSubmatch(body)[1]
			if !defined[name] {
				*errs = append(*errs, fmt.Sprintf("%s: variable {{.%s}} is not defined here (only case vars, earlier extracts and %s are allowed)", where, name, strings.Join(p.AllowedVars(), ", ")))
			}
		default:
			*errs = append(*errs, fmt.Sprintf("%s: template action {{%s}} is not allowed", where, body))
		}
	}
	if strings.Count(s, "{{") != strings.Count(s, "}}") {
		*errs = append(*errs, fmt.Sprintf("%s: unbalanced {{ }}", where))
	}
}

func walkStrings(v any, fn func(string)) {
	switch t := v.(type) {
	case string:
		fn(t)
	case map[string]any:
		for _, x := range t {
			walkStrings(x, fn)
		}
	case []any:
		for _, x := range t {
			walkStrings(x, fn)
		}
	}
}

func (p *Policy) checkParams(where string, s dsl.Step, defined map[string]bool, errs *[]string) {
	walkStrings(s.Params, func(str string) { p.checkTemplates(where, str, defined, errs) })
	add := func(format string, a ...any) { *errs = append(*errs, where+": "+fmt.Sprintf(format, a...)) }
	str := func(k string) string { v, _ := s.Params[k].(string); return v }
	neutral := func(x string) string { return actionRe.ReplaceAllString(x, "0") } // make templates parseable

	switch s.Type {
	case "mysql":
		if str("sql") == "" {
			add("params.sql is required")
			return
		}
		if _, err := guard.AnalyzeSQL(neutral(str("sql"))); err != nil {
			add("%v", err)
		}
	case "redis":
		list, _ := s.Params["commands"].([]any)
		if len(list) == 0 {
			add("params.commands is required")
		}
		for _, c := range list {
			cs, _ := c.(string)
			if fields := strings.Fields(neutral(cs)); len(fields) == 0 {
				add("empty redis command")
			} else if err := guard.CheckRedis(fields); err != nil {
				add("%v", err)
			}
		}
	case "es":
		if str("path") == "" {
			add("params.path is required")
			return
		}
		if err := guard.CheckES(str("method"), neutral(str("path"))); err != nil {
			add("%v", err)
		}
	case "http", "ws":
		p.checkURL(where, s, str("url"), errs)
	case "browser":
		p.checkBrowser(where, s, errs)
	case "kafka":
		// A topic is shared: consuming "the next ORDER_X message" returns some other
		// run's event. The consume must be narrowed by a value unique to this run.
		if str("action") == "consume" && !strings.Contains(str("contains")+str("key"), "{{.") {
			add("kafka consume must filter by a per-run value, e.g. contains: '{{.order_id}}' (or key), otherwise it returns other runs' messages")
		}
	}
}

// datasourceTypeFor maps a step type to the datasource type it runs against.
func datasourceTypeFor(stepType string) string {
	if stepType == "browser" {
		return "web"
	}
	return stepType
}

var browserActions = map[string]bool{"goto": true, "click": true, "fill": true, "press": true,
	"wait_visible": true, "wait_hidden": true, "wait_text": true, "text": true, "count": true}

// checkBrowser: a generated UI flow is a short list of known actions; navigation stays on the
// datasource's own site (paths only), the executor additionally blocks every other host.
func (p *Policy) checkBrowser(where string, s dsl.Step, errs *[]string) {
	add := func(format string, a ...any) { *errs = append(*errs, where+": "+fmt.Sprintf(format, a...)) }
	list, _ := s.Params["actions"].([]any)
	if len(list) == 0 {
		add("params.actions is required")
		return
	}
	if len(list) > 40 {
		add("at most 40 actions per browser step")
	}
	for i, it := range list {
		m, ok := it.(map[string]any)
		if !ok || len(m) != 1 {
			add("action %d must be a map with exactly one key", i+1)
			continue
		}
		for k, v := range m {
			if !browserActions[k] {
				add("action %d: unknown action %q (allowed: goto click fill press wait_visible wait_hidden wait_text text count)", i+1, k)
			}
			if k == "goto" {
				if u, _ := v.(string); !strings.HasPrefix(u, "/") || strings.HasPrefix(u, "//") {
					add("action %d: goto must be a path on the datasource, starting with a single /", i+1)
				}
			}
		}
	}
}

// allowedHosts: hosts of base_url and of every http/ws/es datasource.
func (p *Policy) allowedHosts() map[string]bool {
	hosts := map[string]bool{}
	add := func(raw string) {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			hosts[strings.ToLower(u.Host)] = true
		}
	}
	add(p.Env.Vars["base_url"])
	for _, ds := range p.Env.Datasources {
		switch ds.Type {
		case "http", "ws", "es":
			add(ds.Addr)
		}
	}
	return hosts
}

func (p *Policy) checkURL(where string, s dsl.Step, raw string, errs *[]string) {
	add := func(format string, a ...any) { *errs = append(*errs, where+": "+fmt.Sprintf(format, a...)) }
	switch {
	case raw == "":
		add("params.url is required")
	case strings.HasPrefix(raw, "{{.base_url}}") || strings.HasPrefix(raw, "{{ .base_url }}"):
		// resolves to the environment's own base URL
	case strings.HasPrefix(raw, "/"):
		if ds, ok := p.Env.Datasources[s.Datasource]; !ok || ds.Type != s.Type {
			add("relative url %q needs a %s datasource", raw, s.Type)
		}
	default:
		if strings.Contains(raw, "{{") {
			add("url %q: a template may only appear as the {{.base_url}} prefix", raw)
			return
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			add("invalid url %q", raw)
			return
		}
		if !p.allowedHosts()[strings.ToLower(u.Host)] {
			add("url host %q is not the environment's base_url or a configured datasource; generated cases may not call other hosts", u.Host)
		}
	}
}
