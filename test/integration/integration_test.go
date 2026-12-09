//go:build integration

// Integration tests against REAL MySQL, Redis, Elasticsearch and Kafka.
// Run: go test -tags integration -count=1 ./test/integration/
// Endpoints can be overridden with TP_IT_MYSQL_DSN, TP_IT_REDIS_ADDR,
// TP_IT_REDIS_PASSWORD, TP_IT_ES_ADDR, TP_IT_KAFKA_ADDR.
package integration

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"github.com/redis/go-redis/v9"
	"github.com/segmentio/kafka-go"

	"test-platform/internal/config"
	"test-platform/internal/executor"
	"test-platform/internal/report"
	"test-platform/internal/suite"
)

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

var (
	mysqlDSN  = getenv("TP_IT_MYSQL_DSN", "tp:tppass@tcp(127.0.0.1:3306)/trade?parseTime=true&timeout=5s")
	redisAddr = getenv("TP_IT_REDIS_ADDR", "127.0.0.1:6379")
	redisPass = getenv("TP_IT_REDIS_PASSWORD", "rpass")
	esAddr    = getenv("TP_IT_ES_ADDR", "http://127.0.0.1:9200")
	kafkaAddr = getenv("TP_IT_KAFKA_ADDR", "127.0.0.1:9092")
)

func envCfg() *config.Environment {
	return &config.Environment{Name: "it", Datasources: map[string]*config.DataSource{
		"db":    {Type: "mysql", Env: "it", DSN: mysqlDSN},
		"redis": {Type: "redis", Env: "it", Addr: redisAddr, Password: redisPass},
		"es":    {Type: "es", Env: "it", Addr: esAddr},
		"kafka": {Type: "kafka", Env: "it", Addr: kafkaAddr},
	}}
}

func uniq(prefix string) string { return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano()) }

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestMySQL(t *testing.T) {
	m := executor.NewMySQL(envCfg())
	defer m.Close()
	uid := uniq("u")

	res, err := m.Execute(ctx(t), "db", map[string]any{"sql": fmt.Sprintf("INSERT INTO users (uid, balance) VALUES ('%s', 1000)", uid)})
	if err != nil {
		t.Fatal(err)
	}
	id := res.Data["last_insert_id"].(int64)
	if id == 0 || res.Data["rows_affected"] != int64(1) {
		t.Fatalf("%v", res.Data)
	}
	res, err = m.Execute(ctx(t), "db", map[string]any{"sql": fmt.Sprintf("SELECT uid, balance FROM users WHERE id = %d", id)})
	if err != nil {
		t.Fatal(err)
	}
	rows := res.Data["rows"].([]map[string]any)
	if len(rows) != 1 || rows[0]["uid"] != uid || rows[0]["balance"] != int64(1000) {
		t.Fatalf("rows=%v", rows) // []byte -> string conversion must have happened
	}
	// multi-statement script, as in the doc's teardown
	res, err = m.Execute(ctx(t), "db", map[string]any{"sql": fmt.Sprintf("DELETE FROM orders WHERE order_id = 'none'; DELETE FROM users WHERE id = %d;", id)})
	if err != nil || res.Data["rows_affected"] != int64(1) {
		t.Fatalf("%v %v", res, err)
	}

	// Guard against the real server: sentinel row must survive blocked statements.
	sent := uniq("sentinel")
	if _, err := m.Execute(ctx(t), "db", map[string]any{"sql": fmt.Sprintf("INSERT INTO users (uid, balance) VALUES ('%s', 1)", sent)}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"DELETE FROM users", "UPDATE users SET balance = 0", "TRUNCATE TABLE users", "DROP TABLE users", "DELETE FROM users WHERE 1=1"} {
		if _, err := m.Execute(ctx(t), "db", map[string]any{"sql": bad}); err == nil || !strings.Contains(err.Error(), "sql guard") {
			t.Errorf("%q not blocked: %v", bad, err)
		}
	}
	res, _ = m.Execute(ctx(t), "db", map[string]any{"sql": fmt.Sprintf("SELECT COUNT(*) AS n FROM users WHERE uid = '%s'", sent)})
	if res.Data["rows"].([]map[string]any)[0]["n"] != int64(1) {
		t.Fatal("sentinel row was destroyed despite guard")
	}
	_, _ = m.Execute(ctx(t), "db", map[string]any{"sql": fmt.Sprintf("DELETE FROM users WHERE uid = '%s'", sent)})

	// real SQL error surfaces, wrong datasource label refused
	if _, err := m.Execute(ctx(t), "db", map[string]any{"sql": "SELECT * FROM no_such_table"}); err == nil {
		t.Fatal("expected sql error")
	}
}

func TestRedis(t *testing.T) {
	r := executor.NewRedis(envCfg())
	defer r.Close()
	k := uniq("stock")
	res, err := r.Execute(ctx(t), "redis", map[string]any{"commands": []any{
		fmt.Sprintf("SET %s 10 EX 300", k), fmt.Sprintf("DECR %s", k), fmt.Sprintf("GET %s", k), "GET missing_key_xyz",
		fmt.Sprintf(`SET %s_q "hello world"`, k), fmt.Sprintf("GET %s_q", k)}})
	if err != nil {
		t.Fatal(err)
	}
	rs := res.Data["results"].([]any)
	if rs[1] != int64(9) || rs[2] != "9" || rs[3] != nil || rs[5] != "hello world" {
		t.Fatalf("%#v", rs)
	}
	for _, bad := range []string{"FLUSHALL", "flushdb", "CONFIG GET *", "SHUTDOWN", "KEYS *"} {
		if _, err := r.Execute(ctx(t), "redis", map[string]any{"commands": []any{bad}}); err == nil || !strings.Contains(err.Error(), "redis guard") {
			t.Errorf("%q not blocked: %v", bad, err)
		}
	}
	res, _ = r.Execute(ctx(t), "redis", map[string]any{"commands": []any{"GET " + k}})
	if res.Data["result"] != "9" {
		t.Fatal("key lost after blocked FLUSHALL")
	}
	res, _ = r.Execute(ctx(t), "redis", map[string]any{"commands": []any{"DEL " + k + " " + k + "_q"}})
	if res.Data["result"] != int64(2) {
		t.Fatalf("%v", res.Data)
	}
	// wrong password is a real auth error
	bad := envCfg()
	bad.Datasources["redis"].Password = "wrong"
	r2 := executor.NewRedis(bad)
	defer r2.Close()
	if _, err := r2.Execute(ctx(t), "redis", map[string]any{"commands": []any{"PING"}}); err == nil {
		t.Fatal("expected auth failure")
	}
}

func TestElasticsearch(t *testing.T) {
	e := executor.NewES(envCfg())
	id := uniq("sku")
	if _, err := e.Execute(ctx(t), "es", map[string]any{"method": "PUT", "path": "/it_products/_doc/" + id + "?refresh=true",
		"body": map[string]any{"sku_id": id, "status": "ON_SALE", "price": 99}}); err != nil {
		t.Fatal(err)
	}
	res, err := e.Execute(ctx(t), "es", map[string]any{"method": "POST", "path": "/it_products/_search",
		"body": map[string]any{"query": map[string]any{"term": map[string]any{"sku_id.keyword": id}}}})
	if err != nil {
		t.Fatal(err)
	}
	hits := res.Data["body"].(map[string]any)["hits"].(map[string]any)["hits"].([]any)
	if len(hits) != 1 || hits[0].(map[string]any)["_source"].(map[string]any)["price"] != int64(99) {
		t.Fatalf("%v", res.Data["body"])
	}
	// Blocked: whole-index delete must never reach the server.
	for _, p := range []string{"/it_products", "/_all", "/it_*/_doc/1"} {
		if _, err := e.Execute(ctx(t), "es", map[string]any{"method": "DELETE", "path": p}); err == nil || !strings.Contains(err.Error(), "es guard") {
			t.Errorf("DELETE %s not blocked: %v", p, err)
		}
	}
	if _, err := e.Execute(ctx(t), "es", map[string]any{"method": "GET", "path": "/it_products/_doc/" + id}); err != nil {
		t.Fatalf("index/doc lost after blocked deletes: %v", err)
	}
	if _, err := e.Execute(ctx(t), "es", map[string]any{"method": "DELETE", "path": "/it_products/_doc/" + id + "?refresh=true"}); err != nil {
		t.Fatal(err)
	}
	// 404 is an error unless ignored
	p := map[string]any{"method": "GET", "path": "/it_products/_doc/" + id}
	if _, err := e.Execute(ctx(t), "es", p); err == nil {
		t.Fatal("404 should error")
	}
	p["ignore_status"] = []any{404}
	if res, err := e.Execute(ctx(t), "es", p); err != nil || res.Data["status_code"] != int64(404) {
		t.Fatalf("%v %v", res, err)
	}
}

func createTopic(t *testing.T, topic string) {
	t.Helper()
	conn, err := kafka.Dial("tcp", kafkaAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.CreateTopics(kafka.TopicConfig{Topic: topic, NumPartitions: 1, ReplicationFactor: 1}); err != nil {
		t.Fatal(err)
	}
}

func TestKafka(t *testing.T) {
	topic := uniq("it-events")
	createTopic(t, topic)
	k := executor.NewKafka(envCfg())
	defer k.Close()
	marker := uniq("m")
	res, err := k.Execute(ctx(t), "kafka", map[string]any{"action": "produce", "topic": topic, "messages": []any{
		map[string]any{"event": "NOISE", "ref": "other"},
		map[string]any{"key": "k1", "value": map[string]any{"event": "ORDER_CREATED", "ref": marker}},
		"plain text " + marker}})
	if err != nil || res.Data["produced"] != int64(3) {
		t.Fatalf("%v %v", res, err)
	}
	res, err = k.Execute(ctx(t), "kafka", map[string]any{"action": "consume", "topic": topic, "contains": marker, "count": 2, "timeout": "10s", "from": "first"})
	if err != nil {
		t.Fatal(err)
	}
	ms := res.Data["messages"].([]any)
	first := ms[0].(map[string]any)
	if len(ms) != 2 || first["key"] != "k1" || first["value"].(map[string]any)["event"] != "ORDER_CREATED" || ms[1].(map[string]any)["value"] != "plain text "+marker {
		t.Fatalf("%v", ms)
	}
	// time-based start (default 5m ago) and key filter
	res, err = k.Execute(ctx(t), "kafka", map[string]any{"action": "consume", "topic": topic, "key": "k1", "timeout": "10s"})
	if err != nil || res.Data["count"] != int64(1) {
		t.Fatalf("%v %v", res, err)
	}
	// absent message times out with a useful error
	if _, err := k.Execute(ctx(t), "kafka", map[string]any{"action": "consume", "topic": topic, "contains": "never-there", "timeout": "1500ms"}); err == nil || !strings.Contains(err.Error(), "0/1") {
		t.Fatalf("want timeout error, got %v", err)
	}
}

// orderService simulates the system under test: it writes MySQL, Redis and
// Kafka, and finishes payment asynchronously (the eventual-consistency case).
func orderService(t *testing.T, topic string) *httptest.Server {
	db, err := sql.Open("mysql", mysqlDSN)
	if err != nil {
		t.Fatal(err)
	}
	rc := redis.NewClient(&redis.Options{Addr: redisAddr, Password: redisPass})
	kw := &kafka.Writer{Addr: kafka.TCP(kafkaAddr), Topic: topic, RequiredAcks: kafka.RequireAll}
	var n atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			UID   string `json:"uid"`
			SkuID string `json:"sku_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.UID == "" {
			w.WriteHeader(400)
			return
		}
		oid := fmt.Sprintf("O%d%d", time.Now().UnixNano(), n.Add(1))
		if _, err := db.Exec("INSERT INTO orders(order_id, uid, sku_id, status) VALUES (?,?,?, 'NEW')", oid, in.UID, in.SkuID); err != nil {
			w.WriteHeader(500)
			return
		}
		rc.Decr(r.Context(), "stock:"+in.SkuID)
		go func() {
			time.Sleep(400 * time.Millisecond) // async payment
			_, _ = db.Exec("UPDATE orders SET status='PAID' WHERE order_id=?", oid)
			ev, _ := json.Marshal(map[string]any{"event": "ORDER_CREATED", "order_id": oid})
			_ = kw.WriteMessages(context.Background(), kafka.Message{Value: ev})
		}()
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"order_id": oid}})
	}))
	t.Cleanup(func() { srv.Close(); db.Close(); rc.Close(); kw.Close() })
	return srv
}

const caseYAML = `
name: %s
env: it
tags: [it]
timeout: 30s
vars:
  test_uid: "test_user_{{uuid}}"
  sku_id: "SKU_{{timestamp}}"
setup:
  - name: insert user
    type: mysql
    datasource: trade_db
    params:
      sql: "INSERT INTO users (uid, balance) VALUES ('{{.test_uid}}', 1000)"
    extract:
      db_user_id: "last_insert_id"
  - name: seed stock cache
    type: redis
    datasource: main_redis
    params:
      commands: ["SET stock:{{.sku_id}} 10 EX 300"]
  - name: index product
    type: es
    datasource: product_es
    params:
      method: PUT
      path: "/it_products/_doc/{{.sku_id}}?refresh=true"
      body: {sku_id: "{{.sku_id}}", status: "ON_SALE"}
steps:
  - name: place order
    type: http
    params:
      method: POST
      url: "{{.base_url}}/api/v1/orders"
      body: {uid: "{{.test_uid}}", sku_id: "{{.sku_id}}", qty: 1}
    extract:
      order_id: "body.data.order_id"
    assert: ["status_code == 200", "body.code == 0"]
  - name: poll order status
    type: mysql
    datasource: trade_db
    retry: {max_attempts: 10, interval: 200ms}
    params:
      sql: "SELECT status FROM orders WHERE order_id = '{{.order_id}}'"
    assert: ["len(rows) == 1", "rows[0].status == '%s'"]
  - name: stock decremented
    type: redis
    datasource: main_redis
    params: {commands: ["GET stock:{{.sku_id}}"]}
    assert: ["result == '9'"]
  - name: event published
    type: kafka
    datasource: main_kafka
    params: {action: consume, topic: "%s", contains: "{{.order_id}}", timeout: 10s}
    assert: ["count == 1", "messages[0].value.event == 'ORDER_CREATED'"]
  - name: product still indexed
    type: es
    datasource: product_es
    params: {method: GET, path: "/it_products/_doc/{{.sku_id}}"}
    assert: ["body._source.status == 'ON_SALE'"]
teardown:
  - name: clean db
    type: mysql
    datasource: trade_db
    params:
      sql: |
        DELETE FROM orders WHERE order_id = '{{.order_id}}';
        DELETE FROM users WHERE id = {{.db_user_id}};
  - name: clean redis
    type: redis
    datasource: main_redis
    params: {commands: ["DEL stock:{{.sku_id}}"]}
  - name: clean es
    type: es
    datasource: product_es
    params: {method: DELETE, path: "/it_products/_doc/{{.sku_id}}?refresh=true", ignore_status: [404]}
`

// TestEndToEnd drives the full YAML lifecycle through suite.Run against all four
// real middlewares, including the failure path (teardown must still clean up).
func TestEndToEnd(t *testing.T) {
	topic := uniq("it-order-events")
	createTopic(t, topic)
	api := orderService(t, topic)

	dir := t.TempDir()
	cases := filepath.Join(dir, "cases")
	_ = os.MkdirAll(cases, 0o755)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(cases, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("ok.yaml", fmt.Sprintf(caseYAML, "order flow passes", "PAID", topic))
	write("fail.yaml", fmt.Sprintf(caseYAML, "order flow fails on assert", "NEVER", topic))
	cfg := filepath.Join(dir, "ds.yaml")
	_ = os.WriteFile(cfg, []byte(fmt.Sprintf(`
environments:
  it:
    vars: {base_url: %q}
    datasources:
      trade_db:   {type: mysql, env: it, dsn: %q}
      main_redis: {type: redis, env: it, addr: %q, password: %q}
      product_es: {type: es, env: it, addr: %q}
      main_kafka: {type: kafka, env: it, addr: %q}
`, api.URL, mysqlDSN, redisAddr, redisPass, esAddr, kafkaAddr)), 0o600)

	db, _ := sql.Open("mysql", mysqlDSN)
	defer db.Close()
	count := func(q string) int {
		var n int
		if err := db.QueryRow(q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	usersBefore := count("SELECT COUNT(*) FROM users")
	ordersBefore := count("SELECT COUNT(*) FROM orders")

	rs, err := suite.Run(ctx(t), suite.Options{ConfigPath: cfg, Env: "it", Paths: []string{cases}, Jobs: 2})
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]*report.CaseReport{}
	for _, r := range rs {
		byName[r.Name] = r
	}
	ok := byName["order flow passes"]
	if ok.Status != report.Passed {
		t.Fatalf("passing case failed: %+v", ok.Steps)
	}
	var polled report.StepResult
	for _, s := range ok.Steps {
		if s.Name == "poll order status" {
			polled = s
		}
	}
	if polled.Attempts < 2 {
		t.Fatalf("expected async polling to need retries, attempts=%d", polled.Attempts)
	}
	bad := byName["order flow fails on assert"]
	if bad.Status != report.Failed || bad.Failure().Name != "poll order status" ||
		!strings.Contains(bad.Failure().Error, "failed after 10 attempts") {
		t.Fatalf("failing case: %+v", bad)
	}
	for _, r := range rs {
		if n := len(r.TeardownErrors()); n != 0 {
			t.Errorf("%s: teardown errors: %+v", r.Name, r.TeardownErrors())
		}
	}

	// Nothing may remain, for BOTH the passing and the failing case.
	time.Sleep(600 * time.Millisecond) // let the mock's async goroutines finish
	if n := count("SELECT COUNT(*) FROM users"); n != usersBefore {
		t.Errorf("users leaked: %d -> %d", usersBefore, n)
	}
	if n := count("SELECT COUNT(*) FROM orders"); n != ordersBefore {
		t.Errorf("orders leaked: %d -> %d", ordersBefore, n)
	}
	rc := redis.NewClient(&redis.Options{Addr: redisAddr, Password: redisPass})
	defer rc.Close()
	if keys, _ := rc.Keys(ctx(t), "stock:SKU_*").Result(); len(keys) != 0 {
		t.Errorf("redis keys leaked: %v", keys)
	}
	resp, err := http.Get(esAddr + "/it_products/_search?q=status:ON_SALE")
	if err == nil {
		var out struct {
			Hits struct {
				Total struct{ Value int } `json:"total"`
			} `json:"hits"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if out.Hits.Total.Value != 0 {
			t.Errorf("es docs leaked: %d", out.Hits.Total.Value)
		}
	}
}
