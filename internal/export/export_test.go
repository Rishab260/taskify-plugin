package export_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/db"
	"github.com/rishab/taskify/internal/export"
	"github.com/rishab/taskify/internal/store"
)

func setupExportStore(t *testing.T) *store.Store {
	t.Helper()
	root := t.TempDir()
	if _, err := config.InitProject(root); err != nil {
		t.Fatalf("InitProject: %v", err)
	}
	database, err := db.Open(filepath.Join(root, ".taskify", "tasks.duckdb"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() {
		_ = database.Close()
	})
	return store.New(database, root)
}

func TestExportMarkdownAndJSON(t *testing.T) {
	ctx := context.Background()
	st := setupExportStore(t)

	ses, err := st.CreateSession(ctx, store.CreateSessionInput{
		Host:      "cli",
		AgentRole: "worker",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	plan, err := st.CreatePlan(ctx, store.CreatePlanInput{
		Title:              "Auth Migration",
		Description:        "Migrate legacy sessions to OAuth2.",
		Goal:               "Zero-downtime OAuth2 rollout",
		AcceptanceCriteria: "All auth integration tests pass",
		Status:             "active",
		Priority:           "high",
		SessionID:          ses.ID,
	})
	if err != nil {
		t.Fatalf("CreatePlan: %v", err)
	}

	otherPlan, err := st.CreatePlan(ctx, store.CreatePlanInput{
		Title:  "Unrelated Cleanup",
		Status: "draft",
	})
	if err != nil {
		t.Fatalf("CreatePlan other: %v", err)
	}
	if _, err := st.CreateTodo(ctx, store.CreateTodoInput{
		PlanID: otherPlan.ID,
		Title:  "Should not appear in scoped export",
	}); err != nil {
		t.Fatalf("CreateTodo other: %v", err)
	}

	todo1, err := st.CreateTodo(ctx, store.CreateTodoInput{
		PlanID:               plan.ID,
		Title:                "Design OAuth schema",
		VerificationCriteria: "Migrations apply cleanly",
		Status:               "completed",
		Priority:             "high",
		SortOrder:            1,
	})
	if err != nil {
		t.Fatalf("CreateTodo 1: %v", err)
	}

	todo2, err := st.CreateTodo(ctx, store.CreateTodoInput{
		PlanID:    plan.ID,
		Title:     "Implement token endpoint",
		Priority:  "critical",
		SortOrder: 2,
	})
	if err != nil {
		t.Fatalf("CreateTodo 2: %v", err)
	}
	if _, err := st.ClaimTodo(ctx, store.ClaimTodoInput{
		TodoID:    todo2.ID,
		SessionID: ses.ID,
	}); err != nil {
		t.Fatalf("ClaimTodo 2: %v", err)
	}
	if err := st.AddDependency(ctx, store.AddDependencyInput{
		TodoID:          todo2.ID,
		DependsOnTodoID: todo1.ID,
	}); err != nil {
		t.Fatalf("AddDependency: %v", err)
	}

	subtask, err := st.CreateTodo(ctx, store.CreateTodoInput{
		PlanID:    plan.ID,
		ParentID:  todo2.ID,
		Title:     "Write PKCE unit tests",
		Priority:  "medium",
		SortOrder: 1,
	})
	if err != nil {
		t.Fatalf("CreateTodo subtask: %v", err)
	}

	if _, err := st.CreateReport(ctx, store.CreateReportInput{
		PlanID:     plan.ID,
		TodoID:     todo1.ID,
		SessionID:  ses.ID,
		ReportType: "completion",
		Title:      "OAuth schema verified",
		Summary:    "Schema tables and indexes added.",
		DetailsMD:  "Verified with `go test ./internal/db/...`.",
		Outcome:    "passed",
	}); err != nil {
		t.Fatalf("CreateReport: %v", err)
	}

	dec, err := st.CreateDecision(ctx, store.CreateDecisionInput{
		PlanID:    plan.ID,
		TodoID:    todo2.ID,
		SessionID: ses.ID,
		Kind:      "decision",
		Title:     "Use PKCE S256 for public clients",
		Body:      "Avoids client secret distribution in CLI.",
	})
	if err != nil {
		t.Fatalf("CreateDecision: %v", err)
	}
	if _, err := st.ResolveDecision(ctx, store.ResolveDecisionInput{
		ID:         dec.ID,
		Resolution: "Adopted S256 challenge method",
	}); err != nil {
		t.Fatalf("ResolveDecision: %v", err)
	}

	if _, err := st.AttachArtifact(ctx, store.AttachArtifactInput{
		PlanID:       plan.ID,
		TodoID:       todo1.ID,
		ArtifactType: "file",
		PathOrURI:    "internal/auth/schema.go",
		Description:  "OAuth schema definitions",
	}); err != nil {
		t.Fatalf("AttachArtifact: %v", err)
	}

	mdBytes, err := export.Export(ctx, st, export.Options{
		Format: "md",
		PlanID: plan.ID,
	})
	if err != nil {
		t.Fatalf("Export markdown: %v", err)
	}
	md := string(mdBytes)

	for _, want := range []string{
		"# Taskify Export",
		"## Plans",
		"Auth Migration",
		plan.ID,
		"Zero-downtime OAuth2 rollout",
		"## Todos",
		"- [x] **Design OAuth schema**",
		"- [ ] **Implement token endpoint**",
		"  - [ ] **Write PKCE unit tests**",
		subtask.ID,
		"## Reports",
		"OAuth schema verified",
		"Schema tables and indexes added.",
		"## Decisions",
		"Use PKCE S256 for public clients",
		"Adopted S256 challenge method",
		"## Artifacts",
		"internal/auth/schema.go",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("markdown export missing %q\n--- markdown ---\n%s", want, md)
		}
	}
	if strings.Contains(md, "Unrelated Cleanup") || strings.Contains(md, "Should not appear in scoped export") {
		t.Fatalf("scoped markdown export leaked unrelated plan/todo:\n%s", md)
	}

	jsonBytes, err := export.Export(ctx, st, export.Options{
		Format: "json",
		PlanID: plan.ID,
	})
	if err != nil {
		t.Fatalf("Export json: %v", err)
	}

	var rawMap map[string]any
	if err := json.Unmarshal(jsonBytes, &rawMap); err != nil {
		t.Fatalf("invalid JSON export: %v\n%s", err, string(jsonBytes))
	}
	for _, key := range []string{"generated_at", "plans", "todos", "dependencies", "reports", "decisions", "artifacts"} {
		if _, ok := rawMap[key]; !ok {
			t.Fatalf("JSON export missing key %q", key)
		}
	}

	var bundle export.Bundle
	if err := json.Unmarshal(jsonBytes, &bundle); err != nil {
		t.Fatalf("unmarshal bundle: %v", err)
	}
	if len(bundle.Plans) != 1 || bundle.Plans[0].ID != plan.ID {
		t.Fatalf("expected 1 plan %s, got %+v", plan.ID, bundle.Plans)
	}
	if len(bundle.Todos) != 3 {
		t.Fatalf("expected 3 todos, got %d", len(bundle.Todos))
	}
	if len(bundle.Dependencies) != 1 || bundle.Dependencies[0].DependsOnTodoID != todo1.ID {
		t.Fatalf("expected 1 dependency on %s, got %+v", todo1.ID, bundle.Dependencies)
	}
	if len(bundle.Reports) != 1 || bundle.Reports[0].Outcome != "passed" {
		t.Fatalf("expected 1 passed report, got %+v", bundle.Reports)
	}
	if len(bundle.Decisions) != 1 || bundle.Decisions[0].Status != "resolved" {
		t.Fatalf("expected 1 resolved decision, got %+v", bundle.Decisions)
	}
	if len(bundle.Artifacts) != 1 || bundle.Artifacts[0].PathOrURI != "internal/auth/schema.go" {
		t.Fatalf("expected 1 artifact, got %+v", bundle.Artifacts)
	}

	// Global export should include both plans.
	allJSON, err := export.Export(ctx, st, export.Options{Format: "json"})
	if err != nil {
		t.Fatalf("Export all json: %v", err)
	}
	var allBundle export.Bundle
	if err := json.Unmarshal(allJSON, &allBundle); err != nil {
		t.Fatalf("unmarshal all bundle: %v", err)
	}
	if len(allBundle.Plans) != 2 {
		t.Fatalf("expected 2 plans in global export, got %d", len(allBundle.Plans))
	}

	// Unknown format fails cleanly.
	if _, err := export.Export(ctx, st, export.Options{Format: "yaml"}); err == nil {
		t.Fatalf("expected error for unsupported format")
	}

	// Missing plan returns ErrNotFound.
	if _, err := export.Export(ctx, st, export.Options{Format: "md", PlanID: "pln_missing"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing plan, got %v", err)
	}
}
