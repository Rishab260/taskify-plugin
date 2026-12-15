package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/db"
	"github.com/rishab/taskify/internal/store"
)

func openTestStore(t *testing.T, syncMode string) (*store.Store, *db.DB, string) {
	t.Helper()
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	if syncMode != "" {
		cfg := config.DefaultConfig()
		cfg.SyncMode = syncMode
		if err := config.SaveConfig(root, cfg); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
	}

	paths := config.Paths(root)
	database, err := db.Open(paths.DB)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = database.Close()
	})

	return store.New(database, root), database, root
}

func ptrString(s string) *string { return &s }
func ptrBool(b bool) *bool       { return &b }

func TestPlanAndTodoCRUDAndActivityLog(t *testing.T) {
	st, _, _ := openTestStore(t, "soft")
	ctx := context.Background()

	// Create and upsert sessions.
	ses, err := st.UpsertSession(ctx, store.UpsertSessionInput{
		Host:              "antigravity",
		AgentRole:         "coordinator",
		ExternalSessionID: "conv-123",
	})
	if err != nil {
		t.Fatalf("UpsertSession create: %v", err)
	}
	if !strings.HasPrefix(ses.ID, "ses_") || ses.Status != "active" {
		t.Fatalf("unexpected created session: %+v", ses)
	}

	// Re-upserting with same (host, external_session_id) must reuse the session ID.
	sesAgain, err := st.UpsertSession(ctx, store.UpsertSessionInput{
		Host:              "antigravity",
		AgentRole:         "coordinator",
		ExternalSessionID: "conv-123",
	})
	if err != nil {
		t.Fatalf("UpsertSession reuse: %v", err)
	}
	if sesAgain.ID != ses.ID {
		t.Fatalf("expected reused session ID %q, got %q", ses.ID, sesAgain.ID)
	}

	if err := st.TouchSession(ctx, ses.ID); err != nil {
		t.Fatalf("TouchSession: %v", err)
	}
	if err := st.TouchSession(ctx, "ses_nonexistent"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing session touch, got %v", err)
	}

	ses2, err := st.CreateSession(ctx, store.CreateSessionInput{
		Host:      "cli",
		AgentRole: "human",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	sessions, err := st.ListSessions(ctx, store.SessionFilter{Status: "active"})
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("expected 2 active sessions, got %d", len(sessions))
	}

	// Plan CRUD.
	plan, err := st.CreatePlan(ctx, store.CreatePlanInput{
		Title:              "Build Domain Store",
		Description:        "Implement DuckDB persistence",
		Goal:               "All store operations safe and audited",
		AcceptanceCriteria: "go test -race passes",
		Status:             "active",
		Priority:           "high",
		OwnerSessionID:     ses.ID,
	})
	if err != nil {
		t.Fatalf("CreatePlan: %v", err)
	}
	if !strings.HasPrefix(plan.ID, "pln_") || plan.Status != "active" || plan.Priority != "high" {
		t.Fatalf("unexpected plan: %+v", plan)
	}

	gotPlan, err := st.GetPlan(ctx, plan.ID)
	if err != nil {
		t.Fatalf("GetPlan: %v", err)
	}
	if gotPlan.Title != "Build Domain Store" {
		t.Fatalf("unexpected GetPlan title: %q", gotPlan.Title)
	}
	if _, err := st.GetPlan(ctx, "pln_missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing plan, got %v", err)
	}

	updPlanRes, err := st.UpdatePlan(ctx, store.UpdatePlanInput{
		ID:        plan.ID,
		Title:     ptrString("Build DuckDB Domain Store"),
		SessionID: ses.ID,
	})
	if err != nil {
		t.Fatalf("UpdatePlan: %v", err)
	}
	if updPlanRes.Plan.Title != "Build DuckDB Domain Store" {
		t.Fatalf("expected updated plan title, got %q", updPlanRes.Plan.Title)
	}

	plans, err := st.ListPlans(ctx, store.PlanFilter{Status: "active"})
	if err != nil {
		t.Fatalf("ListPlans: %v", err)
	}
	if len(plans) != 1 || plans[0].ID != plan.ID {
		t.Fatalf("unexpected ListPlans: %+v", plans)
	}

	// Todo & subtask CRUD.
	parentTodo, err := st.CreateTodo(ctx, store.CreateTodoInput{
		PlanID:               plan.ID,
		Title:                "Implement store package",
		Description:          "Core store methods",
		VerificationCriteria: "Unit tests green",
		Priority:             "high",
		SortOrder:            1,
		SessionID:            ses.ID,
	})
	if err != nil {
		t.Fatalf("CreateTodo parent: %v", err)
	}
	if !strings.HasPrefix(parentTodo.ID, "tod_") || parentTodo.Status != "pending" {
		t.Fatalf("unexpected parent todo: %+v", parentTodo)
	}

	subTodo, err := st.CreateTodo(ctx, store.CreateTodoInput{
		PlanID:    plan.ID,
		ParentID:  parentTodo.ID,
		Title:     "Write SQL guard",
		SortOrder: 2,
		SessionID: ses.ID,
	})
	if err != nil {
		t.Fatalf("CreateTodo subtask: %v", err)
	}

	gotTodo, err := st.GetTodo(ctx, subTodo.ID)
	if err != nil {
		t.Fatalf("GetTodo: %v", err)
	}
	if gotTodo.ParentID != parentTodo.ID || gotTodo.PlanID != plan.ID {
		t.Fatalf("unexpected GetTodo: %+v", gotTodo)
	}
	if _, err := st.GetTodo(ctx, "tod_missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing todo, got %v", err)
	}
	if _, err := st.UpdatePlan(ctx, store.UpdatePlanInput{ID: "pln_missing", Title: ptrString("x")}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for UpdatePlan missing, got %v", err)
	}
	if _, err := st.UpdateTodo(ctx, store.UpdateTodoInput{ID: "tod_missing", Title: ptrString("x")}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for UpdateTodo missing, got %v", err)
	}
	if _, err := st.ReleaseTodo(ctx, store.ReleaseTodoInput{TodoID: "tod_missing"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for ReleaseTodo missing, got %v", err)
	}
	if err := st.EndSession(ctx, "ses_missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for EndSession missing, got %v", err)
	}
	if _, err := st.ResolveDecision(ctx, store.ResolveDecisionInput{ID: "dec_missing", Resolution: "x"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for ResolveDecision missing, got %v", err)
	}
	if _, err := st.CreateTodo(ctx, store.CreateTodoInput{PlanID: "pln_missing", Title: "orphan"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for nonexistent plan_id, got %v", err)
	}
	if _, err := st.UpdateTodo(ctx, store.UpdateTodoInput{ID: parentTodo.ID, ParentID: ptrString(subTodo.ID)}); !errors.Is(err, store.ErrDependencyCycle) {
		t.Fatalf("expected ErrDependencyCycle reparenting parent under subtask, got %v", err)
	}

	updTodoRes, err := st.UpdateTodo(ctx, store.UpdateTodoInput{
		ID:        subTodo.ID,
		Status:    ptrString("completed"),
		SessionID: ses.ID,
	})
	if err != nil {
		t.Fatalf("UpdateTodo: %v", err)
	}
	if updTodoRes.Todo.Status != "completed" || updTodoRes.Todo.CompletedAt == nil {
		t.Fatalf("expected completed todo with CompletedAt, got %+v", updTodoRes.Todo)
	}

	todos, err := st.ListTodos(ctx, store.TodoFilter{PlanID: plan.ID})
	if err != nil {
		t.Fatalf("ListTodos: %v", err)
	}
	if len(todos) != 2 {
		t.Fatalf("expected 2 todos, got %d", len(todos))
	}

	// Report CRUD.
	rep, err := st.CreateReport(ctx, store.CreateReportInput{
		PlanID:     plan.ID,
		TodoID:     subTodo.ID,
		SessionID:  ses.ID,
		ReportType: "verification",
		Title:      "SQL Guard verified",
		Summary:    "Tested read-only SQL enforcement",
		DetailsMD:  "- Tested SELECT\n- Tested DROP",
		Outcome:    "passed",
	})
	if err != nil {
		t.Fatalf("CreateReport: %v", err)
	}
	if !strings.HasPrefix(rep.ID, "rep_") {
		t.Fatalf("unexpected report ID: %q", rep.ID)
	}
	reports, err := st.ListReports(ctx, store.ReportFilter{PlanID: plan.ID, ReportType: "verification"})
	if err != nil {
		t.Fatalf("ListReports: %v", err)
	}
	if len(reports) != 1 || reports[0].ID != rep.ID {
		t.Fatalf("unexpected ListReports: %+v", reports)
	}

	// Decision CRUD + Resolve.
	dec, err := st.CreateDecision(ctx, store.CreateDecisionInput{
		PlanID:    plan.ID,
		TodoID:    parentTodo.ID,
		SessionID: ses.ID,
		Kind:      "open_question",
		Title:     "Should EndSession release active claims?",
		Body:      "Need to avoid orphaned locks",
	})
	if err != nil {
		t.Fatalf("CreateDecision: %v", err)
	}
	if !strings.HasPrefix(dec.ID, "dec_") || dec.Status != "open" {
		t.Fatalf("unexpected decision: %+v", dec)
	}
	resolvedDec, err := st.ResolveDecision(ctx, store.ResolveDecisionInput{
		ID:         dec.ID,
		Resolution: "Yes, EndSession releases non-terminal claims",
		SessionID:  ses2.ID,
	})
	if err != nil {
		t.Fatalf("ResolveDecision: %v", err)
	}
	if resolvedDec.Status != "resolved" || resolvedDec.ResolvedAt == nil || resolvedDec.Resolution == "" {
		t.Fatalf("unexpected resolved decision: %+v", resolvedDec)
	}
	decs, err := st.ListDecisions(ctx, store.DecisionFilter{PlanID: plan.ID, Status: "resolved"})
	if err != nil {
		t.Fatalf("ListDecisions: %v", err)
	}
	if len(decs) != 1 || decs[0].ID != dec.ID {
		t.Fatalf("unexpected ListDecisions: %+v", decs)
	}

	// Artifact CRUD.
	art, err := st.AttachArtifact(ctx, store.AttachArtifactInput{
		PlanID:       plan.ID,
		TodoID:       subTodo.ID,
		ReportID:     rep.ID,
		ArtifactType: "file",
		PathOrURI:    "internal/store/sql.go",
		Description:  "SQL guard implementation",
		MetadataJSON: `{"lines":120}`,
		SessionID:    ses.ID,
	})
	if err != nil {
		t.Fatalf("AttachArtifact: %v", err)
	}
	if !strings.HasPrefix(art.ID, "art_") {
		t.Fatalf("unexpected artifact ID: %q", art.ID)
	}
	arts, err := st.ListArtifacts(ctx, store.ArtifactFilter{ReportID: rep.ID})
	if err != nil {
		t.Fatalf("ListArtifacts: %v", err)
	}
	if len(arts) != 1 || arts[0].ID != art.ID {
		t.Fatalf("unexpected ListArtifacts: %+v", arts)
	}

	// Activity log verification for every entity type mutated above.
	activities, err := st.ListActivity(ctx, store.ActivityFilter{})
	if err != nil {
		t.Fatalf("ListActivity: %v", err)
	}
	seenEntities := make(map[string]bool)
	for _, a := range activities {
		if !strings.HasPrefix(a.ID, "act_") {
			t.Fatalf("unexpected activity ID: %q", a.ID)
		}
		if a.Actor == "" || a.DiffJSON == "" || a.CreatedAt.IsZero() {
			t.Fatalf("incomplete activity log row: %+v", a)
		}
		var js any
		if err := json.Unmarshal([]byte(a.DiffJSON), &js); err != nil {
			t.Fatalf("invalid diff_json %q: %v", a.DiffJSON, err)
		}
		seenEntities[a.EntityType+":"+a.EntityID+":"+a.Action] = true
	}

	requiredLogs := []string{
		"session:" + ses.ID + ":created",
		"plan:" + plan.ID + ":created",
		"plan:" + plan.ID + ":updated",
		"todo:" + parentTodo.ID + ":created",
		"todo:" + subTodo.ID + ":created",
		"todo:" + subTodo.ID + ":completed",
		"report:" + rep.ID + ":created",
		"decision:" + dec.ID + ":created",
		"artifact:" + art.ID + ":created",
	}
	for _, key := range requiredLogs {
		if !seenEntities[key] {
			t.Fatalf("missing activity log entry %q; got %v", key, seenEntities)
		}
	}
}

func TestConcurrentClaimTodoAndExpiry(t *testing.T) {
	st, database, _ := openTestStore(t, "soft")
	ctx := context.Background()

	plan, err := st.CreatePlan(ctx, store.CreatePlanInput{Title: "Concurrency Plan"})
	if err != nil {
		t.Fatalf("CreatePlan: %v", err)
	}
	todo, err := st.CreateTodo(ctx, store.CreateTodoInput{
		PlanID: plan.ID,
		Title:  "Contested Task",
	})
	if err != nil {
		t.Fatalf("CreateTodo: %v", err)
	}

	const workers = 8
	sessionIDs := make([]string, workers)
	for i := 0; i < workers; i++ {
		ses, err := st.CreateSession(ctx, store.CreateSessionInput{
			Host:      "antigravity",
			AgentRole: fmt.Sprintf("worker-%d", i),
		})
		if err != nil {
			t.Fatalf("CreateSession %d: %v", i, err)
		}
		sessionIDs[i] = ses.ID
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make([]error, workers)
	claimed := make([]*store.Todo, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			claimed[idx], errs[idx] = st.ClaimTodo(ctx, store.ClaimTodoInput{
				TodoID:    todo.ID,
				SessionID: sessionIDs[idx],
			})
		}(i)
	}
	close(start)
	wg.Wait()

	var successCount, alreadyClaimedCount int
	var winnerSession string
	for i := 0; i < workers; i++ {
		if errs[i] == nil {
			successCount++
			winnerSession = sessionIDs[i]
			if claimed[i].Status != "in_progress" || claimed[i].ClaimedBySessionID != winnerSession {
				t.Fatalf("winner returned unexpected todo state: %+v", claimed[i])
			}
			if claimed[i].ClaimedAt == nil || claimed[i].ClaimExpiresAt == nil {
				t.Fatalf("expected ClaimedAt and ClaimExpiresAt set, got %+v", claimed[i])
			}
		} else if errors.Is(errs[i], store.ErrAlreadyClaimed) {
			alreadyClaimedCount++
		} else {
			t.Fatalf("worker %d unexpected error: %v", i, errs[i])
		}
	}

	if successCount != 1 || alreadyClaimedCount != workers-1 {
		t.Fatalf("expected 1 success and %d ErrAlreadyClaimed; got %d success and %d alreadyClaimed",
			workers-1, successCount, alreadyClaimedCount)
	}

	// Expire the claim by setting claim_expires_at in the past.
	past := time.Now().UTC().Add(-10 * time.Minute)
	if _, err := database.SQL().ExecContext(ctx, `UPDATE todos SET claim_expires_at = ? WHERE id = ?`, past, todo.ID); err != nil {
		t.Fatalf("force expired claim_expires_at: %v", err)
	}

	released, err := st.ExpireStaleClaims(ctx)
	if err != nil {
		t.Fatalf("ExpireStaleClaims: %v", err)
	}
	if released != 1 {
		t.Fatalf("expected 1 stale claim released, got %d", released)
	}

	afterExpiry, err := st.GetTodo(ctx, todo.ID)
	if err != nil {
		t.Fatalf("GetTodo after expiry: %v", err)
	}
	if afterExpiry.Status != "pending" || afterExpiry.ClaimedBySessionID != "" || afterExpiry.ClaimExpiresAt != nil {
		t.Fatalf("expected unclaimed pending todo after expiry, got %+v", afterExpiry)
	}

	// Another session can now claim the todo.
	otherSession := sessionIDs[0]
	if otherSession == winnerSession {
		otherSession = sessionIDs[1]
	}
	reclaimed, err := st.ClaimTodo(ctx, store.ClaimTodoInput{
		TodoID:     todo.ID,
		SessionID:  otherSession,
		TTLMinutes: 15,
	})
	if err != nil {
		t.Fatalf("ClaimTodo after expiry: %v", err)
	}
	if reclaimed.ClaimedBySessionID != otherSession || reclaimed.Status != "in_progress" {
		t.Fatalf("unexpected reclaimed todo: %+v", reclaimed)
	}

	// EndSession must mark session ended and release its active non-terminal claims.
	if err := st.EndSession(ctx, otherSession); err != nil {
		t.Fatalf("EndSession: %v", err)
	}
	afterEnd, err := st.GetTodo(ctx, todo.ID)
	if err != nil {
		t.Fatalf("GetTodo after EndSession: %v", err)
	}
	if afterEnd.Status != "pending" || afterEnd.ClaimedBySessionID != "" {
		t.Fatalf("expected EndSession to release claim and revert status to pending, got %+v", afterEnd)
	}

	// Explicit ReleaseTodo also clears claims.
	if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: todo.ID, SessionID: winnerSession}); err != nil {
		t.Fatalf("reclaim before ReleaseTodo: %v", err)
	}
	releasedTodo, err := st.ReleaseTodo(ctx, store.ReleaseTodoInput{TodoID: todo.ID, SessionID: winnerSession})
	if err != nil {
		t.Fatalf("ReleaseTodo: %v", err)
	}
	if releasedTodo.Status != "pending" || releasedTodo.ClaimedBySessionID != "" {
		t.Fatalf("expected ReleaseTodo to clear claim, got %+v", releasedTodo)
	}

	// Completed claimed todos must not be cleared or reverted by ExpireStaleClaims or EndSession.
	doneTodo, err := st.CreateTodo(ctx, store.CreateTodoInput{PlanID: plan.ID, Title: "Finished Task"})
	if err != nil {
		t.Fatalf("CreateTodo doneTodo: %v", err)
	}
	if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: doneTodo.ID, SessionID: winnerSession}); err != nil {
		t.Fatalf("ClaimTodo doneTodo: %v", err)
	}
	if _, err := st.UpdateTodo(ctx, store.UpdateTodoInput{ID: doneTodo.ID, Status: ptrString("completed"), SessionID: winnerSession}); err != nil {
		t.Fatalf("complete doneTodo: %v", err)
	}
	if _, err := database.SQL().ExecContext(ctx, `UPDATE todos SET claim_expires_at = ? WHERE id = ?`, past, doneTodo.ID); err != nil {
		t.Fatalf("set past claim_expires_at on completed todo: %v", err)
	}
	expCount, err := st.ExpireStaleClaims(ctx)
	if err != nil {
		t.Fatalf("ExpireStaleClaims after completion: %v", err)
	}
	if expCount != 0 {
		t.Fatalf("expected 0 expired claims on completed todo, got %d", expCount)
	}
	if err := st.EndSession(ctx, winnerSession); err != nil {
		t.Fatalf("EndSession winnerSession: %v", err)
	}
	gotDone, err := st.GetTodo(ctx, doneTodo.ID)
	if err != nil {
		t.Fatalf("GetTodo doneTodo: %v", err)
	}
	if gotDone.Status != "completed" || gotDone.ClaimedBySessionID != winnerSession {
		t.Fatalf("expected completed todo to retain status and claimant, got %+v", gotDone)
	}
}

func TestTodoDependenciesAndCycleDetection(t *testing.T) {
	st, _, _ := openTestStore(t, "soft")
	ctx := context.Background()

	plan, err := st.CreatePlan(ctx, store.CreatePlanInput{Title: "Dependency Graph"})
	if err != nil {
		t.Fatalf("CreatePlan: %v", err)
	}

	a, err := st.CreateTodo(ctx, store.CreateTodoInput{PlanID: plan.ID, Title: "Todo A", SortOrder: 1})
	if err != nil {
		t.Fatalf("CreateTodo A: %v", err)
	}
	b, err := st.CreateTodo(ctx, store.CreateTodoInput{PlanID: plan.ID, Title: "Todo B", SortOrder: 2})
	if err != nil {
		t.Fatalf("CreateTodo B: %v", err)
	}
	c, err := st.CreateTodo(ctx, store.CreateTodoInput{PlanID: plan.ID, Title: "Todo C", SortOrder: 3})
	if err != nil {
		t.Fatalf("CreateTodo C: %v", err)
	}

	// Self-dependency must be rejected.
	if err := st.AddDependency(ctx, store.AddDependencyInput{TodoID: a.ID, DependsOnTodoID: a.ID}); !errors.Is(err, store.ErrDependencyCycle) {
		t.Fatalf("expected ErrDependencyCycle for self-dependency, got %v", err)
	}

	// A depends on B; B depends on C.
	if err := st.AddDependency(ctx, store.AddDependencyInput{TodoID: a.ID, DependsOnTodoID: b.ID}); err != nil {
		t.Fatalf("AddDependency A->B: %v", err)
	}
	if err := st.AddDependency(ctx, store.AddDependencyInput{TodoID: b.ID, DependsOnTodoID: c.ID}); err != nil {
		t.Fatalf("AddDependency B->C: %v", err)
	}

	// C depends on A creates cycle C -> A -> B -> C.
	if err := st.AddDependency(ctx, store.AddDependencyInput{TodoID: c.ID, DependsOnTodoID: a.ID}); !errors.Is(err, store.ErrDependencyCycle) {
		t.Fatalf("expected ErrDependencyCycle for C->A, got %v", err)
	}

	// NextReadyTodos returns only C initially.
	ready, err := st.NextReadyTodos(ctx, plan.ID, 10)
	if err != nil {
		t.Fatalf("NextReadyTodos step 1: %v", err)
	}
	if len(ready) != 1 || ready[0].ID != c.ID {
		t.Fatalf("expected only C ready, got %+v", ready)
	}

	// Complete C -> only B becomes ready.
	if _, err := st.UpdateTodo(ctx, store.UpdateTodoInput{ID: c.ID, Status: ptrString("completed")}); err != nil {
		t.Fatalf("complete C: %v", err)
	}
	ready, err = st.NextReadyTodos(ctx, plan.ID, 10)
	if err != nil {
		t.Fatalf("NextReadyTodos step 2: %v", err)
	}
	if len(ready) != 1 || ready[0].ID != b.ID {
		t.Fatalf("expected only B ready after C completed, got %+v", ready)
	}

	// Complete B -> A becomes ready.
	if _, err := st.UpdateTodo(ctx, store.UpdateTodoInput{ID: b.ID, Status: ptrString("completed")}); err != nil {
		t.Fatalf("complete B: %v", err)
	}
	ready, err = st.NextReadyTodos(ctx, plan.ID, 10)
	if err != nil {
		t.Fatalf("NextReadyTodos step 3: %v", err)
	}
	if len(ready) != 1 || ready[0].ID != a.ID {
		t.Fatalf("expected only A ready after B completed, got %+v", ready)
	}
}

func TestNextReadyDependencyStatuses(t *testing.T) {
	ctx := context.Background()
	cases := map[string]bool{
		"completed":   true,
		"skipped":     true,
		"pending":     false,
		"in_progress": false,
		"blocked":     false,
		"failed":      false,
	}
	for depStatus, wantReady := range cases {
		t.Run(depStatus, func(t *testing.T) {
			st, _, _ := openTestStore(t, "soft")
			a, err := st.CreateTodo(ctx, store.CreateTodoInput{Title: "A", Status: depStatus})
			if err != nil {
				t.Fatalf("CreateTodo A: %v", err)
			}
			b, err := st.CreateTodo(ctx, store.CreateTodoInput{Title: "B"})
			if err != nil {
				t.Fatalf("CreateTodo B: %v", err)
			}
			if err := st.AddDependency(ctx, store.AddDependencyInput{TodoID: b.ID, DependsOnTodoID: a.ID}); err != nil {
				t.Fatalf("AddDependency: %v", err)
			}
			ready, err := st.NextReadyTodos(ctx, "", 100)
			if err != nil {
				t.Fatalf("NextReadyTodos: %v", err)
			}
			got := false
			for _, r := range ready {
				if r.ID == b.ID {
					got = true
				}
			}
			if got != wantReady {
				t.Fatalf("dependency %s: B ready = %v, want %v", depStatus, got, wantReady)
			}
		})
	}
}

func TestNextReadyPlanStatuses(t *testing.T) {
	ctx := context.Background()
	cases := map[string]bool{
		"draft":     true,
		"active":    true,
		"paused":    false,
		"completed": false,
		"cancelled": false,
		"archived":  false,
	}
	contains := func(todos []store.Todo, id string) bool {
		for _, td := range todos {
			if td.ID == id {
				return true
			}
		}
		return false
	}
	for planStatus, wantReady := range cases {
		t.Run(planStatus, func(t *testing.T) {
			st, _, _ := openTestStore(t, "soft")
			plan, err := st.CreatePlan(ctx, store.CreatePlanInput{Title: "P", Status: planStatus})
			if err != nil {
				t.Fatalf("CreatePlan: %v", err)
			}
			td, err := st.CreateTodo(ctx, store.CreateTodoInput{PlanID: plan.ID, Title: "T"})
			if err != nil {
				t.Fatalf("CreateTodo: %v", err)
			}
			for _, planID := range []string{"", plan.ID} {
				ready, err := st.NextReadyTodos(ctx, planID, 100)
				if err != nil {
					t.Fatalf("NextReadyTodos(%q): %v", planID, err)
				}
				if got := contains(ready, td.ID); got != wantReady {
					t.Fatalf("plan %s planID=%q: ready = %v, want %v", planStatus, planID, got, wantReady)
				}
			}
		})
	}

	t.Run("no plan", func(t *testing.T) {
		st, _, _ := openTestStore(t, "soft")
		td, err := st.CreateTodo(ctx, store.CreateTodoInput{Title: "T"})
		if err != nil {
			t.Fatalf("CreateTodo: %v", err)
		}
		ready, err := st.NextReadyTodos(ctx, "", 100)
		if err != nil {
			t.Fatalf("NextReadyTodos: %v", err)
		}
		if !contains(ready, td.ID) {
			t.Fatalf("todo without plan should be ready, got %+v", ready)
		}
	})
}

func TestSyncModeSoftVsStrict(t *testing.T) {
	ctx := context.Background()

	// 1. Soft mode: closing plan with open todo returns non-empty Warnings and succeeds.
	softStore, _, _ := openTestStore(t, "soft")
	softPlan, err := softStore.CreatePlan(ctx, store.CreatePlanInput{Title: "Soft Plan", Status: "active"})
	if err != nil {
		t.Fatalf("soft CreatePlan: %v", err)
	}
	softParent, err := softStore.CreateTodo(ctx, store.CreateTodoInput{PlanID: softPlan.ID, Title: "Parent"})
	if err != nil {
		t.Fatalf("soft CreateTodo parent: %v", err)
	}
	if _, err := softStore.CreateTodo(ctx, store.CreateTodoInput{PlanID: softPlan.ID, ParentID: softParent.ID, Title: "Open Subtask"}); err != nil {
		t.Fatalf("soft CreateTodo child: %v", err)
	}

	softTodoRes, err := softStore.UpdateTodo(ctx, store.UpdateTodoInput{ID: softParent.ID, Status: ptrString("completed")})
	if err != nil {
		t.Fatalf("soft close parent todo: %v", err)
	}
	if len(softTodoRes.Warnings) == 0 || softTodoRes.Todo.Status != "completed" {
		t.Fatalf("expected soft todo close to succeed with warnings, got %+v", softTodoRes)
	}

	softPlanRes, err := softStore.UpdatePlan(ctx, store.UpdatePlanInput{ID: softPlan.ID, Status: ptrString("completed")})
	if err != nil {
		t.Fatalf("soft close plan: %v", err)
	}
	if len(softPlanRes.Warnings) == 0 || softPlanRes.Plan.Status != "completed" {
		t.Fatalf("expected soft plan close to succeed with warnings, got %+v", softPlanRes)
	}

	// 2. Strict mode: rejects closing plan/parent with open children or missing completion report unless Force: true.
	strictStore, _, _ := openTestStore(t, "strict")
	ses, err := strictStore.CreateSession(ctx, store.CreateSessionInput{Host: "cli", AgentRole: "tester"})
	if err != nil {
		t.Fatalf("strict CreateSession: %v", err)
	}
	strictPlan, err := strictStore.CreatePlan(ctx, store.CreatePlanInput{Title: "Strict Plan", Status: "active", OwnerSessionID: ses.ID})
	if err != nil {
		t.Fatalf("strict CreatePlan: %v", err)
	}
	strictParent, err := strictStore.CreateTodo(ctx, store.CreateTodoInput{PlanID: strictPlan.ID, Title: "Strict Parent", SessionID: ses.ID})
	if err != nil {
		t.Fatalf("strict CreateTodo parent: %v", err)
	}
	strictChild, err := strictStore.CreateTodo(ctx, store.CreateTodoInput{PlanID: strictPlan.ID, ParentID: strictParent.ID, Title: "Strict Child", SessionID: ses.ID})
	if err != nil {
		t.Fatalf("strict CreateTodo child: %v", err)
	}

	// Closing parent todo with open subtask must fail with ErrSyncViolation.
	if _, err := strictStore.UpdateTodo(ctx, store.UpdateTodoInput{ID: strictParent.ID, Status: ptrString("completed"), SessionID: ses.ID}); !errors.Is(err, store.ErrSyncViolation) {
		t.Fatalf("expected ErrSyncViolation closing parent with open subtask, got %v", err)
	}

	// Force-closing parent todo with open subtask succeeds and logs forced override.
	forcedTodoRes, err := strictStore.UpdateTodo(ctx, store.UpdateTodoInput{
		ID:        strictParent.ID,
		Status:    ptrString("completed"),
		Force:     true,
		SessionID: ses.ID,
	})
	if err != nil {
		t.Fatalf("strict force close parent todo: %v", err)
	}
	if forcedTodoRes.Todo.Status != "completed" {
		t.Fatalf("expected forced parent todo completed, got %+v", forcedTodoRes.Todo)
	}

	// Closing plan with open child todo must fail with ErrSyncViolation.
	if _, err := strictStore.UpdatePlan(ctx, store.UpdatePlanInput{ID: strictPlan.ID, Status: ptrString("completed"), SessionID: ses.ID}); !errors.Is(err, store.ErrSyncViolation) {
		t.Fatalf("expected ErrSyncViolation closing plan with open child, got %v", err)
	}

	// Complete child todo; closing plan WITHOUT a completion report must STILL fail with ErrSyncViolation.
	if _, err := strictStore.UpdateTodo(ctx, store.UpdateTodoInput{ID: strictChild.ID, Status: ptrString("completed"), SessionID: ses.ID}); err != nil {
		t.Fatalf("complete strictChild: %v", err)
	}
	if _, err := strictStore.UpdatePlan(ctx, store.UpdatePlanInput{ID: strictPlan.ID, Status: ptrString("completed"), SessionID: ses.ID}); !errors.Is(err, store.ErrSyncViolation) {
		t.Fatalf("expected ErrSyncViolation closing plan without completion report, got %v", err)
	}

	// Force-closing plan without completion report succeeds and logs force in activity_logs.
	forcedPlanRes, err := strictStore.UpdatePlan(ctx, store.UpdatePlanInput{
		ID:        strictPlan.ID,
		Status:    ptrString("completed"),
		Force:     true,
		SessionID: ses.ID,
	})
	if err != nil {
		t.Fatalf("strict force close plan: %v", err)
	}
	if forcedPlanRes.Plan.Status != "completed" {
		t.Fatalf("expected forced plan completed, got %+v", forcedPlanRes.Plan)
	}

	acts, err := strictStore.ListActivity(ctx, store.ActivityFilter{EntityType: "plan", EntityID: strictPlan.ID})
	if err != nil {
		t.Fatalf("ListActivity forced plan: %v", err)
	}
	foundForce := false
	for _, a := range acts {
		if strings.Contains(a.DiffJSON, `"force":true`) {
			foundForce = true
			break
		}
	}
	if !foundForce {
		t.Fatalf("expected forced override recorded in activity_logs diff_json, got %+v", acts)
	}

	// Strict plan with all todos completed AND a completion report closes cleanly without Force.
	cleanPlan, err := strictStore.CreatePlan(ctx, store.CreatePlanInput{Title: "Clean Strict Plan", Status: "active"})
	if err != nil {
		t.Fatalf("create cleanPlan: %v", err)
	}
	cleanTodo, err := strictStore.CreateTodo(ctx, store.CreateTodoInput{PlanID: cleanPlan.ID, Title: "Done Task"})
	if err != nil {
		t.Fatalf("create cleanTodo: %v", err)
	}
	if _, err := strictStore.UpdateTodo(ctx, store.UpdateTodoInput{ID: cleanTodo.ID, Status: ptrString("completed")}); err != nil {
		t.Fatalf("complete cleanTodo: %v", err)
	}
	if _, err := strictStore.CreateReport(ctx, store.CreateReportInput{
		PlanID:     cleanPlan.ID,
		ReportType: "completion",
		Title:      "All done",
		Outcome:    "passed",
	}); err != nil {
		t.Fatalf("create completion report: %v", err)
	}
	cleanRes, err := strictStore.UpdatePlan(ctx, store.UpdatePlanInput{ID: cleanPlan.ID, Status: ptrString("completed")})
	if err != nil {
		t.Fatalf("close cleanPlan: %v", err)
	}
	if len(cleanRes.Warnings) != 0 || cleanRes.Plan.Status != "completed" {
		t.Fatalf("expected clean closure with 0 warnings, got %+v", cleanRes)
	}
}

func TestRulesFilteringAndPermissionAudits(t *testing.T) {
	st, _, _ := openTestStore(t, "soft")
	ctx := context.Background()

	// Insert project, path, tool, phase rules and a disabled rule.
	rProj, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:     "Always use Taskify",
		Content:  "Never create ad-hoc markdown todo files.",
		Scope:    "project",
		Priority: 100,
		Enabled:  ptrBool(true),
		Source:   "human",
	})
	if err != nil {
		t.Fatalf("UpsertRule project: %v", err)
	}
	rPathAPI, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:         "API validation",
		Content:      "Validate all JSON request bodies.",
		Scope:        "path",
		ScopePattern: "src/api/**",
		Priority:     50,
		Enabled:      ptrBool(true),
	})
	if err != nil {
		t.Fatalf("UpsertRule path api: %v", err)
	}
	rPathAPILow, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:         "API logging",
		Content:      "Log request IDs.",
		Scope:        "path",
		ScopePattern: "src/api/*.go",
		Priority:     10,
		Enabled:      ptrBool(true),
	})
	if err != nil {
		t.Fatalf("UpsertRule path api low: %v", err)
	}
	if _, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:         "Web CSS",
		Content:      "Use CSS variables.",
		Scope:        "path",
		ScopePattern: "web/**",
		Priority:     90,
		Enabled:      ptrBool(true),
	}); err != nil {
		t.Fatalf("UpsertRule path web: %v", err)
	}
	if _, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:         "Disabled API rule",
		Content:      "Old rule",
		Scope:        "path",
		ScopePattern: "src/api/**",
		Priority:     999,
		Enabled:      ptrBool(false),
	}); err != nil {
		t.Fatalf("UpsertRule disabled: %v", err)
	}
	rTool, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:         "Bash safety",
		Content:      "Never run destructive rm -rf.",
		Scope:        "tool",
		ScopePattern: "bash",
		Priority:     70,
		Enabled:      ptrBool(true),
	})
	if err != nil {
		t.Fatalf("UpsertRule tool: %v", err)
	}
	rPhase, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		Name:         "Testing race detector",
		Content:      "Always run go test -race.",
		Scope:        "phase",
		ScopePattern: "testing",
		Priority:     60,
		Enabled:      ptrBool(true),
	})
	if err != nil {
		t.Fatalf("UpsertRule phase: %v", err)
	}

	// Project scope filter.
	projRules, err := st.GetRules(ctx, store.RuleFilter{Scope: "project", Enabled: ptrBool(true)})
	if err != nil {
		t.Fatalf("GetRules project: %v", err)
	}
	if len(projRules) != 1 || projRules[0].ID != rProj.ID {
		t.Fatalf("unexpected project rules: %+v", projRules)
	}

	// Path glob matching + enabled filter + priority DESC ordering.
	apiRules, err := st.GetRules(ctx, store.RuleFilter{
		Scope:   "path",
		Path:    filepath.ToSlash("src/api/users.go"),
		Enabled: ptrBool(true),
	})
	if err != nil {
		t.Fatalf("GetRules path: %v", err)
	}
	if len(apiRules) != 2 || apiRules[0].ID != rPathAPI.ID || apiRules[1].ID != rPathAPILow.ID {
		t.Fatalf("expected [rPathAPI(50), rPathAPILow(10)], got %+v", apiRules)
	}

	// Nested path under src/api/** matches ** but not single-*.
	nestedRules, err := st.GetRules(ctx, store.RuleFilter{
		Path:    "src/api/v1/handlers/auth.go",
		Enabled: ptrBool(true),
	})
	if err != nil {
		t.Fatalf("GetRules nested path: %v", err)
	}
	if len(nestedRules) != 1 || nestedRules[0].ID != rPathAPI.ID {
		t.Fatalf("expected only src/api/** rule for nested path, got %+v", nestedRules)
	}

	// Tool and phase filters.
	toolRules, err := st.GetRules(ctx, store.RuleFilter{Tool: "bash", Enabled: ptrBool(true)})
	if err != nil {
		t.Fatalf("GetRules tool: %v", err)
	}
	if len(toolRules) != 1 || toolRules[0].ID != rTool.ID {
		t.Fatalf("unexpected tool rules: %+v", toolRules)
	}

	phaseRules, err := st.GetRules(ctx, store.RuleFilter{Phase: "testing", Enabled: ptrBool(true)})
	if err != nil {
		t.Fatalf("GetRules phase: %v", err)
	}
	if len(phaseRules) != 1 || phaseRules[0].ID != rPhase.ID {
		t.Fatalf("unexpected phase rules: %+v", phaseRules)
	}

	// UpsertRule updates existing rule by ID.
	updatedProj, err := st.UpsertRule(ctx, store.UpsertRuleInput{
		ID:       rProj.ID,
		Name:     rProj.Name,
		Content:  "Updated content",
		Scope:    "project",
		Priority: 200,
		Enabled:  ptrBool(false),
	})
	if err != nil {
		t.Fatalf("UpsertRule update: %v", err)
	}
	if updatedProj.ID != rProj.ID || updatedProj.Enabled || updatedProj.Priority != 200 {
		t.Fatalf("unexpected updated rule: %+v", updatedProj)
	}

	// Permission audit pending -> granted/denied correlation by tool_call_id.
	ses, err := st.CreateSession(ctx, store.CreateSessionInput{Host: "claude", AgentRole: "coder"})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	p1, err := st.RecordPermissionPending(ctx, store.RecordPermissionPendingInput{
		SessionID:     ses.ID,
		ToolCallID:    "call_001",
		ToolName:      "bash",
		ActionSummary: "run tests",
		Target:        "go test ./...",
	})
	if err != nil {
		t.Fatalf("RecordPermissionPending 1: %v", err)
	}
	if p1.Decision != "pending" || p1.CaptureSource != "hook" {
		t.Fatalf("unexpected pending audit: %+v", p1)
	}

	g1, err := st.ResolvePermission(ctx, store.ResolvePermissionInput{
		ToolCallID: "call_001",
		Decision:   "granted",
	})
	if err != nil {
		t.Fatalf("ResolvePermission granted: %v", err)
	}
	if g1.ID != p1.ID || g1.Decision != "granted" {
		t.Fatalf("unexpected resolved granted audit: %+v", g1)
	}

	p2, err := st.RecordPermissionPending(ctx, store.RecordPermissionPendingInput{
		SessionID:     ses.ID,
		ToolCallID:    "call_002",
		ToolName:      "bash",
		ActionSummary: "delete files",
		Target:        "rm -rf /tmp/x",
	})
	if err != nil {
		t.Fatalf("RecordPermissionPending 2: %v", err)
	}
	d2, err := st.ResolvePermission(ctx, store.ResolvePermissionInput{
		ToolCallID: "call_002",
		Decision:   "denied",
		Reason:     "User rejected dangerous command",
	})
	if err != nil {
		t.Fatalf("ResolvePermission denied: %v", err)
	}
	if d2.ID != p2.ID || d2.Decision != "denied" || d2.Reason != "User rejected dangerous command" {
		t.Fatalf("unexpected resolved denied audit: %+v", d2)
	}

	if _, err := st.LogPermissionAudit(ctx, store.LogPermissionAuditInput{
		SessionID:     ses.ID,
		ToolName:      "write_file",
		ActionSummary: "write config",
		Target:        "config.json",
		Decision:      "auto_approved",
		CaptureSource: "mcp_tool",
	}); err != nil {
		t.Fatalf("LogPermissionAudit: %v", err)
	}

	audits, err := st.ListPermissionAudits(ctx, store.PermissionAuditFilter{SessionID: ses.ID})
	if err != nil {
		t.Fatalf("ListPermissionAudits: %v", err)
	}
	if len(audits) != 3 {
		t.Fatalf("expected 3 permission audits, got %d", len(audits))
	}
}

func TestQuerySQLReadOnlyGuard(t *testing.T) {
	st, _, _ := openTestStore(t, "soft")
	ctx := context.Background()

	p, err := st.CreatePlan(ctx, store.CreatePlanInput{Title: "Query Plan"})
	if err != nil {
		t.Fatalf("CreatePlan: %v", err)
	}

	// Valid read-only queries.
	res, err := st.QuerySQL(ctx, "SELECT id, title FROM plans;", true)
	if err != nil {
		t.Fatalf("QuerySQL SELECT: %v", err)
	}
	if len(res.Columns) != 2 || res.Columns[0] != "id" || res.Columns[1] != "title" {
		t.Fatalf("unexpected columns: %v", res.Columns)
	}
	if res.RowCount != 1 || len(res.Rows) != 1 || res.Rows[0][0] != p.ID || res.Rows[0][1] != "Query Plan" {
		t.Fatalf("unexpected rows: %+v", res)
	}

	// Comments, dollar-quoting, escape string literals, and semicolons inside string literals must be allowed.
	for _, allowed := range []string{
		"/* leading comment */\n-- another comment\nSELECT ';' AS semi, 'DROP TABLE plans' AS txt",
		"SELECT $q$DROP TABLE plans;$q$ AS dollar_txt, count(*) AS cnt FROM plans",
		`SELECT E'hello\nworld' AS esc_txt`,
		`SELECT E'hello\\nworld' AS esc_backslash`,
		`SELECT e'it\'s ''fine'' \\ ok; DROP TABLE plans' AS esc_lower`,
		"WITH q AS (SELECT id, title FROM plans) SELECT * FROM q",
		"DESCRIBE plans",
		"SHOW TABLES",
		"PRAGMA table_info('plans')",
	} {
		out, err := st.QuerySQL(ctx, allowed, true)
		if err != nil {
			t.Fatalf("expected read-only query %q to succeed, got %v", allowed, err)
		}
		if _, err := json.Marshal(out); err != nil {
			t.Fatalf("json.Marshal SQLResult for %q: %v", allowed, err)
		}
	}

	// Forbidden statements and multi-statement writes must return ErrReadOnlyViolation.
	forbidden := []string{
		"DELETE FROM plans",
		"DROP TABLE plans",
		"INSERT INTO plans (id, title, created_at, updated_at) VALUES ('x', 'y', now(), now())",
		"UPDATE plans SET title = 'hacked'",
		"ALTER TABLE plans ADD COLUMN extra VARCHAR",
		"ATTACH '/tmp/other.db'",
		"COPY plans TO '/tmp/out.csv'",
		"CREATE TABLE rogue (id INTEGER)",
		"REPLACE INTO plans (id, title) VALUES ('x', 'y')",
		"MERGE INTO plans USING plans AS p2 ON plans.id = p2.id WHEN MATCHED THEN DELETE",
		"TRUNCATE TABLE plans",
		"CALL duckdb_tables()",
		"SELECT 1; DROP TABLE plans",
		"SELECT 1; SELECT 2",
		"/* sneaky */ DELETE FROM plans",
		"/* outer /* nested */ */ DELETE FROM plans",
		"-- sneaky\nDROP TABLE plans",
		"\u00a0DELETE FROM plans",
		"PRAGMA threads = 4",
		"WITH d AS (DELETE FROM plans RETURNING *) SELECT * FROM d",
		`SELECT E'\''; DROP TABLE plans; SELECT 1 -- '`,
		`SELECT e'\''; DROP TABLE plans; SELECT 1 -- '`,
		`SELECT E'\\\''; DROP TABLE plans; SELECT 1 -- '`,
		`SELECT e'unterminated\'`,
	}
	for _, q := range forbidden {
		if _, err := st.QuerySQL(ctx, q, true); !errors.Is(err, store.ErrReadOnlyViolation) {
			t.Fatalf("expected ErrReadOnlyViolation for %q, got %v", q, err)
		}
	}

	// readOnly == false allows writes.
	if _, err := st.QuerySQL(ctx, fmt.Sprintf("UPDATE plans SET title = 'Updated Title' WHERE id = '%s'", p.ID), false); err != nil {
		t.Fatalf("QuerySQL write with readOnly=false: %v", err)
	}
	updated, err := st.GetPlan(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetPlan after SQL update: %v", err)
	}
	if updated.Title != "Updated Title" {
		t.Fatalf("expected 'Updated Title', got %q", updated.Title)
	}
}

func TestQuerySQLReadOnlyEnforcedByEngine(t *testing.T) {
	st, _, _ := openTestStore(t, "soft")
	ctx := context.Background()

	if _, err := st.CreateTodo(ctx, store.CreateTodoInput{Title: "Seed"}); err != nil {
		t.Fatalf("CreateTodo: %v", err)
	}
	countTodos := func() any {
		t.Helper()
		res, err := st.QuerySQL(ctx, "SELECT count(*) FROM todos", true)
		if err != nil {
			t.Fatalf("count todos: %v", err)
		}
		return res.Rows[0][0]
	}
	before := countTodos()

	res, err := st.QuerySQL(ctx, "SELECT replace('abc','b','x')", true)
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if res.Rows[0][0] != "axc" {
		t.Fatalf("replace value = %v", res.Rows[0][0])
	}
	for _, q := range []string{
		"SELECT now() - INTERVAL 5 MINUTE",
		"SELECT json_extract(diff_json, '$.title') FROM activity_logs",
		"PRAGMA table_info('todos')",
	} {
		if _, err := st.QuerySQL(ctx, q, true); err != nil {
			t.Fatalf("expected %q to succeed: %v", q, err)
		}
	}

	for _, q := range []string{
		"PRAGMA create_fts_index('todos','id','title')",
		"PRAGMA enable_profiling",
		"SELECT * FROM read_text('/etc/passwd')",
	} {
		if _, err := st.QuerySQL(ctx, q, true); err == nil {
			t.Fatalf("expected %q to fail", q)
		}
	}

	for _, q := range []string{
		"WITH x AS (SELECT 1) DELETE FROM todos",
		"EXPLAIN ANALYZE DELETE FROM todos",
		"SELECT 1; COMMIT; DELETE FROM todos",
	} {
		if _, err := st.QuerySQL(ctx, q, true); !errors.Is(err, store.ErrReadOnlyViolation) {
			t.Fatalf("expected ErrReadOnlyViolation for %q, got %v", q, err)
		}
	}

	if after := countTodos(); after != before {
		t.Fatalf("todo count changed: %v -> %v", before, after)
	}
	if _, err := st.CreateTodo(ctx, store.CreateTodoInput{Title: "After"}); err != nil {
		t.Fatalf("CreateTodo after read-only queries: %v", err)
	}
	if _, err := st.QuerySQL(ctx, "UPDATE todos SET title = 'Seed2' WHERE title = 'Seed'", false); err != nil {
		t.Fatalf("write QuerySQL: %v", err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := st.QuerySQL(cancelled, "SELECT 1", true); err == nil {
		t.Fatal("expected error for cancelled context")
	}
	if _, err := st.CreateTodo(ctx, store.CreateTodoInput{Title: "After cancel"}); err != nil {
		t.Fatalf("CreateTodo after cancelled query: %v", err)
	}
}

func TestQuerySQLNormalizesValues(t *testing.T) {
	st, _, _ := openTestStore(t, "soft")
	ctx := context.Background()

	cases := []struct{ query, want string }{
		{"SELECT 1.50::DECIMAL(5,2)", `1.5`},
		{"SELECT '550e8400-e29b-41d4-a716-446655440000'::UUID", `"550e8400-e29b-41d4-a716-446655440000"`},
		{"SELECT 'nan'::DOUBLE", `"NaN"`},
		{"SELECT '-inf'::FLOAT", `"-Infinity"`},
		{"SELECT [1.5::DECIMAL(5,2)]", `[1.5]`},
		{"SELECT {'a': 'nan'::DOUBLE}", `{"a":"NaN"}`},
		{"SELECT MAP{1:'x'}", `{"1":"x"}`},
		{`SELECT '\x00\xFF'::BLOB`, `"\\x00ff"`},
		{"SELECT NULL", `null`},
	}
	for _, tc := range cases {
		res, err := st.QuerySQL(ctx, tc.query, true)
		if err != nil {
			t.Fatalf("%s: %v", tc.query, err)
		}
		if len(res.Rows) != 1 || len(res.Rows[0]) != 1 {
			t.Fatalf("%s: unexpected shape %v", tc.query, res.Rows)
		}
		got, err := json.Marshal(res.Rows[0][0])
		if err != nil {
			t.Fatalf("%s: marshal: %v", tc.query, err)
		}
		if string(got) != tc.want {
			t.Fatalf("%s: got %s, want %s", tc.query, got, tc.want)
		}
	}
}

func newClaimFixture(t *testing.T) (*store.Store, *db.DB, *store.Todo, []string) {
	t.Helper()
	st, database, _ := openTestStore(t, "soft")
	ctx := context.Background()
	plan, err := st.CreatePlan(ctx, store.CreatePlanInput{Title: "Claim Plan"})
	if err != nil {
		t.Fatalf("CreatePlan: %v", err)
	}
	todo, err := st.CreateTodo(ctx, store.CreateTodoInput{PlanID: plan.ID, Title: "Claim Task"})
	if err != nil {
		t.Fatalf("CreateTodo: %v", err)
	}
	var sessions []string
	for i := 0; i < 2; i++ {
		ses, err := st.CreateSession(ctx, store.CreateSessionInput{Host: "cli", AgentRole: fmt.Sprintf("w%d", i)})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		sessions = append(sessions, ses.ID)
	}
	return st, database, todo, sessions
}

func setClaimExpiry(t *testing.T, database *db.DB, todoID string, at any) {
	t.Helper()
	if _, err := database.SQL().ExecContext(context.Background(), `UPDATE todos SET claim_expires_at = ? WHERE id = ?`, at, todoID); err != nil {
		t.Fatalf("set claim_expires_at: %v", err)
	}
}

func assertExpiresIn(t *testing.T, got *time.Time, want time.Duration) {
	t.Helper()
	if got == nil {
		t.Fatalf("expected claim expiry about %v from now, got nil", want)
	}
	if d := time.Until(*got) - want; d < -2*time.Minute || d > 2*time.Minute {
		t.Fatalf("expected claim expiry about %v from now, got %v (off by %v)", want, *got, d)
	}
}

func readyContains(t *testing.T, st *store.Store, id string) bool {
	t.Helper()
	ready, err := st.NextReadyTodos(context.Background(), "", 100)
	if err != nil {
		t.Fatalf("NextReadyTodos: %v", err)
	}
	for _, r := range ready {
		if r.ID == id {
			return true
		}
	}
	return false
}

func TestClaimRenewedByHolder(t *testing.T) {
	st, _, todo, ses := newClaimFixture(t)
	ctx := context.Background()

	first, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: todo.ID, SessionID: ses[0], TTLMinutes: 5})
	if err != nil {
		t.Fatalf("ClaimTodo: %v", err)
	}
	assertExpiresIn(t, first.ClaimExpiresAt, 5*time.Minute)

	renewed, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: todo.ID, SessionID: ses[0], TTLMinutes: 60})
	if err != nil {
		t.Fatalf("renew ClaimTodo: %v", err)
	}
	assertExpiresIn(t, renewed.ClaimExpiresAt, 60*time.Minute)
	if renewed.ClaimedAt == nil || !renewed.ClaimedAt.Truncate(time.Microsecond).Equal(first.ClaimedAt.Truncate(time.Microsecond)) {
		t.Fatalf("expected ClaimedAt unchanged, first=%v renewed=%v", first.ClaimedAt, renewed.ClaimedAt)
	}

	got, err := st.GetTodo(ctx, todo.ID)
	if err != nil {
		t.Fatalf("GetTodo: %v", err)
	}
	assertExpiresIn(t, got.ClaimExpiresAt, 60*time.Minute)
	if got.ClaimedAt == nil || !got.ClaimedAt.Truncate(time.Microsecond).Equal(first.ClaimedAt.Truncate(time.Microsecond)) {
		t.Fatalf("expected stored ClaimedAt unchanged, first=%v got=%v", first.ClaimedAt, got.ClaimedAt)
	}

	if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: todo.ID, SessionID: ses[1]}); !errors.Is(err, store.ErrAlreadyClaimed) {
		t.Fatalf("expected ErrAlreadyClaimed for other session, got %v", err)
	}
}

func TestUpdateByHolderRenewsClaim(t *testing.T) {
	st, database, todo, ses := newClaimFixture(t)
	ctx := context.Background()

	if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: todo.ID, SessionID: ses[0], TTLMinutes: 5}); err != nil {
		t.Fatalf("ClaimTodo: %v", err)
	}
	setClaimExpiry(t, database, todo.ID, time.Now().UTC().Add(time.Minute))

	// Another session and an anonymous update leave the expiry alone.
	for _, sid := range []string{ses[1], ""} {
		res, err := st.UpdateTodo(ctx, store.UpdateTodoInput{ID: todo.ID, Description: ptrString("by " + sid), SessionID: sid})
		if err != nil {
			t.Fatalf("UpdateTodo by %q: %v", sid, err)
		}
		assertExpiresIn(t, res.Todo.ClaimExpiresAt, time.Minute)
		got, err := st.GetTodo(ctx, todo.ID)
		if err != nil {
			t.Fatalf("GetTodo: %v", err)
		}
		assertExpiresIn(t, got.ClaimExpiresAt, time.Minute)
	}

	res, err := st.UpdateTodo(ctx, store.UpdateTodoInput{ID: todo.ID, Description: ptrString("by holder"), SessionID: ses[0]})
	if err != nil {
		t.Fatalf("UpdateTodo by holder: %v", err)
	}
	assertExpiresIn(t, res.Todo.ClaimExpiresAt, 30*time.Minute)
	got, err := st.GetTodo(ctx, todo.ID)
	if err != nil {
		t.Fatalf("GetTodo: %v", err)
	}
	assertExpiresIn(t, got.ClaimExpiresAt, 30*time.Minute)

	// A longer lease is never shortened.
	setClaimExpiry(t, database, todo.ID, time.Now().UTC().Add(120*time.Minute))
	if _, err := st.UpdateTodo(ctx, store.UpdateTodoInput{ID: todo.ID, Description: ptrString("again"), SessionID: ses[0]}); err != nil {
		t.Fatalf("UpdateTodo long lease: %v", err)
	}
	got, err = st.GetTodo(ctx, todo.ID)
	if err != nil {
		t.Fatalf("GetTodo: %v", err)
	}
	assertExpiresIn(t, got.ClaimExpiresAt, 120*time.Minute)
}

func TestReopenClearsClaim(t *testing.T) {
	for _, terminal := range []string{"completed", "skipped", "failed"} {
		t.Run(terminal, func(t *testing.T) {
			st, _, todo, ses := newClaimFixture(t)
			ctx := context.Background()

			if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: todo.ID, SessionID: ses[0]}); err != nil {
				t.Fatalf("ClaimTodo: %v", err)
			}
			if _, err := st.UpdateTodo(ctx, store.UpdateTodoInput{ID: todo.ID, Status: ptrString(terminal), SessionID: ses[0]}); err != nil {
				t.Fatalf("finish: %v", err)
			}
			res, err := st.UpdateTodo(ctx, store.UpdateTodoInput{ID: todo.ID, Status: ptrString("pending"), SessionID: ses[0]})
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			if res.Todo.ClaimedBySessionID != "" || res.Todo.ClaimedAt != nil || res.Todo.ClaimExpiresAt != nil {
				t.Fatalf("expected claim cleared in result, got %+v", res.Todo)
			}
			got, err := st.GetTodo(ctx, todo.ID)
			if err != nil {
				t.Fatalf("GetTodo: %v", err)
			}
			if got.ClaimedBySessionID != "" || got.ClaimedAt != nil || got.ClaimExpiresAt != nil {
				t.Fatalf("expected stored claim cleared, got %+v", got)
			}
			if !readyContains(t, st, todo.ID) {
				t.Fatalf("reopened todo missing from ready list")
			}
			if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: todo.ID, SessionID: ses[1]}); err != nil {
				t.Fatalf("another session could not claim reopened todo: %v", err)
			}
		})
	}
}

func TestExpiredClaimAppearsInReadyList(t *testing.T) {
	st, database, todo, ses := newClaimFixture(t)
	ctx := context.Background()

	if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: todo.ID, SessionID: ses[0]}); err != nil {
		t.Fatalf("ClaimTodo: %v", err)
	}
	setClaimExpiry(t, database, todo.ID, time.Now().UTC().Add(-10*time.Minute))
	if !readyContains(t, st, todo.ID) {
		t.Fatalf("expired todo missing from ready list")
	}

	if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: todo.ID, SessionID: ses[0]}); err != nil {
		t.Fatalf("re-ClaimTodo: %v", err)
	}
	setClaimExpiry(t, database, todo.ID, time.Now().UTC().Add(-10*time.Minute))
	list, err := st.ListTodos(ctx, store.TodoFilter{})
	if err != nil {
		t.Fatalf("ListTodos: %v", err)
	}
	if len(list) != 1 || list[0].Status != "pending" || list[0].ClaimedBySessionID != "" {
		t.Fatalf("expected pending unclaimed todo, got %+v", list)
	}
}

func TestStuckClaimWithoutExpiryIsReleased(t *testing.T) {
	st, database, todo, ses := newClaimFixture(t)
	ctx := context.Background()

	if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: todo.ID, SessionID: ses[0]}); err != nil {
		t.Fatalf("ClaimTodo: %v", err)
	}
	setClaimExpiry(t, database, todo.ID, nil)
	if !readyContains(t, st, todo.ID) {
		t.Fatalf("stuck todo missing from ready list")
	}

	// A fresh stuck todo can be claimed directly by another session.
	direct, err := st.CreateTodo(ctx, store.CreateTodoInput{PlanID: todo.PlanID, Title: "Direct"})
	if err != nil {
		t.Fatalf("CreateTodo direct: %v", err)
	}
	if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: direct.ID, SessionID: ses[0]}); err != nil {
		t.Fatalf("ClaimTodo direct: %v", err)
	}
	setClaimExpiry(t, database, direct.ID, nil)
	claimed, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: direct.ID, SessionID: ses[1]})
	if err != nil {
		t.Fatalf("direct claim of stuck todo: %v", err)
	}
	if claimed.ClaimedBySessionID != ses[1] || claimed.ClaimExpiresAt == nil {
		t.Fatalf("expected stuck todo claimed by second session with expiry, got %+v", claimed)
	}

	done, err := st.CreateTodo(ctx, store.CreateTodoInput{PlanID: todo.PlanID, Title: "Done"})
	if err != nil {
		t.Fatalf("CreateTodo: %v", err)
	}
	if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{TodoID: done.ID, SessionID: ses[0]}); err != nil {
		t.Fatalf("ClaimTodo done: %v", err)
	}
	if _, err := st.UpdateTodo(ctx, store.UpdateTodoInput{ID: done.ID, Status: ptrString("completed"), SessionID: ses[0]}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if _, err := st.ExpireStaleClaims(ctx); err != nil {
		t.Fatalf("ExpireStaleClaims: %v", err)
	}
	got, err := st.GetTodo(ctx, done.ID)
	if err != nil {
		t.Fatalf("GetTodo: %v", err)
	}
	if got.Status != "completed" || got.ClaimedBySessionID != ses[0] {
		t.Fatalf("completed todo must keep its claimant, got %+v", got)
	}
}

func TestRulesMatchAbsolutePaths(t *testing.T) {
	st, database, root := openTestStore(t, "")
	ctx := context.Background()

	for _, in := range []store.UpsertRuleInput{
		{Name: "api", Content: "api rule", Scope: "path", ScopePattern: "src/api/**"},
		{Name: "docs", Content: "docs rule", Scope: "path", ScopePattern: root + "/docs/**"},
	} {
		if _, err := st.UpsertRule(ctx, in); err != nil {
			t.Fatalf("UpsertRule %s: %v", in.Name, err)
		}
	}

	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	linked := store.New(database, link)

	has := func(s *store.Store, scope, p, name string) bool {
		t.Helper()
		rules, err := s.GetRules(ctx, store.RuleFilter{Scope: scope, Path: p})
		if err != nil {
			t.Fatalf("GetRules(%q): %v", p, err)
		}
		for _, r := range rules {
			if r.Name == name {
				return true
			}
		}
		return false
	}

	cases := []struct {
		path string
		name string
		want bool
	}{
		{"src/api/a.go", "api", true},
		{"./src/api/a.go", "api", true},
		{"src/x/../api/a.go", "api", true},
		{root + "/src/api/a.go", "api", true},
		{root + "/src/x/../api/a.go", "api", true},
		{root + "/src/web/a.go", "api", false},
		{root + "-other/src/api/a.go", "api", false},
		{"/src/other/a.go", "api", false},
		{root + "/../src/api/a.go", "api", false},
		{root + "/docs/x.md", "docs", true},
	}
	for _, tc := range cases {
		for _, scope := range []string{"path", ""} {
			if got := has(st, scope, tc.path, tc.name); got != tc.want {
				t.Errorf("scope=%q path=%q rule=%s: got %v, want %v", scope, tc.path, tc.name, got, tc.want)
			}
		}
	}

	for _, scope := range []string{"path", ""} {
		if !has(linked, scope, realRoot+"/src/api/a.go", "api") {
			t.Errorf("scope=%q: symlinked root did not match real path", scope)
		}
	}
}
