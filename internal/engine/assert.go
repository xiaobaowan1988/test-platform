package engine

import (
	"fmt"

	"github.com/expr-lang/expr"
)

// EvaluateAsserts evaluates every expression against the step result (plus
// vars). All must be true; the first failure is reported with its expression.
func EvaluateAsserts(asserts []string, data, vars map[string]any) error {
	env := exprEnv(vars, data)
	for _, a := range asserts {
		prog, err := expr.Compile(a, expr.Env(env), expr.AsBool())
		if err != nil {
			return fmt.Errorf("assert %q: %w", a, err)
		}
		out, err := expr.Run(prog, env)
		if err != nil {
			return fmt.Errorf("assert %q: %w", a, err)
		}
		if ok, _ := out.(bool); !ok {
			return fmt.Errorf("assertion failed: %s", a)
		}
	}
	return nil
}
