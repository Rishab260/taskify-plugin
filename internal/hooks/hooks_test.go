package hooks_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/daemon"
	"github.com/rishab/taskify/internal/db"
	"github.com/rishab/taskify/internal/hooks"
	"github.com/rishab/taskify/internal/store"
)

func setupHookTestEnv(t *testing.T, permissionAudits bool) (string, *store.Store, *daemon.Client, func(string) (*daemon.Client, error)) {
	t.Helper()

	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	cfg := config.DefaultConfig()
	cfg.PermissionAudits = permissionAudits
	if err := config.SaveConfig(root, cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	paths := config.Paths(root)
	database, err := db.Open(paths.DB)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = database.Close()
	})

	st := store.New(database, root)
	srv := daemon.NewServer(root, st, 10*time.Second)
	errCh := make(chan error, 1)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		errCh <- srv.ServeUnix(paths.Socket, paths.PID)
	}()

	client := daemon.NewClient(paths.Socket)
	deadline := time.Now().Add(3 * time.Second)
	healthy := false
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err := client.Health(ctx)
		cancel()
		if err == nil {
			healthy = true
			break
		}
		select {
		case serveErr := <-errCh:
			t.Fatalf("ServeUnix exited early: %v", serveErr)
		case <-time.After(15 * time.Millisecond):
		}
	}
	if !healthy {
		t.Fatalf("daemon did not become healthy in time")
	}

	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(stopCtx)
		select {
		case <-doneCh:
		case <-time.After(2 * time.Second):
		}
	})

	factory := func(projectRoot string) (*daemon.Client, error) {
		if projectRoot != root {
			return nil, errors.New("unexpected projectRoot: " + projectRoot)
		}
		return daemon.NewClient(paths.Socket), nil
	}

	return root, st, client, factory
}

func TestUninitializedRepoNoOp(t *testing.T) {
	uninitDir := t.TempDir()
	called := false
	factory := func(projectRoot string) (*daemon.Client, error) {
		called = true
		return nil, errors.New("clientFactory must not be called")
	}

	cases := []struct {
		name    string
		event   string
		payload map[string]any
	}{
		{
			name:  "antigravity SessionStart",
			event: "SessionStart",
			payload: map[string]any{
				"conversationId": "conv-uninit-1",
				"cwd":            uninitDir,
				"hookEventName":  "SessionStart",
			},
		},
		{
			name:  "antigravity PreToolUse",
			event: "PreToolUse",
			payload: map[string]any{
				"conversationId": "conv-uninit-1",
				"cwd":            uninitDir,
				"hookEventName":  "PreToolUse",
				"toolCall": map[string]any{
					"id":   "tc-1",
					"name": "run_command",
					"args": map[string]any{"CommandLine": "ls"},
				},
			},
		},
		{
			name:  "claude SessionStart",
			event: "SessionStart",
			payload: map[string]any{
				"session_id":      "claude-uninit-1",
				"cwd":             uninitDir,
				"hook_event_name": "SessionStart",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatalf("marshal payload: %v", err)
			}
			var stdout bytes.Buffer
			if err := hooks.Handle(context.Background(), tc.event, bytes.NewReader(raw), &stdout, factory); err != nil {
				t.Fatalf("Handle returned error: %v", err)
			}
			if stdout.String() != "{}\n" {
				t.Fatalf("expected stdout %q, got %q", "{}\n", stdout.String())
			}
			if called {
				t.Fatalf("clientFactory was called on uninitialized repo")
			}
			if _, err := os.Stat(filepath.Join(uninitDir, ".taskify")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected no .taskify dir, stat err=%v", err)
			}
			if _, err := os.Stat(filepath.Join(uninitDir, ".gitignore")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected no .gitignore file, stat err=%v", err)
			}
		})
	}
}

func TestAntigravityAndClaudeSessionStart(t *testing.T) {
	root, st, _, factory := setupHookTestEnv(t, false)
	ctx := context.Background()

	// Seed project-scoped rule, path-scoped rule, disabled project rule, active plan, in_progress and blocked todos.
	if _, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:    "always-run-tests",
		Content: "Run CGO_ENABLED=1 go test before reporting done.",
		Scope:   "project",
	}); err != nil {
		t.Fatalf("UpsertRule project: %v", err)
	}
	if _, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:         "go-path-only",
		Content:      "Should not appear in SessionStart project rules.",
		Scope:        "path",
		ScopePattern: "internal/**/*.go",
	}); err != nil {
		t.Fatalf("UpsertRule path: %v", err)
	}
	if _, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:         "tool-only-rule",
		Content:      "Tool rule must not appear in SessionStart.",
		Scope:        "tool",
		ScopePattern: "run_command",
	}); err != nil {
		t.Fatalf("UpsertRule tool: %v", err)
	}
	if _, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:         "phase-only-rule",
		Content:      "Phase rule must not appear in SessionStart.",
		Scope:        "phase",
		ScopePattern: "verify",
	}); err != nil {
		t.Fatalf("UpsertRule phase: %v", err)
	}
	disabled := false
	if _, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:    "disabled-rule",
		Content: "Disabled rule content must not appear.",
		Scope:   "project",
		Enabled: &disabled,
	}); err != nil {
		t.Fatalf("UpsertRule disabled: %v", err)
	}

	plan, err := st.CreatePlan(ctx, store.CreatePlanInput{
		Title:    "Taskify MVP Rollout",
		Status:   "active",
		Priority: "high",
	})
	if err != nil {
		t.Fatalf("CreatePlan: %v", err)
	}

	inProgTodo, err := st.CreateTodo(ctx, store.CreateTodoInput{
		PlanID:   plan.ID,
		Title:    "Implement lifecycle hooks",
		Status:   "in_progress",
		Priority: "high",
	})
	if err != nil {
		t.Fatalf("CreateTodo in_progress: %v", err)
	}
	blockedTodo, err := st.CreateTodo(ctx, store.CreateTodoInput{
		PlanID:   plan.ID,
		Title:    "Publish plugin bundle",
		Status:   "blocked",
		Priority: "medium",
	})
	if err != nil {
		t.Fatalf("CreateTodo blocked: %v", err)
	}

	// 1. Antigravity SessionStart
	agPayload, _ := json.Marshal(map[string]any{
		"conversationId": "conv-ag-123",
		"cwd":            root,
		"hookEventName":  "SessionStart",
	})
	var agOut bytes.Buffer
	if err := hooks.Handle(ctx, "SessionStart", bytes.NewReader(agPayload), &agOut, factory); err != nil {
		t.Fatalf("Antigravity Handle SessionStart: %v", err)
	}

	var agResp struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(agOut.Bytes(), &agResp); err != nil {
		t.Fatalf("unmarshal Antigravity response %q: %v", agOut.String(), err)
	}
	if len(agResp.InjectSteps) != 1 {
		t.Fatalf("expected 1 injectStep, got %d (%s)", len(agResp.InjectSteps), agOut.String())
	}
	agMsg := agResp.InjectSteps[0].SystemMessage.SystemMessage

	agSessions, err := st.ListSessions(ctx, store.SessionFilter{
		Host:              "antigravity",
		ExternalSessionID: "conv-ag-123",
	})
	if err != nil || len(agSessions) != 1 {
		t.Fatalf("ListSessions antigravity: err=%v len=%d", err, len(agSessions))
	}
	agSessionID := agSessions[0].ID

	for _, want := range []string{
		agSessionID,
		"always-run-tests",
		"Run CGO_ENABLED=1 go test before reporting done.",
		plan.Title,
		inProgTodo.Title,
		blockedTodo.Title,
	} {
		if !strings.Contains(agMsg, want) {
			t.Errorf("Antigravity systemMessage missing %q\ngot:\n%s", want, agMsg)
		}
	}
	for _, unwanted := range []string{
		"go-path-only",
		"Should not appear in SessionStart project rules.",
		"tool-only-rule",
		"Tool rule must not appear in SessionStart.",
		"phase-only-rule",
		"Phase rule must not appear in SessionStart.",
		"disabled-rule",
		"Disabled rule content must not appear.",
	} {
		if strings.Contains(agMsg, unwanted) {
			t.Errorf("Antigravity systemMessage unexpectedly contained %q\ngot:\n%s", unwanted, agMsg)
		}
	}

	// 2. Claude Code SessionStart
	claudePayload, _ := json.Marshal(map[string]any{
		"session_id":      "claude-ses-456",
		"cwd":             root,
		"hook_event_name": "SessionStart",
	})
	var claudeOut bytes.Buffer
	if err := hooks.Handle(ctx, "SessionStart", bytes.NewReader(claudePayload), &claudeOut, factory); err != nil {
		t.Fatalf("Claude Handle SessionStart: %v", err)
	}

	var claudeResp struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(claudeOut.Bytes(), &claudeResp); err != nil {
		t.Fatalf("unmarshal Claude response %q: %v", claudeOut.String(), err)
	}
	if claudeResp.HookSpecificOutput.HookEventName != "SessionStart" {
		t.Fatalf("expected hookEventName SessionStart, got %q", claudeResp.HookSpecificOutput.HookEventName)
	}
	claudeCtx := claudeResp.HookSpecificOutput.AdditionalContext

	claudeSessions, err := st.ListSessions(ctx, store.SessionFilter{
		Host:              "claude",
		ExternalSessionID: "claude-ses-456",
	})
	if err != nil || len(claudeSessions) != 1 {
		t.Fatalf("ListSessions claude: err=%v len=%d", err, len(claudeSessions))
	}
	claudeSessionID := claudeSessions[0].ID

	for _, want := range []string{
		claudeSessionID,
		"always-run-tests",
		"Run CGO_ENABLED=1 go test before reporting done.",
		plan.Title,
		inProgTodo.Title,
		blockedTodo.Title,
	} {
		if !strings.Contains(claudeCtx, want) {
			t.Errorf("Claude additionalContext missing %q\ngot:\n%s", want, claudeCtx)
		}
	}
	if strings.Contains(claudeCtx, "go-path-only") ||
		strings.Contains(claudeCtx, "tool-only-rule") ||
		strings.Contains(claudeCtx, "phase-only-rule") ||
		strings.Contains(claudeCtx, "disabled-rule") {
		t.Errorf("Claude additionalContext unexpectedly contained non-project/disabled rule:\n%s", claudeCtx)
	}
}

func TestStopPreservesClaimsAndSessionEndReleases(t *testing.T) {
	root, st, _, factory := setupHookTestEnv(t, false)
	ctx := context.Background()

	// Start session via SessionStart
	startPayload, _ := json.Marshal(map[string]any{
		"conversationId": "conv-stop-end-1",
		"cwd":            root,
		"hookEventName":  "SessionStart",
	})
	var startOut bytes.Buffer
	if err := hooks.Handle(ctx, "SessionStart", bytes.NewReader(startPayload), &startOut, factory); err != nil {
		t.Fatalf("SessionStart: %v", err)
	}

	sessions, err := st.ListSessions(ctx, store.SessionFilter{
		Host:              "antigravity",
		ExternalSessionID: "conv-stop-end-1",
	})
	if err != nil || len(sessions) != 1 {
		t.Fatalf("ListSessions: err=%v len=%d", err, len(sessions))
	}
	ses := sessions[0]

	todo, err := st.CreateTodo(ctx, store.CreateTodoInput{
		Title: "Claimed work item",
	})
	if err != nil {
		t.Fatalf("CreateTodo: %v", err)
	}
	claimed, err := st.ClaimTodo(ctx, store.ClaimTodoInput{
		TodoID:    todo.ID,
		SessionID: ses.ID,
	})
	if err != nil {
		t.Fatalf("ClaimTodo: %v", err)
	}
	if claimed.Status != "in_progress" || claimed.ClaimedBySessionID != ses.ID {
		t.Fatalf("unexpected claimed todo: %+v", claimed)
	}

	// Fire Stop: must preserve claim, touch last_seen_at, and keep session active
	time.Sleep(5 * time.Millisecond)
	stopPayload, _ := json.Marshal(map[string]any{
		"conversationId": "conv-stop-end-1",
		"cwd":            root,
		"hookEventName":  "Stop",
	})
	var stopOut bytes.Buffer
	if err := hooks.Handle(ctx, "Stop", bytes.NewReader(stopPayload), &stopOut, factory); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if stopOut.String() != "{}\n" {
		t.Fatalf("expected Stop stdout %q, got %q", "{}\n", stopOut.String())
	}

	afterStopTodo, err := st.GetTodo(ctx, todo.ID)
	if err != nil {
		t.Fatalf("GetTodo after Stop: %v", err)
	}
	if afterStopTodo.Status != "in_progress" || afterStopTodo.ClaimedBySessionID != ses.ID {
		t.Fatalf("Stop modified claim unexpectedly: %+v", afterStopTodo)
	}

	afterStopSessions, err := st.ListSessions(ctx, store.SessionFilter{
		Host:              "antigravity",
		ExternalSessionID: "conv-stop-end-1",
	})
	if err != nil || len(afterStopSessions) != 1 {
		t.Fatalf("ListSessions after Stop: err=%v len=%d", err, len(afterStopSessions))
	}
	if afterStopSessions[0].Status != "active" {
		t.Fatalf("expected session active after Stop, got %q", afterStopSessions[0].Status)
	}
	if !afterStopSessions[0].LastSeenAt.After(ses.LastSeenAt) {
		t.Fatalf("expected Stop to advance last_seen_at (%v > %v)", afterStopSessions[0].LastSeenAt, ses.LastSeenAt)
	}

	// Fire SessionEnd: must mark session ended and release claims
	endPayload, _ := json.Marshal(map[string]any{
		"conversationId": "conv-stop-end-1",
		"cwd":            root,
		"hookEventName":  "SessionEnd",
	})
	var endOut bytes.Buffer
	if err := hooks.Handle(ctx, "SessionEnd", bytes.NewReader(endPayload), &endOut, factory); err != nil {
		t.Fatalf("SessionEnd: %v", err)
	}
	if endOut.String() != "{}\n" {
		t.Fatalf("expected SessionEnd stdout %q, got %q", "{}\n", endOut.String())
	}

	afterEndSessions, err := st.ListSessions(ctx, store.SessionFilter{
		Host:              "antigravity",
		ExternalSessionID: "conv-stop-end-1",
	})
	if err != nil || len(afterEndSessions) != 1 {
		t.Fatalf("ListSessions after SessionEnd: err=%v len=%d", err, len(afterEndSessions))
	}
	if afterEndSessions[0].Status != "ended" {
		t.Fatalf("expected session ended after SessionEnd, got %q", afterEndSessions[0].Status)
	}

	afterEndTodo, err := st.GetTodo(ctx, todo.ID)
	if err != nil {
		t.Fatalf("GetTodo after SessionEnd: %v", err)
	}
	if afterEndTodo.ClaimedBySessionID != "" || afterEndTodo.Status != "pending" {
		t.Fatalf("expected claim released and status pending after SessionEnd, got %+v", afterEndTodo)
	}
}

func TestPermissionAuditsOptInAndLifecycle(t *testing.T) {
	ctx := context.Background()

	t.Run("disabled writes zero audit rows", func(t *testing.T) {
		root, st, _, factory := setupHookTestEnv(t, false)

		prePayload, _ := json.Marshal(map[string]any{
			"session_id":      "claude-audit-off",
			"cwd":             root,
			"hook_event_name": "PreToolUse",
			"tool_use_id":     "tu-off-1",
			"tool_name":       "Bash",
			"tool_input":      map[string]any{"command": "echo hi"},
		})
		var preOut bytes.Buffer
		if err := hooks.Handle(ctx, "PreToolUse", bytes.NewReader(prePayload), &preOut, factory); err != nil {
			t.Fatalf("PreToolUse: %v", err)
		}
		if preOut.String() != "{}\n" {
			t.Fatalf("expected PreToolUse stdout %q, got %q", "{}\n", preOut.String())
		}

		postPayload, _ := json.Marshal(map[string]any{
			"session_id":      "claude-audit-off",
			"cwd":             root,
			"hook_event_name": "PostToolUse",
			"tool_use_id":     "tu-off-1",
			"tool_name":       "Bash",
			"tool_input":      map[string]any{"command": "echo hi"},
		})
		var postOut bytes.Buffer
		if err := hooks.Handle(ctx, "PostToolUse", bytes.NewReader(postPayload), &postOut, factory); err != nil {
			t.Fatalf("PostToolUse: %v", err)
		}
		if postOut.String() != "{}\n" {
			t.Fatalf("expected PostToolUse stdout %q, got %q", "{}\n", postOut.String())
		}

		audits, err := st.ListPermissionAudits(ctx, store.PermissionAuditFilter{})
		if err != nil {
			t.Fatalf("ListPermissionAudits: %v", err)
		}
		if len(audits) != 0 {
			t.Fatalf("expected 0 audits when permission_audits=false, got %d: %+v", len(audits), audits)
		}
	})

	t.Run("enabled records pending and resolves granted or denied", func(t *testing.T) {
		root, st, _, factory := setupHookTestEnv(t, true)

		// Start an Antigravity session so session_id is attached to audits
		startPayload, _ := json.Marshal(map[string]any{
			"conversationId": "conv-audit-on",
			"cwd":            root,
			"hookEventName":  "SessionStart",
		})
		var startOut bytes.Buffer
		if err := hooks.Handle(ctx, "SessionStart", bytes.NewReader(startPayload), &startOut, factory); err != nil {
			t.Fatalf("SessionStart: %v", err)
		}

		// 1. Antigravity PreToolUse -> pending, PostToolUse -> granted
		agPre, _ := json.Marshal(map[string]any{
			"conversationId": "conv-audit-on",
			"cwd":            root,
			"hookEventName":  "PreToolUse",
			"toolCall": map[string]any{
				"id":   "ag-call-1",
				"name": "run_command",
				"args": map[string]any{"CommandLine": "go test ./..."},
			},
		})
		var out bytes.Buffer
		if err := hooks.Handle(ctx, "PreToolUse", bytes.NewReader(agPre), &out, factory); err != nil {
			t.Fatalf("AG PreToolUse: %v", err)
		}
		if out.String() != "{}\n" {
			t.Fatalf("expected {}\n from PreToolUse, got %q", out.String())
		}

		audits, err := st.ListPermissionAudits(ctx, store.PermissionAuditFilter{ToolCallID: "ag-call-1"})
		if err != nil || len(audits) != 1 {
			t.Fatalf("expected 1 pending audit, err=%v len=%d", err, len(audits))
		}
		if audits[0].Decision != "pending" || audits[0].ToolName != "run_command" || audits[0].CaptureSource != "hook" {
			t.Fatalf("unexpected pending audit: %+v", audits[0])
		}

		agPost, _ := json.Marshal(map[string]any{
			"conversationId": "conv-audit-on",
			"cwd":            root,
			"hookEventName":  "PostToolUse",
			"toolCall": map[string]any{
				"id":   "ag-call-1",
				"name": "run_command",
			},
		})
		out.Reset()
		if err := hooks.Handle(ctx, "PostToolUse", bytes.NewReader(agPost), &out, factory); err != nil {
			t.Fatalf("AG PostToolUse: %v", err)
		}
		if out.String() != "{}\n" {
			t.Fatalf("expected {}\n from PostToolUse, got %q", out.String())
		}

		audits, err = st.ListPermissionAudits(ctx, store.PermissionAuditFilter{ToolCallID: "ag-call-1"})
		if err != nil || len(audits) != 1 {
			t.Fatalf("ListPermissionAudits after PostToolUse: err=%v len=%d", err, len(audits))
		}
		if audits[0].Decision != "granted" {
			t.Fatalf("expected decision=granted, got %q", audits[0].Decision)
		}

		// 2. Claude PreToolUse -> pending, PostToolUseFailure -> denied
		clPre, _ := json.Marshal(map[string]any{
			"session_id":      "claude-audit-on",
			"cwd":             root,
			"hook_event_name": "PreToolUse",
			"tool_use_id":     "cl-call-2",
			"tool_name":       "Edit",
			"tool_input":      map[string]any{"file_path": "internal/hooks/hooks.go"},
		})
		out.Reset()
		if err := hooks.Handle(ctx, "PreToolUse", bytes.NewReader(clPre), &out, factory); err != nil {
			t.Fatalf("Claude PreToolUse: %v", err)
		}
		if out.String() != "{}\n" {
			t.Fatalf("expected {}\n from Claude PreToolUse, got %q", out.String())
		}

		clFail, _ := json.Marshal(map[string]any{
			"session_id":      "claude-audit-on",
			"cwd":             root,
			"hook_event_name": "PostToolUseFailure",
			"tool_use_id":     "cl-call-2",
			"tool_name":       "Edit",
			"error":           "user denied write",
		})
		out.Reset()
		if err := hooks.Handle(ctx, "PostToolUseFailure", bytes.NewReader(clFail), &out, factory); err != nil {
			t.Fatalf("Claude PostToolUseFailure: %v", err)
		}
		if out.String() != "{}\n" {
			t.Fatalf("expected {}\n from Claude PostToolUseFailure, got %q", out.String())
		}

		audits2, err := st.ListPermissionAudits(ctx, store.PermissionAuditFilter{ToolCallID: "cl-call-2"})
		if err != nil || len(audits2) != 1 {
			t.Fatalf("ListPermissionAudits after PostToolUseFailure: err=%v len=%d", err, len(audits2))
		}
		if audits2[0].Decision != "denied" || !strings.Contains(audits2[0].Reason, "user denied write") {
			t.Fatalf("expected decision=denied with reason, got %+v", audits2[0])
		}

		// 3. PostToolUse with error payload resolves to denied
		agPreErr, _ := json.Marshal(map[string]any{
			"conversationId": "conv-audit-on",
			"cwd":            root,
			"hookEventName":  "PreToolUse",
			"toolCall": map[string]any{
				"id":   "ag-call-3",
				"name": "write_to_file",
				"args": map[string]any{"TargetFile": "foo.go"},
			},
		})
		out.Reset()
		if err := hooks.Handle(ctx, "PreToolUse", bytes.NewReader(agPreErr), &out, factory); err != nil {
			t.Fatalf("AG PreToolUse 3: %v", err)
		}

		agPostErr, _ := json.Marshal(map[string]any{
			"conversationId": "conv-audit-on",
			"cwd":            root,
			"hookEventName":  "PostToolUse",
			"toolCall": map[string]any{
				"id":   "ag-call-3",
				"name": "write_to_file",
			},
			"error": map[string]any{"message": "blocked by policy"},
		})
		out.Reset()
		if err := hooks.Handle(ctx, "PostToolUse", bytes.NewReader(agPostErr), &out, factory); err != nil {
			t.Fatalf("AG PostToolUse with error: %v", err)
		}

		audits3, err := st.ListPermissionAudits(ctx, store.PermissionAuditFilter{ToolCallID: "ag-call-3"})
		if err != nil || len(audits3) != 1 {
			t.Fatalf("ListPermissionAudits for ag-call-3: err=%v len=%d", err, len(audits3))
		}
		if audits3[0].Decision != "denied" || !strings.Contains(audits3[0].Reason, "blocked by policy") {
			t.Fatalf("expected decision=denied with reason, got %+v", audits3[0])
		}
	})
}
