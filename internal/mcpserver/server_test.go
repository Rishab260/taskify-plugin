package mcpserver_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/daemon"
	"github.com/rishab/taskify/internal/db"
	"github.com/rishab/taskify/internal/mcpserver"
	"github.com/rishab/taskify/internal/store"
)

type testDaemonHarness struct {
	root   string
	db     *db.DB
	store  *store.Store
	srv    *daemon.Server
	client *daemon.Client
	doneCh chan struct{}
}

func startTestDaemonForRoot(t *testing.T, root string) *testDaemonHarness {
	t.Helper()

	paths := config.Paths(root)
	database, err := db.Open(paths.DB)
	if err != nil {
		t.Fatalf("db.Open(%s): %v", paths.DB, err)
	}

	st := store.New(database, root)
	srv := daemon.NewServer(root, st, 10*time.Second)
	errCh := make(chan error, 1)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		errCh <- srv.ServeUnix(paths.Socket, paths.PID)
	}()

	dClient := daemon.NewClient(paths.Socket)
	deadline := time.Now().Add(3 * time.Second)
	healthy := false
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err := dClient.Health(ctx)
		cancel()
		if err == nil {
			healthy = true
			break
		}
		select {
		case serveErr := <-errCh:
			_ = database.Close()
			t.Fatalf("ServeUnix exited early: %v", serveErr)
		case <-time.After(15 * time.Millisecond):
		}
	}
	if !healthy {
		_ = database.Close()
		t.Fatalf("daemon did not become healthy in time")
	}

	h := &testDaemonHarness{
		root:   root,
		db:     database,
		store:  st,
		srv:    srv,
		client: dClient,
		doneCh: doneCh,
	}

	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(stopCtx)
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
		}
		_ = database.Close()
	})

	return h
}

func newInProcessMCPClient(t *testing.T, srv *mcpserver.Server) *client.Client {
	t.Helper()
	ctx := context.Background()
	c, err := client.NewInProcessClient(srv.MCPServer())
	if err != nil {
		t.Fatalf("NewInProcessClient: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("client.Start: %v", err)
	}
	t.Cleanup(func() {
		_ = c.Close()
	})

	_, err = c.Initialize(ctx, mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			ClientInfo: mcp.Implementation{
				Name:    "taskify-test-client",
				Version: "1.0.0",
			},
		},
	})
	if err != nil {
		t.Fatalf("client.Initialize: %v", err)
	}
	return c
}

func callTool(t *testing.T, c *client.Client, name string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := c.CallTool(ctx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{
			Name:      name,
			Arguments: args,
		},
	})
	if err != nil {
		t.Fatalf("CallTool(%s) transport/protocol error: %v", name, err)
	}
	return res
}

func extractResultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res == nil || len(res.Content) == 0 {
		t.Fatalf("empty CallToolResult: %+v", res)
	}
	return mcp.GetTextFromContent(res.Content[0])
}

func decodeToolJSON[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	if res.IsError {
		t.Fatalf("expected success tool result, got error: %s", extractResultText(t, res))
	}
	var out T
	text := extractResultText(t, res)
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("unmarshal tool JSON (%s): %v", text, err)
	}
	return out
}

func TestUninitializedRepoToolsAndInit(t *testing.T) {
	uninitDir := t.TempDir()

	var (
		mu      sync.Mutex
		harness *testDaemonHarness
		calls   int
	)
	factory := func(projectRoot string) (*daemon.Client, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if projectRoot != uninitDir {
			return nil, errors.New("unexpected projectRoot: " + projectRoot)
		}
		if harness == nil {
			harness = startTestDaemonForRoot(t, projectRoot)
		}
		return daemon.NewClient(config.Paths(projectRoot).Socket), nil
	}

	srv := mcpserver.New(uninitDir, factory)
	t.Cleanup(func() {
		_ = srv.Close(context.Background())
	})
	c := newInProcessMCPClient(t, srv)

	// Verify all 22 expected tools are registered.
	listRes, err := c.ListTools(context.Background(), mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	expectedTools := []string{
		"taskify_init",
		"plan_create", "plan_update", "plan_get", "plan_list",
		"todo_create", "todo_update", "todo_list", "todo_claim", "todo_release", "todo_add_dependency", "todo_next_ready",
		"report_create", "report_list", "artifact_attach",
		"decision_create", "decision_resolve", "decision_list",
		"rules_get", "rule_upsert", "permission_audit_log",
		"query_sql",
	}
	gotTools := make(map[string]bool, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		gotTools[tool.Name] = true
	}
	for _, name := range expectedTools {
		if !gotTools[name] {
			t.Fatalf("missing registered MCP tool %q", name)
		}
	}
	if len(listRes.Tools) != len(expectedTools) {
		t.Fatalf("expected %d tools, got %d", len(expectedTools), len(listRes.Tools))
	}

	// Uninitialized repo: plan_list must return not_initialized without calling clientFactory.
	planListErr := callTool(t, c, "plan_list", nil)
	if !planListErr.IsError {
		t.Fatalf("expected plan_list on uninitialized dir to return IsError=true")
	}
	errText := extractResultText(t, planListErr)
	if !strings.Contains(errText, "not_initialized") {
		t.Fatalf("expected error text to contain 'not_initialized', got: %s", errText)
	}

	sqlErr := callTool(t, c, "query_sql", map[string]any{"query": "SELECT 1"})
	if !sqlErr.IsError || !strings.Contains(extractResultText(t, sqlErr), "not_initialized") {
		t.Fatalf("expected query_sql to return not_initialized error, got: %+v", sqlErr)
	}

	mu.Lock()
	if calls != 0 {
		mu.Unlock()
		t.Fatalf("expected clientFactory calls == 0 before init, got %d", calls)
	}
	mu.Unlock()

	// Initialize via taskify_init.
	initRes := callTool(t, c, "taskify_init", nil)
	if initRes.IsError {
		t.Fatalf("taskify_init failed: %s", extractResultText(t, initRes))
	}
	paths := config.Paths(uninitDir)
	if _, err := os.Stat(paths.DB); err != nil {
		t.Fatalf("expected %s to exist after taskify_init: %v", paths.DB, err)
	}
	if _, err := os.Stat(paths.Config); err != nil {
		t.Fatalf("expected %s to exist after taskify_init: %v", paths.Config, err)
	}

	// Now plan_create should succeed and lazily register an MCP session.
	createdPlan := decodeToolJSON[store.Plan](t, callTool(t, c, "plan_create", map[string]any{
		"title":    "Bootstrapped Plan",
		"status":   "active",
		"priority": "high",
	}))
	if createdPlan.ID == "" || createdPlan.Title != "Bootstrapped Plan" {
		t.Fatalf("unexpected created plan: %+v", createdPlan)
	}

	// Verify session was registered with host="mcp".
	sessions, err := harness.store.ListSessions(context.Background(), store.SessionFilter{Host: "mcp"})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 1 || sessions[0].Status != "active" {
		t.Fatalf("expected 1 active mcp session, got: %+v", sessions)
	}

	if err := srv.Close(context.Background()); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	sessionsAfter, err := harness.store.ListSessions(context.Background(), store.SessionFilter{Host: "mcp"})
	if err != nil {
		t.Fatalf("ListSessions after close: %v", err)
	}
	if len(sessionsAfter) != 1 || sessionsAfter[0].Status != "ended" {
		t.Fatalf("expected mcp session to be ended after Close(), got: %+v", sessionsAfter)
	}
}

func TestFullMCPToolLifecycle(t *testing.T) {
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	// Create DB before starting daemon.
	initDB, err := db.Open(config.Paths(root).DB)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	_ = initDB.Close()

	harness := startTestDaemonForRoot(t, root)
	factory := func(projectRoot string) (*daemon.Client, error) {
		if projectRoot != root {
			return nil, errors.New("unexpected projectRoot: " + projectRoot)
		}
		return daemon.NewClient(config.Paths(projectRoot).Socket), nil
	}

	srv := mcpserver.New(root, factory)
	t.Cleanup(func() {
		_ = srv.Close(context.Background())
	})
	c := newInProcessMCPClient(t, srv)

	// 1. plan_create, plan_get, plan_list, plan_update
	plan := decodeToolJSON[store.Plan](t, callTool(t, c, "plan_create", map[string]any{
		"title":               "MCP Lifecycle Plan",
		"description":         "Verify every MCP tool",
		"goal":                "100% tool coverage",
		"acceptance_criteria": "All tests pass",
		"status":              "active",
		"priority":            "high",
		"agent_role":          "coordinator",
	}))
	fetchedPlan := decodeToolJSON[store.Plan](t, callTool(t, c, "plan_get", map[string]any{
		"id": plan.ID,
	}))
	if fetchedPlan.ID != plan.ID || fetchedPlan.Goal != "100% tool coverage" {
		t.Fatalf("unexpected plan_get result: %+v", fetchedPlan)
	}

	planList := decodeToolJSON[struct {
		Plans []store.Plan `json:"plans"`
		Count int          `json:"count"`
	}](t, callTool(t, c, "plan_list", map[string]any{
		"status": "active",
	}))
	if planList.Count != 1 || len(planList.Plans) != 1 || planList.Plans[0].ID != plan.ID {
		t.Fatalf("unexpected plan_list result: %+v", planList)
	}

	updatedPlanRes := decodeToolJSON[store.UpdateResult](t, callTool(t, c, "plan_update", map[string]any{
		"id":       plan.ID,
		"priority": "critical",
	}))
	if updatedPlanRes.Plan == nil || updatedPlanRes.Plan.Priority != "critical" {
		t.Fatalf("unexpected plan_update result: %+v", updatedPlanRes)
	}

	// 2. todo_create, todo_list, todo_add_dependency, todo_next_ready
	todoA := decodeToolJSON[store.Todo](t, callTool(t, c, "todo_create", map[string]any{
		"plan_id":    plan.ID,
		"title":      "Task A (blocked by B)",
		"priority":   "high",
		"sort_order": 1,
	}))
	todoB := decodeToolJSON[store.Todo](t, callTool(t, c, "todo_create", map[string]any{
		"plan_id":    plan.ID,
		"title":      "Task B (ready)",
		"priority":   "medium",
		"sort_order": 2,
	}))
	todoC := decodeToolJSON[store.Todo](t, callTool(t, c, "todo_create", map[string]any{
		"plan_id":    plan.ID,
		"title":      "Task C (ready)",
		"priority":   "low",
		"sort_order": 3,
	}))

	depRes := callTool(t, c, "todo_add_dependency", map[string]any{
		"todo_id":            todoA.ID,
		"depends_on_todo_id": todoB.ID,
		"relation_type":      "depends_on",
	})
	if depRes.IsError {
		t.Fatalf("todo_add_dependency failed: %s", extractResultText(t, depRes))
	}

	// Cycle detection check: B -> A should fail with dependency_cycle.
	cycleRes := callTool(t, c, "todo_add_dependency", map[string]any{
		"todo_id":            todoB.ID,
		"depends_on_todo_id": todoA.ID,
	})
	if !cycleRes.IsError || !strings.Contains(extractResultText(t, cycleRes), "dependency_cycle") {
		t.Fatalf("expected dependency_cycle error, got: %+v", cycleRes)
	}

	readyBefore := decodeToolJSON[struct {
		Todos []store.Todo `json:"todos"`
		Count int          `json:"count"`
	}](t, callTool(t, c, "todo_next_ready", map[string]any{
		"plan_id": plan.ID,
	}))
	if readyBefore.Count != 2 {
		t.Fatalf("expected 2 ready todos (B and C), got %d: %+v", readyBefore.Count, readyBefore.Todos)
	}
	for _, td := range readyBefore.Todos {
		if td.ID == todoA.ID {
			t.Fatalf("todoA should not be ready while todoB is pending")
		}
	}

	// 3. todo_claim & todo_release
	claimedB := decodeToolJSON[store.Todo](t, callTool(t, c, "todo_claim", map[string]any{
		"todo_id":     todoB.ID,
		"agent_role":  "implementer",
		"ttl_minutes": 15,
	}))
	if claimedB.ClaimedBySessionID == "" || claimedB.Status != "in_progress" {
		t.Fatalf("expected todoB claimed and in_progress, got: %+v", claimedB)
	}
	mcpSessionID := claimedB.ClaimedBySessionID

	// Contended claim by another session fails with already_claimed.
	otherSes, err := harness.store.CreateSession(context.Background(), store.CreateSessionInput{
		Host:      "claude",
		AgentRole: "rival",
	})
	if err != nil {
		t.Fatalf("CreateSession rival: %v", err)
	}
	contendedRes := callTool(t, c, "todo_claim", map[string]any{
		"todo_id":    todoB.ID,
		"session_id": otherSes.ID,
	})
	if !contendedRes.IsError || !strings.Contains(extractResultText(t, contendedRes), "already_claimed") {
		t.Fatalf("expected already_claimed error, got: %+v", contendedRes)
	}

	// Claim and release todoC.
	claimedC := decodeToolJSON[store.Todo](t, callTool(t, c, "todo_claim", map[string]any{
		"todo_id": todoC.ID,
	}))
	if claimedC.ClaimedBySessionID != mcpSessionID {
		t.Fatalf("expected default mcpSessionID %s, got %s", mcpSessionID, claimedC.ClaimedBySessionID)
	}
	releasedC := decodeToolJSON[store.Todo](t, callTool(t, c, "todo_release", map[string]any{
		"todo_id": todoC.ID,
	}))
	if releasedC.ClaimedBySessionID != "" || releasedC.Status != "pending" {
		t.Fatalf("expected todoC released and pending, got: %+v", releasedC)
	}

	// Update todoC to completed.
	updC := decodeToolJSON[store.UpdateResult](t, callTool(t, c, "todo_update", map[string]any{
		"id":     todoC.ID,
		"status": "completed",
	}))
	if updC.Todo == nil || updC.Todo.Status != "completed" {
		t.Fatalf("expected todoC completed, got: %+v", updC)
	}

	listedTodos := decodeToolJSON[struct {
		Todos []store.Todo `json:"todos"`
		Count int          `json:"count"`
	}](t, callTool(t, c, "todo_list", map[string]any{
		"plan_id": plan.ID,
		"status":  "completed",
	}))
	if listedTodos.Count != 1 || listedTodos.Todos[0].ID != todoC.ID {
		t.Fatalf("unexpected todo_list filtered result: %+v", listedTodos)
	}

	// 4. report_create, report_list, artifact_attach
	rep := decodeToolJSON[store.Report](t, callTool(t, c, "report_create", map[string]any{
		"plan_id":     plan.ID,
		"todo_id":     todoC.ID,
		"report_type": "verification",
		"title":       "Todo C verified",
		"summary":     "All checks green",
		"details_md":  "- `go test` passed",
		"outcome":     "passed",
	}))
	if rep.ID == "" || rep.SessionID != mcpSessionID {
		t.Fatalf("unexpected report_create result: %+v", rep)
	}

	repList := decodeToolJSON[struct {
		Reports []store.Report `json:"reports"`
		Count   int            `json:"count"`
	}](t, callTool(t, c, "report_list", map[string]any{
		"plan_id": plan.ID,
	}))
	if repList.Count != 1 || repList.Reports[0].ID != rep.ID {
		t.Fatalf("unexpected report_list result: %+v", repList)
	}

	art := decodeToolJSON[store.Artifact](t, callTool(t, c, "artifact_attach", map[string]any{
		"plan_id":       plan.ID,
		"todo_id":       todoC.ID,
		"report_id":     rep.ID,
		"artifact_type": "file",
		"path_or_uri":   "internal/mcpserver/server.go",
		"description":   "MCP server implementation",
	}))
	if art.ID == "" || art.ReportID != rep.ID {
		t.Fatalf("unexpected artifact_attach result: %+v", art)
	}

	// 5. decision_create, decision_list, decision_resolve
	dec := decodeToolJSON[store.Decision](t, callTool(t, c, "decision_create", map[string]any{
		"plan_id": plan.ID,
		"todo_id": todoB.ID,
		"kind":    "decision",
		"title":   "Use mcp-go in-process transport for tests",
		"body":    "Fast deterministic testing without subprocess overhead",
	}))
	if dec.Status != "open" || dec.SessionID != mcpSessionID {
		t.Fatalf("unexpected decision_create result: %+v", dec)
	}

	decList := decodeToolJSON[struct {
		Decisions []store.Decision `json:"decisions"`
		Count     int              `json:"count"`
	}](t, callTool(t, c, "decision_list", map[string]any{
		"plan_id": plan.ID,
		"status":  "open",
	}))
	if decList.Count != 1 || decList.Decisions[0].ID != dec.ID {
		t.Fatalf("unexpected decision_list result: %+v", decList)
	}

	decResolved := decodeToolJSON[store.Decision](t, callTool(t, c, "decision_resolve", map[string]any{
		"id":         dec.ID,
		"resolution": "Confirmed with mcp-go NewInProcessClient",
		"status":     "resolved",
	}))
	if decResolved.Status != "resolved" {
		t.Fatalf("unexpected decision_resolve result: %+v", decResolved)
	}

	// 6. rule_upsert, rules_get
	rule := decodeToolJSON[store.AgentRule](t, callTool(t, c, "rule_upsert", map[string]any{
		"name":         "MCP Go Coding Rule",
		"content":      "Always run go test -race",
		"scope":        "path",
		"scope_pattern": "internal/mcpserver/**",
		"priority":     100,
		"enabled":      true,
		"source":       "agent",
	}))
	if rule.ID == "" || rule.Scope != "path" {
		t.Fatalf("unexpected rule_upsert result: %+v", rule)
	}

	rulesRes := decodeToolJSON[struct {
		Rules []store.AgentRule `json:"rules"`
		Count int               `json:"count"`
	}](t, callTool(t, c, "rules_get", map[string]any{
		"scope":   "path",
		"path":    "internal/mcpserver/server.go",
		"enabled": true,
	}))
	if rulesRes.Count != 1 || rulesRes.Rules[0].ID != rule.ID {
		t.Fatalf("unexpected rules_get result: %+v", rulesRes)
	}

	// 7. permission_audit_log
	audit := decodeToolJSON[store.PermissionAudit](t, callTool(t, c, "permission_audit_log", map[string]any{
		"todo_id":        todoB.ID,
		"tool_name":      "bash",
		"action_summary": "go test -race",
		"target":         "./internal/mcpserver/...",
		"decision":       "granted",
	}))
	if audit.ID == "" || audit.CaptureSource != "mcp_tool" || audit.SessionID != mcpSessionID {
		t.Fatalf("unexpected permission_audit_log result: %+v", audit)
	}

	// 8. query_sql (read-only allowed; write rejected)
	sqlRes := decodeToolJSON[store.SQLResult](t, callTool(t, c, "query_sql", map[string]any{
		"query": "SELECT id, title FROM plans ORDER BY created_at DESC",
	}))
	if sqlRes.RowCount != 1 || len(sqlRes.Columns) != 2 {
		t.Fatalf("unexpected query_sql result: %+v", sqlRes)
	}

	writeSQLRes := callTool(t, c, "query_sql", map[string]any{
		"query": "DELETE FROM plans",
	})
	if !writeSQLRes.IsError || !strings.Contains(extractResultText(t, writeSQLRes), "read_only_violation") {
		t.Fatalf("expected read_only_violation error on DELETE, got: %+v", writeSQLRes)
	}

	// 9. Close() must mark the MCP session ended and release todoB's active claim.
	if err := srv.Close(context.Background()); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	// Idempotent second Close().
	if err := srv.Close(context.Background()); err != nil {
		t.Fatalf("second srv.Close: %v", err)
	}

	sessions, err := harness.store.ListSessions(context.Background(), store.SessionFilter{Host: "mcp"})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 1 || sessions[0].ID != mcpSessionID || sessions[0].Status != "ended" || sessions[0].EndedAt == nil {
		t.Fatalf("expected MCP session ended, got: %+v", sessions)
	}

	todoBAfterClose, err := harness.store.GetTodo(context.Background(), todoB.ID)
	if err != nil {
		t.Fatalf("GetTodo(todoB): %v", err)
	}
	if todoBAfterClose.ClaimedBySessionID != "" || todoBAfterClose.Status != "pending" {
		t.Fatalf("expected todoB claim released and status pending after Close(), got: %+v", todoBAfterClose)
	}
}

func TestSessionEnvOverrides(t *testing.T) {
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	initDB, err := db.Open(config.Paths(root).DB)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	_ = initDB.Close()

	harness := startTestDaemonForRoot(t, root)
	factory := func(projectRoot string) (*daemon.Client, error) {
		return daemon.NewClient(config.Paths(projectRoot).Socket), nil
	}

	// Case A: TASKIFY_SESSION_ID attaches to an existing session.
	existingSes, err := harness.store.CreateSession(context.Background(), store.CreateSessionInput{
		Host:      "claude",
		AgentRole: "subagent",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	todo, err := harness.store.CreateTodo(context.Background(), store.CreateTodoInput{
		Title: "Env session todo",
	})
	if err != nil {
		t.Fatalf("CreateTodo: %v", err)
	}

	t.Setenv("TASKIFY_SESSION_ID", existingSes.ID)
	srv1 := mcpserver.New(root, factory)
	c1 := newInProcessMCPClient(t, srv1)

	claimed := decodeToolJSON[store.Todo](t, callTool(t, c1, "todo_claim", map[string]any{
		"todo_id": todo.ID,
	}))
	if claimed.ClaimedBySessionID != existingSes.ID {
		t.Fatalf("expected todo claimed by TASKIFY_SESSION_ID %s, got %s", existingSes.ID, claimed.ClaimedBySessionID)
	}

	// Should not have created any extra session rows.
	allSes, err := harness.store.ListSessions(context.Background(), store.SessionFilter{})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(allSes) != 1 {
		t.Fatalf("expected 1 session row, got %d", len(allSes))
	}

	if err := srv1.Close(context.Background()); err != nil {
		t.Fatalf("srv1.Close: %v", err)
	}
	todoAfter, err := harness.store.GetTodo(context.Background(), todo.ID)
	if err != nil {
		t.Fatalf("GetTodo: %v", err)
	}
	if todoAfter.ClaimedBySessionID != "" {
		t.Fatalf("expected claim released on Close(), got %s", todoAfter.ClaimedBySessionID)
	}

	// Case B: TASKIFY_HOST overrides default "mcp" host when TASKIFY_SESSION_ID is unset.
	t.Setenv("TASKIFY_SESSION_ID", "")
	t.Setenv("TASKIFY_HOST", "antigravity")
	srv2 := mcpserver.New(root, factory)
	t.Cleanup(func() {
		_ = srv2.Close(context.Background())
	})
	c2 := newInProcessMCPClient(t, srv2)
	_ = decodeToolJSON[store.Plan](t, callTool(t, c2, "plan_create", map[string]any{
		"title": "Antigravity Host Plan",
	}))

	agSessions, err := harness.store.ListSessions(context.Background(), store.SessionFilter{Host: "antigravity"})
	if err != nil {
		t.Fatalf("ListSessions(antigravity): %v", err)
	}
	if len(agSessions) != 1 || agSessions[0].Status != "active" {
		t.Fatalf("expected 1 active antigravity session, got: %+v", agSessions)
	}
}
