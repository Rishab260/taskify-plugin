package db

import (
	"database/sql"
	"fmt"
)

type migration struct {
	version int
	stmts   []string
}

var migrations = []migration{
	{
		version: 1,
		stmts: []string{
			`CREATE TABLE IF NOT EXISTS sessions (
				id VARCHAR PRIMARY KEY,
				host VARCHAR NOT NULL,
				agent_role VARCHAR,
				external_session_id VARCHAR,
				status VARCHAR NOT NULL,
				started_at TIMESTAMPTZ NOT NULL,
				last_seen_at TIMESTAMPTZ NOT NULL,
				ended_at TIMESTAMPTZ
			)`,
			`CREATE TABLE IF NOT EXISTS plans (
				id VARCHAR PRIMARY KEY,
				title VARCHAR NOT NULL,
				description VARCHAR NOT NULL DEFAULT '',
				goal VARCHAR NOT NULL DEFAULT '',
				acceptance_criteria VARCHAR NOT NULL DEFAULT '',
				status VARCHAR NOT NULL DEFAULT 'draft',
				priority VARCHAR NOT NULL DEFAULT 'medium',
				owner_session_id VARCHAR,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL,
				completed_at TIMESTAMPTZ
			)`,
			`CREATE TABLE IF NOT EXISTS todos (
				id VARCHAR PRIMARY KEY,
				plan_id VARCHAR,
				parent_id VARCHAR,
				title VARCHAR NOT NULL,
				description VARCHAR NOT NULL DEFAULT '',
				verification_criteria VARCHAR NOT NULL DEFAULT '',
				status VARCHAR NOT NULL DEFAULT 'pending',
				priority VARCHAR NOT NULL DEFAULT 'medium',
				sort_order INTEGER NOT NULL DEFAULT 0,
				claimed_by_session_id VARCHAR,
				claimed_at TIMESTAMPTZ,
				claim_expires_at TIMESTAMPTZ,
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL,
				completed_at TIMESTAMPTZ
			)`,
			`CREATE TABLE IF NOT EXISTS todo_dependencies (
				todo_id VARCHAR NOT NULL,
				depends_on_todo_id VARCHAR NOT NULL,
				relation_type VARCHAR NOT NULL,
				created_at TIMESTAMPTZ NOT NULL,
				PRIMARY KEY (todo_id, depends_on_todo_id)
			)`,
			`CREATE TABLE IF NOT EXISTS reports (
				id VARCHAR PRIMARY KEY,
				plan_id VARCHAR,
				todo_id VARCHAR,
				session_id VARCHAR,
				report_type VARCHAR NOT NULL,
				title VARCHAR NOT NULL,
				summary VARCHAR NOT NULL DEFAULT '',
				details_md VARCHAR NOT NULL DEFAULT '',
				outcome VARCHAR NOT NULL,
				created_at TIMESTAMPTZ NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS activity_logs (
				id VARCHAR PRIMARY KEY,
				session_id VARCHAR,
				entity_type VARCHAR NOT NULL,
				entity_id VARCHAR NOT NULL,
				action VARCHAR NOT NULL,
				actor VARCHAR NOT NULL,
				diff_json VARCHAR NOT NULL DEFAULT '{}',
				created_at TIMESTAMPTZ NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS decisions (
				id VARCHAR PRIMARY KEY,
				plan_id VARCHAR,
				todo_id VARCHAR,
				session_id VARCHAR,
				kind VARCHAR NOT NULL,
				title VARCHAR NOT NULL,
				body VARCHAR NOT NULL DEFAULT '',
				resolution VARCHAR,
				status VARCHAR NOT NULL DEFAULT 'open',
				created_at TIMESTAMPTZ NOT NULL,
				resolved_at TIMESTAMPTZ
			)`,
			`CREATE TABLE IF NOT EXISTS artifacts (
				id VARCHAR PRIMARY KEY,
				plan_id VARCHAR,
				todo_id VARCHAR,
				report_id VARCHAR,
				artifact_type VARCHAR NOT NULL,
				path_or_uri VARCHAR NOT NULL,
				description VARCHAR NOT NULL DEFAULT '',
				metadata_json VARCHAR NOT NULL DEFAULT '{}',
				created_at TIMESTAMPTZ NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS agent_rules (
				id VARCHAR PRIMARY KEY,
				name VARCHAR NOT NULL,
				content VARCHAR NOT NULL,
				scope VARCHAR NOT NULL,
				scope_pattern VARCHAR,
				priority INTEGER NOT NULL DEFAULT 0,
				enabled BOOLEAN NOT NULL DEFAULT TRUE,
				source VARCHAR NOT NULL DEFAULT 'human',
				created_at TIMESTAMPTZ NOT NULL,
				updated_at TIMESTAMPTZ NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS permission_audits (
				id VARCHAR PRIMARY KEY,
				session_id VARCHAR,
				todo_id VARCHAR,
				tool_call_id VARCHAR,
				tool_name VARCHAR NOT NULL,
				action_summary VARCHAR NOT NULL DEFAULT '',
				target VARCHAR NOT NULL DEFAULT '',
				decision VARCHAR NOT NULL,
				reason VARCHAR,
				capture_source VARCHAR NOT NULL,
				created_at TIMESTAMPTZ NOT NULL
			)`,
		},
	},
}

func applyMigrations(sqlDB *sql.DB) error {
	if _, err := sqlDB.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	for _, m := range migrations {
		var count int
		if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, m.version).Scan(&count); err != nil {
			return fmt.Errorf("check migration v%d: %w", m.version, err)
		}
		if count > 0 {
			continue
		}

		tx, err := sqlDB.Begin()
		if err != nil {
			return fmt.Errorf("begin migration v%d: %w", m.version, err)
		}

		for _, stmt := range m.stmts {
			if _, err := tx.Exec(stmt); err != nil {
				_ = tx.Rollback()
				return fmt.Errorf("exec migration v%d: %w", m.version, err)
			}
		}

		if _, err := tx.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, now())`, m.version); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration v%d: %w", m.version, err)
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration v%d: %w", m.version, err)
		}
	}

	return nil
}
