// Package server is the control plane: HTTP API, scheduler, history, alerts, UI.
package server

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"test-platform/internal/notify"
	"test-platform/internal/report"
	"test-platform/internal/store"
	"test-platform/internal/suite"
)

//go:embed web/index.html
var indexHTML []byte

type Config struct {
	Addr          string
	Token         string // required unless Addr is loopback
	DBPath        string
	CasesRoot     string // runs may only touch files under here
	ConfigPath    string // datasources.yaml
	BaseURL       string // used for links in alerts (optional)
	MaxConcurrent int    // simultaneous runs (default 2)
}

type Server struct {
	cfg  Config
	st   *store.Store
	sem  chan struct{}
	cron *cron.Cron

	mu      sync.Mutex
	entries map[int64]cron.EntryID
	ctx     context.Context
	wg      sync.WaitGroup
}

func New(cfg Config) (*Server, error) {
	root, err := filepath.EvalSymlinks(cfg.CasesRoot)
	if err != nil {
		return nil, fmt.Errorf("cases root: %w", err)
	}
	if root, err = filepath.Abs(root); err != nil {
		return nil, err
	}
	cfg.CasesRoot = root
	if cfg.MaxConcurrent < 1 {
		cfg.MaxConcurrent = 2
	}
	if cfg.DBPath == "" {
		cfg.DBPath = "test-platform.db"
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		return nil, err
	}
	if err := st.FailInterrupted(); err != nil {
		st.Close()
		return nil, err
	}
	return &Server{cfg: cfg, st: st, sem: make(chan struct{}, cfg.MaxConcurrent),
		cron: cron.New(), entries: map[int64]cron.EntryID{}, ctx: context.Background()}, nil
}

func (s *Server) Close() error { return s.st.Close() }

// Serve blocks until ctx is cancelled, then drains running work.
func (s *Server) Serve(ctx context.Context) error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return err
	}
	return s.ServeListener(ctx, ln)
}

func (s *Server) ServeListener(ctx context.Context, ln net.Listener) error {
	if s.cfg.Token == "" {
		if ta, ok := ln.Addr().(*net.TCPAddr); !ok || !ta.IP.IsLoopback() {
			ln.Close()
			return errors.New("refusing to listen on a non-loopback address without an auth token (set --token or TP_TOKEN)")
		}
	}
	s.ctx = ctx
	if err := s.reloadSchedules(); err != nil {
		return err
	}
	s.cron.Start()
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	<-s.cron.Stop().Done()
	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
	s.wg.Wait() // runs observe ctx cancellation and finish quickly
	return nil
}

// Wait blocks until all submitted runs have finished (used by tests).
func (s *Server) Wait() { s.wg.Wait() }

// ---- running ----------------------------------------------------------------

// prepare validates spec and resolves its paths under CasesRoot.
func (s *Server) prepare(spec *store.Spec) ([]string, error) {
	if spec.Env == "" {
		return nil, errors.New("env is required")
	}
	if spec.Jobs < 0 || spec.Jobs > 16 {
		return nil, errors.New("jobs must be between 0 and 16")
	}
	if spec.NotifyOn != "" && spec.NotifyOn != "failure" && spec.NotifyOn != "always" {
		return nil, errors.New("notify_on must be failure or always")
	}
	for _, n := range spec.Notify {
		if err := notify.Validate(n.Type, n.URL); err != nil {
			return nil, err
		}
	}
	paths := spec.Paths
	if len(paths) == 0 {
		paths = []string{"."}
	}
	var out []string
	for _, p := range paths {
		full, err := filepath.EvalSymlinks(filepath.Join(s.cfg.CasesRoot, filepath.Clean("/"+p)))
		if err != nil {
			return nil, fmt.Errorf("path %q: %w", p, err)
		}
		if rel, err := filepath.Rel(s.cfg.CasesRoot, full); err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("path %q escapes the cases root", p)
		}
		out = append(out, full)
	}
	return out, nil
}

// Submit records a run and executes it asynchronously.
func (s *Server) Submit(spec store.Spec, trigger string) (int64, error) {
	paths, err := s.prepare(&spec)
	if err != nil {
		return 0, err
	}
	id, err := s.st.CreateRun(spec, trigger)
	if err != nil {
		return 0, err
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.execute(id, spec, paths)
	}()
	return id, nil
}

func (s *Server) execute(id int64, spec store.Spec, paths []string) {
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-s.ctx.Done():
		_ = s.st.FinishRun(id, "error", "server shutting down", nil, nil)
		return
	}
	_ = s.st.StartRun(id)
	reports, err := suite.Run(s.ctx, suite.Options{ConfigPath: s.cfg.ConfigPath, Env: spec.Env, Paths: paths, Tags: spec.Tags, Jobs: spec.Jobs})
	status, errMsg := "passed", ""
	var sum report.Summary
	switch {
	case err != nil:
		status, errMsg = "error", err.Error()
	default:
		sum = report.Summarize(reports)
		if sum.Failed > 0 {
			status = "failed"
		}
	}
	if err := s.st.FinishRun(id, status, errMsg, sum, reports); err != nil {
		log.Printf("run %d: store result: %v", id, err)
	}
	s.alert(id, spec, status, errMsg, sum, reports)
}

func (s *Server) alert(id int64, spec store.Spec, status, errMsg string, sum report.Summary, rs []*report.CaseReport) {
	if len(spec.Notify) == 0 || (status == "passed" && spec.NotifyOn != "always") {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[test-platform] run #%d env=%s: %s", id, spec.Env, strings.ToUpper(status))
	if errMsg != "" {
		fmt.Fprintf(&b, "\n%s", errMsg)
	} else {
		fmt.Fprintf(&b, " (%d cases: %d passed, %d failed, %d skipped)", sum.Total, sum.Passed, sum.Failed, sum.Skipped)
	}
	shown := 0
	for _, r := range rs {
		if r.Status != report.Failed || shown >= 10 {
			continue
		}
		shown++
		if f := r.Failure(); f != nil {
			fmt.Fprintf(&b, "\n- %s [%s] %s: %.200s", r.Name, f.Phase, f.Name, f.Error)
		} else {
			fmt.Fprintf(&b, "\n- %s: %s", r.Name, r.Reason)
		}
	}
	if s.cfg.BaseURL != "" {
		fmt.Fprintf(&b, "\n%s/#run-%d", strings.TrimRight(s.cfg.BaseURL, "/"), id)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	for _, n := range spec.Notify {
		if err := notify.Send(ctx, n.Type, n.URL, b.String()); err != nil {
			log.Printf("run %d: notify %s: %v", id, n.Type, err)
		}
	}
}

// ---- scheduling ---------------------------------------------------------------

func (s *Server) reloadSchedules() error {
	list, err := s.st.ListSchedules()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		s.cron.Remove(e)
	}
	s.entries = map[int64]cron.EntryID{}
	for _, sc := range list {
		if !sc.Enabled {
			continue
		}
		sc := sc
		e, err := s.cron.AddFunc(sc.Cron, func() {
			if _, err := s.Submit(sc.Spec, "schedule:"+strconv.FormatInt(sc.ID, 10)); err != nil {
				log.Printf("schedule %d (%s): %v", sc.ID, sc.Name, err)
			}
		})
		if err != nil {
			log.Printf("schedule %d: bad cron %q: %v", sc.ID, sc.Cron, err)
			continue
		}
		s.entries[sc.ID] = e
	}
	return nil
}

// ---- HTTP ---------------------------------------------------------------------

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'")
		_, _ = w.Write(indexHTML)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok") })

	api := http.NewServeMux()
	api.HandleFunc("POST /api/runs", s.postRun)
	api.HandleFunc("GET /api/runs", s.listRuns)
	api.HandleFunc("GET /api/runs/{id}", s.getRun)
	api.HandleFunc("GET /api/schedules", s.listSchedules)
	api.HandleFunc("POST /api/schedules", s.postSchedule)
	api.HandleFunc("PATCH /api/schedules/{id}", s.patchSchedule)
	api.HandleFunc("DELETE /api/schedules/{id}", s.deleteSchedule)
	mux.Handle("/api/", s.auth(api))
	return mux
}

func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.Token != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.Token)) != 1 {
				w.Header().Set("WWW-Authenticate", "Bearer")
				writeErr(w, 401, "unauthorized")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, 400, "bad request body: "+err.Error())
		return false
	}
	return true
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		writeErr(w, 400, "bad id")
		return 0, false
	}
	return id, true
}

func (s *Server) storeErr(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "not found")
		return
	}
	log.Printf("store: %v", err)
	writeErr(w, 500, "internal error")
}

func (s *Server) postRun(w http.ResponseWriter, r *http.Request) {
	var spec store.Spec
	if !decode(w, r, &spec) {
		return
	}
	id, err := s.Submit(spec, "api")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 202, map[string]any{"id": id, "status": "queued"})
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	runs, err := s.st.ListRuns(n)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, runs)
}

func (s *Server) getRun(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	run, err := s.st.GetRun(id)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, run)
}

func (s *Server) listSchedules(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListSchedules()
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, list)
}

func (s *Server) postSchedule(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name    string     `json:"name"`
		Cron    string     `json:"cron"`
		Spec    store.Spec `json:"spec"`
		Enabled *bool      `json:"enabled"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Name == "" {
		writeErr(w, 400, "name is required")
		return
	}
	if _, err := cron.ParseStandard(in.Cron); err != nil {
		writeErr(w, 400, "bad cron expression (5 fields): "+err.Error())
		return
	}
	if _, err := s.prepare(&in.Spec); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	sc := &store.Schedule{Name: in.Name, Cron: in.Cron, Spec: in.Spec, Enabled: in.Enabled == nil || *in.Enabled}
	if err := s.st.CreateSchedule(sc); err != nil {
		s.storeErr(w, err)
		return
	}
	_ = s.reloadSchedules()
	writeJSON(w, 201, sc)
}

func (s *Server) patchSchedule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Enabled *bool `json:"enabled"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Enabled == nil {
		writeErr(w, 400, "enabled is required")
		return
	}
	if err := s.st.SetScheduleEnabled(id, *in.Enabled); err != nil {
		s.storeErr(w, err)
		return
	}
	_ = s.reloadSchedules()
	sc, err := s.st.GetSchedule(id)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, 200, sc)
}

func (s *Server) deleteSchedule(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.st.DeleteSchedule(id); err != nil {
		s.storeErr(w, err)
		return
	}
	_ = s.reloadSchedules()
	w.WriteHeader(204)
}

// TokenFromEnv returns flag if set, else $TP_TOKEN.
func TokenFromEnv(flag string) string {
	if flag != "" {
		return flag
	}
	return os.Getenv("TP_TOKEN")
}
