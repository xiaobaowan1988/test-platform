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
