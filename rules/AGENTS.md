# Taskify Agent Rules

When Taskify is initialized in a repository (`.taskify/tasks.duckdb` exists) or when setting up task tracking via `taskify_init`:

1. **Use Taskify instead of ad-hoc markdown task files.**
   Record plans (`plan_create` / `plan_update`), todos (`todo_create` / `todo_update`), decisions (`decision_create`), and completion reports (`report_create`) in Taskify's DuckDB store rather than creating scattered checklist or status markdown files. Only export markdown on human request via `taskify export`.

2. **Claim todos atomically before editing.**
   Check ready work with `todo_next_ready`, then claim your target todo with `todo_claim` (pass `session_id` / `agent_role` when coordinating subagents) before modifying code. Update status with `todo_update` (`completed`, `blocked`, `failed`) when finished, or release ownership with `todo_release` on handoff.

3. **Pull scoped governance rules before acting.**
   `SessionStart` only auto-injects `project`-scoped rules. Before editing a path, entering a workflow phase (e.g., `testing`, `review`), or using a gated tool, call `rules_get` with `path`, `phase`, or `tool` (with `enabled: true`) to fetch applicable scoped rules.

4. **Log architectural decisions, blockers, and reports.**
   Record trade-offs, open questions, and blockers via `decision_create` (and resolve them via `decision_resolve`). Write a `completion` or `verification` report via `report_create` and link relevant files or commits via `artifact_attach` before marking a plan `completed`.

5. **Use `query_sql` for analytical lookups.**
   Prefer `query_sql` (read-only) when inspecting historical activity, dependency chains, or cross-entity counts instead of guessing prior state.
