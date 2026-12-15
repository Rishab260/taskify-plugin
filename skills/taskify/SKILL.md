---
name: taskify
description: >-
  Use this skill to plan, claim, coordinate, verify, and report multi-step engineering
  work in Taskify's per-project DuckDB store instead of ad-hoc markdown files.
---

# Taskify Workflow Guide

Taskify stores plans, hierarchical todos, dependencies, decisions, reports, artifacts,
and scoped governance rules in `.taskify/tasks.duckdb` via a single-writer daemon.

## 1. Check Initialization & Startup Context

- On `SessionStart`, Taskify injects your `session_id`, active `project`-scoped rules,
  active plans, and `in_progress`/`blocked` todos when `.taskify/tasks.duckdb` exists.
- Pass that injected `session_id` on every Taskify call that accepts it as "session ID
  override" (claims, creates, updates, releases, reports, decisions, artifacts). If you omit
  it, the MCP server records the work under a separate session of its own, and looking up
  your claims with `todo_list(claimed_by_session_id=...)` will miss them.
- If MCP tools return `not_initialized` and you are starting tracked work in the repo,
  call `taskify_init` (or ask the human to run `taskify init`).

## 2. Pull Scoped Governance Rules

Only `project`-scoped rules are auto-injected at startup. Before working on specific
files, workflow phases, or tools, fetch scoped rules:

- File path rules: `rules_get(path="internal/api/handler.go", enabled=true)`
- Phase rules: `rules_get(phase="testing", enabled=true)`
- Tool rules: `rules_get(tool="run_command", enabled=true)`

## 3. Plan → Todo DAG → Atomic Claim

1. Create or inspect the plan:
   - `plan_list(status="active")` or `plan_create(title=..., goal=..., acceptance_criteria=..., status="active")`
2. Break work into todos and dependencies:
   - `todo_create(plan_id=..., title=..., verification_criteria=..., priority="high")`
   - `todo_add_dependency(todo_id=..., depends_on_todo_id=...)`
3. Find unblocked work and claim atomically before editing:
   - `todo_next_ready(plan_id=...)`
   - `todo_claim(todo_id=..., session_id=..., agent_role="implementer")`
   - Claims use a configurable lease (`default_claim_ttl_minutes`) so crashed agents do not strand work.
   - Updating a todo you hold renews its lease; for long work, call todo_claim again to extend it.
4. Keep todo state current:
   - On completion: `todo_update(id=..., status="completed")`
   - On blocker: `todo_update(id=..., status="blocked")` and `decision_create(kind="blocker", ...)`
   - On handoff: `todo_release(todo_id=...)`

## 4. Decisions, Reports & Artifacts

- **Decisions & findings:** Record key choices and open questions with `decision_create`,
  and close them with `decision_resolve(id=..., resolution=...)`.
- **Reports:** Record outcomes with `report_create(report_type="completion"|"verification"|"handoff"|"incident"|"progress", title=..., summary=..., details_md=..., outcome="passed"|"failed"|"partial"|"info")`.
- **Artifacts:** Link modified files, commits, diffs, or logs via `artifact_attach(artifact_type="file"|"commit"|"diff"|"log"|"url"|"output", path_or_uri=..., plan_id=..., todo_id=..., report_id=...)`.
- **Plan completion:** Before setting `plan_update(id=..., status="completed")`, ensure child todos are closed and a `completion` report exists (enforced in `sync_mode: "strict"`).

## 5. Queries, Web UI & Human Export

- Ad-hoc read-only analytics: `query_sql(query="SELECT status, COUNT(*) FROM todos GROUP BY status")`
- CLI inspection: `taskify status`, `taskify sql "..."`, `taskify export --format md`
- Interactive local web UI: `taskify ui --port 7420`
