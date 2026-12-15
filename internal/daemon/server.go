package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/store"
)

// HealthResponse is returned by GET /api/v1/health.
type HealthResponse struct {
	Status      string `json:"status"`
	ProjectRoot string `json:"project_root"`
	PID         int    `json:"pid"`
}

// StatusCounts holds aggregate counts for GET /api/v1/status.
type StatusCounts struct {
	Plans           int `json:"plans"`
	ActivePlans     int `json:"active_plans"`
	Todos           int `json:"todos"`
	PendingTodos    int `json:"pending_todos"`
	InProgressTodos int `json:"in_progress_todos"`
	BlockedTodos    int `json:"blocked_todos"`
	CompletedTodos  int `json:"completed_todos"`
	Reports         int `json:"reports"`
	OpenDecisions   int `json:"open_decisions"`
	ActiveSessions  int `json:"active_sessions"`
}

// StatusSummary is returned by GET /api/v1/status.
type StatusSummary struct {
	ProjectRoot     string           `json:"project_root"`
	Config          config.Config    `json:"config"`
	ActivePlans     []store.Plan     `json:"active_plans"`
	InProgressTodos []store.Todo     `json:"in_progress_todos"`
	BlockedTodos    []store.Todo     `json:"blocked_todos"`
	PendingTodos    []store.Todo     `json:"pending_todos"`
	RecentReports   []store.Report   `json:"recent_reports"`
	OpenDecisions   []store.Decision `json:"open_decisions"`
	ActiveSessions  []store.Session  `json:"active_sessions"`
	Counts          StatusCounts     `json:"counts"`
}

// SQLRequest is the request body for POST /api/v1/sql.
type SQLRequest struct {
	Query    string `json:"query"`
	ReadOnly *bool  `json:"read_only,omitempty"`
}

// ConfigPatch is a partial update payload for PATCH /api/v1/config.
type ConfigPatch struct {
	PermissionAudits       *bool   `json:"permission_audits,omitempty"`
	SyncMode               *string `json:"sync_mode,omitempty"`
	IdleTimeoutMinutes     *int    `json:"idle_timeout_minutes,omitempty"`
	DefaultClaimTTLMinutes *int    `json:"default_claim_ttl_minutes,omitempty"`
}

// APIError represents an HTTP error returned by the daemon, unwrapping to
// matching store sentinel errors where applicable.
type APIError struct {
	StatusCode int    `json:"-"`
	Code       string `json:"code"`
	Message    string `json:"message"`
	Err        error  `json:"-"`
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("daemon API error (status %d)", e.StatusCode)
}

func (e *APIError) Unwrap() error {
	return e.Err
}

// Server exposes the single-writer Store over HTTP-over-Unix-socket.
type Server struct {
	projectRoot string
	store       *store.Store
	idleTimeout time.Duration
	mux         *http.ServeMux

	configMu     sync.Mutex
	mu           sync.Mutex
	httpServer   *http.Server
	idleTimer    *time.Timer
	timerGen     uint64
	inFlight     int
	shuttingDown bool
	shutdownDone chan struct{}
	shutdownOnce sync.Once
	shutdownErr  error
}

// NewServer creates a daemon Server for projectRoot backed by st.
// If idleTimeout > 0, the server automatically shuts down after idleTimeout of inactivity.
func NewServer(projectRoot string, st *store.Store, idleTimeout time.Duration) *Server {
	s := &Server{
		projectRoot:  projectRoot,
		store:        st,
		idleTimeout:  idleTimeout,
		mux:          http.NewServeMux(),
		shutdownDone: make(chan struct{}),
	}
	s.registerRoutes()
	return s
}

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("POST /api/v1/shutdown", s.handleShutdown)
	s.mux.HandleFunc("GET /api/v1/status", s.handleStatus)

	s.mux.HandleFunc("GET /api/v1/plans", s.handleListPlans)
	s.mux.HandleFunc("POST /api/v1/plans", s.handleCreatePlan)
	s.mux.HandleFunc("GET /api/v1/plans/{id}", s.handleGetPlan)
	s.mux.HandleFunc("PATCH /api/v1/plans/{id}", s.handleUpdatePlan)

	s.mux.HandleFunc("GET /api/v1/todos", s.handleListTodos)
	s.mux.HandleFunc("POST /api/v1/todos", s.handleCreateTodo)
	s.mux.HandleFunc("GET /api/v1/todos/next-ready", s.handleNextReadyTodos)
	s.mux.HandleFunc("POST /api/v1/todos/expire-claims", s.handleExpireClaims)
	s.mux.HandleFunc("GET /api/v1/todos/{id}", s.handleGetTodo)
	s.mux.HandleFunc("PATCH /api/v1/todos/{id}", s.handleUpdateTodo)
	s.mux.HandleFunc("POST /api/v1/todos/{id}/claim", s.handleClaimTodo)
	s.mux.HandleFunc("POST /api/v1/todos/{id}/release", s.handleReleaseTodo)
	s.mux.HandleFunc("POST /api/v1/todos/{id}/dependencies", s.handleAddDependency)
	s.mux.HandleFunc("GET /api/v1/todos/{id}/dependencies", s.handleListDependencies)

	s.mux.HandleFunc("GET /api/v1/reports", s.handleListReports)
	s.mux.HandleFunc("POST /api/v1/reports", s.handleCreateReport)

	s.mux.HandleFunc("GET /api/v1/decisions", s.handleListDecisions)
	s.mux.HandleFunc("POST /api/v1/decisions", s.handleCreateDecision)
	s.mux.HandleFunc("POST /api/v1/decisions/{id}/resolve", s.handleResolveDecision)

	s.mux.HandleFunc("GET /api/v1/artifacts", s.handleListArtifacts)
	s.mux.HandleFunc("POST /api/v1/artifacts", s.handleAttachArtifact)

	s.mux.HandleFunc("GET /api/v1/sessions", s.handleListSessions)
	s.mux.HandleFunc("POST /api/v1/sessions", s.handleCreateSession)
	s.mux.HandleFunc("POST /api/v1/sessions/upsert", s.handleUpsertSession)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/touch", s.handleTouchSession)
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/end", s.handleEndSession)

	s.mux.HandleFunc("GET /api/v1/activity", s.handleListActivity)

	s.mux.HandleFunc("GET /api/v1/rules", s.handleGetRules)
	s.mux.HandleFunc("POST /api/v1/rules", s.handleUpsertRule)

	s.mux.HandleFunc("GET /api/v1/audits", s.handleListAudits)
	s.mux.HandleFunc("POST /api/v1/audits", s.handleLogAudit)
	s.mux.HandleFunc("POST /api/v1/audits/pending", s.handleRecordPendingAudit)
	s.mux.HandleFunc("POST /api/v1/audits/resolve", s.handleResolveAudit)

	s.mux.HandleFunc("POST /api/v1/sql", s.handleQuerySQL)

	s.mux.HandleFunc("GET /api/v1/config", s.handleGetConfig)
	s.mux.HandleFunc("PATCH /api/v1/config", s.handleUpdateConfig)
}

// Handler returns the HTTP handler with idle activity tracking.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.beginRequest()
		defer s.endRequest()
		s.mux.ServeHTTP(w, r)
	})
}

func (s *Server) beginRequest() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inFlight++
	s.timerGen++
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
}

func (s *Server) endRequest() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlight > 0 {
		s.inFlight--
	}
	if s.inFlight == 0 && !s.shuttingDown && s.idleTimeout > 0 {
		s.scheduleIdleTimerLocked()
	}
}

func (s *Server) scheduleIdleTimerLocked() {
	s.timerGen++
	gen := s.timerGen
	if s.idleTimer != nil {
		s.idleTimer.Stop()
	}
	s.idleTimer = time.AfterFunc(s.idleTimeout, func() {
		s.onIdleTimeout(gen)
	})
}

func (s *Server) onIdleTimeout(gen uint64) {
	s.mu.Lock()
	if s.shuttingDown || s.inFlight > 0 || gen != s.timerGen {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.Shutdown(ctx)
}

// CleanStaleFiles removes stale socket and PID files if no live daemon is
// listening on socketPath. An undialable socket is treated as stale even if
// pidPath points to a live (possibly recycled) PID.
func CleanStaleFiles(socketPath, pidPath string) error {
	if canDialUnix(socketPath) {
		return fmt.Errorf("daemon already running on %s", socketPath)
	}

	if err := removeIfExists(socketPath); err != nil {
		return fmt.Errorf("remove stale socket: %w", err)
	}
	if err := removeIfExists(pidPath); err != nil {
		return fmt.Errorf("remove stale pid: %w", err)
	}
	return nil
}

// ServeUnix cleans stale socket/PID files, binds socketPath, writes pidPath,
// and serves HTTP requests until Shutdown or idle auto-shutdown.
func (s *Server) ServeUnix(socketPath, pidPath string) error {
	if err := config.EnsureSocketDir(socketPath); err != nil {
		return err
	}
	if err := CleanStaleFiles(socketPath, pidPath); err != nil {
		return err
	}

	if pidPath != "" {
		if dir := filepath.Dir(pidPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create pid directory: %w", err)
			}
		}
	}

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return fmt.Errorf("listen unix %s: %w", socketPath, err)
	}
	_ = os.Chmod(socketPath, 0o600)

	if pidPath != "" {
		if err := os.WriteFile(pidPath, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o644); err != nil {
			_ = ln.Close()
			_ = removeIfExists(socketPath)
			return fmt.Errorf("write pid file: %w", err)
		}
	}

	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	s.mu.Lock()
	if s.shuttingDown {
		s.mu.Unlock()
		_ = ln.Close()
		cleanupUnixFiles(socketPath, pidPath)
		return nil
	}
	s.httpServer = srv
	if s.idleTimeout > 0 {
		s.scheduleIdleTimerLocked()
	}
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		if s.idleTimer != nil {
			s.idleTimer.Stop()
		}
		s.mu.Unlock()
		cleanupUnixFiles(socketPath, pidPath)
	}()

	serveErr := srv.Serve(ln)
	if errors.Is(serveErr, http.ErrServerClosed) {
		<-s.shutdownDone
		return nil
	}
	return serveErr
}

// Shutdown gracefully stops the HTTP server and waits for in-flight requests.
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		s.mu.Lock()
		s.shuttingDown = true
		if s.idleTimer != nil {
			s.idleTimer.Stop()
		}
		srv := s.httpServer
		s.mu.Unlock()

		if srv != nil {
			s.shutdownErr = srv.Shutdown(ctx)
		}
		close(s.shutdownDone)
	})

	select {
	case <-s.shutdownDone:
		return s.shutdownErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func cleanupUnixFiles(socketPath, pidPath string) {
	_ = removeIfExists(socketPath)
	if pidPath != "" {
		if pid, ok := readPIDFile(pidPath); !ok || pid == os.Getpid() {
			_ = removeIfExists(pidPath)
		}
	}
}

func canDialUnix(socketPath string) bool {
	if socketPath == "" {
		return false
	}
	info, err := os.Stat(socketPath)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return false
	}
	conn, err := net.DialTimeout("unix", socketPath, 150*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func readPIDFile(pidPath string) (int, bool) {
	if pidPath == "" {
		return 0, false
	}
	data, err := os.ReadFile(pidPath)
	if err != nil {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

func removeIfExists(path string) error {
	if path == "" {
		return nil
	}
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// --- HTTP Handlers ---

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, HealthResponse{
		Status:      "ok",
		ProjectRoot: s.projectRoot,
		PID:         os.Getpid(),
	})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "shutting_down"})
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
	}()
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	s.configMu.Lock()
	cfg, err := s.loadProjectConfig()
	s.configMu.Unlock()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	activePlans, err := s.store.ListPlans(ctx, store.PlanFilter{Status: "active"})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	inProgressTodos, err := s.store.ListTodos(ctx, store.TodoFilter{Status: "in_progress"})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	blockedTodos, err := s.store.ListTodos(ctx, store.TodoFilter{Status: "blocked"})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	pendingTodos, err := s.store.ListTodos(ctx, store.TodoFilter{Status: "pending", Limit: 50})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	recentReports, err := s.store.ListReports(ctx, store.ReportFilter{Limit: 10})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	openDecisions, err := s.store.ListDecisions(ctx, store.DecisionFilter{Status: "open", Limit: 20})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	activeSessions, err := s.store.ListSessions(ctx, store.SessionFilter{Status: "active"})
	if err != nil {
		writeStoreError(w, err)
		return
	}

	var counts StatusCounts
	res, err := s.store.QuerySQL(ctx, `
		SELECT
			(SELECT COUNT(*) FROM plans),
			(SELECT COUNT(*) FROM plans WHERE status = 'active'),
			(SELECT COUNT(*) FROM todos),
			(SELECT COUNT(*) FROM todos WHERE status = 'pending'),
			(SELECT COUNT(*) FROM todos WHERE status = 'in_progress'),
			(SELECT COUNT(*) FROM todos WHERE status = 'blocked'),
			(SELECT COUNT(*) FROM todos WHERE status = 'completed'),
			(SELECT COUNT(*) FROM reports),
			(SELECT COUNT(*) FROM decisions WHERE status = 'open'),
			(SELECT COUNT(*) FROM sessions WHERE status = 'active')
	`, true)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if len(res.Rows) == 1 && len(res.Rows[0]) == 10 {
		row := res.Rows[0]
		counts = StatusCounts{
			Plans:           toInt(row[0]),
			ActivePlans:     toInt(row[1]),
			Todos:           toInt(row[2]),
			PendingTodos:    toInt(row[3]),
			InProgressTodos: toInt(row[4]),
			BlockedTodos:    toInt(row[5]),
			CompletedTodos:  toInt(row[6]),
			Reports:         toInt(row[7]),
			OpenDecisions:   toInt(row[8]),
			ActiveSessions:  toInt(row[9]),
		}
	}

	writeJSON(w, http.StatusOK, StatusSummary{
		ProjectRoot:     s.projectRoot,
		Config:          cfg,
		ActivePlans:     activePlans,
		InProgressTodos: inProgressTodos,
		BlockedTodos:    blockedTodos,
		PendingTodos:    pendingTodos,
		RecentReports:   recentReports,
		OpenDecisions:   openDecisions,
		ActiveSessions:  activeSessions,
		Counts:          counts,
	})
}

func (s *Server) handleListPlans(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := parseIntQuery(w, q.Get("limit"))
	if !ok {
		return
	}
	out, err := s.store.ListPlans(r.Context(), store.PlanFilter{
		Status:         q.Get("status"),
		Priority:       q.Get("priority"),
		OwnerSessionID: q.Get("owner_session_id"),
		Limit:          limit,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreatePlan(w http.ResponseWriter, r *http.Request) {
	var in store.CreatePlanInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.CreatePlan(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleGetPlan(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.GetPlan(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUpdatePlan(w http.ResponseWriter, r *http.Request) {
	var in store.UpdatePlanInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.ID = r.PathValue("id")
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.UpdatePlan(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleListTodos(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := parseIntQuery(w, q.Get("limit"))
	if !ok {
		return
	}
	unclaimedOnly, _, ok := parseBoolQuery(w, q.Get("unclaimed_only"))
	if !ok {
		return
	}
	out, err := s.store.ListTodos(r.Context(), store.TodoFilter{
		PlanID:             q.Get("plan_id"),
		ParentID:           q.Get("parent_id"),
		Status:             q.Get("status"),
		ClaimedBySessionID: q.Get("claimed_by_session_id"),
		UnclaimedOnly:      unclaimedOnly,
		Limit:              limit,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateTodo(w http.ResponseWriter, r *http.Request) {
	var in store.CreateTodoInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.CreateTodo(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleGetTodo(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.GetTodo(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUpdateTodo(w http.ResponseWriter, r *http.Request) {
	var in store.UpdateTodoInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.ID = r.PathValue("id")
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.UpdateTodo(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleClaimTodo(w http.ResponseWriter, r *http.Request) {
	var in store.ClaimTodoInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.TodoID = r.PathValue("id")
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.ClaimTodo(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleReleaseTodo(w http.ResponseWriter, r *http.Request) {
	var in store.ReleaseTodoInput
	if !decodeJSONAllowEmpty(w, r, &in) {
		return
	}
	in.TodoID = r.PathValue("id")
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.ReleaseTodo(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAddDependency(w http.ResponseWriter, r *http.Request) {
	var in store.AddDependencyInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.TodoID = r.PathValue("id")
	in.SessionID = headerSessionID(r, in.SessionID)
	if err := s.store.AddDependency(r.Context(), in); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"status": "ok"})
}

func (s *Server) handleListDependencies(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.ListDependencies(r.Context(), r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleNextReadyTodos(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := parseIntQuery(w, q.Get("limit"))
	if !ok {
		return
	}
	out, err := s.store.NextReadyTodos(r.Context(), q.Get("plan_id"), limit)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleExpireClaims(w http.ResponseWriter, r *http.Request) {
	released, err := s.store.ExpireStaleClaims(r.Context())
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"released": released})
}

func (s *Server) handleListReports(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := parseIntQuery(w, q.Get("limit"))
	if !ok {
		return
	}
	out, err := s.store.ListReports(r.Context(), store.ReportFilter{
		PlanID:     q.Get("plan_id"),
		TodoID:     q.Get("todo_id"),
		SessionID:  q.Get("session_id"),
		ReportType: q.Get("report_type"),
		Outcome:    q.Get("outcome"),
		Limit:      limit,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateReport(w http.ResponseWriter, r *http.Request) {
	var in store.CreateReportInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.CreateReport(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleListDecisions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := parseIntQuery(w, q.Get("limit"))
	if !ok {
		return
	}
	out, err := s.store.ListDecisions(r.Context(), store.DecisionFilter{
		PlanID:    q.Get("plan_id"),
		TodoID:    q.Get("todo_id"),
		SessionID: q.Get("session_id"),
		Kind:      q.Get("kind"),
		Status:    q.Get("status"),
		Limit:     limit,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateDecision(w http.ResponseWriter, r *http.Request) {
	var in store.CreateDecisionInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.CreateDecision(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleResolveDecision(w http.ResponseWriter, r *http.Request) {
	var in store.ResolveDecisionInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.ID = r.PathValue("id")
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.ResolveDecision(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleListArtifacts(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := parseIntQuery(w, q.Get("limit"))
	if !ok {
		return
	}
	out, err := s.store.ListArtifacts(r.Context(), store.ArtifactFilter{
		PlanID:       q.Get("plan_id"),
		TodoID:       q.Get("todo_id"),
		ReportID:     q.Get("report_id"),
		ArtifactType: q.Get("artifact_type"),
		Limit:        limit,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAttachArtifact(w http.ResponseWriter, r *http.Request) {
	var in store.AttachArtifactInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.AttachArtifact(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := parseIntQuery(w, q.Get("limit"))
	if !ok {
		return
	}
	out, err := s.store.ListSessions(r.Context(), store.SessionFilter{
		Host:              q.Get("host"),
		Status:            q.Get("status"),
		ExternalSessionID: q.Get("external_session_id"),
		Limit:             limit,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var in store.CreateSessionInput
	if !decodeJSON(w, r, &in) {
		return
	}
	out, err := s.store.CreateSession(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleUpsertSession(w http.ResponseWriter, r *http.Request) {
	var in store.UpsertSessionInput
	if !decodeJSON(w, r, &in) {
		return
	}
	out, err := s.store.UpsertSession(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleTouchSession(w http.ResponseWriter, r *http.Request) {
	if err := s.store.TouchSession(r.Context(), r.PathValue("id")); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleEndSession(w http.ResponseWriter, r *http.Request) {
	if err := s.store.EndSession(r.Context(), r.PathValue("id")); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ended"})
}

func (s *Server) handleListActivity(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := parseIntQuery(w, q.Get("limit"))
	if !ok {
		return
	}
	out, err := s.store.ListActivity(r.Context(), store.ActivityFilter{
		SessionID:  q.Get("session_id"),
		EntityType: q.Get("entity_type"),
		EntityID:   q.Get("entity_id"),
		Action:     q.Get("action"),
		Limit:      limit,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetRules(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	enabledVal, hasEnabled, ok := parseBoolQuery(w, q.Get("enabled"))
	if !ok {
		return
	}
	var enabledPtr *bool
	if hasEnabled {
		enabledPtr = &enabledVal
	}
	out, err := s.store.GetRules(r.Context(), store.RuleFilter{
		Scope:        q.Get("scope"),
		Path:         q.Get("path"),
		Phase:        q.Get("phase"),
		Tool:         q.Get("tool"),
		ScopePattern: q.Get("scope_pattern"),
		Enabled:      enabledPtr,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleUpsertRule(w http.ResponseWriter, r *http.Request) {
	var in store.UpsertRuleInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.UpsertRule(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleListAudits(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := parseIntQuery(w, q.Get("limit"))
	if !ok {
		return
	}
	out, err := s.store.ListPermissionAudits(r.Context(), store.PermissionAuditFilter{
		SessionID:  q.Get("session_id"),
		TodoID:     q.Get("todo_id"),
		ToolCallID: q.Get("tool_call_id"),
		ToolName:   q.Get("tool_name"),
		Decision:   q.Get("decision"),
		Limit:      limit,
	})
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleLogAudit(w http.ResponseWriter, r *http.Request) {
	var in store.LogPermissionAuditInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.LogPermissionAudit(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleRecordPendingAudit(w http.ResponseWriter, r *http.Request) {
	var in store.RecordPermissionPendingInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.RecordPermissionPending(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleResolveAudit(w http.ResponseWriter, r *http.Request) {
	var in store.ResolvePermissionInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.SessionID = headerSessionID(r, in.SessionID)
	out, err := s.store.ResolvePermission(r.Context(), in)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleQuerySQL(w http.ResponseWriter, r *http.Request) {
	var req SQLRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	readOnly := true
	if req.ReadOnly != nil {
		readOnly = *req.ReadOnly
	}
	res, err := s.store.QuerySQL(r.Context(), req.Query, readOnly)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	s.configMu.Lock()
	cfg, err := s.loadProjectConfig()
	s.configMu.Unlock()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handleUpdateConfig(w http.ResponseWriter, r *http.Request) {
	var patch ConfigPatch
	if !decodeJSON(w, r, &patch) {
		return
	}

	s.configMu.Lock()
	defer s.configMu.Unlock()

	cfg, err := s.loadProjectConfig()
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if patch.PermissionAudits != nil {
		cfg.PermissionAudits = *patch.PermissionAudits
	}
	if patch.SyncMode != nil {
		cfg.SyncMode = *patch.SyncMode
	}
	if patch.IdleTimeoutMinutes != nil {
		cfg.IdleTimeoutMinutes = *patch.IdleTimeoutMinutes
	}
	if patch.DefaultClaimTTLMinutes != nil {
		cfg.DefaultClaimTTLMinutes = *patch.DefaultClaimTTLMinutes
	}
	if err := config.SaveConfig(s.projectRoot, cfg); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) loadProjectConfig() (config.Config, error) {
	if strings.TrimSpace(s.projectRoot) == "" {
		return config.DefaultConfig(), nil
	}
	cfg, err := config.LoadConfig(s.projectRoot)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return config.DefaultConfig(), nil
		}
		return config.Config{}, err
	}
	return cfg, nil
}

// --- Helpers ---

func headerSessionID(r *http.Request, bodySessionID string) string {
	if bodySessionID != "" {
		return bodySessionID
	}
	return strings.TrimSpace(r.Header.Get("X-Taskify-Session-ID"))
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("invalid JSON body: %v", err))
		return false
	}
	return true
}

func decodeJSONAllowEmpty(w http.ResponseWriter, r *http.Request, dst any) bool {
	err := json.NewDecoder(r.Body).Decode(dst)
	if err != nil && !errors.Is(err, io.EOF) {
		writeAPIError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("invalid JSON body: %v", err))
		return false
	}
	return true
}

func parseIntQuery(w http.ResponseWriter, raw string) (int, bool) {
	if raw == "" {
		return 0, true
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("invalid integer query param %q", raw))
		return 0, false
	}
	return v, true
}

func parseBoolQuery(w http.ResponseWriter, raw string) (val bool, present bool, ok bool) {
	if raw == "" {
		return false, false, true
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("invalid boolean query param %q", raw))
		return false, false, false
	}
	return v, true, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(v); err != nil {
		buf.Reset()
		status = http.StatusInternalServerError
		_ = json.NewEncoder(&buf).Encode(APIError{
			StatusCode: status,
			Code:       "encode_error",
			Message:    err.Error(),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func writeAPIError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, APIError{
		StatusCode: status,
		Code:       code,
		Message:    msg,
	})
}

func writeStoreError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, store.ErrAlreadyClaimed):
		writeAPIError(w, http.StatusConflict, "already_claimed", err.Error())
	case errors.Is(err, store.ErrDependencyCycle):
		writeAPIError(w, http.StatusConflict, "dependency_cycle", err.Error())
	case errors.Is(err, store.ErrSyncViolation):
		writeAPIError(w, http.StatusConflict, "sync_violation", err.Error())
	case errors.Is(err, store.ErrReadOnlyViolation):
		writeAPIError(w, http.StatusBadRequest, "read_only_violation", err.Error())
	default:
		writeAPIError(w, http.StatusBadRequest, "bad_request", err.Error())
	}
}

func toInt(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case int32:
		return int(n)
	case int64:
		return int(n)
	case uint64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}
