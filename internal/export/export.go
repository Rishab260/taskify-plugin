package export

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rishab/taskify/internal/store"
)

// Reader abstracts store.Store and daemon.Client for exporting Taskify state.
type Reader interface {
	GetPlan(ctx context.Context, planID string) (*store.Plan, error)
	ListPlans(ctx context.Context, filter store.PlanFilter) ([]store.Plan, error)
	ListTodos(ctx context.Context, filter store.TodoFilter) ([]store.Todo, error)
	ListReports(ctx context.Context, filter store.ReportFilter) ([]store.Report, error)
	ListDecisions(ctx context.Context, filter store.DecisionFilter) ([]store.Decision, error)
	ListArtifacts(ctx context.Context, filter store.ArtifactFilter) ([]store.Artifact, error)
	ListDependencies(ctx context.Context, todoID string) ([]store.TodoDependency, error)
}

// Options configures an export operation.
type Options struct {
	Format string
	PlanID string
}

// Bundle is the structured export snapshot across Taskify entities.
type Bundle struct {
	GeneratedAt  time.Time              `json:"generated_at"`
	PlanID       string                 `json:"plan_id,omitempty"`
	Plans        []store.Plan           `json:"plans"`
	Todos        []store.Todo           `json:"todos"`
	Dependencies []store.TodoDependency `json:"dependencies"`
	Reports      []store.Report         `json:"reports"`
	Decisions    []store.Decision       `json:"decisions"`
	Artifacts    []store.Artifact       `json:"artifacts"`
}

// Export collects Taskify state and renders it in Markdown ("md") or JSON ("json").
func Export(ctx context.Context, r Reader, opts Options) ([]byte, error) {
	if r == nil {
		return nil, errors.New("export reader is required")
	}

	format, err := normalizeFormat(opts.Format)
	if err != nil {
		return nil, err
	}

	bundle, err := Collect(ctx, r, strings.TrimSpace(opts.PlanID))
	if err != nil {
		return nil, err
	}

	switch format {
	case "md":
		return []byte(RenderMarkdown(bundle)), nil
	case "json":
		return RenderJSON(bundle)
	default:
		return nil, fmt.Errorf("unsupported export format %q", opts.Format)
	}
}

// Collect gathers plans, todos, dependencies, reports, decisions, and artifacts,
// optionally scoped to a single planID.
func Collect(ctx context.Context, r Reader, planID string) (*Bundle, error) {
	if r == nil {
		return nil, errors.New("export reader is required")
	}

	bundle := &Bundle{
		GeneratedAt:  time.Now().UTC(),
		PlanID:       planID,
		Plans:        make([]store.Plan, 0),
		Todos:        make([]store.Todo, 0),
		Dependencies: make([]store.TodoDependency, 0),
		Reports:      make([]store.Report, 0),
		Decisions:    make([]store.Decision, 0),
		Artifacts:    make([]store.Artifact, 0),
	}

	if planID != "" {
		plan, err := r.GetPlan(ctx, planID)
		if err != nil {
			return nil, err
		}
		bundle.Plans = append(bundle.Plans, *plan)

		todos, err := r.ListTodos(ctx, store.TodoFilter{PlanID: planID})
		if err != nil {
			return nil, err
		}
		bundle.Todos = nonNilSlice(todos)
	} else {
		plans, err := r.ListPlans(ctx, store.PlanFilter{})
		if err != nil {
			return nil, err
		}
		bundle.Plans = nonNilSlice(plans)

		todos, err := r.ListTodos(ctx, store.TodoFilter{})
		if err != nil {
			return nil, err
		}
		bundle.Todos = nonNilSlice(todos)
	}

	todoSet := make(map[string]bool, len(bundle.Todos))
	for _, t := range bundle.Todos {
		todoSet[t.ID] = true
		deps, err := r.ListDependencies(ctx, t.ID)
		if err != nil {
			return nil, err
		}
		bundle.Dependencies = append(bundle.Dependencies, deps...)
	}

	allReports, err := r.ListReports(ctx, store.ReportFilter{})
	if err != nil {
		return nil, err
	}
	for _, rep := range allReports {
		if planID == "" || rep.PlanID == planID || (rep.PlanID == "" && todoSet[rep.TodoID]) {
			bundle.Reports = append(bundle.Reports, rep)
		}
	}

	allDecisions, err := r.ListDecisions(ctx, store.DecisionFilter{})
	if err != nil {
		return nil, err
	}
	for _, dec := range allDecisions {
		if planID == "" || dec.PlanID == planID || (dec.PlanID == "" && todoSet[dec.TodoID]) {
			bundle.Decisions = append(bundle.Decisions, dec)
		}
	}

	allArtifacts, err := r.ListArtifacts(ctx, store.ArtifactFilter{})
	if err != nil {
		return nil, err
	}
	for _, art := range allArtifacts {
		if planID == "" || art.PlanID == planID || (art.PlanID == "" && todoSet[art.TodoID]) {
			bundle.Artifacts = append(bundle.Artifacts, art)
		}
	}

	return bundle, nil
}

// RenderJSON serializes bundle as indented JSON.
func RenderJSON(b *Bundle) ([]byte, error) {
	if b == nil {
		return nil, errors.New("bundle is nil")
	}
	out, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal export JSON: %w", err)
	}
	return append(out, '\n'), nil
}

// RenderMarkdown formats bundle as human-readable Markdown with checklists.
func RenderMarkdown(b *Bundle) string {
	if b == nil {
		return ""
	}

	var sb strings.Builder
	sb.WriteString("# Taskify Export\n\n")
	fmt.Fprintf(&sb, "- Generated: `%s`\n", b.GeneratedAt.UTC().Format(time.RFC3339))
	if b.PlanID != "" {
		fmt.Fprintf(&sb, "- Scope: plan `%s`\n", b.PlanID)
	} else {
		sb.WriteString("- Scope: all plans\n")
	}

	renderPlansSection(&sb, b.Plans)
	renderTodosSection(&sb, b.Todos, b.Dependencies, b.PlanID == "")
	renderReportsSection(&sb, b.Reports)
	renderDecisionsSection(&sb, b.Decisions)
	renderArtifactsSection(&sb, b.Artifacts)

	return strings.TrimRight(sb.String(), "\n") + "\n"
}

func renderPlansSection(sb *strings.Builder, plans []store.Plan) {
	sb.WriteString("\n## Plans\n\n")
	if len(plans) == 0 {
		sb.WriteString("_None._\n")
		return
	}
	for _, p := range plans {
		fmt.Fprintf(sb, "### %s (`%s`)\n", p.Title, p.ID)
		fmt.Fprintf(sb, "- Status: `%s` | Priority: `%s`\n", p.Status, p.Priority)
		if p.OwnerSessionID != "" {
			fmt.Fprintf(sb, "- Owner Session: `%s`\n", p.OwnerSessionID)
		}
		if strings.TrimSpace(p.Goal) != "" {
			fmt.Fprintf(sb, "- Goal: %s\n", strings.TrimSpace(p.Goal))
		}
		if strings.TrimSpace(p.AcceptanceCriteria) != "" {
			fmt.Fprintf(sb, "- Acceptance Criteria: %s\n", strings.TrimSpace(p.AcceptanceCriteria))
		}
		if strings.TrimSpace(p.Description) != "" {
			fmt.Fprintf(sb, "\n%s\n", strings.TrimSpace(p.Description))
		}
		sb.WriteByte('\n')
	}
}

func renderTodosSection(sb *strings.Builder, todos []store.Todo, deps []store.TodoDependency, showPlanID bool) {
	sb.WriteString("\n## Todos\n\n")
	if len(todos) == 0 {
		sb.WriteString("_None._\n")
		return
	}

	byID := make(map[string]store.Todo, len(todos))
	for _, t := range todos {
		byID[t.ID] = t
	}

	depsByTodo := make(map[string][]string)
	for _, d := range deps {
		depsByTodo[d.TodoID] = append(depsByTodo[d.TodoID], d.DependsOnTodoID)
	}

	children := make(map[string][]store.Todo)
	roots := make([]store.Todo, 0)
	for _, t := range todos {
		if t.ParentID != "" && hasTodo(byID, t.ParentID) {
			children[t.ParentID] = append(children[t.ParentID], t)
		} else {
			roots = append(roots, t)
		}
	}

	visited := make(map[string]bool, len(todos))
	var renderNode func(t store.Todo, depth int)
	renderNode = func(t store.Todo, depth int) {
		if visited[t.ID] {
			return
		}
		visited[t.ID] = true

		indent := strings.Repeat("  ", depth)
		mark := "[ ]"
		if t.Status == "completed" {
			mark = "[x]"
		}

		var meta []string
		meta = append(meta, fmt.Sprintf("status: `%s`", t.Status))
		meta = append(meta, fmt.Sprintf("priority: `%s`", t.Priority))
		if showPlanID && t.PlanID != "" {
			meta = append(meta, fmt.Sprintf("plan: `%s`", t.PlanID))
		}
		if t.ClaimedBySessionID != "" {
			meta = append(meta, fmt.Sprintf("claimed by: `%s`", t.ClaimedBySessionID))
		}
		if ds := depsByTodo[t.ID]; len(ds) > 0 {
			quoted := make([]string, len(ds))
			for i, id := range ds {
				quoted[i] = "`" + id + "`"
			}
			meta = append(meta, "depends on: "+strings.Join(quoted, ", "))
		}

		fmt.Fprintf(sb, "%s- %s **%s** (`%s`) — %s\n", indent, mark, t.Title, t.ID, strings.Join(meta, ", "))
		if strings.TrimSpace(t.VerificationCriteria) != "" {
			fmt.Fprintf(sb, "%s  - Verification: %s\n", indent, strings.TrimSpace(t.VerificationCriteria))
		}
		if strings.TrimSpace(t.Description) != "" {
			fmt.Fprintf(sb, "%s  - Description: %s\n", indent, strings.TrimSpace(t.Description))
		}
		for _, ch := range children[t.ID] {
			renderNode(ch, depth+1)
		}
	}

	for _, r := range roots {
		renderNode(r, 0)
	}
	for _, t := range todos {
		if !visited[t.ID] {
			renderNode(t, 0)
		}
	}
}

func renderReportsSection(sb *strings.Builder, reports []store.Report) {
	sb.WriteString("\n## Reports\n\n")
	if len(reports) == 0 {
		sb.WriteString("_None._\n")
		return
	}
	for _, r := range reports {
		fmt.Fprintf(sb, "### %s (`%s`)\n", r.Title, r.ID)
		fmt.Fprintf(sb, "- Type: `%s` | Outcome: `%s` | Created: `%s`\n", r.ReportType, r.Outcome, r.CreatedAt.UTC().Format(time.RFC3339))
		if r.PlanID != "" || r.TodoID != "" || r.SessionID != "" {
			var refs []string
			if r.PlanID != "" {
				refs = append(refs, fmt.Sprintf("Plan: `%s`", r.PlanID))
			}
			if r.TodoID != "" {
				refs = append(refs, fmt.Sprintf("Todo: `%s`", r.TodoID))
			}
			if r.SessionID != "" {
				refs = append(refs, fmt.Sprintf("Session: `%s`", r.SessionID))
			}
			fmt.Fprintf(sb, "- %s\n", strings.Join(refs, " | "))
		}
		if strings.TrimSpace(r.Summary) != "" {
			fmt.Fprintf(sb, "- Summary: %s\n", strings.TrimSpace(r.Summary))
		}
		if strings.TrimSpace(r.DetailsMD) != "" {
			fmt.Fprintf(sb, "\n%s\n", strings.TrimSpace(r.DetailsMD))
		}
		sb.WriteByte('\n')
	}
}

func renderDecisionsSection(sb *strings.Builder, decisions []store.Decision) {
	sb.WriteString("\n## Decisions\n\n")
	if len(decisions) == 0 {
		sb.WriteString("_None._\n")
		return
	}
	for _, d := range decisions {
		fmt.Fprintf(sb, "### [%s] %s (`%s`)\n", d.Kind, d.Title, d.ID)
		meta := []string{fmt.Sprintf("Status: `%s`", d.Status)}
		if d.PlanID != "" {
			meta = append(meta, fmt.Sprintf("Plan: `%s`", d.PlanID))
		}
		if d.TodoID != "" {
			meta = append(meta, fmt.Sprintf("Todo: `%s`", d.TodoID))
		}
		fmt.Fprintf(sb, "- %s\n", strings.Join(meta, " | "))
		if strings.TrimSpace(d.Body) != "" {
			fmt.Fprintf(sb, "- Context: %s\n", strings.TrimSpace(d.Body))
		}
		if strings.TrimSpace(d.Resolution) != "" {
			fmt.Fprintf(sb, "- Resolution: %s\n", strings.TrimSpace(d.Resolution))
		}
		sb.WriteByte('\n')
	}
}

func renderArtifactsSection(sb *strings.Builder, artifacts []store.Artifact) {
	sb.WriteString("\n## Artifacts\n\n")
	if len(artifacts) == 0 {
		sb.WriteString("_None._\n")
		return
	}
	for _, a := range artifacts {
		var refs []string
		refs = append(refs, fmt.Sprintf("`%s`", a.ID))
		if a.PlanID != "" {
			refs = append(refs, fmt.Sprintf("plan: `%s`", a.PlanID))
		}
		if a.TodoID != "" {
			refs = append(refs, fmt.Sprintf("todo: `%s`", a.TodoID))
		}
		if a.ReportID != "" {
			refs = append(refs, fmt.Sprintf("report: `%s`", a.ReportID))
		}
		line := fmt.Sprintf("- **[%s]** `%s` (%s)", a.ArtifactType, a.PathOrURI, strings.Join(refs, ", "))
		if strings.TrimSpace(a.Description) != "" {
			line += " — " + strings.TrimSpace(a.Description)
		}
		sb.WriteString(line + "\n")
	}
}

func normalizeFormat(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "md", "markdown":
		return "md", nil
	case "json":
		return "json", nil
	default:
		return "", fmt.Errorf("unsupported export format %q: must be \"md\" or \"json\"", raw)
	}
}

func hasTodo(m map[string]store.Todo, id string) bool {
	_, ok := m[id]
	return ok
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return make([]T, 0)
	}
	return s
}
