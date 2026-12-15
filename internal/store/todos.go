package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rishab/taskify/internal/id"
)

func (s *Store) CreateTodo(ctx context.Context, in CreateTodoInput) (*Todo, error) {
	if strings.TrimSpace(in.Title) == "" {
		return nil, errors.New("todo title is required")
	}
	status := defaultStr(in.Status, "pending")
	if err := validateEnum("status", status, "pending", "in_progress", "blocked", "completed", "skipped", "failed"); err != nil {
		return nil, err
	}
	priority := defaultStr(in.Priority, "medium")
	if err := validateEnum("priority", priority, "low", "medium", "high", "critical"); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	var completedAt *time.Time
	if status == "completed" {
		completedAt = &now
	}

	todo := &Todo{
		ID:                   id.New("tod"),
		PlanID:               in.PlanID,
		ParentID:             in.ParentID,
		Title:                in.Title,
		Description:          in.Description,
		VerificationCriteria: in.VerificationCriteria,
		Status:               status,
		Priority:             priority,
		SortOrder:            in.SortOrder,
		CreatedAt:            now,
		UpdatedAt:            now,
		CompletedAt:          completedAt,
	}

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := requireExists(ctx, tx, "plans", todo.PlanID, "plan"); err != nil {
			return err
		}
		if todo.ParentID != "" {
			parent, err := getTodoTx(ctx, tx, todo.ParentID)
			if err != nil {
				return err
			}
			if todo.PlanID == "" && parent.PlanID != "" {
				todo.PlanID = parent.PlanID
			}
		}

		if _, err := tx.ExecContext(ctx, `
			INSERT INTO todos (
				id, plan_id, parent_id, title, description, verification_criteria,
				status, priority, sort_order, claimed_by_session_id, claimed_at, claim_expires_at,
				created_at, updated_at, completed_at
			)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, NULL, ?, ?, ?)
		`, todo.ID, nullIfEmpty(todo.PlanID), nullIfEmpty(todo.ParentID),
			todo.Title, todo.Description, todo.VerificationCriteria,
			todo.Status, todo.Priority, todo.SortOrder,
			todo.CreatedAt, todo.UpdatedAt, nullTime(todo.CompletedAt)); err != nil {
			return fmt.Errorf("insert todo: %w", err)
		}

		return recordActivity(ctx, tx, in.SessionID, "todo", todo.ID, "created", in.Actor, map[string]any{
			"plan_id":   todo.PlanID,
			"parent_id": todo.ParentID,
			"title":     todo.Title,
			"status":    todo.Status,
			"priority":  todo.Priority,
		})
	})
	if err != nil {
		return nil, err
	}
	return todo, nil
}

func (s *Store) UpdateTodo(ctx context.Context, in UpdateTodoInput) (*UpdateResult, error) {
	if in.ID == "" {
		return nil, fmt.Errorf("todo id required: %w", ErrNotFound)
	}
	cfg, err := s.loadConfig()
	if err != nil {
		return nil, err
	}

	var result *UpdateResult
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		existing, err := getTodoTx(ctx, tx, in.ID)
		if err != nil {
			return err
		}

		updated := *existing
		changes := make(map[string]any)

		if in.PlanID != nil && *in.PlanID != existing.PlanID {
			if err := requireExists(ctx, tx, "plans", *in.PlanID, "plan"); err != nil {
				return err
			}
			changes["plan_id"] = *in.PlanID
			updated.PlanID = *in.PlanID
		}
		if in.ParentID != nil && *in.ParentID != existing.ParentID {
			if *in.ParentID != "" {
				if err := ensureNoParentCycle(ctx, tx, existing.ID, *in.ParentID); err != nil {
					return err
				}
			}
			changes["parent_id"] = *in.ParentID
			updated.ParentID = *in.ParentID
		}
		if in.Title != nil {
			if strings.TrimSpace(*in.Title) == "" {
				return errors.New("todo title cannot be empty")
			}
			if *in.Title != existing.Title {
				changes["title"] = *in.Title
				updated.Title = *in.Title
			}
		}
		if in.Description != nil && *in.Description != existing.Description {
			changes["description"] = *in.Description
			updated.Description = *in.Description
		}
		if in.VerificationCriteria != nil && *in.VerificationCriteria != existing.VerificationCriteria {
			changes["verification_criteria"] = *in.VerificationCriteria
			updated.VerificationCriteria = *in.VerificationCriteria
		}
		if in.Priority != nil {
			if err := validateEnum("priority", *in.Priority, "low", "medium", "high", "critical"); err != nil {
				return err
			}
			if *in.Priority != existing.Priority {
				changes["priority"] = *in.Priority
				updated.Priority = *in.Priority
			}
		}
		if in.SortOrder != nil && *in.SortOrder != existing.SortOrder {
			changes["sort_order"] = *in.SortOrder
			updated.SortOrder = *in.SortOrder
		}

		var warnings []string
		now := time.Now().UTC()
		if in.Status != nil {
			if err := validateEnum("status", *in.Status, "pending", "in_progress", "blocked", "completed", "skipped", "failed"); err != nil {
				return err
			}
			if *in.Status == "completed" && existing.Status != "completed" {
				var openSubtasks int
				if err := tx.QueryRowContext(ctx, `
					SELECT COUNT(*) FROM todos
					WHERE parent_id = ? AND status NOT IN ('completed', 'skipped', 'failed')
				`, existing.ID).Scan(&openSubtasks); err != nil {
					return fmt.Errorf("count open subtasks: %w", err)
				}
				if openSubtasks > 0 {
					warnings = append(warnings, fmt.Sprintf("todo %s has %d open subtask(s)", existing.ID, openSubtasks))
				}

				if len(warnings) > 0 && cfg.SyncMode == "strict" && !in.Force {
					return fmt.Errorf("%s: %w", strings.Join(warnings, "; "), ErrSyncViolation)
				}
				updated.CompletedAt = &now
				updated.ClaimExpiresAt = nil
			} else if *in.Status == "skipped" || *in.Status == "failed" {
				updated.ClaimExpiresAt = nil
				updated.CompletedAt = nil
			} else if *in.Status != "completed" && existing.Status == "completed" {
				updated.CompletedAt = nil
			}
			if *in.Status != existing.Status {
				changes["status"] = *in.Status
				updated.Status = *in.Status
			}
		}

		if isTerminalStatus(existing.Status) && !isTerminalStatus(updated.Status) {
			updated.ClaimedBySessionID = ""
			updated.ClaimedAt = nil
			updated.ClaimExpiresAt = nil
		} else if in.SessionID != "" && existing.ClaimedBySessionID == in.SessionID && !isTerminalStatus(updated.Status) {
			renewed := now.Add(time.Duration(cfg.DefaultClaimTTLMinutes) * time.Minute)
			if updated.ClaimExpiresAt == nil || updated.ClaimExpiresAt.Before(renewed) {
				updated.ClaimExpiresAt = &renewed
			}
		}

		updated.UpdatedAt = now
		if _, err := tx.ExecContext(ctx, `
			UPDATE todos
			SET plan_id = ?, parent_id = ?, title = ?, description = ?, verification_criteria = ?,
			    status = ?, priority = ?, sort_order = ?,
			    claimed_by_session_id = ?, claimed_at = ?, claim_expires_at = ?, updated_at = ?, completed_at = ?
			WHERE id = ?
		`, nullIfEmpty(updated.PlanID), nullIfEmpty(updated.ParentID), updated.Title, updated.Description,
			updated.VerificationCriteria, updated.Status, updated.Priority, updated.SortOrder,
			nullIfEmpty(updated.ClaimedBySessionID), nullTime(updated.ClaimedAt),
			nullTime(updated.ClaimExpiresAt), updated.UpdatedAt, nullTime(updated.CompletedAt), updated.ID); err != nil {
			return fmt.Errorf("update todo %q: %w", updated.ID, err)
		}

		action := "updated"
		if updated.Status != existing.Status {
			if updated.Status == "completed" {
				action = "completed"
			} else {
				action = "status_changed"
			}
		}
		if in.Force {
			changes["force"] = true
		}
		if len(warnings) > 0 {
			changes["warnings"] = warnings
		}

		sesID := defaultStr(in.SessionID, existing.ClaimedBySessionID)
		if err := recordActivity(ctx, tx, sesID, "todo", updated.ID, action, in.Actor, changes); err != nil {
			return err
		}

		result = &UpdateResult{
			Todo:     &updated,
			Warnings: warnings,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func isTerminalStatus(status string) bool {
	return status == "completed" || status == "skipped" || status == "failed"
}

func ensureNoParentCycle(ctx context.Context, tx *sql.Tx, todoID, newParentID string) error {
	if newParentID == todoID {
		return fmt.Errorf("todo %q cannot be its own parent: %w", todoID, ErrDependencyCycle)
	}
	visited := map[string]bool{todoID: true}
	curr := newParentID
	for curr != "" {
		if visited[curr] {
			return fmt.Errorf("parent relationship creates cycle for todo %q: %w", todoID, ErrDependencyCycle)
		}
		visited[curr] = true

		var parentID sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT parent_id FROM todos WHERE id = ?`, curr).Scan(&parentID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("parent todo %q: %w", curr, ErrNotFound)
			}
			return fmt.Errorf("check parent todo %q: %w", curr, err)
		}
		curr = parentID.String
	}
	return nil
}

func (s *Store) GetTodo(ctx context.Context, todoID string) (*Todo, error) {
	return getTodoTx(ctx, s.db.SQL(), todoID)
}

func getTodoTx(ctx context.Context, q queryable, todoID string) (*Todo, error) {
	t, err := scanTodoScanner(q.QueryRowContext(ctx, `
		SELECT id, plan_id, parent_id, title, description, verification_criteria,
		       status, priority, sort_order, claimed_by_session_id, claimed_at, claim_expires_at,
		       created_at, updated_at, completed_at
		FROM todos
		WHERE id = ?
	`, todoID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("todo %q: %w", todoID, ErrNotFound)
		}
		return nil, fmt.Errorf("get todo %q: %w", todoID, err)
	}
	return t, nil
}

func (s *Store) ListTodos(ctx context.Context, filter TodoFilter) ([]Todo, error) {
	if _, err := s.ExpireStaleClaims(ctx); err != nil {
		return nil, err
	}
	var wb whereBuilder
	wb.addEq("plan_id", filter.PlanID)
	wb.addEq("parent_id", filter.ParentID)
	wb.addEq("status", filter.Status)
	wb.addEq("claimed_by_session_id", filter.ClaimedBySessionID)
	if filter.UnclaimedOnly {
		wb.addRaw("claimed_by_session_id IS NULL")
	}

	query := `SELECT id, plan_id, parent_id, title, description, verification_criteria,
	                 status, priority, sort_order, claimed_by_session_id, claimed_at, claim_expires_at,
	                 created_at, updated_at, completed_at
	          FROM todos` + wb.sql() + ` ORDER BY sort_order ASC, created_at ASC, id ASC`
	query, args := appendLimit(query, wb.args, filter.Limit)

	rows, err := s.db.SQL().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list todos: %w", err)
	}
	defer rows.Close()

	return scanTodos(rows)
}

func (s *Store) ClaimTodo(ctx context.Context, in ClaimTodoInput) (*Todo, error) {
	if in.TodoID == "" {
		return nil, fmt.Errorf("todo_id required: %w", ErrNotFound)
	}
	if strings.TrimSpace(in.SessionID) == "" {
		return nil, errors.New("session_id is required to claim a todo")
	}

	ttlMinutes := in.TTLMinutes
	if ttlMinutes <= 0 {
		cfg, err := s.loadConfig()
		if err != nil {
			return nil, err
		}
		ttlMinutes = cfg.DefaultClaimTTLMinutes
	}

	var out *Todo
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		existing, err := getTodoTx(ctx, tx, in.TodoID)
		if err != nil {
			return err
		}
		if existing.Status == "completed" || existing.Status == "skipped" || existing.Status == "failed" {
			return fmt.Errorf("cannot claim todo %q in terminal status %q", existing.ID, existing.Status)
		}

		now := time.Now().UTC()
		held := existing.ClaimedBySessionID != "" && existing.ClaimExpiresAt != nil && existing.ClaimExpiresAt.After(now)
		renewing := held && existing.ClaimedBySessionID == in.SessionID
		if held && !renewing {
			return fmt.Errorf("todo %q is already claimed by %q: %w", existing.ID, existing.ClaimedBySessionID, ErrAlreadyClaimed)
		}

		expiresAt := now.Add(time.Duration(ttlMinutes) * time.Minute)
		newStatus := existing.Status
		if newStatus == "pending" {
			newStatus = "in_progress"
		}

		claimedAt := now
		if renewing && existing.ClaimedAt != nil {
			claimedAt = *existing.ClaimedAt
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE todos
			SET status = ?, claimed_by_session_id = ?, claimed_at = ?, claim_expires_at = ?, updated_at = ?
			WHERE id = ?
		`, newStatus, in.SessionID, claimedAt, expiresAt, now, existing.ID); err != nil {
			return fmt.Errorf("claim todo %q: %w", existing.ID, err)
		}

		existing.Status = newStatus
		existing.ClaimedBySessionID = in.SessionID
		existing.ClaimedAt = &claimedAt
		existing.ClaimExpiresAt = &expiresAt
		existing.UpdatedAt = now
		out = existing

		actor := in.Actor
		if actor == "" && in.AgentRole != "" {
			actor = in.AgentRole
		}
		details := map[string]any{
			"session_id":       in.SessionID,
			"claim_expires_at": expiresAt,
			"status":           newStatus,
		}
		if renewing {
			details["renewed"] = true
		}
		return recordActivity(ctx, tx, in.SessionID, "todo", existing.ID, "claimed", actor, details)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) ReleaseTodo(ctx context.Context, in ReleaseTodoInput) (*Todo, error) {
	if in.TodoID == "" {
		return nil, fmt.Errorf("todo_id required: %w", ErrNotFound)
	}

	var out *Todo
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		existing, err := getTodoTx(ctx, tx, in.TodoID)
		if err != nil {
			return err
		}

		prevClaimant := existing.ClaimedBySessionID
		now := time.Now().UTC()
		newStatus := existing.Status
		if newStatus == "in_progress" {
			newStatus = "pending"
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE todos
			SET status = ?, claimed_by_session_id = NULL, claimed_at = NULL, claim_expires_at = NULL, updated_at = ?
			WHERE id = ?
		`, newStatus, now, existing.ID); err != nil {
			return fmt.Errorf("release todo %q: %w", existing.ID, err)
		}

		existing.Status = newStatus
		existing.ClaimedBySessionID = ""
		existing.ClaimedAt = nil
		existing.ClaimExpiresAt = nil
		existing.UpdatedAt = now
		out = existing

		sesID := defaultStr(in.SessionID, prevClaimant)
		return recordActivity(ctx, tx, sesID, "todo", existing.ID, "released", in.Actor, map[string]any{
			"previous_session_id": prevClaimant,
			"status":              newStatus,
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) ExpireStaleClaims(ctx context.Context) (int, error) {
	var released int
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		ids, err := releaseClaimsForQuery(ctx, tx, `
			SELECT id, status, claimed_by_session_id
			FROM todos
			WHERE claimed_by_session_id IS NOT NULL
			  AND (claim_expires_at IS NULL OR claim_expires_at <= ?)
			  AND status NOT IN ('completed', 'skipped', 'failed')
		`, []any{now}, "", "claim_expired", now)
		if err != nil {
			return err
		}
		released = len(ids)
		return nil
	})
	return released, err
}

func releaseClaimsForQuery(ctx context.Context, tx *sql.Tx, selectSQL string, args []any, actorSessionID, reason string, now time.Time) ([]string, error) {
	type claimedRow struct {
		id        string
		status    string
		sessionID string
	}

	rows, err := tx.QueryContext(ctx, selectSQL, args...)
	if err != nil {
		return nil, fmt.Errorf("query claims to release: %w", err)
	}
	var targets []claimedRow
	for rows.Next() {
		var r claimedRow
		var sesID sql.NullString
		if err := rows.Scan(&r.id, &r.status, &sesID); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan claimed todo: %w", err)
		}
		r.sessionID = sesID.String
		targets = append(targets, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	releasedIDs := make([]string, 0, len(targets))
	for _, t := range targets {
		newStatus := t.status
		if newStatus == "in_progress" {
			newStatus = "pending"
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE todos
			SET status = ?, claimed_by_session_id = NULL, claimed_at = NULL, claim_expires_at = NULL, updated_at = ?
			WHERE id = ?
		`, newStatus, now, t.id); err != nil {
			return nil, fmt.Errorf("release claim on todo %q: %w", t.id, err)
		}

		sesID := defaultStr(actorSessionID, t.sessionID)
		if err := recordActivity(ctx, tx, sesID, "todo", t.id, "released", "", map[string]any{
			"reason":              reason,
			"previous_session_id": t.sessionID,
			"status":              newStatus,
		}); err != nil {
			return nil, err
		}
		releasedIDs = append(releasedIDs, t.id)
	}
	return releasedIDs, nil
}

func (s *Store) AddDependency(ctx context.Context, in AddDependencyInput) error {
	if in.TodoID == "" || in.DependsOnTodoID == "" {
		return errors.New("todo_id and depends_on_todo_id are required")
	}
	if in.TodoID == in.DependsOnTodoID {
		return fmt.Errorf("todo %q cannot depend on itself: %w", in.TodoID, ErrDependencyCycle)
	}
	relType := defaultStr(in.RelationType, "depends_on")
	if err := validateEnum("relation_type", relType, "depends_on", "blocks"); err != nil {
		return err
	}

	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := requireExists(ctx, tx, "todos", in.TodoID, "todo"); err != nil {
			return err
		}
		if err := requireExists(ctx, tx, "todos", in.DependsOnTodoID, "depends_on_todo"); err != nil {
			return err
		}

		adj, err := loadDependencyGraph(ctx, tx)
		if err != nil {
			return err
		}

		// Idempotent if this exact edge already exists.
		for _, existingDep := range adj[in.TodoID] {
			if existingDep == in.DependsOnTodoID {
				return nil
			}
		}

		// Cycle check: adding TodoID -> DependsOnTodoID creates a cycle iff DependsOnTodoID can already reach TodoID.
		if hasPath(adj, in.DependsOnTodoID, in.TodoID) {
			return fmt.Errorf("adding dependency %s -> %s: %w", in.TodoID, in.DependsOnTodoID, ErrDependencyCycle)
		}

		now := time.Now().UTC()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO todo_dependencies (todo_id, depends_on_todo_id, relation_type, created_at)
			VALUES (?, ?, ?, ?)
		`, in.TodoID, in.DependsOnTodoID, relType, now); err != nil {
			return fmt.Errorf("insert todo_dependency: %w", err)
		}

		return recordActivity(ctx, tx, in.SessionID, "todo", in.TodoID, "updated", in.Actor, map[string]any{
			"added_dependency": in.DependsOnTodoID,
			"relation_type":    relType,
		})
	})
}

func loadDependencyGraph(ctx context.Context, q queryable) (map[string][]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT todo_id, depends_on_todo_id FROM todo_dependencies`)
	if err != nil {
		return nil, fmt.Errorf("query dependency graph: %w", err)
	}
	defer rows.Close()

	adj := make(map[string][]string)
	for rows.Next() {
		var todoID, depID string
		if err := rows.Scan(&todoID, &depID); err != nil {
			return nil, fmt.Errorf("scan dependency edge: %w", err)
		}
		adj[todoID] = append(adj[todoID], depID)
	}
	return adj, rows.Err()
}

func hasPath(adj map[string][]string, start, target string) bool {
	visited := make(map[string]bool)
	stack := []string{start}
	for len(stack) > 0 {
		curr := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if curr == target {
			return true
		}
		if visited[curr] {
			continue
		}
		visited[curr] = true
		stack = append(stack, adj[curr]...)
	}
	return false
}

func (s *Store) ListDependencies(ctx context.Context, todoID string) ([]TodoDependency, error) {
	var wb whereBuilder
	wb.addEq("todo_id", todoID)

	query := `SELECT todo_id, depends_on_todo_id, relation_type, created_at FROM todo_dependencies` +
		wb.sql() + ` ORDER BY created_at ASC`
	rows, err := s.db.SQL().QueryContext(ctx, query, wb.args...)
	if err != nil {
		return nil, fmt.Errorf("list dependencies: %w", err)
	}
	defer rows.Close()

	out := make([]TodoDependency, 0)
	for rows.Next() {
		var d TodoDependency
		var createdAt time.Time
		if err := rows.Scan(&d.TodoID, &d.DependsOnTodoID, &d.RelationType, &createdAt); err != nil {
			return nil, fmt.Errorf("scan todo_dependency: %w", err)
		}
		d.CreatedAt = createdAt.UTC()
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) NextReadyTodos(ctx context.Context, planID string, limit int) ([]Todo, error) {
	if _, err := s.ExpireStaleClaims(ctx); err != nil {
		return nil, err
	}
	var wb whereBuilder
	wb.addRaw("t.status = 'pending'")
	wb.addRaw("t.claimed_by_session_id IS NULL")
	wb.addRaw(`NOT EXISTS (
		SELECT 1 FROM todo_dependencies d
		JOIN todos dep ON d.depends_on_todo_id = dep.id
		WHERE d.todo_id = t.id AND dep.status NOT IN ('completed', 'skipped')
	)`)
	wb.addRaw(`(t.plan_id IS NULL OR t.plan_id = '' OR EXISTS (
		SELECT 1 FROM plans p
		WHERE p.id = t.plan_id AND p.status IN ('draft', 'active')
	))`)
	wb.addEq("t.plan_id", planID)

	query := `SELECT t.id, t.plan_id, t.parent_id, t.title, t.description, t.verification_criteria,
	                 t.status, t.priority, t.sort_order, t.claimed_by_session_id, t.claimed_at, t.claim_expires_at,
	                 t.created_at, t.updated_at, t.completed_at
	          FROM todos t` + wb.sql() + `
	          ORDER BY CASE t.priority
	              WHEN 'critical' THEN 0
	              WHEN 'high' THEN 1
	              WHEN 'medium' THEN 2
	              WHEN 'low' THEN 3
	              ELSE 4
	          END ASC, t.sort_order ASC, t.created_at ASC, t.id ASC`
	query, args := appendLimit(query, wb.args, limit)

	rows, err := s.db.SQL().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("next ready todos: %w", err)
	}
	defer rows.Close()

	return scanTodos(rows)
}

func scanTodos(rows *sql.Rows) ([]Todo, error) {
	out := make([]Todo, 0)
	for rows.Next() {
		t, err := scanTodoScanner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

func scanTodoScanner(sc rowScanner) (*Todo, error) {
	var t Todo
	var planID, parentID, claimedBy sql.NullString
	var claimedAt, claimExpiresAt, completedAt sql.NullTime
	var createdAt, updatedAt time.Time

	if err := sc.Scan(
		&t.ID, &planID, &parentID, &t.Title, &t.Description, &t.VerificationCriteria,
		&t.Status, &t.Priority, &t.SortOrder, &claimedBy, &claimedAt, &claimExpiresAt,
		&createdAt, &updatedAt, &completedAt,
	); err != nil {
		return nil, err
	}
	t.PlanID = planID.String
	t.ParentID = parentID.String
	t.ClaimedBySessionID = claimedBy.String
	t.ClaimedAt = scanNullTime(claimedAt)
	t.ClaimExpiresAt = scanNullTime(claimExpiresAt)
	t.CreatedAt = createdAt.UTC()
	t.UpdatedAt = updatedAt.UTC()
	t.CompletedAt = scanNullTime(completedAt)
	return &t, nil
}
