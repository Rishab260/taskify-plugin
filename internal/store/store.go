package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/db"
	"github.com/rishab/taskify/internal/id"
)

var (
	ErrNotFound          = errors.New("not found")
	ErrAlreadyClaimed    = errors.New("todo already claimed")
	ErrDependencyCycle   = errors.New("dependency cycle detected")
	ErrSyncViolation     = errors.New("sync mode violation")
	ErrReadOnlyViolation = errors.New("read-only SQL violation")
)

// Store is the single-writer domain persistence layer backed by DuckDB.
type Store struct {
	db          *db.DB
	projectRoot string
	mu          sync.Mutex
}

// New constructs a Store over database and projectRoot.
func New(database *db.DB, projectRoot string) *Store {
	return &Store{
		db:          database,
		projectRoot: projectRoot,
	}
}

type queryable interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func (s *Store) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.SQL().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit tx: %w", err)
	}
	return nil
}

func (s *Store) loadConfig() (config.Config, error) {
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

func nullIfEmpty(v string) any {
	if v == "" {
		return nil
	}
	return v
}

func nullTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

func scanNullTime(nt sql.NullTime) *time.Time {
	if !nt.Valid {
		return nil
	}
	t := nt.Time.UTC()
	return &t
}

func validateEnum(field, val string, allowed ...string) error {
	for _, a := range allowed {
		if val == a {
			return nil
		}
	}
	return fmt.Errorf("invalid %s %q", field, val)
}

func defaultStr(val, fallback string) string {
	if val == "" {
		return fallback
	}
	return val
}

func requireExists(ctx context.Context, q queryable, table, entityID, label string) error {
	if entityID == "" {
		return nil
	}
	var count int
	if err := q.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE id = ?", table), entityID).Scan(&count); err != nil {
		return fmt.Errorf("check %s %q: %w", label, entityID, err)
	}
	if count == 0 {
		return fmt.Errorf("%s %q: %w", label, entityID, ErrNotFound)
	}
	return nil
}

func resolveActor(ctx context.Context, q queryable, sessionID, actor string) string {
	if actor != "" {
		return actor
	}
	if sessionID != "" {
		var host string
		var role sql.NullString
		err := q.QueryRowContext(ctx, `SELECT host, agent_role FROM sessions WHERE id = ?`, sessionID).Scan(&host, &role)
		if err == nil {
			if role.Valid && role.String != "" {
				return host + "/" + role.String
			}
			return host
		}
		return sessionID
	}
	return "system"
}

func marshalDiffJSON(diff any) string {
	if diff == nil {
		return "{}"
	}
	b, err := json.Marshal(diff)
	if err != nil || len(b) == 0 {
		return "{}"
	}
	return string(b)
}

func recordActivity(ctx context.Context, q queryable, sessionID, entityType, entityID, action, actor string, diff any) error {
	resolved := resolveActor(ctx, q, sessionID, actor)
	diffJSON := marshalDiffJSON(diff)
	now := time.Now().UTC()
	_, err := q.ExecContext(ctx, `
		INSERT INTO activity_logs (id, session_id, entity_type, entity_id, action, actor, diff_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, id.New("act"), nullIfEmpty(sessionID), entityType, entityID, action, resolved, diffJSON, now)
	if err != nil {
		return fmt.Errorf("insert activity_log: %w", err)
	}
	return nil
}

type whereBuilder struct {
	clauses []string
	args    []any
}

func (w *whereBuilder) addEq(col, val string) {
	if val == "" {
		return
	}
	w.clauses = append(w.clauses, col+" = ?")
	w.args = append(w.args, val)
}

func (w *whereBuilder) addRaw(clause string, args ...any) {
	w.clauses = append(w.clauses, clause)
	w.args = append(w.args, args...)
}

func (w *whereBuilder) sql() string {
	if len(w.clauses) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(w.clauses, " AND ")
}

func appendLimit(query string, args []any, limit int) (string, []any) {
	if limit > 0 {
		query += " LIMIT ?"
		args = append(args, limit)
	}
	return query, args
}

// --- Sessions & Activity ---

func (s *Store) CreateSession(ctx context.Context, in CreateSessionInput) (*Session, error) {
	if err := validateEnum("host", in.Host, "claude", "antigravity", "cli", "web", "mcp"); err != nil {
		return nil, err
	}
	status := defaultStr(in.Status, "active")
	if err := validateEnum("status", status, "active", "ended", "crashed"); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	var endedAt *time.Time
	if status != "active" {
		endedAt = &now
	}

	ses := &Session{
		ID:                id.New("ses"),
		Host:              in.Host,
		AgentRole:         in.AgentRole,
		ExternalSessionID: in.ExternalSessionID,
		Status:            status,
		StartedAt:         now,
		LastSeenAt:        now,
		EndedAt:           endedAt,
	}

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, host, agent_role, external_session_id, status, started_at, last_seen_at, ended_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, ses.ID, ses.Host, nullIfEmpty(ses.AgentRole), nullIfEmpty(ses.ExternalSessionID),
			ses.Status, ses.StartedAt, ses.LastSeenAt, nullTime(ses.EndedAt)); err != nil {
			return fmt.Errorf("insert session: %w", err)
		}
		return recordActivity(ctx, tx, ses.ID, "session", ses.ID, "created", "", map[string]any{
			"host":                ses.Host,
			"agent_role":          ses.AgentRole,
			"external_session_id": ses.ExternalSessionID,
			"status":              ses.Status,
		})
	})
	if err != nil {
		return nil, err
	}
	return ses, nil
}

func (s *Store) UpsertSession(ctx context.Context, in UpsertSessionInput) (*Session, error) {
	if err := validateEnum("host", in.Host, "claude", "antigravity", "cli", "web", "mcp"); err != nil {
		return nil, err
	}

	var out *Session
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		if in.ExternalSessionID != "" {
			existing, err := scanSessionRow(tx.QueryRowContext(ctx, `
				SELECT id, host, agent_role, external_session_id, status, started_at, last_seen_at, ended_at
				FROM sessions
				WHERE host = ? AND external_session_id = ?
				ORDER BY started_at DESC
				LIMIT 1
			`, in.Host, in.ExternalSessionID))
			if err == nil {
				role := existing.AgentRole
				if in.AgentRole != "" {
					role = in.AgentRole
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE sessions
					SET agent_role = ?, status = 'active', last_seen_at = ?, ended_at = NULL
					WHERE id = ?
				`, nullIfEmpty(role), now, existing.ID); err != nil {
					return fmt.Errorf("update session %q: %w", existing.ID, err)
				}
				existing.AgentRole = role
				existing.Status = "active"
				existing.LastSeenAt = now
				existing.EndedAt = nil
				out = existing
				return recordActivity(ctx, tx, existing.ID, "session", existing.ID, "updated", "", map[string]any{
					"status":     "active",
					"agent_role": role,
				})
			} else if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("lookup session: %w", err)
			}
		}

		ses := &Session{
			ID:                id.New("ses"),
			Host:              in.Host,
			AgentRole:         in.AgentRole,
			ExternalSessionID: in.ExternalSessionID,
			Status:            "active",
			StartedAt:         now,
			LastSeenAt:        now,
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO sessions (id, host, agent_role, external_session_id, status, started_at, last_seen_at, ended_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, NULL)
		`, ses.ID, ses.Host, nullIfEmpty(ses.AgentRole), nullIfEmpty(ses.ExternalSessionID),
			ses.Status, ses.StartedAt, ses.LastSeenAt); err != nil {
			return fmt.Errorf("insert session: %w", err)
		}
		out = ses
		return recordActivity(ctx, tx, ses.ID, "session", ses.ID, "created", "", map[string]any{
			"host":                ses.Host,
			"agent_role":          ses.AgentRole,
			"external_session_id": ses.ExternalSessionID,
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) TouchSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("session_id required: %w", ErrNotFound)
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		res, err := tx.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ? WHERE id = ?`, now, sessionID)
		if err != nil {
			return fmt.Errorf("touch session %q: %w", sessionID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("touch session rows affected: %w", err)
		}
		if n == 0 {
			return fmt.Errorf("session %q: %w", sessionID, ErrNotFound)
		}
		return nil
	})
}

func (s *Store) EndSession(ctx context.Context, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("session_id required: %w", ErrNotFound)
	}
	return s.withTx(ctx, func(tx *sql.Tx) error {
		if err := requireExists(ctx, tx, "sessions", sessionID, "session"); err != nil {
			return err
		}
		now := time.Now().UTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE sessions
			SET status = 'ended', ended_at = ?, last_seen_at = ?
			WHERE id = ?
		`, now, now, sessionID); err != nil {
			return fmt.Errorf("end session %q: %w", sessionID, err)
		}

		// Release active non-terminal todo claims held by this session.
		releasedIDs, err := releaseClaimsForQuery(ctx, tx, `
			SELECT id, status, claimed_by_session_id
			FROM todos
			WHERE claimed_by_session_id = ? AND status NOT IN ('completed', 'skipped', 'failed')
		`, []any{sessionID}, sessionID, "session_ended", now)
		if err != nil {
			return err
		}

		return recordActivity(ctx, tx, sessionID, "session", sessionID, "status_changed", "", map[string]any{
			"status":          "ended",
			"released_claims": releasedIDs,
		})
	})
}

func (s *Store) ListSessions(ctx context.Context, filter SessionFilter) ([]Session, error) {
	var wb whereBuilder
	wb.addEq("host", filter.Host)
	wb.addEq("status", filter.Status)
	wb.addEq("external_session_id", filter.ExternalSessionID)

	query := `SELECT id, host, agent_role, external_session_id, status, started_at, last_seen_at, ended_at FROM sessions` + wb.sql() + ` ORDER BY started_at DESC`
	query, args := appendLimit(query, wb.args, filter.Limit)

	rows, err := s.db.SQL().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()

	out := make([]Session, 0)
	for rows.Next() {
		ses, err := scanSessionScanner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *ses)
	}
	return out, rows.Err()
}

func (s *Store) ListActivity(ctx context.Context, filter ActivityFilter) ([]ActivityLog, error) {
	var wb whereBuilder
	wb.addEq("session_id", filter.SessionID)
	wb.addEq("entity_type", filter.EntityType)
	wb.addEq("entity_id", filter.EntityID)
	wb.addEq("action", filter.Action)

	query := `SELECT id, session_id, entity_type, entity_id, action, actor, diff_json, created_at FROM activity_logs` + wb.sql() + ` ORDER BY created_at DESC, id DESC`
	query, args := appendLimit(query, wb.args, filter.Limit)

	rows, err := s.db.SQL().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list activity: %w", err)
	}
	defer rows.Close()

	out := make([]ActivityLog, 0)
	for rows.Next() {
		var a ActivityLog
		var sesID sql.NullString
		var createdAt time.Time
		if err := rows.Scan(&a.ID, &sesID, &a.EntityType, &a.EntityID, &a.Action, &a.Actor, &a.DiffJSON, &createdAt); err != nil {
			return nil, fmt.Errorf("scan activity_log: %w", err)
		}
		a.SessionID = sesID.String
		a.CreatedAt = createdAt.UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSessionRow(row *sql.Row) (*Session, error) {
	return scanSessionScanner(row)
}

func scanSessionScanner(sc rowScanner) (*Session, error) {
	var ses Session
	var role, extID sql.NullString
	var startedAt, lastSeenAt time.Time
	var endedAt sql.NullTime
	if err := sc.Scan(&ses.ID, &ses.Host, &role, &extID, &ses.Status, &startedAt, &lastSeenAt, &endedAt); err != nil {
		return nil, err
	}
	ses.AgentRole = role.String
	ses.ExternalSessionID = extID.String
	ses.StartedAt = startedAt.UTC()
	ses.LastSeenAt = lastSeenAt.UTC()
	ses.EndedAt = scanNullTime(endedAt)
	return &ses, nil
}

// --- Plans ---

func (s *Store) CreatePlan(ctx context.Context, in CreatePlanInput) (*Plan, error) {
	if strings.TrimSpace(in.Title) == "" {
		return nil, errors.New("plan title is required")
	}
	status := defaultStr(in.Status, "draft")
	if err := validateEnum("status", status, "draft", "active", "paused", "completed", "archived", "cancelled"); err != nil {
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

	plan := &Plan{
		ID:                 id.New("pln"),
		Title:              in.Title,
		Description:        in.Description,
		Goal:               in.Goal,
		AcceptanceCriteria: in.AcceptanceCriteria,
		Status:             status,
		Priority:           priority,
		OwnerSessionID:     in.OwnerSessionID,
		CreatedAt:          now,
		UpdatedAt:          now,
		CompletedAt:        completedAt,
	}

	sesID := defaultStr(in.SessionID, in.OwnerSessionID)
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO plans (id, title, description, goal, acceptance_criteria, status, priority, owner_session_id, created_at, updated_at, completed_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, plan.ID, plan.Title, plan.Description, plan.Goal, plan.AcceptanceCriteria,
			plan.Status, plan.Priority, nullIfEmpty(plan.OwnerSessionID),
			plan.CreatedAt, plan.UpdatedAt, nullTime(plan.CompletedAt)); err != nil {
			return fmt.Errorf("insert plan: %w", err)
		}
		return recordActivity(ctx, tx, sesID, "plan", plan.ID, "created", in.Actor, map[string]any{
			"title":    plan.Title,
			"status":   plan.Status,
			"priority": plan.Priority,
		})
	})
	if err != nil {
		return nil, err
	}
	return plan, nil
}

func (s *Store) UpdatePlan(ctx context.Context, in UpdatePlanInput) (*UpdateResult, error) {
	if in.ID == "" {
		return nil, fmt.Errorf("plan id required: %w", ErrNotFound)
	}
	cfg, err := s.loadConfig()
	if err != nil {
		return nil, err
	}

	var result *UpdateResult
	err = s.withTx(ctx, func(tx *sql.Tx) error {
		existing, err := getPlanTx(ctx, tx, in.ID)
		if err != nil {
			return err
		}

		updated := *existing
		changes := make(map[string]any)

		if in.Title != nil {
			if strings.TrimSpace(*in.Title) == "" {
				return errors.New("plan title cannot be empty")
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
		if in.Goal != nil && *in.Goal != existing.Goal {
			changes["goal"] = *in.Goal
			updated.Goal = *in.Goal
		}
		if in.AcceptanceCriteria != nil && *in.AcceptanceCriteria != existing.AcceptanceCriteria {
			changes["acceptance_criteria"] = *in.AcceptanceCriteria
			updated.AcceptanceCriteria = *in.AcceptanceCriteria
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
		if in.OwnerSessionID != nil && *in.OwnerSessionID != existing.OwnerSessionID {
			changes["owner_session_id"] = *in.OwnerSessionID
			updated.OwnerSessionID = *in.OwnerSessionID
		}

		var warnings []string
		now := time.Now().UTC()
		if in.Status != nil {
			if err := validateEnum("status", *in.Status, "draft", "active", "paused", "completed", "archived", "cancelled"); err != nil {
				return err
			}
			if *in.Status == "completed" && existing.Status != "completed" {
				var openTodos int
				if err := tx.QueryRowContext(ctx, `
					SELECT COUNT(*) FROM todos
					WHERE plan_id = ? AND status NOT IN ('completed', 'skipped', 'failed')
				`, existing.ID).Scan(&openTodos); err != nil {
					return fmt.Errorf("count open todos: %w", err)
				}
				if openTodos > 0 {
					warnings = append(warnings, fmt.Sprintf("plan %s has %d open todo(s)", existing.ID, openTodos))
				}

				var completionReports int
				if err := tx.QueryRowContext(ctx, `
					SELECT COUNT(*) FROM reports
					WHERE plan_id = ? AND report_type = 'completion'
				`, existing.ID).Scan(&completionReports); err != nil {
					return fmt.Errorf("count completion reports: %w", err)
				}
				if completionReports == 0 {
					warnings = append(warnings, fmt.Sprintf("plan %s has no completion report", existing.ID))
				}

				if len(warnings) > 0 && cfg.SyncMode == "strict" && !in.Force {
					return fmt.Errorf("%s: %w", strings.Join(warnings, "; "), ErrSyncViolation)
				}
				updated.CompletedAt = &now
			} else if *in.Status != "completed" && existing.Status == "completed" {
				updated.CompletedAt = nil
			}
			if *in.Status != existing.Status {
				changes["status"] = *in.Status
				updated.Status = *in.Status
			}
		}

		updated.UpdatedAt = now
		if _, err := tx.ExecContext(ctx, `
			UPDATE plans
			SET title = ?, description = ?, goal = ?, acceptance_criteria = ?, status = ?, priority = ?, owner_session_id = ?, updated_at = ?, completed_at = ?
			WHERE id = ?
		`, updated.Title, updated.Description, updated.Goal, updated.AcceptanceCriteria,
			updated.Status, updated.Priority, nullIfEmpty(updated.OwnerSessionID),
			updated.UpdatedAt, nullTime(updated.CompletedAt), updated.ID); err != nil {
			return fmt.Errorf("update plan %q: %w", updated.ID, err)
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

		sesID := defaultStr(in.SessionID, updated.OwnerSessionID)
		if err := recordActivity(ctx, tx, sesID, "plan", updated.ID, action, in.Actor, changes); err != nil {
			return err
		}

		result = &UpdateResult{
			Plan:     &updated,
			Warnings: warnings,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Store) GetPlan(ctx context.Context, planID string) (*Plan, error) {
	return getPlanTx(ctx, s.db.SQL(), planID)
}

func getPlanTx(ctx context.Context, q queryable, planID string) (*Plan, error) {
	p, err := scanPlanScanner(q.QueryRowContext(ctx, `
		SELECT id, title, description, goal, acceptance_criteria, status, priority, owner_session_id, created_at, updated_at, completed_at
		FROM plans
		WHERE id = ?
	`, planID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("plan %q: %w", planID, ErrNotFound)
		}
		return nil, fmt.Errorf("get plan %q: %w", planID, err)
	}
	return p, nil
}

func (s *Store) ListPlans(ctx context.Context, filter PlanFilter) ([]Plan, error) {
	var wb whereBuilder
	wb.addEq("status", filter.Status)
	wb.addEq("priority", filter.Priority)
	wb.addEq("owner_session_id", filter.OwnerSessionID)

	query := `SELECT id, title, description, goal, acceptance_criteria, status, priority, owner_session_id, created_at, updated_at, completed_at FROM plans` +
		wb.sql() + ` ORDER BY created_at DESC, id DESC`
	query, args := appendLimit(query, wb.args, filter.Limit)

	rows, err := s.db.SQL().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list plans: %w", err)
	}
	defer rows.Close()

	out := make([]Plan, 0)
	for rows.Next() {
		p, err := scanPlanScanner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func scanPlanScanner(sc rowScanner) (*Plan, error) {
	var p Plan
	var owner sql.NullString
	var createdAt, updatedAt time.Time
	var completedAt sql.NullTime
	if err := sc.Scan(
		&p.ID, &p.Title, &p.Description, &p.Goal, &p.AcceptanceCriteria,
		&p.Status, &p.Priority, &owner, &createdAt, &updatedAt, &completedAt,
	); err != nil {
		return nil, err
	}
	p.OwnerSessionID = owner.String
	p.CreatedAt = createdAt.UTC()
	p.UpdatedAt = updatedAt.UTC()
	p.CompletedAt = scanNullTime(completedAt)
	return &p, nil
}

// --- Reports, Decisions & Artifacts ---

func (s *Store) CreateReport(ctx context.Context, in CreateReportInput) (*Report, error) {
	if strings.TrimSpace(in.Title) == "" {
		return nil, errors.New("report title is required")
	}
	if err := validateEnum("report_type", in.ReportType, "completion", "verification", "handoff", "incident", "progress"); err != nil {
		return nil, err
	}
	outcome := defaultStr(in.Outcome, "info")
	if err := validateEnum("outcome", outcome, "passed", "failed", "partial", "info"); err != nil {
		return nil, err
	}

	rep := &Report{
		ID:         id.New("rep"),
		PlanID:     in.PlanID,
		TodoID:     in.TodoID,
		SessionID:  in.SessionID,
		ReportType: in.ReportType,
		Title:      in.Title,
		Summary:    in.Summary,
		DetailsMD:  in.DetailsMD,
		Outcome:    outcome,
		CreatedAt:  time.Now().UTC(),
	}

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := requireExists(ctx, tx, "plans", rep.PlanID, "plan"); err != nil {
			return err
		}
		if err := requireExists(ctx, tx, "todos", rep.TodoID, "todo"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO reports (id, plan_id, todo_id, session_id, report_type, title, summary, details_md, outcome, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, rep.ID, nullIfEmpty(rep.PlanID), nullIfEmpty(rep.TodoID), nullIfEmpty(rep.SessionID),
			rep.ReportType, rep.Title, rep.Summary, rep.DetailsMD, rep.Outcome, rep.CreatedAt); err != nil {
			return fmt.Errorf("insert report: %w", err)
		}
		return recordActivity(ctx, tx, rep.SessionID, "report", rep.ID, "created", in.Actor, map[string]any{
			"plan_id":     rep.PlanID,
			"todo_id":     rep.TodoID,
			"report_type": rep.ReportType,
			"outcome":     rep.Outcome,
		})
	})
	if err != nil {
		return nil, err
	}
	return rep, nil
}

func (s *Store) ListReports(ctx context.Context, filter ReportFilter) ([]Report, error) {
	var wb whereBuilder
	wb.addEq("plan_id", filter.PlanID)
	wb.addEq("todo_id", filter.TodoID)
	wb.addEq("session_id", filter.SessionID)
	wb.addEq("report_type", filter.ReportType)
	wb.addEq("outcome", filter.Outcome)

	query := `SELECT id, plan_id, todo_id, session_id, report_type, title, summary, details_md, outcome, created_at FROM reports` +
		wb.sql() + ` ORDER BY created_at DESC, id DESC`
	query, args := appendLimit(query, wb.args, filter.Limit)

	rows, err := s.db.SQL().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list reports: %w", err)
	}
	defer rows.Close()

	out := make([]Report, 0)
	for rows.Next() {
		var r Report
		var planID, todoID, sesID sql.NullString
		var createdAt time.Time
		if err := rows.Scan(&r.ID, &planID, &todoID, &sesID, &r.ReportType, &r.Title, &r.Summary, &r.DetailsMD, &r.Outcome, &createdAt); err != nil {
			return nil, fmt.Errorf("scan report: %w", err)
		}
		r.PlanID = planID.String
		r.TodoID = todoID.String
		r.SessionID = sesID.String
		r.CreatedAt = createdAt.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) CreateDecision(ctx context.Context, in CreateDecisionInput) (*Decision, error) {
	if strings.TrimSpace(in.Title) == "" {
		return nil, errors.New("decision title is required")
	}
	kind := defaultStr(in.Kind, "decision")
	if err := validateEnum("kind", kind, "decision", "finding", "open_question", "blocker"); err != nil {
		return nil, err
	}
	status := defaultStr(in.Status, "open")
	if err := validateEnum("status", status, "open", "resolved", "superseded"); err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	var resolvedAt *time.Time
	if status != "open" {
		resolvedAt = &now
	}

	dec := &Decision{
		ID:         id.New("dec"),
		PlanID:     in.PlanID,
		TodoID:     in.TodoID,
		SessionID:  in.SessionID,
		Kind:       kind,
		Title:      in.Title,
		Body:       in.Body,
		Resolution: in.Resolution,
		Status:     status,
		CreatedAt:  now,
		ResolvedAt: resolvedAt,
	}

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := requireExists(ctx, tx, "plans", dec.PlanID, "plan"); err != nil {
			return err
		}
		if err := requireExists(ctx, tx, "todos", dec.TodoID, "todo"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO decisions (id, plan_id, todo_id, session_id, kind, title, body, resolution, status, created_at, resolved_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, dec.ID, nullIfEmpty(dec.PlanID), nullIfEmpty(dec.TodoID), nullIfEmpty(dec.SessionID),
			dec.Kind, dec.Title, dec.Body, nullIfEmpty(dec.Resolution), dec.Status, dec.CreatedAt, nullTime(dec.ResolvedAt)); err != nil {
			return fmt.Errorf("insert decision: %w", err)
		}
		return recordActivity(ctx, tx, dec.SessionID, "decision", dec.ID, "created", in.Actor, map[string]any{
			"kind":   dec.Kind,
			"title":  dec.Title,
			"status": dec.Status,
		})
	})
	if err != nil {
		return nil, err
	}
	return dec, nil
}

func (s *Store) ResolveDecision(ctx context.Context, in ResolveDecisionInput) (*Decision, error) {
	if in.ID == "" {
		return nil, fmt.Errorf("decision id required: %w", ErrNotFound)
	}
	status := defaultStr(in.Status, "resolved")
	if err := validateEnum("status", status, "resolved", "superseded"); err != nil {
		return nil, err
	}

	var out *Decision
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		existing, err := scanDecisionScanner(tx.QueryRowContext(ctx, `
			SELECT id, plan_id, todo_id, session_id, kind, title, body, resolution, status, created_at, resolved_at
			FROM decisions WHERE id = ?
		`, in.ID))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("decision %q: %w", in.ID, ErrNotFound)
			}
			return fmt.Errorf("get decision %q: %w", in.ID, err)
		}

		now := time.Now().UTC()
		if _, err := tx.ExecContext(ctx, `
			UPDATE decisions SET resolution = ?, status = ?, resolved_at = ? WHERE id = ?
		`, nullIfEmpty(in.Resolution), status, now, in.ID); err != nil {
			return fmt.Errorf("resolve decision %q: %w", in.ID, err)
		}

		existing.Resolution = in.Resolution
		existing.Status = status
		existing.ResolvedAt = &now
		out = existing

		sesID := defaultStr(in.SessionID, existing.SessionID)
		return recordActivity(ctx, tx, sesID, "decision", existing.ID, "status_changed", in.Actor, map[string]any{
			"status":     status,
			"resolution": in.Resolution,
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Store) ListDecisions(ctx context.Context, filter DecisionFilter) ([]Decision, error) {
	var wb whereBuilder
	wb.addEq("plan_id", filter.PlanID)
	wb.addEq("todo_id", filter.TodoID)
	wb.addEq("session_id", filter.SessionID)
	wb.addEq("kind", filter.Kind)
	wb.addEq("status", filter.Status)

	query := `SELECT id, plan_id, todo_id, session_id, kind, title, body, resolution, status, created_at, resolved_at FROM decisions` +
		wb.sql() + ` ORDER BY created_at DESC, id DESC`
	query, args := appendLimit(query, wb.args, filter.Limit)

	rows, err := s.db.SQL().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list decisions: %w", err)
	}
	defer rows.Close()

	out := make([]Decision, 0)
	for rows.Next() {
		d, err := scanDecisionScanner(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *d)
	}
	return out, rows.Err()
}

func scanDecisionScanner(sc rowScanner) (*Decision, error) {
	var d Decision
	var planID, todoID, sesID, res sql.NullString
	var createdAt time.Time
	var resolvedAt sql.NullTime
	if err := sc.Scan(
		&d.ID, &planID, &todoID, &sesID, &d.Kind, &d.Title, &d.Body,
		&res, &d.Status, &createdAt, &resolvedAt,
	); err != nil {
		return nil, err
	}
	d.PlanID = planID.String
	d.TodoID = todoID.String
	d.SessionID = sesID.String
	d.Resolution = res.String
	d.CreatedAt = createdAt.UTC()
	d.ResolvedAt = scanNullTime(resolvedAt)
	return &d, nil
}

func (s *Store) AttachArtifact(ctx context.Context, in AttachArtifactInput) (*Artifact, error) {
	if strings.TrimSpace(in.PathOrURI) == "" {
		return nil, errors.New("artifact path_or_uri is required")
	}
	if err := validateEnum("artifact_type", in.ArtifactType, "file", "commit", "diff", "log", "url", "output"); err != nil {
		return nil, err
	}
	meta := defaultStr(in.MetadataJSON, "{}")
	if !json.Valid([]byte(meta)) {
		return nil, errors.New("metadata_json must be valid JSON")
	}

	art := &Artifact{
		ID:           id.New("art"),
		PlanID:       in.PlanID,
		TodoID:       in.TodoID,
		ReportID:     in.ReportID,
		ArtifactType: in.ArtifactType,
		PathOrURI:    in.PathOrURI,
		Description:  in.Description,
		MetadataJSON: meta,
		CreatedAt:    time.Now().UTC(),
	}

	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if err := requireExists(ctx, tx, "plans", art.PlanID, "plan"); err != nil {
			return err
		}
		if err := requireExists(ctx, tx, "todos", art.TodoID, "todo"); err != nil {
			return err
		}
		if err := requireExists(ctx, tx, "reports", art.ReportID, "report"); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO artifacts (id, plan_id, todo_id, report_id, artifact_type, path_or_uri, description, metadata_json, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, art.ID, nullIfEmpty(art.PlanID), nullIfEmpty(art.TodoID), nullIfEmpty(art.ReportID),
			art.ArtifactType, art.PathOrURI, art.Description, art.MetadataJSON, art.CreatedAt); err != nil {
			return fmt.Errorf("insert artifact: %w", err)
		}
		return recordActivity(ctx, tx, in.SessionID, "artifact", art.ID, "created", in.Actor, map[string]any{
			"artifact_type": art.ArtifactType,
			"path_or_uri":   art.PathOrURI,
		})
	})
	if err != nil {
		return nil, err
	}
	return art, nil
}

func (s *Store) ListArtifacts(ctx context.Context, filter ArtifactFilter) ([]Artifact, error) {
	var wb whereBuilder
	wb.addEq("plan_id", filter.PlanID)
	wb.addEq("todo_id", filter.TodoID)
	wb.addEq("report_id", filter.ReportID)
	wb.addEq("artifact_type", filter.ArtifactType)

	query := `SELECT id, plan_id, todo_id, report_id, artifact_type, path_or_uri, description, metadata_json, created_at FROM artifacts` +
		wb.sql() + ` ORDER BY created_at DESC, id DESC`
	query, args := appendLimit(query, wb.args, filter.Limit)

	rows, err := s.db.SQL().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list artifacts: %w", err)
	}
	defer rows.Close()

	out := make([]Artifact, 0)
	for rows.Next() {
		var a Artifact
		var planID, todoID, reportID sql.NullString
		var createdAt time.Time
		if err := rows.Scan(&a.ID, &planID, &todoID, &reportID, &a.ArtifactType, &a.PathOrURI, &a.Description, &a.MetadataJSON, &createdAt); err != nil {
			return nil, fmt.Errorf("scan artifact: %w", err)
		}
		a.PlanID = planID.String
		a.TodoID = todoID.String
		a.ReportID = reportID.String
		a.CreatedAt = createdAt.UTC()
		out = append(out, a)
	}
	return out, rows.Err()
}
