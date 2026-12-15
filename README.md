# Taskify

Taskify is a single-binary Go plugin for **Antigravity** and **Claude Code** backed by a per-project **DuckDB** database (`.taskify/tasks.duckdb`). It replaces ad-hoc markdown checklists and status files with a relational task, coordination, decision, report, and rule store, complete with an MCP stdio server, lifecycle hooks, CLI, direct SQL queries, Markdown/JSON export, and an embedded local web UI.

## Prerequisites

- **Go 1.27+** with a C compiler (`gcc`/`clang`) and `CGO_ENABLED=1` (required by `github.com/duckdb/duckdb-go/v2`).
- `taskify` binary installed on your `$PATH` (so plugin MCP servers and hooks can invoke `taskify`).

## Build, Test & Install

```bash
# Run the full test suite (with race detector)
make test

# Build bin/taskify
make build

# Build and install taskify into $(go env GOBIN) or $(go env GOPATH)/bin
make install
```

Ensure `$(go env GOPATH)/bin` (or `$(go env GOBIN)`) is in your `$PATH`:

```bash
export PATH="$(go env GOPATH)/bin:$PATH"
taskify version
```

## Plugin Setup

### Antigravity

This repository ships Antigravity's native root plugin layout:
- `plugin.json` — plugin manifest (`name: "taskify"`)
- `mcp_config.json` — MCP stdio server (`taskify mcp`)
- `hooks.json` — native hooks (`SessionStart`, `PreToolUse`, `PostToolUse`, `Stop`)
- `rules/AGENTS.md` — agent coordination rules
- `skills/taskify/SKILL.md` — Taskify workflow guide

Link or install the repository into Antigravity's global or workspace plugin directory:

```bash
# Global plugin symlink
mkdir -p ~/.gemini/config/plugins
ln -s /path/to/taskify ~/.gemini/config/plugins/taskify

# Or workspace-local plugin symlink
mkdir -p .agents/plugins
ln -s /path/to/taskify .agents/plugins/taskify
```

### Claude Code

This repository also ships Claude Code's plugin layout:
- `.claude-plugin/plugin.json` — Claude Code plugin manifest
- `.claude-plugin/marketplace.json` — marketplace entry used by `install.sh`
- `.mcp.json` — MCP stdio server (`taskify mcp`)
- `hooks/hooks.json` — hooks (`SessionStart`, `PreToolUse`, `PostToolUse`, `PostToolUseFailure`, `Stop`, `SessionEnd`)
- `skills/taskify/SKILL.md` — Taskify workflow guide

Install it from a checkout of this repository (needs the prerequisites above and the `claude` CLI):

```bash
./install.sh
```

This builds `taskify`, puts it on your `$PATH`, and installs the plugin for your user. Restart Claude Code afterwards. Re-run the script to upgrade, or run `./install.sh --uninstall` to remove it (project `.taskify/` data is kept). Set `INSTALL_DIR` to choose where the binary goes.

To try the plugin for one session without installing it (`taskify` must already be on your `$PATH`):

```bash
claude --plugin-dir /path/to/taskify
```

## Repository Quickstart

Initialize Taskify inside any project repository (adds `.taskify/` to `.gitignore` and creates `.taskify/tasks.duckdb` + `.taskify/config.json`):

```bash
cd /path/to/your/repo
taskify init
```

In uninitialized repositories, `taskify hook` fast-paths cleanly (`{}` with exit code `0`) without creating `.taskify/` or starting a daemon.

### Common CLI Commands

```bash
# Overview
taskify status

# Plans & Todos
taskify plan create --title "Auth Migration" --goal "Move to OAuth2" --status active --priority high
taskify plan list
taskify todo create --plan <plan-id> --title "Implement PKCE flow" --priority high
taskify todo next --plan <plan-id>
taskify todo claim <todo-id> --role implementer
taskify todo update <todo-id> --status completed

# Reports, Decisions & Rules
taskify report create --plan <plan-id> --todo <todo-id> --type completion --title "PKCE verified" --outcome passed
taskify decision create --plan <plan-id> --title "Use S256 challenge"
taskify decision resolve <decision-id> --resolution "Confirmed"
taskify rule upsert --name "run-tests" --scope project --content "Run make test before completion."
taskify rule list

# Direct SQL (read-only by default; pass --write for mutations)
taskify sql "SELECT id, status, title FROM todos ORDER BY created_at"

# Export Markdown or JSON snapshots
taskify export --format md
taskify export --format json --plan <plan-id> --out snapshot.json

# Configuration (including opt-in permission audits and strict sync enforcement)
taskify config get
taskify config set permission_audits true
taskify config set sync_mode strict

# Embedded Interactive Web UI (default http://127.0.0.1:7420)
taskify ui --port 7420

# Daemon management (auto-started on demand; exits after idle timeout)
taskify daemon status
taskify daemon stop
```

## Architecture Notes

- **Single-Writer Per-Project Daemon:** `.taskify/taskify.sock` serializes all writes from concurrent MCP sessions, lifecycle hooks, CLI invocations, and the web UI against `.taskify/tasks.duckdb` without DuckDB lock collisions.
- **Permission Audits (Opt-In):** Disabled by default (`permission_audits: false`). Enable with `taskify config set permission_audits true` to record `PreToolUse` → `PostToolUse` / `PostToolUseFailure` tool audit events.
- **Sync Enforcement (`sync_mode`):** Defaults to `"soft"` (returns warnings when closing plans/todos with open children or missing completion reports). Set `"strict"` to block incomplete closures unless `--force` / `force: true` is passed.
