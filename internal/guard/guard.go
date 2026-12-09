// Package guard blocks destructive operations before they reach a data source.
package guard

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/xwb1989/sqlparser"
)

// Stmt is one analyzed SQL statement.
type Stmt struct {
	Text    string
	IsQuery bool // returns rows (SELECT/SHOW/EXPLAIN...)
}

// AnalyzeSQL splits a script into statements and rejects dangerous ones.
// It fails closed: anything the parser cannot understand is refused.
func AnalyzeSQL(script string) ([]Stmt, error) {
	pieces, err := sqlparser.SplitStatementToPieces(script)
	if err != nil {
		return nil, fmt.Errorf("sql guard: cannot split statements: %w", err)
	}
	var out []Stmt
	for _, p := range pieces {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		node, err := sqlparser.Parse(p)
		if err != nil {
			return nil, fmt.Errorf("sql guard: cannot parse %q: %w", p, err)
		}
		isQuery := false
		switch n := node.(type) {
		case *sqlparser.DDL:
			if n.Action == sqlparser.DropStr || n.Action == sqlparser.TruncateStr {
				return nil, fmt.Errorf("sql guard: %s is forbidden: %s", strings.ToUpper(n.Action), p)
			}
		case *sqlparser.DBDDL:
			if n.Action == sqlparser.DropStr {
				return nil, fmt.Errorf("sql guard: DROP DATABASE is forbidden: %s", p)
			}
		case *sqlparser.Delete:
			if err := requireWhere("DELETE", n.Where, p); err != nil {
				return nil, err
			}
		case *sqlparser.Update:
			if err := requireWhere("UPDATE", n.Where, p); err != nil {
				return nil, err
			}
		case *sqlparser.Select, *sqlparser.Union, *sqlparser.Show, *sqlparser.OtherRead:
			isQuery = true
		}
		out = append(out, Stmt{Text: p, IsQuery: isQuery})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("sql guard: empty statement")
	}
	return out, nil
}

func requireWhere(kind string, w *sqlparser.Where, stmt string) error {
	if w == nil {
		return fmt.Errorf("sql guard: %s without WHERE is forbidden: %s", kind, stmt)
	}
	// Reject trivially-true predicates such as WHERE 1=1.
	if c, ok := w.Expr.(*sqlparser.ComparisonExpr); ok && c.Operator == sqlparser.EqualStr {
		l, lok := c.Left.(*sqlparser.SQLVal)
		r, rok := c.Right.(*sqlparser.SQLVal)
		if lok && rok && string(l.Val) == string(r.Val) {
			return fmt.Errorf("sql guard: %s with always-true WHERE is forbidden: %s", kind, stmt)
		}
	}
	return nil
}

var redisDenied = map[string]bool{
	"FLUSHALL": true, "FLUSHDB": true, "CONFIG": true, "SHUTDOWN": true,
	"DEBUG": true, "REPLICAOF": true, "SLAVEOF": true, "MIGRATE": true,
}

// CheckRedis validates one command given as argv.
func CheckRedis(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("redis guard: empty command")
	}
	cmd := strings.ToUpper(args[0])
	if redisDenied[cmd] {
		return fmt.Errorf("redis guard: command %s is forbidden", cmd)
	}
	if cmd == "KEYS" && (len(args) < 2 || args[1] == "*") {
		return fmt.Errorf("redis guard: KEYS * is forbidden")
	}
	return nil
}

// CheckES validates an Elasticsearch REST call.
func CheckES(method, path string) error {
	method = strings.ToUpper(method)
	p := path
	if i := strings.IndexAny(p, "?#"); i >= 0 {
		p = p[:i]
	}
	if dec, err := url.PathUnescape(p); err == nil {
		p = dec
	}
	var segs []string
	for _, s := range strings.Split(p, "/") {
		if s != "" {
			segs = append(segs, s)
		}
	}
	for _, s := range segs {
		if s == "_delete_by_query" {
			return fmt.Errorf("es guard: _delete_by_query is forbidden")
		}
	}
	if method == "DELETE" {
		if len(segs) == 0 {
			return fmt.Errorf("es guard: DELETE / is forbidden")
		}
		if len(segs) == 1 {
			return fmt.Errorf("es guard: deleting whole index %q is forbidden; target a document id", segs[0])
		}
		if segs[0] == "_all" || strings.ContainsAny(segs[0], "*,") {
			return fmt.Errorf("es guard: DELETE on wildcard/multi index %q is forbidden", segs[0])
		}
	}
	return nil
}
