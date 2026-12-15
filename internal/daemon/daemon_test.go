package daemon_test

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
	"testing"
	"time"

	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/daemon"
	"github.com/rishab/taskify/internal/db"
	"github.com/rishab/taskify/internal/store"
)

func TestMain(m *testing.M) {
	if os.Getenv("TASKIFY_TEST_DAEMON_HELPER") == "1" && len(os.Args) >= 4 && os.Args[1] == "daemon" && os.Args[2] == "--project" {
		projectRoot := os.Args[3]
		paths := config.Paths(projectRoot)
		database, err := db.Open(paths.DB)
		if err != nil {
			fmt.Fprintf(os.Stderr, "helper db.Open: %v\n", err)
			os.Exit(1)
		}
		st := store.New(database, projectRoot)
		srv := daemon.NewServer(projectRoot, st, 2*time.Second)
		if err := srv.ServeUnix(paths.Socket, paths.PID); err != nil {
			_ = database.Close()
			fmt.Fprintf(os.Stderr, "helper ServeUnix: %v\n", err)
			os.Exit(1)
		}
		_ = database.Close()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func setupTestProject(t *testing.T) (string, *store.Store, config.ProjectPaths) {
	t.Helper()
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	paths := config.Paths(root)
	database, err := db.Open(paths.DB)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = database.Close()
	})
	return root, store.New(database, root), paths
}

func startTestDaemon(t *testing.T, root string, st *store.Store, paths config.ProjectPaths, idleTimeout time.Duration) (*daemon.Server, *daemon.Client, <-chan error) {
	t.Helper()
	srv := daemon.NewServer(root, st, idleTimeout)
	errCh := make(chan error, 1)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		errCh <- srv.ServeUnix(paths.Socket, paths.PID)
	}()

	client := daemon.NewClient(paths.Socket)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err := client.Health(ctx)
		cancel()
		if err == nil {
			t.Cleanup(func() {
				stopCtx, stopCancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer stopCancel()
				_ = srv.Shutdown(stopCtx)
				select {
				case <-doneCh:
				case <-time.After(2 * time.Second):
				}
			})
			return srv, client, errCh
		}
		select {
		case serveErr := <-errCh:
			t.Fatalf("ServeUnix exited early: %v", serveErr)
		case <-time.After(15 * time.Millisecond):
		}
	}
	t.Fatalf("daemon did not become healthy in time")
	return nil, nil, nil
}

func TestDaemonServeAndClientRoundTrip(t *testing.T) {
	root, st, paths := setupTestProject(t)
	_, client, errCh := startTestDaemon(t, root, st, paths, 10*time.Second)
	ctx := context.Background()

	if err := client.Health(ctx); err != nil {
		t.Fatalf("Health: %v", err)
	}
	hs, err := client.HealthStatus(ctx)
	if err != nil || hs.Status != "ok" || hs.PID != os.Getpid() || client.HTTPClient() == nil {
		t.Fatalf("HealthStatus: err=%v hs=%+v", err, hs)
	}

	// Sessions: create, upsert, touch, list.
	ses1, err := client.UpsertSession(ctx, store.UpsertSessionInput{
		Host:              "antigravity",
		AgentRole:         "coordinator",
		ExternalSessionID: "conv-1",
	})
	if err != nil {
		t.Fatalf("UpsertSession: %v", err)
	}
	ses2, err := client.CreateSession(ctx, store.CreateSessionInput{
		Host:      "cli",
		AgentRole: "worker",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := client.TouchSession(ctx, ses1.ID); err != nil {
		t.Fatalf("TouchSession: %v", err)
	}
	sessions, err := client.ListSessions(ctx, store.SessionFilter{Status: "active"})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("expected 2 active sessions, got %d", len(sessions))
	}

	// Plans: create, get, list, update, 404.
	plan, err := client.CreatePlan(ctx, store.CreatePlanInput{
		Title:     "Daemon Plan",
		Goal:      "Test roundtrip",
		Status:    "active",
		Priority:  "high",
		SessionID: ses1.ID,
	})
	if err != nil {
		t.Fatalf("CreatePlan: %v", err)
	}
	gotPlan, err := client.GetPlan(ctx, plan.ID)
	if err != nil {
		t.Fatalf("GetPlan: %v", err)
	}
	if gotPlan.Title != "Daemon Plan" {
		t.Fatalf("unexpected plan title: %q", gotPlan.Title)
	}
	if _, err := client.GetPlan(ctx, "pln_does_not_exist"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected store.ErrNotFound, got %v", err)
	}
	plans, err := client.ListPlans(ctx, store.PlanFilter{Status: "active"})
	if err != nil {
		t.Fatalf("ListPlans: %v", err)
	}
	if len(plans) != 1 {
		t.Fatalf("expected 1 active plan, got %d", len(plans))
	}

	// Todos: create, claim (including conflict), release, dependencies (including cycle), next-ready.
	t1, err := client.CreateTodo(ctx, store.CreateTodoInput{
		PlanID:    plan.ID,
		Title:     "First todo",
		Priority:  "high",
		SessionID: ses1.ID,
	})
	if err != nil {
		t.Fatalf("CreateTodo t1: %v", err)
	}
	t2, err := client.CreateTodo(ctx, store.CreateTodoInput{
		PlanID:    plan.ID,
		Title:     "Second todo",
		Priority:  "medium",
		SessionID: ses1.ID,
	})
	if err != nil {
		t.Fatalf("CreateTodo t2: %v", err)
	}

	claimed, err := client.ClaimTodo(ctx, store.ClaimTodoInput{
		TodoID:    t1.ID,
		SessionID: ses1.ID,
	})
	if err != nil {
		t.Fatalf("ClaimTodo: %v", err)
	}
	if claimed.ClaimedBySessionID != ses1.ID || claimed.Status != "in_progress" {
		t.Fatalf("unexpected claimed todo: %+v", claimed)
	}
	if _, err := client.ClaimTodo(ctx, store.ClaimTodoInput{
		TodoID:    t1.ID,
		SessionID: ses2.ID,
	}); !errors.Is(err, store.ErrAlreadyClaimed) {
		t.Fatalf("expected store.ErrAlreadyClaimed, got %v", err)
	}

	released, err := client.ReleaseTodo(ctx, store.ReleaseTodoInput{
		TodoID:    t1.ID,
		SessionID: ses1.ID,
	})
	if err != nil {
		t.Fatalf("ReleaseTodo: %v", err)
	}
	if released.ClaimedBySessionID != "" || released.Status != "pending" {
		t.Fatalf("unexpected released todo: %+v", released)
	}

	if err := client.AddDependency(ctx, store.AddDependencyInput{
		TodoID:          t2.ID,
		DependsOnTodoID: t1.ID,
		SessionID:       ses1.ID,
	}); err != nil {
		t.Fatalf("AddDependency: %v", err)
	}
	deps, err := client.ListDependencies(ctx, t2.ID)
	if err != nil || len(deps) != 1 || deps[0].DependsOnTodoID != t1.ID {
		t.Fatalf("ListDependencies: err=%v deps=%+v", err, deps)
	}
	if err := client.AddDependency(ctx, store.AddDependencyInput{
		TodoID:          t1.ID,
		DependsOnTodoID: t2.ID,
		SessionID:       ses1.ID,
	}); !errors.Is(err, store.ErrDependencyCycle) {
		t.Fatalf("expected store.ErrDependencyCycle, got %v", err)
	}

	gotT1, err := client.GetTodo(ctx, t1.ID)
	if err != nil || gotT1.ID != t1.ID {
		t.Fatalf("GetTodo: err=%v todo=%+v", err, gotT1)
	}
	allTodos, err := client.ListTodos(ctx, store.TodoFilter{PlanID: plan.ID})
	if err != nil || len(allTodos) != 2 {
		t.Fatalf("ListTodos: err=%v len=%d", err, len(allTodos))
	}
	expiredCount, err := client.ExpireStaleClaims(ctx)
	if err != nil || expiredCount != 0 {
		t.Fatalf("ExpireStaleClaims: err=%v count=%d", err, expiredCount)
	}

	ready, err := client.NextReadyTodos(ctx, plan.ID, 10)
	if err != nil {
		t.Fatalf("NextReadyTodos: %v", err)
	}
	if len(ready) != 1 || ready[0].ID != t1.ID {
		t.Fatalf("expected only %s ready, got %+v", t1.ID, ready)
	}

	newTitle := "First todo updated"
	updTodo, err := client.UpdateTodo(ctx, store.UpdateTodoInput{
		ID:        t1.ID,
		Title:     &newTitle,
		SessionID: ses1.ID,
	})
	if err != nil || updTodo.Todo.Title != newTitle {
		t.Fatalf("UpdateTodo: err=%v res=%+v", err, updTodo)
	}

	// Reports & Artifacts & Decisions.
	rep, err := client.CreateReport(ctx, store.CreateReportInput{
		PlanID:     plan.ID,
		TodoID:     t1.ID,
		SessionID:  ses1.ID,
		ReportType: "progress",
		Title:      "Progress report",
		Summary:    "Halfway done",
		Outcome:    "info",
	})
	if err != nil {
		t.Fatalf("CreateReport: %v", err)
	}
	reps, err := client.ListReports(ctx, store.ReportFilter{PlanID: plan.ID})
	if err != nil || len(reps) != 1 {
		t.Fatalf("ListReports: err=%v len=%d", err, len(reps))
	}

	art, err := client.AttachArtifact(ctx, store.AttachArtifactInput{
		PlanID:       plan.ID,
		ReportID:     rep.ID,
		ArtifactType: "file",
		PathOrURI:    "internal/daemon/server.go",
		SessionID:    ses1.ID,
	})
	if err != nil {
		t.Fatalf("AttachArtifact: %v", err)
	}
	arts, err := client.ListArtifacts(ctx, store.ArtifactFilter{PlanID: plan.ID})
	if err != nil || len(arts) != 1 || arts[0].ID != art.ID {
		t.Fatalf("ListArtifacts: err=%v arts=%+v", err, arts)
	}

	dec, err := client.CreateDecision(ctx, store.CreateDecisionInput{
		PlanID:    plan.ID,
		SessionID: ses1.ID,
		Kind:      "open_question",
		Title:     "Use HTTP over Unix socket?",
	})
	if err != nil {
		t.Fatalf("CreateDecision: %v", err)
	}
	resolvedDec, err := client.ResolveDecision(ctx, store.ResolveDecisionInput{
		ID:         dec.ID,
		Resolution: "Yes",
		SessionID:  ses1.ID,
	})
	if err != nil || resolvedDec.Status != "resolved" {
		t.Fatalf("ResolveDecision: err=%v dec=%+v", err, resolvedDec)
	}
	decs, err := client.ListDecisions(ctx, store.DecisionFilter{PlanID: plan.ID})
	if err != nil || len(decs) != 1 {
		t.Fatalf("ListDecisions: err=%v len=%d", err, len(decs))
	}

	// Rules upsert/get.
	rule, err := client.UpsertRule(ctx, store.UpsertRuleInput{
		Name:      "no-todo-without-plan",
		Content:   "Always link todos to plans",
		Scope:     "project",
		Priority:  10,
		SessionID: ses1.ID,
	})
	if err != nil {
		t.Fatalf("UpsertRule: %v", err)
	}
	rules, err := client.GetRules(ctx, store.RuleFilter{Scope: "project"})
	if err != nil || len(rules) != 1 || rules[0].ID != rule.ID {
		t.Fatalf("GetRules: err=%v rules=%+v", err, rules)
	}

	// Audits.
	if _, err := client.RecordPermissionPending(ctx, store.RecordPermissionPendingInput{
		SessionID:  ses1.ID,
		ToolCallID: "call-1",
		ToolName:   "run_command",
		Target:     "go test",
	}); err != nil {
		t.Fatalf("RecordPermissionPending: %v", err)
	}
	resolvedAud, err := client.ResolvePermission(ctx, store.ResolvePermissionInput{
		ToolCallID: "call-1",
		SessionID:  ses1.ID,
		Decision:   "granted",
	})
	if err != nil || resolvedAud.Decision != "granted" {
		t.Fatalf("ResolvePermission: err=%v aud=%+v", err, resolvedAud)
	}
	if _, err := client.LogPermissionAudit(ctx, store.LogPermissionAuditInput{
		SessionID: ses1.ID,
		TodoID:    t1.ID,
		ToolName:  "mcp_tool_x",
		Decision:  "auto_approved",
	}); err != nil {
		t.Fatalf("LogPermissionAudit: %v", err)
	}
	auds, err := client.ListPermissionAudits(ctx, store.PermissionAuditFilter{ToolCallID: "call-1"})
	if err != nil || len(auds) != 1 {
		t.Fatalf("ListPermissionAudits: err=%v len=%d", err, len(auds))
	}

	// SQL query + read-only violation.
	sqlRes, err := client.QuerySQL(ctx, "SELECT COUNT(*) AS cnt FROM plans", true)
	if err != nil || sqlRes.RowCount != 1 {
		t.Fatalf("QuerySQL: err=%v res=%+v", err, sqlRes)
	}
	if _, err := client.QuerySQL(ctx, "DROP TABLE plans", true); !errors.Is(err, store.ErrReadOnlyViolation) {
		t.Fatalf("expected store.ErrReadOnlyViolation, got %v", err)
	}

	// Config get/update + strict sync violation check.
	strictMode := "strict"
	updatedCfg, err := client.UpdateConfig(ctx, daemon.ConfigPatch{SyncMode: &strictMode})
	if err != nil || updatedCfg.SyncMode != "strict" {
		t.Fatalf("UpdateConfig: err=%v cfg=%+v", err, updatedCfg)
	}
	cfg, err := client.GetConfig(ctx)
	if err != nil || cfg.SyncMode != "strict" {
		t.Fatalf("GetConfig: err=%v cfg=%+v", err, cfg)
	}
	completedStatus := "completed"
	if _, err := client.UpdatePlan(ctx, store.UpdatePlanInput{
		ID:        plan.ID,
		Status:    &completedStatus,
		SessionID: ses1.ID,
	}); !errors.Is(err, store.ErrSyncViolation) {
		t.Fatalf("expected store.ErrSyncViolation, got %v", err)
	}

	// X-Taskify-Session-ID header fallback via DoRaw.
	webSes, err := client.CreateSession(ctx, store.CreateSessionInput{Host: "web", AgentRole: "human"})
	if err != nil {
		t.Fatalf("CreateSession web: %v", err)
	}
	bodyBytes, _ := json.Marshal(store.CreatePlanInput{Title: "Web Header Plan"})
	rawReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/api/v1/plans", bytes.NewReader(bodyBytes))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	rawReq.Header.Set("Content-Type", "application/json")
	rawReq.Header.Set("X-Taskify-Session-ID", webSes.ID)
	rawResp, err := client.DoRaw(rawReq)
	if err != nil {
		t.Fatalf("DoRaw: %v", err)
	}
	rawBody, _ := io.ReadAll(rawResp.Body)
	_ = rawResp.Body.Close()
	if rawResp.StatusCode != http.StatusCreated && rawResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200/201 from DoRaw plan create, got %d: %s", rawResp.StatusCode, string(rawBody))
	}
	var webPlan store.Plan
	if err := json.Unmarshal(rawBody, &webPlan); err != nil {
		t.Fatalf("unmarshal webPlan: %v", err)
	}
	acts, err := client.ListActivity(ctx, store.ActivityFilter{EntityID: webPlan.ID})
	if err != nil || len(acts) != 1 || acts[0].SessionID != webSes.ID {
		t.Fatalf("expected activity attributed to web session %q, got err=%v acts=%+v", webSes.ID, err, acts)
	}

	// Status summary.
	status, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(status.ActivePlans) != 1 || len(status.RecentReports) != 1 || len(status.ActiveSessions) != 3 {
		t.Fatalf("unexpected status summary: %+v", status)
	}

	if err := client.EndSession(ctx, ses2.ID); err != nil {
		t.Fatalf("EndSession: %v", err)
	}

	// Graceful Stop.
	if err := client.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			t.Fatalf("ServeUnix returned error after Stop: %v", serveErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("ServeUnix did not exit after Stop")
	}
	if _, err := os.Stat(paths.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected socket file removed on stop, got %v", err)
	}
	if _, err := os.Stat(paths.PID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected pid file removed on stop, got %v", err)
	}
}

func TestDaemonLongProjectPath(t *testing.T) {
	root := filepath.Join(t.TempDir(), strings.Repeat("long-project-directory-", 7))
	if len(root) < 150 {
		t.Fatalf("test root too short: %d", len(root))
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	paths := config.Paths(root)
	if filepath.Dir(paths.Socket) == paths.Dir {
		t.Fatalf("expected fallback socket path, got %s", paths.Socket)
	}
	database, err := db.Open(paths.DB)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	st := store.New(database, root)

	_, client, errCh := startTestDaemon(t, root, st, paths, 10*time.Second)
	ctx := context.Background()
	plan, err := client.CreatePlan(ctx, store.CreatePlanInput{Title: "Long path plan", Goal: "g", Status: "active", Priority: "high"})
	if err != nil {
		t.Fatalf("CreatePlan: %v", err)
	}
	got, err := client.GetPlan(ctx, plan.ID)
	if err != nil || got.Title != "Long path plan" {
		t.Fatalf("GetPlan: %v %+v", err, got)
	}

	if err := client.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case serveErr := <-errCh:
		if serveErr != nil {
			t.Fatalf("ServeUnix returned error: %v", serveErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("ServeUnix did not exit after Stop")
	}
	if _, err := os.Stat(paths.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected socket removed, got %v", err)
	}
}

func TestStaleSocketAndPIDRecovery(t *testing.T) {
	root, st, paths := setupTestProject(t)

	if err := os.WriteFile(paths.Socket, []byte("stale-socket"), 0o644); err != nil {
		t.Fatalf("write stale socket: %v", err)
	}
	if err := os.WriteFile(paths.PID, []byte("999999\n"), 0o644); err != nil {
		t.Fatalf("write stale pid: %v", err)
	}

	_, client, errCh := startTestDaemon(t, root, st, paths, time.Minute)

	ctx := context.Background()
	if err := client.Health(ctx); err != nil {
		t.Fatalf("Health after stale recovery: %v", err)
	}

	pidBytes, err := os.ReadFile(paths.PID)
	if err != nil {
		t.Fatalf("read pid: %v", err)
	}
	gotPID, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err != nil || gotPID != os.Getpid() {
		t.Fatalf("expected PID %d in %s, got %q (err=%v)", os.Getpid(), paths.PID, string(pidBytes), err)
	}

	if err := client.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if serveErr := <-errCh; serveErr != nil {
		t.Fatalf("ServeUnix returned error: %v", serveErr)
	}
}

func TestIdleAutoShutdown(t *testing.T) {
	root, st, paths := setupTestProject(t)
	_, client, errCh := startTestDaemon(t, root, st, paths, 150*time.Millisecond)

	// Keep alive with health pings for 250ms (longer than 150ms idle timeout).
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		time.Sleep(50 * time.Millisecond)
		if err := client.Health(ctx); err != nil {
			t.Fatalf("Health ping %d failed: %v", i, err)
		}
	}

	select {
	case err := <-errCh:
		t.Fatalf("daemon exited prematurely while receiving pings: %v", err)
	default:
	}

	// Stop pinging and wait for idle auto-shutdown.
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("expected clean nil exit on idle shutdown, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("daemon did not auto-shutdown after idle timeout")
	}

	if _, err := os.Stat(paths.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected socket removed after idle shutdown, got %v", err)
	}
	if _, err := os.Stat(paths.PID); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected pid removed after idle shutdown, got %v", err)
	}
}

func TestEnsureDaemonAutoStartAndStaleRecovery(t *testing.T) {
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	paths := config.Paths(root)
	database, err := db.Open(paths.DB)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	// Seed stale files with a dead PID.
	if err := os.WriteFile(paths.Socket, []byte("dead"), 0o644); err != nil {
		t.Fatalf("write stale sock: %v", err)
	}
	if err := os.WriteFile(paths.PID, []byte("999999\n"), 0o644); err != nil {
		t.Fatalf("write stale pid: %v", err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	t.Setenv("TASKIFY_TEST_DAEMON_HELPER", "1")

	client, err := daemon.EnsureDaemon(root, exe)
	if err != nil {
		t.Fatalf("EnsureDaemon: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = client.Stop(ctx)
	})

	ctx := context.Background()
	if err := client.Health(ctx); err != nil {
		t.Fatalf("Health on auto-started daemon: %v", err)
	}
	if err := client.Stop(ctx); err != nil {
		t.Fatalf("Stop auto-started daemon: %v", err)
	}
}

func TestRecycledPIDWithStaleSocketRecovery(t *testing.T) {
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	paths := config.Paths(root)
	database, err := db.Open(paths.DB)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	// Create a real stale Unix socket inode (without unlinking on close) and
	// pair it with a guaranteed-live PID (our own PID) to simulate PID recycling.
	ln, err := net.Listen("unix", paths.Socket)
	if err != nil {
		t.Fatalf("net.Listen unix: %v", err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln.Close()

	if err := os.WriteFile(paths.PID, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o644); err != nil {
		t.Fatalf("write recycled pid: %v", err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	t.Setenv("TASKIFY_TEST_DAEMON_HELPER", "1")

	client, err := daemon.EnsureDaemon(root, exe)
	if err != nil {
		t.Fatalf("EnsureDaemon failed to recover recycled-PID stale socket: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = client.Stop(ctx)
	})

	ctx := context.Background()
	hs, err := client.HealthStatus(ctx)
	if err != nil {
		t.Fatalf("HealthStatus: %v", err)
	}
	if hs.PID == os.Getpid() {
		t.Fatalf("expected spawned daemon PID != test PID %d", os.Getpid())
	}
	if err := client.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestConcurrentEnsureDaemon(t *testing.T) {
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	paths := config.Paths(root)
	database, err := db.Open(paths.DB)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	t.Setenv("TASKIFY_TEST_DAEMON_HELPER", "1")

	const workers = 8
	var wg sync.WaitGroup
	pids := make([]int, workers)
	errs := make([]error, workers)
	clients := make([]*daemon.Client, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, err := daemon.EnsureDaemon(root, exe)
			if err != nil {
				errs[idx] = err
				return
			}
			clients[idx] = c
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			hs, err := c.HealthStatus(ctx)
			if err != nil {
				errs[idx] = err
				return
			}
			pids[idx] = hs.PID
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
	}
	firstPID := pids[0]
	if firstPID <= 0 {
		t.Fatalf("invalid daemon PID %d", firstPID)
	}
	for i, pid := range pids {
		if pid != firstPID {
			t.Fatalf("worker %d saw PID %d, want shared PID %d", i, pid, firstPID)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := clients[0].Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestConcurrentStatusAndConfigUpdates(t *testing.T) {
	root, st, paths := setupTestProject(t)
	_, client, _ := startTestDaemon(t, root, st, paths, 5*time.Second)

	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 16)

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if _, err := client.Status(ctx); err != nil {
					errs <- fmt.Errorf("status %d/%d: %w", idx, j, err)
					return
				}
			}
		}(i)

		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				val := (idx+j)%2 == 0
				if _, err := client.UpdateConfig(ctx, daemon.ConfigPatch{PermissionAudits: &val}); err != nil {
					errs <- fmt.Errorf("update config %d/%d: %w", idx, j, err)
					return
				}
			}
		}(i)
	}

	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func TestIdleTimerBoundaryResilience(t *testing.T) {
	root, st, paths := setupTestProject(t)
	_, client, errCh := startTestDaemon(t, root, st, paths, 80*time.Millisecond)

	ctx := context.Background()
	for i := 0; i < 8; i++ {
		time.Sleep(55 * time.Millisecond)
		if _, err := client.Status(ctx); err != nil {
			t.Fatalf("Status ping %d failed: %v", i, err)
		}
	}

	select {
	case err := <-errCh:
		t.Fatalf("daemon exited prematurely during boundary activity: %v", err)
	default:
	}

	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("expected clean nil exit after idle timeout, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("daemon did not shut down after inactivity")
	}
}

func TestSQLNaNSurvivesHTTP(t *testing.T) {
	root, st, paths := setupTestProject(t)
	_, client, _ := startTestDaemon(t, root, st, paths, 10*time.Second)

	res, err := client.QuerySQL(context.Background(), "SELECT 'nan'::DOUBLE AS v", true)
	if err != nil {
		t.Fatalf("QuerySQL: %v", err)
	}
	if len(res.Columns) != 1 || res.Columns[0] != "v" {
		t.Fatalf("columns = %v", res.Columns)
	}
	if len(res.Rows) != 1 || len(res.Rows[0]) != 1 || res.Rows[0][0] != "NaN" {
		t.Fatalf("rows = %v", res.Rows)
	}
}

func startReconnectProject(t *testing.T) (string, config.ProjectPaths, *daemon.Client) {
	t.Helper()
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	paths := config.Paths(root)
	database, err := db.Open(paths.DB)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	if err := database.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	t.Setenv("TASKIFY_TEST_DAEMON_HELPER", "1")
	client, err := daemon.EnsureDaemon(root, exe)
	if err != nil {
		t.Fatalf("EnsureDaemon: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = daemon.NewClient(paths.Socket).Stop(ctx)
	})
	return root, paths, client
}

func stopDaemonSeparately(t *testing.T, paths config.ProjectPaths) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := daemon.NewClient(paths.Socket).Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestClientReconnectsAfterDaemonStops(t *testing.T) {
	_, paths, client := startReconnectProject(t)
	ctx := context.Background()
	if _, err := client.CreatePlan(ctx, store.CreatePlanInput{Title: "first"}); err != nil {
		t.Fatalf("CreatePlan: %v", err)
	}

	stopDaemonSeparately(t, paths)
	if _, err := client.CreatePlan(ctx, store.CreatePlanInput{Title: "second"}); err != nil {
		t.Fatalf("CreatePlan after stop: %v", err)
	}
	plans, err := client.ListPlans(ctx, store.PlanFilter{})
	if err != nil {
		t.Fatalf("ListPlans: %v", err)
	}
	if len(plans) != 2 {
		t.Fatalf("plans = %d, want 2", len(plans))
	}

	for i := 0; i < 5; i++ {
		stopDaemonSeparately(t, paths)
		if _, err := client.CreatePlan(ctx, store.CreatePlanInput{Title: fmt.Sprintf("repeat-%d", i)}); err != nil {
			t.Fatalf("CreatePlan after stop %d: %v", i, err)
		}
	}

	stopDaemonSeparately(t, paths)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/plans", strings.NewReader(`{"title":"raw"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.DoRaw(req)
	if err != nil {
		t.Fatalf("DoRaw after stop: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("DoRaw status %d: %s", resp.StatusCode, body)
	}
}

func TestPlainClientDoesNotStartDaemon(t *testing.T) {
	_, paths, _ := startReconnectProject(t)
	stopDaemonSeparately(t, paths)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := daemon.NewClient(paths.Socket).Health(ctx); err == nil {
		t.Fatal("Health on plain client succeeded after stop")
	}
	if _, err := os.Stat(paths.Socket); err == nil {
		t.Fatal("socket appeared after plain client call")
	}
}

func TestReconnectSkipsRemovedProject(t *testing.T) {
	root, paths, client := startReconnectProject(t)
	stopDaemonSeparately(t, paths)
	if err := os.RemoveAll(filepath.Join(root, ".taskify")); err != nil {
		t.Fatalf("RemoveAll: %v", err)
	}

	if _, err := client.CreatePlan(context.Background(), store.CreatePlanInput{Title: "orphan"}); err == nil {
		t.Fatal("CreatePlan succeeded for removed project")
	}
	if _, err := os.Stat(filepath.Join(root, ".taskify")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".taskify stat err = %v, want not exist", err)
	}
}

func TestConcurrentReconnect(t *testing.T) {
	_, paths, client := startReconnectProject(t)
	stopDaemonSeparately(t, paths)

	const workers = 10
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			_, errs[idx] = client.CreatePlan(context.Background(), store.CreatePlanInput{Title: fmt.Sprintf("p-%d", idx)})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}
	plans, err := client.ListPlans(context.Background(), store.PlanFilter{})
	if err != nil {
		t.Fatalf("ListPlans: %v", err)
	}
	if len(plans) != workers {
		t.Fatalf("plans = %d, want %d", len(plans), workers)
	}
}
