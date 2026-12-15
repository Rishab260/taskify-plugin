#!/usr/bin/env bash
# Installs Taskify into Claude Code: builds the binary, puts it on PATH, and
# registers the plugin (MCP server, hooks, skill). Safe to re-run to upgrade.
set -euo pipefail

PLUGIN="taskify@taskify"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
STAGE="${XDG_DATA_HOME:-$HOME/.local/share}/taskify/claude-plugin"

usage() {
  cat <<'USAGE'
Usage: ./install.sh [--uninstall | --help]

Builds taskify and installs it as a Claude Code plugin for the current user.

  --uninstall   Remove the plugin and the binary. Project .taskify/ data is kept.

Environment:
  INSTALL_DIR   Where to put the binary. Default: Go's bin directory, or
                ~/.local/bin if only that one is on PATH.
USAGE
}

say() { printf '==> %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "$2"; }
on_path() { case ":$PATH:" in *":$1:"*) return 0 ;; *) return 1 ;; esac; }

resolve_install_dir() {
  local dir="${INSTALL_DIR:-}" gopath
  if [ -z "$dir" ]; then
    dir="$(go env GOBIN)"
    if [ -z "$dir" ]; then
      gopath="$(go env GOPATH)"
      dir="${gopath%%:*}/bin"
    fi
    if ! on_path "$dir" && on_path "$HOME/.local/bin"; then
      dir="$HOME/.local/bin"
    fi
  fi
  case "$dir" in /*) ;; *) dir="$PWD/$dir" ;; esac
  printf '%s\n' "${dir%/}"
}

plugin_installed() {
  local list
  list="$(claude plugin list --json)" || die "could not list Claude Code plugins"
  case "$list" in *"\"$PLUGIN\""*) return 0 ;; *) return 1 ;; esac
}

marketplace_added() {
  local list
  list="$(claude plugin marketplace list --json)" || die "could not list Claude Code marketplaces"
  printf '%s' "$list" | grep -Eq '"name": *"taskify"'
}

remove_plugin() {
  if plugin_installed; then
    claude plugin uninstall "$PLUGIN" --scope user --keep-data
  fi
  if marketplace_added; then
    claude plugin marketplace remove taskify
  fi
}

install_all() {
  need claude "Claude Code not found. Install it first: https://claude.com/claude-code"
  need go "Go not found. Install Go 1.27+: https://go.dev/dl/"
  local cc dir tmp found
  cc="$(go env CC)"
  need "${cc%% *}" "C compiler '$cc' not found (DuckDB needs one). Install gcc or clang."

  dir="$(resolve_install_dir)"
  mkdir -p "$dir"

  say "Building taskify (the first build can take a few minutes)"
  tmp="$(mktemp "$dir/.taskify.XXXXXX")"
  # shellcheck disable=SC2064
  trap "rm -f '$tmp'" EXIT
  (cd "$REPO" && CGO_ENABLED=1 go build -o "$tmp" ./cmd/taskify)
  chmod 0755 "$tmp"
  "$tmp" version >/dev/null || die "the built binary does not run"
  mv -f "$tmp" "$dir/taskify"
  say "Installed $dir/taskify"

  # Register a small copy holding only the plugin files, so the plugin does not
  # carry the checkout's build output or break if the checkout moves.
  say "Registering the Claude Code plugin"
  remove_plugin
  rm -rf "$STAGE"
  mkdir -p "$STAGE"
  cp -R "$REPO/.claude-plugin" "$REPO/.mcp.json" "$REPO/hooks" "$REPO/skills" "$STAGE/"
  claude plugin marketplace add "$STAGE"
  claude plugin install "$PLUGIN" --scope user

  # The plugin's hooks and MCP server run plain `taskify`, so PATH must find it.
  found="$(command -v taskify || true)"
  if [ "$found" != "$dir/taskify" ]; then
    printf '\n' >&2
    if [ -n "$found" ]; then
      printf 'warning: PATH finds another taskify first: %s\n' "$found" >&2
    else
      printf 'warning: %s is not on your PATH.\n' "$dir" >&2
    fi
    printf 'The plugin will not work until you add this to your shell profile:\n' >&2
    printf '  export PATH="%s:$PATH"\n' "$dir" >&2
  fi

  cat <<'DONE'

Taskify is installed. Next:
  1. Restart Claude Code.
  2. In each project you want to track, run: taskify init
DONE
}

uninstall_all() {
  need claude "Claude Code not found."
  local dir
  if [ -z "${INSTALL_DIR:-}" ]; then
    need go "Go not found. Set INSTALL_DIR to the folder that holds taskify."
  fi
  dir="$(resolve_install_dir)"
  remove_plugin
  rm -rf "$STAGE"
  rm -f "$dir/taskify"
  say "Removed the plugin and $dir/taskify. Project .taskify/ folders were kept."
}

case "${1:-}" in
  "") install_all ;;
  --uninstall) uninstall_all ;;
  -h|--help) usage ;;
  *) usage >&2; exit 2 ;;
esac
