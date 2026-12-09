package executor

import (
	"context"
	"fmt"
	"sync"

	_ "github.com/go-sql-driver/mysql"
	"github.com/jmoiron/sqlx"

	"test-platform/internal/config"
	"test-platform/internal/guard"
)

// MySQL runs one or more SQL statements. SELECTs yield rows; others yield
// rows_affected / last_insert_id.
type MySQL struct {
	env *config.Environment
	mu  sync.Mutex
	dbs map[string]*sqlx.DB
}

func NewMySQL(env *config.Environment) *MySQL {
	return &MySQL{env: env, dbs: map[string]*sqlx.DB{}}
}

func (m *MySQL) Type() string { return "mysql" }

func (m *MySQL) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, db := range m.dbs {
		db.Close()
	}
}

func (m *MySQL) db(name string) (*sqlx.DB, error) {
	ds, err := m.env.Datasource(name, "mysql")
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if db, ok := m.dbs[name]; ok {
		return db, nil
	}
	db, err := sqlx.Open("mysql", ds.DSN)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(10)
	m.dbs[name] = db
	return db, nil
}

func (m *MySQL) Execute(ctx context.Context, dsName string, params map[string]any) (*Result, error) {
	script, ok := strParam(params, "sql")
	if !ok {
		return nil, fmt.Errorf("mysql: params.sql is required")
	}
	// Guard everything before touching the connection.
	stmts, err := guard.AnalyzeSQL(script)
	if err != nil {
		return nil, err
	}
	db, err := m.db(dsName)
	if err != nil {
		return nil, err
	}

	data := map[string]any{"rows": []map[string]any{}, "rows_affected": int64(0), "last_insert_id": int64(0)}
	for _, st := range stmts {
		if st.IsQuery {
			rows, err := db.QueryxContext(ctx, st.Text)
			if err != nil {
				return nil, fmt.Errorf("mysql: %w", err)
			}
			var list []map[string]any
			for rows.Next() {
				row := map[string]any{}
				if err := rows.MapScan(row); err != nil {
					rows.Close()
					return nil, fmt.Errorf("mysql: scan: %w", err)
				}
				for k, v := range row {
					if b, ok := v.([]byte); ok {
						row[k] = string(b)
					}
				}
				list = append(list, row)
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return nil, fmt.Errorf("mysql: %w", err)
			}
			if list == nil {
				list = []map[string]any{}
			}
			data["rows"] = list
			continue
		}
		res, err := db.ExecContext(ctx, st.Text)
		if err != nil {
			return nil, fmt.Errorf("mysql: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			data["rows_affected"] = n
		}
		if id, err := res.LastInsertId(); err == nil {
			data["last_insert_id"] = id
		}
	}
	return &Result{Data: data, Raw: fmt.Sprintf("%v", data["rows"])}, nil
}
