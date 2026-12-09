# Evaluating generated test cases (mutation testing)

`runner generate` output is only as good as the bugs it can catch. This harness measures that.

* `shop/` — a small but real order service (own Go module): MySQL rows, Redis stock counters,
  Kafka events, Elasticsearch index, async payment settlement, cancel. It is the "merge request".
* `eval.py` — compiles 14 mutants of the service (one planted bug each), runs the generated cases
  against every one, and reports which bugs were caught and whether failing runs left data behind.

```bash
scripts/it-up.sh                                   # MySQL / Redis / ES / Kafka in Docker
go build -o runner ./cmd/runner

# 1. build the service and the sample MR (a git repo with the service as one feature commit)
rm -rf /tmp/tp-eval-repo && mkdir -p /tmp/tp-eval-repo && cp -r test/eval/shop/. /tmp/tp-eval-repo/ && cd /tmp/tp-eval-repo
git init -q -b main && git add go.mod go.sum && git -c user.email=t@t -c user.name=t commit -qm base
git checkout -q -b feat && git add . && git -c user.email=t@t -c user.name=t commit -qm "Order lifecycle"
cd -

# 2. generate cases with the real claude CLI, from that MR
(cd /tmp/tp-eval-repo && $OLDPWD/runner generate -e staging -c $OLDPWD/test/eval/ds.yaml \
   --git-range main...HEAD --mr-id 101 --max-cases 8 --out /tmp/tp-eval-cases \
   --title "Order lifecycle: create with stock reservation, async settlement, cancel" \
   --description "Adds POST /api/v1/orders, async settlement publishing ORDER_PAID and indexing to ES, GET and cancel endpoints.")

# 3. mutate
python3 test/eval/eval.py --cases /tmp/tp-eval-cases --runner ./runner
```

Recorded results (one generation per prompt version; LLM output varies between runs):

| prompt version | cases | bugs caught | runs leaving data behind |
| --- | --- | --- | --- |
| first | 3 | 12/14 (missed `qty=0` accepted, ES not updated on cancel) | not measured |
| + coverage rules (boundaries, state transitions, every side-effect system) | 7 | 14/14 | 5/14 |
| + cleanup by pre-chosen unique values | 7 | 14/14 | 0/14 |

## Stability: 5 independent generations per prompt version

Same MR, same model, 5 separate `generate` runs, each evaluated against all 14 mutants.

| prompt version | samples valid on the correct service | bugs caught (per sample) | samples leaving data behind |
| --- | --- | --- | --- |
| v3 (cleanup by unique values) | 4/5 | 14/14 in all 4 valid samples | 1/5 (9 of 14 runs; ES doc orphaned) |
| v4 (+ Kafka consume must filter by a per-run value, validator-enforced; + wait for every async effect before teardown) | 5/5 | 14/14 in all 5 | 0/5 |

What the repeated sampling exposed (single samples had hidden it):

* v3 sample 5 consumed `contains: ORDER_CANCELLED` with the default `count: 1`, i.e. "some other run's
  event": it failed on the *correct* service whenever another cancel had happened within 5 minutes.
  Now rejected by `internal/generate/validate.go`, and the repair loop makes the model fix it.
* v3 sample 1 waited only for the DB row to become PAID, then cleaned up; the index write landed after
  the `DELETE` and left a document behind. Prompt rule 3 now requires waiting for every async effect.

Still true: n=5 per version on one sample application is evidence, not a guarantee; rerun this after
changing the prompt or the model. `eval.py` refuses to run if something else already holds :18100
(otherwise mutants are silently tested against the wrong service).
