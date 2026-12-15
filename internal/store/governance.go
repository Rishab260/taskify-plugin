package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/rishab/taskify/internal/id"
)

func (s *Store) UpsertRule(ctx context.Context, in UpsertRuleInput) (*AgentRule, error) {
	if strings.TrimSpace(in.Name) == "" {
		return nil, errors.New("rule name is required")
	}
	if strings.TrimSpace(in.Content) == "" {
		return nil, errors.New("rule content is required")
	}
	if err := validateEnum("scope", in.Scope, "project", "path", "phase", "tool"); err != nil {
		return nil, err
	}
	source := defaultStr(in.Source, "human")
	if err := validateEnum("source", source, "human", "agent", "imported"); err != nil {
		return nil, err
	}

	var out *AgentRule
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()

		var existing *AgentRule
		if in.ID != "" {
			r, err := scanRuleScanner(tx.QueryRowContext(ctx, `
				SELECT id, name, content, scope, scope_pattern, priority, enabled, source, created_at, updated_at
				FROM agent_rules WHERE id = ?
			`, in.ID))
			if err == nil {
				existing = r
			} else if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("lookup rule %q: %w", in.ID, err)
			}
		} else {
			r, err := scanRuleScanner(tx.QueryRowContext(ctx, `
				SELECT id, name, content, scope, scope_pattern, priority, enabled, source, created_at, updated_at
				FROM agent_rules
				WHERE name = ? AND scope = ? AND COALESCE(scope_pattern, '') = ?
				LIMIT 1
			`, in.Name, in.Scope, in.ScopePattern))
			if err == nil {
				existing = r
			} else if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("lookup rule by name/scope: %w", err)
			}
		}

		if existing != nil {
			enabled := existing.Enabled
			if in.Enabled != nil {
				enabled = *in.Enabled
			}
			updSource := existing.Source
			if in.Source != "" {
				updSource = source
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE agent_rules
				SET name = ?, content = ?, scope = ?, scope_pattern = ?, priority = ?, enabled = ?, source = ?, updated_at = ?
				WHERE id = ?
			`, in.Name, in.Content, in.Scope, nullIfEmpty(in.ScopePattern), in.Priority, enabled, updSource, now, existing.ID); err != nil {
				return fmt.Errorf("update rule %q: %w", existing.ID, err)
			}

			existing.Name = in.Name
			existing.Content = in.Content
			existing.Scope = in.Scope
			existing.ScopePattern = in.ScopePattern
			existing.Priority = in.Priority
			existing.Enabled = enabled
			existing.Source = updSource
			existing.UpdatedAt = now
			out = existing

			return recordActivity(ctx, tx, in.SessionID, "rule", existing.ID, "updated", in.Actor, map[string]any{
				"name":          existing.Name,
				"scope":         existing.Scope,
				"scope_pattern": existing.ScopePattern,
				"priority":      existing.Priority,
				"enabled":       existing.Enabled,
			})
		}

		ruleID := in.ID
		if ruleID == "" {
			ruleID = id.New("rul")
		}
		enabled := true
		if in.Enabled != nil {
			enabled = *in.Enabled
		}

		rule := &AgentRule{
			ID:           ruleID,
			Name:         in.Name,
			Content:      in.Content,
			Scope:        in.Scope,
			ScopePattern: in.ScopePattern,
			Priority:     in.Priority,
			Enabled:      enabled,
			Source:       source,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO agent_rules (id, name, content, scope, scope_pattern, priority, enabled, source, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, rule.ID, rule.Name, rule.Content, rule.Scope, nullIfEmpty(rule.ScopePattern),
			rule.Priority, rule.Enabled, rule.Source, rule.CreatedAt, rule.UpdatedAt); err != nil {
			return fmt.Errorf("insert rule: %w", err)
		}
		out = rule

		return recordActivity(ctx, tx, in.SessionID, "rule", rule.ID, "created", in.Actor, map[string]any{
			"name":          rule.Name,
			"scope":         rule.Scope,
			"scope_pattern": rule.ScopePattern,
			"priority":      rule.Priority,
			"enabled":       rule.Enabled,
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) GetRules(ctx context.Context, filter RuleFilter) ([]AgentRule, error) {
	var wb whereBuilder
	wb.addEq("scope", filter.Scope)
	wb.addEq("scope_pattern", filter.ScopePattern)
	if filter.Enabled != nil {
		wb.addRaw("enabled = ?", *filter.Enabled)
	}

	query := `SELECT id, name, content, scope, scope_pattern, priority, enabled, source, created_at, updated_at
	          FROM agent_rules` + wb.sql() + ` ORDER BY priority DESC, created_at DESC, id DESC`

	rows, err := s.db.SQL().QueryContext(ctx, query, wb.args...)
	if err != nil {
		return nil, fmt.Errorf("get rules: %w", err)
	}
	defer rows.Close()

	pathForms := s.pathForms(filter.Path)
	out := make([]AgentRule, 0)
	for rows.Next() {
		r, err := scanRuleScanner(rows)
		if err != nil {
			return nil, fmt.Errorf("scan rule: %w", err)
		}
		if !ruleMatchesFilter(*r, filter, pathForms) {
			continue
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

// pathForms returns the path as given, its cleaned form and, for an absolute
// path inside the project, the project-relative form.
func (s *Store) pathForms(p string) []string {
	if strings.TrimSpace(p) == "" {
		return nil
	}
	forms := []string{p}
	clean := filepath.Clean(p)
	if clean != p {
		forms = append(forms, clean)
	}
	if !filepath.IsAbs(clean) || strings.TrimSpace(s.projectRoot) == "" {
		return forms
	}
	roots := []string{filepath.Clean(s.projectRoot)}
	if real, err := filepath.EvalSymlinks(s.projectRoot); err == nil {
		roots = append(roots, filepath.Clean(real))
	}
	for _, root := range roots {
		rel, err := filepath.Rel(root, clean)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		return append(forms, filepath.ToSlash(rel))
	}
	return forms
}

func matchAnyPath(pattern string, forms []string) bool {
	for _, f := range forms {
		if matchDoublestar(pattern, f) {
			return true
		}
	}
	return false
}

func ruleMatchesFilter(r AgentRule, f RuleFilter, pathForms []string) bool {
	hasTarget := f.Path != "" || f.Phase != "" || f.Tool != ""
	if !hasTarget {
		return true
	}

	if f.Scope != "" {
		switch f.Scope {
		case "path":
			return f.Path == "" || matchAnyPath(r.ScopePattern, pathForms)
		case "phase":
			return f.Phase == "" || matchSimplePattern(r.ScopePattern, f.Phase)
		case "tool":
			return f.Tool == "" || matchSimplePattern(r.ScopePattern, f.Tool)
		default:
			return true
		}
	}

	switch r.Scope {
	case "path":
		return f.Path != "" && matchAnyPath(r.ScopePattern, pathForms)
	case "phase":
		return f.Phase != "" && matchSimplePattern(r.ScopePattern, f.Phase)
	case "tool":
		return f.Tool != "" && matchSimplePattern(r.ScopePattern, f.Tool)
	default:
		return false
	}
}

func normalizeSlashPath(p string) string {
	p = strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	p = strings.TrimPrefix(p, "./")
	p = strings.Trim(p, "/")
	return p
}

// matchDoublestar matches glob patterns supporting '*' within a segment and '**' across path segments.
func matchDoublestar(pattern, target string) bool {
	normPat := normalizeSlashPath(pattern)
	if normPat == "" || normPat == "*" || normPat == "**" {
		return true
	}
	normTgt := normalizeSlashPath(target)
	if normTgt == "" {
		return false
	}

	patSegs := strings.Split(normPat, "/")
	tgtSegs := strings.Split(normTgt, "/")

	memo := make(map[[2]int]bool, len(patSegs)*len(tgtSegs))
	var match func(pi, ti int) bool
	match = func(pi, ti int) bool {
		key := [2]int{pi, ti}
		if v, ok := memo[key]; ok {
			return v
		}
		var res bool
		switch {
		case pi == len(patSegs) && ti == len(tgtSegs):
			res = true
		case pi == len(patSegs):
			res = false
		case patSegs[pi] == "**":
			res = match(pi+1, ti) || (ti < len(tgtSegs) && match(pi, ti+1))
		case ti < len(tgtSegs):
			ok, err := path.Match(patSegs[pi], tgtSegs[ti])
			res = err == nil && ok && match(pi+1, ti+1)
		default:
			res = false
		}
		memo[key] = res
		return res
	}
	return match(0, 0)
}

func matchSimplePattern(pattern, target string) bool {
	p := strings.TrimSpace(pattern)
	if p == "" || p == "*" {
		return true
	}
	t := strings.TrimSpace(target)
	if strings.EqualFold(p, t) {
		return true
	}
	ok, err := path.Match(strings.ToLower(p), strings.ToLower(t))
	return err == nil && ok
}

func scanRuleScanner(sc rowScanner) (*AgentRule, error) {
	var r AgentRule
	var pattern sql.NullString
	var createdAt, updatedAt time.Time
	if err := sc.Scan(
		&r.ID, &r.Name, &r.Content, &r.Scope, &pattern,
		&r.Priority, &r.Enabled, &r.Source, &createdAt, &updatedAt,
	); err != nil {
		return nil, err
	}
	r.ScopePattern = pattern.String
	r.CreatedAt = createdAt.UTC()
	r.UpdatedAt = updatedAt.UTC()
	return &r, nil
}

// --- Permission Audits ---

func (s *Store) RecordPermissionPending(ctx context.Context, in RecordPermissionPendingInput) (*PermissionAudit, error) {
	if strings.TrimSpace(in.ToolCallID) == "" {
		return nil, errors.New("tool_call_id is required")
	}
	if strings.TrimSpace(in.ToolName) == "" {
		return nil, errors.New("tool_name is required")
	}
	src := defaultStr(in.CaptureSource, "hook")
	if err := validateEnum("capture_source", src, "hook", "mcp_tool"); err != nil {
		return nil, err
	}

	return s.insertPermissionAudit(ctx, LogPermissionAuditInput{
		SessionID:     in.SessionID,
		TodoID:        in.TodoID,
		ToolCallID:    in.ToolCallID,
		ToolName:      in.ToolName,
		ActionSummary: in.ActionSummary,
		Target:        in.Target,
		Decision:      "pending",
		CaptureSource: src,
	})
}

func (s *Store) ResolvePermission(ctx context.Context, in ResolvePermissionInput) (*PermissionAudit, error) {
	if strings.TrimSpace(in.ToolCallID) == "" {
		return nil, errors.New("tool_call_id is required")
	}
	if err := validateEnum("decision", in.Decision, "granted", "denied", "auto_approved"); err != nil {
		return nil, err
	}

	var out *PermissionAudit
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		var wb whereBuilder
		wb.addEq("tool_call_id", in.ToolCallID)
		wb.addEq("session_id", in.SessionID)

		query := `SELECT id, session_id, todo_id, tool_call_id, tool_name, action_summary, target, decision, reason, capture_source, created_at
		          FROM permission_audits` + wb.sql() + `
		          ORDER BY CASE WHEN decision = 'pending' THEN 0 ELSE 1 END ASC, created_at DESC
		          LIMIT 1`

		existing, err := scanPermissionAuditScanner(tx.QueryRowContext(ctx, query, wb.args...))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("permission audit for tool_call_id %q: %w", in.ToolCallID, ErrNotFound)
			}
			return fmt.Errorf("lookup permission audit %q: %w", in.ToolCallID, err)
		}

		reason := existing.Reason
		if in.Reason != "" {
			reason = in.Reason
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE permission_audits SET decision = ?, reason = ? WHERE id = ?
		`, in.Decision, nullIfEmpty(reason), existing.ID); err != nil {
			return fmt.Errorf("resolve permission audit %q: %w", existing.ID, err)
		}

		existing.Decision = in.Decision
		existing.Reason = reason
		out = existing
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) LogPermissionAudit(ctx context.Context, in LogPermissionAuditInput) (*PermissionAudit, error) {
	if strings.TrimSpace(in.ToolName) == "" {
		return nil, errors.New("tool_name is required")
	}
	if err := validateEnum("decision", in.Decision, "pending", "granted", "denied", "auto_approved"); err != nil {
		return nil, err
	}
	in.CaptureSource = defaultStr(in.CaptureSource, "mcp_tool")
	if err := validateEnum("capture_source", in.CaptureSource, "hook", "mcp_tool"); err != nil {
		return nil, err
	}
	return s.insertPermissionAudit(ctx, in)
}

func (s *Store) insertPermissionAudit(ctx context.Context, in LogPermissionAuditInput) (*PermissionAudit, error) {
	aud := &PermissionAudit{
		ID:            id.New("aud"),
		SessionID:     in.SessionID,
		TodoID:        in.TodoID,
		ToolCallID:    in.ToolCallID,
		ToolName:      in.ToolName,
		ActionSummary: in.ActionSummary,
		Target:        in.Target,
		Decision:      in.Decision,
		Reason:        in.Reason,
		CaptureSource: in.CaptureSource,
		CreatedAt:     time.Now().UTC(),
	}

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := requireExists(ctx, tx, "todos", aud.TodoID, "todo"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO permission_audits (
				id, session_id, todo_id, tool_call_id, tool_name,
				action_summary, target, decision, reason, capture_source, created_at
			)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, aud.ID, nullIfEmpty(aud.SessionID), nullIfEmpty(aud.TodoID), nullIfEmpty(aud.ToolCallID),
			aud.ToolName, aud.ActionSummary, aud.Target, aud.Decision, nullIfEmpty(aud.Reason),
			aud.CaptureSource, aud.CreatedAt); err != nil {
			return fmt.Errorf("insert permission_audit: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return aud, nil
}

func (s *Store) ListPermissionAudits(ctx context.Context, filter PermissionAuditFilter) ([]PermissionAudit, error) {
	var wb whereBuilder
	wb.addEq("session_id", filter.SessionID)
	wb.addEq("todo_id", filter.TodoID)
	wb.addEq("tool_call_id", filter.ToolCallID)
	wb.addEq("tool_name", filter.ToolName)
	wb.addEq("decision", filter.Decision)

	query := `SELECT id, session_id, todo_id, tool_call_id, tool_name, action_summary, target, decision, reason, capture_source, created_at
	          FROM permission_audits` + wb.sql() + ` ORDER BY created_at DESC, id DESC`
	query, args := appendLimit(query, wb.args, filter.Limit)

	rows, err := s.db.SQL().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list permission_audits: %w", err)
	}
	defer rows.Close()

	out := make([]PermissionAudit, 0)
	for rows.Next() {
		a, err := scanPermissionAuditScanner(rows)
		if err != nil {
			return nil, fmt.Errorf("scan permission_audit: %w", err)
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

func scanPermissionAuditScanner(sc rowScanner) (*PermissionAudit, error) {
	var a PermissionAudit
	var sesID, todoID, callID, reason sql.NullString
	var createdAt time.Time
	if err := sc.Scan(
		&a.ID, &sesID, &todoID, &callID, &a.ToolName,
		&a.ActionSummary, &a.Target, &a.Decision, &reason, &a.CaptureSource, &createdAt,
	); err != nil {
		return nil, err
	}
	a.SessionID = sesID.String
	a.TodoID = todoID.String
	a.ToolCallID = callID.String
	a.Reason = reason.String
	a.CreatedAt = createdAt.UTC()
	return &a, nil
}
