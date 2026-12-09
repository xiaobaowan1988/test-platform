#!/usr/bin/env python3
"""Mutation evaluation of generated test cases.

Builds the sample order service (test/eval/shop), plants 14 bugs one at a time,
runs the given test cases against each mutant and reports which bugs were caught
("killed") and whether failing runs left data behind.

Needs: the middleware from scripts/it-up.sh running, `go`, `docker`, `redis-cli`, `curl`.
    python3 test/eval/eval.py --cases testcases/gen --runner ./runner
Generate cases for the sample MR first, see test/eval/README.md.
"""
import argparse, json, os, shutil, subprocess, sys, time

HERE = os.path.dirname(os.path.abspath(__file__))
SHOP = os.path.join(HERE, "shop")
WORK = "/tmp/tp-eval"
PORT_ENV = dict(MYSQL_DSN="tp:tppass@tcp(127.0.0.1:3306)/shop?parseTime=true", REDIS_ADDR="127.0.0.1:6379",
                REDIS_PASSWORD="rpass", KAFKA_ADDR="127.0.0.1:9092", ES_ADDR="http://127.0.0.1:9200", LISTEN="127.0.0.1:18100")

MUTANTS = [
 ("m01 stock never reserved",        [("DecrBy(ctx, stockKey(in.SkuID), int64(in.Qty))", "DecrBy(ctx, stockKey(in.SkuID), 0)")]),
 ("m02 reserves 1 instead of qty",   [("DecrBy(ctx, stockKey(in.SkuID), int64(in.Qty))", "DecrBy(ctx, stockKey(in.SkuID), 1)")]),
 ("m03 oversell allowed",            [("if left < 0 { // not enough", "if left < -1000000 { // not enough")]),
 ("m04 qty 0 accepted",              [("in.Qty < 1", "in.Qty < 0")]),
 ("m05 qty upper bound removed",     [(" || in.Qty > 10", "")]),
 ("m06 paid status wrong",           [("SET status='PAID'", "SET status='COMPLETED'")]),
 ("m07 no ORDER_PAID event",         [('s.publish(ctx, "ORDER_PAID", o)', "")]),
 ("m08 order not indexed in ES",     [("s.index(ctx, o)", "")]),
 ("m09 cancel keeps stock reserved", [("s.Redis.IncrBy(ctx, stockKey(o.SkuID), int64(o.Qty))", "")]),
 ("m10 repeat cancel returns 200",   [('reply(w, 409, 40902, "order already cancelled")', 'reply(w, 200, 0, map[string]any{"order_id": o.ID, "status": "CANCELLED"})')]),
 ("m11 cancel not persisted",        [("UPDATE orders SET status='CANCELLED' WHERE", "UPDATE orders SET status='PAID' WHERE")]),
 ("m12 no ORDER_CANCELLED event",    [('s.publish(ctx, "ORDER_CANCELLED", o)', "")]),
 ("m13 ES not updated on cancel",    [("s.updateIndexStatus(ctx, o)", "")]),
 ("m14 unknown order -> 200",        [('reply(w, 404, 40401, "order not found")', 'reply(w, 200, 0, nil)')]),
]

def sh(cmd, **kw):
    return subprocess.run(cmd, shell=isinstance(cmd, str), capture_output=True, text=True, **kw)

def prepare_infra():
    sh(["docker", "exec", "tp-it-mysql", "mysql", "-uroot", "-e", "CREATE DATABASE IF NOT EXISTS shop; GRANT ALL ON shop.* TO 'tp'@'%'; FLUSH PRIVILEGES;"])
    sh("docker exec -i tp-it-mysql mysql -uroot shop < %s/migrations/001_orders.sql" % SHOP)
    sh(["docker", "exec", "tp-it-kafka", "/opt/kafka/bin/kafka-topics.sh", "--bootstrap-server", "127.0.0.1:9092", "--create", "--if-not-exists", "--topic", "order-events", "--partitions", "1", "--replication-factor", "1"])
    sh("curl -s -XPUT localhost:9200/orders -H 'content-type: application/json' -d @%s/deploy/es-orders-mapping.json" % SHOP)

def counts():
    o = sh(["docker", "exec", "tp-it-mysql", "mysql", "-uroot", "shop", "-N", "-e", "SELECT COUNT(*) FROM orders"]).stdout.strip()
    e = json.loads(sh("curl -s localhost:9200/orders/_count").stdout)["count"]
    k = sh("redis-cli -a rpass --no-auth-warning --scan --pattern 'stock:*' | wc -l").stdout.strip()
    return "orders=%s es=%s redis=%s" % (o, e, k)

def clean():
    sh(["docker", "exec", "tp-it-mysql", "mysql", "-uroot", "shop", "-e", "DELETE FROM orders"])
    sh("curl -s -XPOST 'localhost:9200/orders/_delete_by_query?refresh=true&conflicts=proceed' -H 'content-type: application/json' -d '{\"query\":{\"match_all\":{}}}'")
    sh("redis-cli -a rpass --no-auth-warning --scan --pattern 'stock:*' | xargs -r redis-cli -a rpass --no-auth-warning DEL")

_started = 0
def start(binary):
    """(Re)start the service from `binary`. Each start uses a fresh file name, and the
    previous process is awaited, so we never overwrite a running executable."""
    global _started
    sh("pkill -f /tmp/tp-eval/shop-run")
    for _ in range(40):  # wait until the old process is really gone
        if sh("pgrep -f /tmp/tp-eval/shop-run").returncode != 0:
            break
        time.sleep(0.1)
    if sh("curl -s -o /dev/null localhost:18100/api/v1/orders/x").returncode == 0:
        sys.exit("port 18100 is held by another process (not started by this harness); "
                 "stop it first, otherwise mutants would silently be tested against that service")
    _started += 1
    path = f"{WORK}/shop-run-{_started}"
    shutil.copy(binary, path)
    subprocess.Popen([path], env={**os.environ, **PORT_ENV}, stdout=open(f"{WORK}/shop.log", "w"), stderr=subprocess.STDOUT)
    for _ in range(40):
        if sh("curl -s -o /dev/null localhost:18100/api/v1/orders/x").returncode == 0:
            return
        time.sleep(0.25)
    sys.exit("shop service did not start")

def build(name, edits, src):
    d = f"{WORK}/{name.split()[0]}"
    shutil.rmtree(d, ignore_errors=True)
    shutil.copytree(SHOP, d)
    s = src
    for a, b in edits:
        assert a in s, f"{name}: pattern not found: {a}"
        s = s.replace(a, b)
    open(f"{d}/internal/order/service.go", "w").write(s)
    r = sh(["go", "build", "-o", f"{d}/shop", "./cmd/shop"], cwd=d)
    if r.returncode:
        sys.exit(f"{name}: build failed\n{r.stderr}")
    return f"{d}/shop"

def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--cases", required=True, help="directory of generated cases")
    ap.add_argument("--runner", default="./runner")
    ap.add_argument("--json", help="write results here")
    a = ap.parse_args()
    runner, cases = os.path.abspath(a.runner), os.path.abspath(a.cases)
    os.makedirs(WORK, exist_ok=True)
    prepare_infra()
    src = open(f"{SHOP}/internal/order/service.go").read()
    clean_bin = f"{WORK}/shop_clean"
    r = sh(["go", "build", "-o", clean_bin, "./cmd/shop"], cwd=SHOP)
    if r.returncode:
        sys.exit(r.stderr)

    def run_cases(tag):
        out = f"{WORK}/{tag}.json"
        sh([runner, "run", "-e", "staging", "-c", f"{HERE}/ds.yaml", "-j", "3", "--json", out, cases])
        time.sleep(3.5)  # let asynchronous work and ES refresh settle
        left = counts(); clean()
        rep = json.load(open(out))
        failed = [f'{c["name"][:36]} -> "{st["name"]}"' for c in rep["cases"] for st in c["steps"]
                  if st["status"] == "failed" and st["phase"] != "teardown"][:2]
        return failed, left, rep

    clean()
    start(clean_bin)
    failed, left, rep = run_cases("baseline")
    if failed:
        sys.exit("baseline (correct service) FAILED, generated cases are wrong:\n  " + "\n  ".join(failed))
    print(f"baseline: {len(rep['cases'])} cases pass on the correct service, leftover[{left}]")

    results = []
    for name, edits in MUTANTS:
        start(build(name, edits, src))
        failed, left, _ = run_cases(name.split()[0])
        results.append({"mutant": name, "killed": bool(failed), "leftover": left, "failed": failed})
        print(f'{name:34} {"KILLED" if failed else "SURVIVED":8} leftover[{left}] | {"; ".join(failed)[:90]}', flush=True)
    start(clean_bin)
    killed = sum(r["killed"] for r in results)
    dirty = sum(1 for r in results if r["leftover"] != "orders=0 es=0 redis=0")
    print(f"\nmutation score: {killed}/{len(results)} killed; runs leaving data behind: {dirty}/{len(results)}")
    if a.json:
        json.dump(results, open(a.json, "w"), indent=2)

main()
