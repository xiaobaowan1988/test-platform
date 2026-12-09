// Package store persists runs and schedules in SQLite (pure Go driver, no cgo).
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

type Notify struct {
	Type string `json:"type"` // feishu | slack | wecom | generic
	URL  string `json:"url"`
}

// Spec describes what to run; shared by ad-hoc runs and schedules.
type Spec struct {
	Env      string   `json:"env"`
	Paths    []string `json:"paths"`
	Tags     []string `json:"tags"`
	Jobs     int      `json:"jobs"`
	Notify   []Notify `json:"notify"`
	NotifyOn string   `json:"notify_on"` // failure (default) | always
}

type Run struct {
	ID         int64           `json:"id"`
	Spec       Spec            `json:"spec"`
	Trigger    string          `json:"trigger"` // api | schedule:<id>
	Status     string          `json:"status"`  // queued | running | passed | failed | error
	Error      string          `json:"error,omitempty"`
	StartedAt  *time.Time      `json:"started_at,omitempty"`
	FinishedAt *time.Time      `json:"finished_at,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	Summary    json.RawMessage `json:"summary,omitempty"`
	Report     json.RawMessage `json:"report,omitempty"` // only in detail view
}

type Schedule struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	Cron      string    `json:"cron"`
	Spec      Spec      `json:"spec"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
}

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite: one writer; keeps things simple and safe
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  spec TEXT NOT NULL, trigger TEXT NOT NULL, status TEXT NOT NULL, error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL, started_at INTEGER, finished_at INTEGER,
  summary TEXT, report TEXT);
CREATE INDEX IF NOT EXISTS runs_created ON runs(created_at DESC);
CREATE TABLE IF NOT EXISTS schedules (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL, cron TEXT NOT NULL, spec TEXT NOT NULL, enabled INTEGER NOT NULL, created_at INTEGER NOT NULL);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

func ts(t time.Time) int64 { return t.UnixMilli() }
func fromTS(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.UnixMilli(v.Int64)
	return &t
}

func (s *Store) CreateRun(spec Spec, trigger string) (int64, error) {
	b, _ := json.Marshal(spec)
	r, err := s.db.Exec(`INSERT INTO runs(spec,trigger,status,created_at) VALUES(?,?,?,?)`, string(b), trigger, "queued", ts(time.Now()))
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

func (s *Store) StartRun(id int64) error {
	_, err := s.db.Exec(`UPDATE runs SET status='running', started_at=? WHERE id=?`, ts(time.Now()), id)
	return err
}

func (s *Store) FinishRun(id int64, status, errMsg string, summary, report any) error {
	sb, _ := json.Marshal(summary)
	rb, _ := json.Marshal(report)
	_, err := s.db.Exec(`UPDATE runs SET status=?, error=?, finished_at=?, summary=?, report=? WHERE id=?`,
		status, errMsg, ts(time.Now()), string(sb), string(rb), id)
	return err
}

// FailInterrupted marks runs left queued/running by a previous process.
func (s *Store) FailInterrupted() error {
	_, err := s.db.Exec(`UPDATE runs SET status='error', error='server restarted during run', finished_at=? WHERE status IN ('queued','running')`, ts(time.Now()))
	return err
}

const runCols = `id, spec, trigger, status, error, created_at, started_at, finished_at, summary`

func scanRun(sc interface{ Scan(...any) error }, withReport bool) (*Run, error) {
	var r Run
	var spec string
	var created int64
	var started, finished sql.NullInt64
	var summary sql.NullString
	var report sql.NullString
	dest := []any{&r.ID, &spec, &r.Trigger, &r.Status, &r.Error, &created, &started, &finished, &summary}
	if withReport {
		dest = append(dest, &report)
	}
	if err := sc.Scan(dest...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	_ = json.Unmarshal([]byte(spec), &r.Spec)
	r.CreatedAt = time.UnixMilli(created)
	r.StartedAt, r.FinishedAt = fromTS(started), fromTS(finished)
	if summary.Valid && summary.String != "" {
		r.Summary = json.RawMessage(summary.String)
	}
	if report.Valid && report.String != "" {
		r.Report = json.RawMessage(report.String)
	}
	return &r, nil
}

func (s *Store) GetRun(id int64) (*Run, error) {
	return scanRun(s.db.QueryRow(`SELECT `+runCols+`, report FROM runs WHERE id=?`, id), true)
}

func (s *Store) ListRuns(limit int) ([]*Run, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	rows, err := s.db.Query(`SELECT `+runCols+` FROM runs ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Run{}
	for rows.Next() {
		r, err := scanRun(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func scanSchedule(sc interface{ Scan(...any) error }) (*Schedule, error) {
	var x Schedule
	var spec string
	var en int
	var created int64
	if err := sc.Scan(&x.ID, &x.Name, &x.Cron, &spec, &en, &created); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	_ = json.Unmarshal([]byte(spec), &x.Spec)
	x.Enabled, x.CreatedAt = en == 1, time.UnixMilli(created)
	return &x, nil
}

const schedCols = `id, name, cron, spec, enabled, created_at`

func (s *Store) CreateSchedule(x *Schedule) error {
	b, _ := json.Marshal(x.Spec)
	en := 0
	if x.Enabled {
		en = 1
	}
	now := time.Now()
	r, err := s.db.Exec(`INSERT INTO schedules(name,cron,spec,enabled,created_at) VALUES(?,?,?,?,?)`, x.Name, x.Cron, string(b), en, ts(now))
	if err != nil {
		return err
	}
	x.ID, _ = r.LastInsertId()
	x.CreatedAt = now
	return nil
}

func (s *Store) GetSchedule(id int64) (*Schedule, error) {
	return scanSchedule(s.db.QueryRow(`SELECT `+schedCols+` FROM schedules WHERE id=?`, id))
}

func (s *Store) ListSchedules() ([]*Schedule, error) {
	rows, err := s.db.Query(`SELECT ` + schedCols + ` FROM schedules ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Schedule{}
	for rows.Next() {
		x, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

func (s *Store) SetScheduleEnabled(id int64, enabled bool) error {
	en := 0
	if enabled {
		en = 1
	}
	r, err := s.db.Exec(`UPDATE schedules SET enabled=? WHERE id=?`, en, id)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteSchedule(id int64) error {
	r, err := s.db.Exec(`DELETE FROM schedules WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return fmt.Errorf("schedule %d: %w", id, ErrNotFound)
	}
	return nil
}
