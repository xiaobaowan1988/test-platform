package guard

import "testing"

func TestAnalyzeSQL(t *testing.T) {
	bad := []string{
		"DROP TABLE users",
		"TRUNCATE TABLE users",
		"DELETE FROM users",
		"UPDATE users SET balance = 0",
		"DELETE FROM users WHERE 1=1",
		"DROP DATABASE trade",
		"SELECT 1; DELETE FROM users", // later statement in a script is still checked
		"NOT VALID SQL AT ALL",        // fail closed
	}
	for _, s := range bad {
		if _, err := AnalyzeSQL(s); err == nil {
			t.Errorf("expected %q to be blocked", s)
		}
	}
	good := map[string]int{
		"SELECT status FROM orders WHERE order_id = 'x'":                           1,
		"INSERT INTO users (uid) VALUES ('a')":                                     1,
		"DELETE FROM orders WHERE order_id = 'a'; DELETE FROM users WHERE id = 3;": 2,
		"UPDATE users SET balance = 1 WHERE id = 2":                                1,
	}
	for s, n := range good {
		got, err := AnalyzeSQL(s)
		if err != nil || len(got) != n {
			t.Errorf("%q: got %d stmts, err %v", s, len(got), err)
		}
	}
	st, _ := AnalyzeSQL("SELECT 1")
	if !st[0].IsQuery {
		t.Error("SELECT should be a query")
	}
}

func TestCheckRedis(t *testing.T) {
	for _, c := range [][]string{{"flushall"}, {"FLUSHDB"}, {"config", "get", "*"}, {"SHUTDOWN"}, {"KEYS", "*"}} {
		if CheckRedis(c) == nil {
			t.Errorf("expected %v blocked", c)
		}
	}
	for _, c := range [][]string{{"SET", "a", "1"}, {"DEL", "a"}, {"KEYS", "stock:*"}} {
		if err := CheckRedis(c); err != nil {
			t.Errorf("%v: %v", c, err)
		}
	}
}

func TestCheckES(t *testing.T) {
	bad := [][2]string{
		{"DELETE", "/products"}, {"delete", "/products/"}, {"DELETE", "/_all"},
		{"DELETE", "/prod*/_doc/1"}, {"DELETE", "/a,b/_doc/1"}, {"DELETE", "/"},
		{"POST", "/products/_delete_by_query"}, {"DELETE", "/products?pretty"},
	}
	for _, c := range bad {
		if CheckES(c[0], c[1]) == nil {
			t.Errorf("expected %v blocked", c)
		}
	}
	good := [][2]string{
		{"DELETE", "/products/_doc/SKU_1"}, {"PUT", "/products/_doc/1?refresh=true"},
		{"GET", "/products/_search"}, {"PUT", "/products"},
	}
	for _, c := range good {
		if err := CheckES(c[0], c[1]); err != nil {
			t.Errorf("%v: %v", c, err)
		}
	}
}
