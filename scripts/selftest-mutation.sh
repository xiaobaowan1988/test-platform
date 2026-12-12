#!/usr/bin/env bash
# Proves that `runner selftest` can actually detect a broken platform: plants one bug at a time in
# the platform's own source and requires selftest to fail. A selftest that stays green here is
# worthless. Usage: scripts/selftest-mutation.sh   (exit 1 if any planted bug goes unnoticed)
set -u
cd "$(dirname "$0")/.."
python3 - <<'PY'
import subprocess, shutil, sys, os, json

M = [  # (description, file, old, new)
 ("assertions never fail",              "internal/engine/assert.go", "if ok, _ := out.(bool); !ok {", "if ok, _ := out.(bool); false && !ok {"),
 ("only the first assertion is checked","internal/engine/assert.go", '			return fmt.Errorf("assertion failed: %s", a)\n		}\n', '			return fmt.Errorf("assertion failed: %s", a)\n		}\n		return nil\n'),
 ("teardown skipped after failure",     "internal/engine/runner.go", "for _, st := range tc.Teardown {", "for _, st := range tc.Teardown {\n\t\t\tif rep.Status == report.Failed {\n\t\t\t\tbreak\n\t\t\t}"),
 ("steps continue after a failure",     "internal/engine/runner.go", 'r.runStepWithRetry(ctx, runCtx, st) }) {\n			return rep', 'r.runStepWithRetry(ctx, runCtx, st) }) {\n			continue'),
 ("exhausted retry reported as success","internal/engine/runner.go", 'return attempts, fmt.Errorf("failed after %d attempts: %w", attempts, lastErr)', "return attempts, nil"),
 ("env mismatch no longer skips",       "internal/engine/runner.go", 'if tc.Env != "" && tc.Env != r.envName {', "if false {"),
 ("case timeout ignored",               "internal/engine/runner.go", "if tc.Timeout > 0 {", "if false {"),
 ("missing extract value accepted",     "internal/engine/context.go", "if v == nil {", "if false {"),
 ("undefined template var tolerated",   "internal/engine/context.go", 'Option("missingkey=error")', 'Option("missingkey=zero")'),
 ("datasource env label not enforced",  "internal/config/config.go", "if ds.Env != e.Name {", "if false {"),
 ("DROP TABLE allowed",                 "internal/guard/guard.go", "if n.Action == sqlparser.DropStr || n.Action == sqlparser.TruncateStr {", "if false {"),
 ("FLUSHALL allowed",                   "internal/guard/guard.go", '"FLUSHALL": true,', '"FLUSHALLX": true,'),
]
missed = []
for desc, f, old, new in M:
    src = open(f).read()
    if src.count(old) != 1:
        print(f"!! cannot apply mutant '{desc}': pattern found {src.count(old)}x in {f}"); sys.exit(2)
    shutil.copy(f, f + ".orig")
    try:
        open(f, "w").write(src.replace(old, new))
        r = subprocess.run(["go", "run", "./cmd/runner", "selftest", "--json"], capture_output=True, text=True)
        try:
            outcomes = json.loads(r.stdout)
        except ValueError:
            outcomes = None
        if not outcomes:   # did not even run: invalid mutant
            print(f"!! '{desc}': selftest did not run (mutant does not build?):\n{r.stderr[:300]}"); sys.exit(2)
        failed = [o["name"] for o in outcomes if not o["ok"]]
        status = "DETECTED" if r.returncode != 0 else "MISSED  "
        print(f"{status} {desc:40s} {('-> ' + str(len(failed)) + ' check(s): ' + '; '.join(failed[:3]) + ('; ...' if len(failed) > 3 else '')) if failed else ''}")
        if r.returncode == 0: missed.append(desc)
    finally:
        os.replace(f + ".orig", f)
print(f"\n{len(M)-len(missed)}/{len(M)} planted platform bugs detected by selftest")
sys.exit(1 if missed else 0)
PY
