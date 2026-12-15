package db_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rishab/taskify/internal/db"
)

func TestOpenAndMigrations(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "tasks.duckdb")

	d, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("Open first time: %v", err)
	}

	expectedTables := map[string][]string{
		"schema_migrations": {"version", "applied_at"},
		"plans": {
			"id", "title", "description", "goal", "acceptance_criteria",
			"status", "priority", "owner_session_id",
			"created_at", "updated_at", "completed_at",
		},
		"todos": {
			"id", "plan_id", "parent_id", "title", "description", "verification_criteria",
			"status", "priority", "sort_order",
			"claimed_by_session_id", "claimed_at", "claim_expires_at",
			"created_at", "updated_at", "completed_at",
		},
		"reports": {
			"id", "plan_id", "todo_id", "session_id",
			"report_type", "title", "summary", "details_md", "outcome", "created_at",
		},
		"todo_dependencies": {
			"todo_id", "depends_on_todo_id", "relation_type", "created_at",
		},
		"sessions": {
			"id", "host", "agent_role", "external_session_id", "status",
			"started_at", "last_seen_at", "ended_at",
		},
		"activity_logs": {
			"id", "session_id", "entity_type", "entity_id", "action",
			"actor", "diff_json", "created_at",
		},
		"decisions": {
			"id", "plan_id", "todo_id", "session_id",
			"kind", "title", "body", "resolution", "status",
			"created_at", "resolved_at",
		},
		"artifacts": {
			"id", "plan_id", "todo_id", "report_id",
			"artifact_type", "path_or_uri", "description", "metadata_json", "created_at",
		},
		"agent_rules": {
			"id", "name", "content", "scope", "scope_pattern",
			"priority", "enabled", "source", "created_at", "updated_at",
		},
		"permission_audits": {
			"id", "session_id", "todo_id", "tool_call_id",
			"tool_name", "action_summary", "target", "decision",
			"reason", "capture_source", "created_at",
		},
	}

	assertSchema := func(database *db.DB) {
		t.Helper()
		rows, err := database.SQL().Query(`
			SELECT table_name, column_name, data_type
			FROM information_schema.columns
			WHERE table_schema = 'main'
			ORDER BY table_name, ordinal_position
		`)
		if err != nil {
			t.Fatalf("query information_schema.columns: %v", err)
		}
		defer rows.Close()

		gotCols := make(map[string][]string)
		colTypes := make(map[string]string)
		for rows.Next() {
			var tbl, col, dtype string
			if err := rows.Scan(&tbl, &col, &dtype); err != nil {
				t.Fatalf("scan column row: %v", err)
			}
			gotCols[tbl] = append(gotCols[tbl], col)
			colTypes[tbl+"."+col] = dtype
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("rows err: %v", err)
		}

		for tbl, wantCols := range expectedTables {
			got, ok := gotCols[tbl]
			if !ok {
				t.Fatalf("missing table %q", tbl)
			}
			if len(got) != len(wantCols) {
				t.Fatalf("table %s: expected columns %v, got %v", tbl, wantCols, got)
			}
			for i, col := range wantCols {
				if got[i] != col {
					t.Fatalf("table %s col %d: expected %q, got %q", tbl, i, col, got[i])
				}
			}
		}

		// Verify timestamp columns use TIMESTAMPTZ.
		for _, tsCol := range []string{
			"schema_migrations.applied_at",
			"plans.created_at", "plans.updated_at", "plans.completed_at",
			"todos.claimed_at", "todos.claim_expires_at", "todos.created_at", "todos.updated_at", "todos.completed_at",
			"reports.created_at",
			"todo_dependencies.created_at",
			"sessions.started_at", "sessions.last_seen_at", "sessions.ended_at",
			"activity_logs.created_at",
			"decisions.created_at", "decisions.resolved_at",
			"artifacts.created_at",
			"agent_rules.created_at", "agent_rules.updated_at",
			"permission_audits.created_at",
		} {
			if gotType := colTypes[tsCol]; gotType != "TIMESTAMP WITH TIME ZONE" {
				t.Fatalf("column %s: expected TIMESTAMP WITH TIME ZONE, got %q", tsCol, gotType)
			}
		}

		var version int
		if err := database.SQL().QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&version); err != nil {
			t.Fatalf("query schema_migrations: %v", err)
		}
		if version < 1 {
			t.Fatalf("expected schema_migrations version >= 1, got %d", version)
		}
	}

	assertSchema(d)
	if err := d.Close(); err != nil {
		t.Fatalf("Close first time: %v", err)
	}

	// Re-open to verify migrations are idempotent.
	d2, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("Open second time: %v", err)
	}
	defer d2.Close()

	assertSchema(d2)
}

func TestOpenDisablesExternalAccess(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tasks.duckdb")

	d, err := db.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	csvPath := filepath.Join(dir, "x.csv")
	for _, q := range []string{
		"SELECT * FROM read_text('/etc/passwd')",
		"COPY (SELECT 1) TO '" + csvPath + "'",
		"ATTACH '" + filepath.Join(dir, "y.duckdb") + "'",
		"SET enable_external_access=true",
	} {
		if _, err := d.SQL().Exec(q); err == nil {
			t.Fatalf("expected error for %q", q)
		}
	}
	if _, err := os.Stat(csvPath); !os.IsNotExist(err) {
		t.Fatalf("x.csv must not exist, stat err: %v", err)
	}

	if _, err := d.SQL().Exec(`INSERT INTO plans (id, title, created_at, updated_at) VALUES ('p1', 'Persisted', now(), now())`); err != nil {
		t.Fatalf("insert plan: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	d, err = db.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer d.Close()
	var title string
	if err := d.SQL().QueryRow(`SELECT title FROM plans WHERE id = 'p1'`).Scan(&title); err != nil {
		t.Fatalf("select plan after reopen: %v", err)
	}
	if title != "Persisted" {
		t.Fatalf("unexpected title %q", title)
	}
}
