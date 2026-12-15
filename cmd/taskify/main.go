package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/daemon"
	"github.com/rishab/taskify/internal/db"
	"github.com/rishab/taskify/internal/export"
	"github.com/rishab/taskify/internal/hooks"
	"github.com/rishab/taskify/internal/mcpserver"
	"github.com/rishab/taskify/internal/store"
	"github.com/rishab/taskify/internal/webui"
)

const version = "0.1.0"

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		var helpErr *helpRequestedError
		if errors.As(err, &helpErr) {
			return
		}
		fmt.Fprintf(os.Stderr, "taskify: %v\n", err)
		os.Exit(1)
	}
}

type helpRequestedError struct{}

func (e *helpRequestedError) Error() string { return "help requested" }

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printRootUsage(stdout)
		return nil
	}

	sub := args[0]
	rest := args[1:]

	switch sub {
	case "help", "-h", "--help":
		printRootUsage(stdout)
		return nil
	case "version", "--version", "-v":
		_, err := fmt.Fprintf(stdout, "taskify %s\n", version)
		return err
	case "init":
		return cmdInit(rest, stdout, stderr)
	case "daemon":
		return cmdDaemon(rest, stdout, stderr)
	case "mcp":
		return cmdMCP(rest, stderr)
	case "hook":
		return cmdHook(rest, stdin, stdout, stderr)
	case "ui":
		return cmdUI(rest, stdout, stderr)
	case "status":
		return cmdStatus(rest, stdout, stderr)
	case "plan":
		return cmdPlan(rest, stdout, stderr)
	case "todo":
		return cmdTodo(rest, stdout, stderr)
	case "report":
		return cmdReport(rest, stdout, stderr)
	case "decision":
		return cmdDecision(rest, stdout, stderr)
	case "rule":
		return cmdRule(rest, stdout, stderr)
	case "audit":
		return cmdAudit(rest, stdout, stderr)
	case "artifact":
		return cmdArtifact(rest, stdout, stderr)
	case "activity":
		return cmdActivity(rest, stdout, stderr)
	case "session":
		return cmdSession(rest, stdout, stderr)
	case "sql":
		return cmdSQL(rest, stdout, stderr)
	case "export":
		return cmdExport(rest, stdout, stderr)
	case "config":
		return cmdConfig(rest, stdout, stderr)
	default:
		printRootUsage(stderr)
		return fmt.Errorf("unknown command %q", sub)
	}
}

func printRootUsage(w io.Writer) {
	fmt.Fprint(w, `Taskify — DuckDB-backed agent task tracking & governance CLI

Usage:
  taskify <command> [flags] [args]

Core Commands:
  init [dir]                 Initialize .taskify/ and tasks.duckdb in the repository
  status                     Show active plans, todos, reports, decisions, and sessions
  plan <create|list|get|update>
  todo <create|list|get|update|claim|release|depend|next>
  report <create|list>
  decision <create|resolve|list>
  rule <upsert|list>
  audit <list|log>
  artifact <attach|list>
  activity <list>
  session <list>
  sql [--write] "<query>"    Run SQL against DuckDB via the daemon (read-only by default)
  export [--format md|json] [--plan <id>] [--out <path>]
  config <get|set> [key] [value]

Runtime Commands:
  daemon [--project <dir>]   Run the per-project DuckDB daemon
  daemon stop                Stop the running project daemon
  daemon status              Check daemon health
  mcp                        Run MCP stdio server
  hook <event>               Handle Antigravity / Claude Code lifecycle hook on stdin
  ui [--port 7420]           Start local interactive web UI server
  version                    Print taskify version
`)
}

// --- Flag & Project Helpers ---

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// parseFlagsPermissive parses flags even when positional arguments precede flags.
func parseFlagsPermissive(fs *flag.FlagSet, args []string) error {
	boolFlags := make(map[string]bool)
	fs.VisitAll(func(f *flag.Flag) {
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			boolFlags[f.Name] = true
		}
	})

	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' {
			flagArgs = append(flagArgs, arg)
			trimmed := strings.TrimLeft(arg, "-")
			name, _, hasEq := strings.Cut(trimmed, "=")
			if !hasEq && fs.Lookup(name) != nil && !boolFlags[name] && i+1 < len(args) {
				i++
				flagArgs = append(flagArgs, args[i])
			}
			continue
		}
		posArgs = append(posArgs, arg)
	}

	reordered := append(flagArgs, posArgs...)
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return &helpRequestedError{}
		}
		return err
	}
	return nil
}

func visitedFlags(fs *flag.FlagSet) map[string]bool {
	set := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		set[f.Name] = true
	})
	return set
}

func resolveProjectRoot(projectDir string) (string, error) {
	dir := strings.TrimSpace(projectDir)
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		dir = wd
	}
	root, ok := config.FindProjectRoot(dir)
	if !ok {
		return "", fmt.Errorf("taskify is not initialized in %s (.taskify/tasks.duckdb not found); run 'taskify init' first", dir)
	}
	return root, nil
}

func ensureProjectClient(projectDir string) (string, *daemon.Client, error) {
	root, err := resolveProjectRoot(projectDir)
	if err != nil {
		return "", nil, err
	}
	client, err := daemon.EnsureDaemon(root, "")
	if err != nil {
		return "", nil, err
	}
	return root, client, nil
}

func defaultSessionID(flagVal string) string {
	if s := strings.TrimSpace(flagVal); s != "" {
		return s
	}
	return strings.TrimSpace(os.Getenv("TASKIFY_SESSION_ID"))
}

func defaultActor(flagVal, fallback string) string {
	if s := strings.TrimSpace(flagVal); s != "" {
		return s
	}
	return fallback
}

func writeJSONOut(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func newTabWriter(w io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
}

func defaultContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 30*time.Second)
}

func printWarnings(w io.Writer, warnings []string) {
	for _, warn := range warnings {
		fmt.Fprintf(w, "warning: %s\n", warn)
	}
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// --- init ---

func cmdInit(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("init", stderr)
	dirFlag := fs.String("dir", "", "Target directory to initialize")
	jsonOut := fs.Bool("json", false, "Output JSON")
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}

	targetDir := strings.TrimSpace(*dirFlag)
	if targetDir == "" && fs.NArg() > 0 {
		targetDir = fs.Arg(0)
	}
	if targetDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return fmt.Errorf("resolve working directory: %w", err)
		}
		targetDir = wd
	}

	existingRoot, already := config.FindProjectRoot(targetDir)
	var projectRoot string
	if already {
		projectRoot = existingRoot
	} else {
		var err error
		projectRoot, err = config.InitProject(targetDir)
		if err != nil {
			return err
		}
	}

	paths := config.Paths(projectRoot)
	skipDBOpen := false
	if already || fileExists(paths.DB) {
		healthCtx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		if daemon.NewClient(paths.Socket).Health(healthCtx) == nil {
			skipDBOpen = true
		}
		cancel()
	}
	if !skipDBOpen {
		database, err := db.Open(paths.DB)
		if err != nil {
			return err
		}
		if err := database.Close(); err != nil {
			return err
		}
	}

	if *jsonOut {
		return writeJSONOut(stdout, map[string]any{
			"project_root":        projectRoot,
			"db_path":             paths.DB,
			"config_path":         paths.Config,
			"already_initialized": already,
		})
	}

	if already {
		fmt.Fprintf(stdout, "Taskify already initialized at %s\n", projectRoot)
	} else {
		fmt.Fprintf(stdout, "Initialized Taskify in %s\n", projectRoot)
	}
	fmt.Fprintf(stdout, "  db:     %s\n", paths.DB)
	fmt.Fprintf(stdout, "  config: %s\n", paths.Config)
	return nil
}

// --- daemon ---

func cmdDaemon(args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "stop" {
		return cmdDaemonStop(args[1:], stdout, stderr)
	}
	if len(args) > 0 && args[0] == "status" {
		return cmdDaemonStatus(args[1:], stdout, stderr)
	}

	fs := newFlagSet("daemon", stderr)
	projectDir := fs.String("project", "", "Project root directory")
	idleTimeoutFlag := fs.Duration("idle-timeout", 0, "Override idle shutdown timeout (e.g. 15m)")
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}

	root, err := resolveProjectRoot(*projectDir)
	if err != nil {
		return err
	}

	cfg, err := config.LoadConfig(root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			cfg = config.DefaultConfig()
		} else {
			return err
		}
	}

	idleTimeout := time.Duration(cfg.IdleTimeoutMinutes) * time.Minute
	if *idleTimeoutFlag > 0 {
		idleTimeout = *idleTimeoutFlag
	}

	paths := config.Paths(root)
	database, err := db.Open(paths.DB)
	if err != nil {
		return err
	}
	defer database.Close()

	st := store.New(database, root)
	srv := daemon.NewServer(root, st, idleTimeout)

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- srv.ServeUnix(paths.Socket, paths.PID)
	}()

	select {
	case err := <-serveErrCh:
		return err
	case <-sigCtx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return err
		}
		return <-serveErrCh
	}
}

func cmdDaemonStop(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("daemon stop", stderr)
	projectDir := fs.String("project", "", "Project root directory")
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}

	root, err := resolveProjectRoot(*projectDir)
	if err != nil {
		return err
	}

	paths := config.Paths(root)
	client := daemon.NewClient(paths.Socket)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := client.Health(ctx); err != nil {
		_ = daemon.CleanStaleFiles(paths.Socket, paths.PID)
		fmt.Fprintf(stdout, "Taskify daemon is not running (%s)\n", root)
		return nil
	}

	if err := client.Stop(ctx); err != nil {
		return fmt.Errorf("stop daemon: %w", err)
	}
	fmt.Fprintf(stdout, "Stopped Taskify daemon (%s)\n", root)
	return nil
}

func cmdDaemonStatus(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("daemon status", stderr)
	projectDir := fs.String("project", "", "Project root directory")
	jsonOut := fs.Bool("json", false, "Output JSON")
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}

	root, err := resolveProjectRoot(*projectDir)
	if err != nil {
		return err
	}

	paths := config.Paths(root)
	client := daemon.NewClient(paths.Socket)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	h, err := client.HealthStatus(ctx)
	if err != nil {
		if *jsonOut {
			return writeJSONOut(stdout, map[string]any{
				"running":      false,
				"project_root": root,
				"socket":       paths.Socket,
			})
		}
		fmt.Fprintf(stdout, "Daemon: stopped (%s)\n", root)
		return nil
	}

	if *jsonOut {
		return writeJSONOut(stdout, map[string]any{
			"running":      true,
			"project_root": h.ProjectRoot,
			"pid":          h.PID,
			"socket":       paths.Socket,
		})
	}
	fmt.Fprintf(stdout, "Daemon: running (pid %d, project %s)\n", h.PID, h.ProjectRoot)
	return nil
}

// --- mcp & hook & ui ---

func cmdMCP(args []string, stderr io.Writer) error {
	fs := newFlagSet("mcp", stderr)
	cwd := fs.String("cwd", "", "Working directory (defaults to current directory)")
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}

	srv := mcpserver.New(*cwd, nil)
	return srv.ServeStdio()
}

func cmdHook(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := newFlagSet("hook", stderr)
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}

	event := ""
	if fs.NArg() > 0 {
		event = fs.Arg(0)
	}

	ctx, cancel := defaultContext()
	defer cancel()

	return hooks.Handle(ctx, event, stdin, stdout, nil)
}

func cmdUI(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("ui", stderr)
	port := fs.Int("port", 7420, "HTTP listen port")
	host := fs.String("host", "127.0.0.1", "HTTP listen host")
	projectDir := fs.String("project", "", "Project root directory")
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}
	if *port <= 0 || *port > 65535 {
		return fmt.Errorf("invalid port %d", *port)
	}

	root, client, err := ensureProjectClient(*projectDir)
	if err != nil {
		return err
	}

	addr := fmt.Sprintf("%s:%d", strings.TrimSpace(*host), *port)
	fmt.Fprintf(stdout, "Taskify Web UI listening on http://%s (project: %s)\n", addr, root)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return webui.Serve(ctx, addr, client)
}

// --- status ---

func cmdStatus(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("status", stderr)
	projectDir := fs.String("project", "", "Project root directory")
	jsonOut := fs.Bool("json", false, "Output JSON")
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}

	_, client, err := ensureProjectClient(*projectDir)
	if err != nil {
		return err
	}

	ctx, cancel := defaultContext()
	defer cancel()

	sum, err := client.Status(ctx)
	if err != nil {
		return err
	}

	if *jsonOut {
		return writeJSONOut(stdout, sum)
	}

	fmt.Fprintf(stdout, "Project: %s\n", sum.ProjectRoot)
	fmt.Fprintf(stdout, "Config:  sync_mode=%s permission_audits=%v\n", sum.Config.SyncMode, sum.Config.PermissionAudits)
	fmt.Fprintf(stdout, "Counts:  plans=%d (active=%d) todos=%d (pending=%d, in_progress=%d, blocked=%d, completed=%d) reports=%d open_decisions=%d active_sessions=%d\n",
		sum.Counts.Plans, sum.Counts.ActivePlans,
		sum.Counts.Todos, sum.Counts.PendingTodos, sum.Counts.InProgressTodos, sum.Counts.BlockedTodos, sum.Counts.CompletedTodos,
		sum.Counts.Reports, sum.Counts.OpenDecisions, sum.Counts.ActiveSessions,
	)

	if len(sum.ActivePlans) > 0 {
		fmt.Fprintln(stdout, "\nActive Plans:")
		for _, p := range sum.ActivePlans {
			fmt.Fprintf(stdout, "  %s  [%s/%s]  %s\n", p.ID, p.Status, p.Priority, p.Title)
		}
	}

	if len(sum.InProgressTodos) > 0 || len(sum.BlockedTodos) > 0 {
		fmt.Fprintln(stdout, "\nIn-Progress & Blocked Todos:")
		for _, t := range append(append([]store.Todo{}, sum.InProgressTodos...), sum.BlockedTodos...) {
			claim := ""
			if t.ClaimedBySessionID != "" {
				claim = " (claimed by " + t.ClaimedBySessionID + ")"
			}
			fmt.Fprintf(stdout, "  %s  [%s/%s]  %s%s\n", t.ID, t.Status, t.Priority, t.Title, claim)
		}
	}

	if len(sum.PendingTodos) > 0 {
		fmt.Fprintln(stdout, "\nPending Todos:")
		limit := len(sum.PendingTodos)
		if limit > 10 {
			limit = 10
		}
		for _, t := range sum.PendingTodos[:limit] {
			fmt.Fprintf(stdout, "  %s  [%s]  %s\n", t.ID, t.Priority, t.Title)
		}
		if len(sum.PendingTodos) > limit {
			fmt.Fprintf(stdout, "  ... and %d more\n", len(sum.PendingTodos)-limit)
		}
	}

	if len(sum.RecentReports) > 0 {
		fmt.Fprintln(stdout, "\nRecent Reports:")
		for _, r := range sum.RecentReports {
			fmt.Fprintf(stdout, "  %s  [%s/%s]  %s\n", r.ID, r.ReportType, r.Outcome, r.Title)
		}
	}

	if len(sum.OpenDecisions) > 0 {
		fmt.Fprintln(stdout, "\nOpen Decisions:")
		for _, d := range sum.OpenDecisions {
			fmt.Fprintf(stdout, "  %s  [%s]  %s\n", d.ID, d.Kind, d.Title)
		}
	}

	if len(sum.ActiveSessions) > 0 {
		fmt.Fprintln(stdout, "\nActive Sessions:")
		for _, s := range sum.ActiveSessions {
			fmt.Fprintf(stdout, "  %s  [%s]  role=%s\n", s.ID, s.Host, s.AgentRole)
		}
	}

	return nil
}

// --- plan ---

func cmdPlan(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: taskify plan <create|list|get|update>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "create":
		fs := newFlagSet("plan create", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		title := fs.String("title", "", "Plan title")
		description := fs.String("description", "", "Plan description")
		goal := fs.String("goal", "", "Plan goal")
		acceptance := fs.String("acceptance", "", "Acceptance criteria")
		acceptanceAlt := fs.String("acceptance-criteria", "", "Acceptance criteria")
		status := fs.String("status", "", "Status (draft|active|paused|completed|archived|cancelled)")
		priority := fs.String("priority", "", "Priority (low|medium|high|critical)")
		ownerSession := fs.String("owner-session", "", "Owner session ID")
		sessionID := fs.String("session", "", "Session ID")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		resolvedTitle := strings.TrimSpace(*title)
		if resolvedTitle == "" && fs.NArg() > 0 {
			resolvedTitle = strings.Join(fs.Args(), " ")
		}
		if resolvedTitle == "" {
			return errors.New("plan title is required (--title or positional arg)")
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		p, err := client.CreatePlan(ctx, store.CreatePlanInput{
			Title:              resolvedTitle,
			Description:        *description,
			Goal:               *goal,
			AcceptanceCriteria: firstNonEmptyStr(*acceptance, *acceptanceAlt),
			Status:             *status,
			Priority:           *priority,
			OwnerSessionID:     *ownerSession,
			SessionID:          defaultSessionID(*sessionID),
			Actor:              defaultActor(*actor, "cli"),
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, p)
		}
		fmt.Fprintf(stdout, "%s\t%s\t[%s/%s]\n", p.ID, p.Title, p.Status, p.Priority)
		return nil

	case "list":
		fs := newFlagSet("plan list", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		status := fs.String("status", "", "Filter by status")
		priority := fs.String("priority", "", "Filter by priority")
		ownerSession := fs.String("owner-session", "", "Filter by owner session ID")
		limit := fs.Int("limit", 0, "Maximum results")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		plans, err := client.ListPlans(ctx, store.PlanFilter{
			Status:         *status,
			Priority:       *priority,
			OwnerSessionID: *ownerSession,
			Limit:          *limit,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, plans)
		}
		if len(plans) == 0 {
			fmt.Fprintln(stdout, "(no plans)")
			return nil
		}
		tw := newTabWriter(stdout)
		fmt.Fprintln(tw, "ID\tSTATUS\tPRIORITY\tTITLE")
		for _, p := range plans {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", p.ID, p.Status, p.Priority, p.Title)
		}
		return tw.Flush()

	case "get":
		fs := newFlagSet("plan get", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		idFlag := fs.String("id", "", "Plan ID")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		planID := firstNonEmptyStr(*idFlag, fs.Arg(0))
		if planID == "" {
			return errors.New("plan id is required")
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		p, err := client.GetPlan(ctx, planID)
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, p)
		}
		fmt.Fprintf(stdout, "ID:       %s\nTitle:    %s\nStatus:   %s\nPriority: %s\n", p.ID, p.Title, p.Status, p.Priority)
		if p.Goal != "" {
			fmt.Fprintf(stdout, "Goal:     %s\n", p.Goal)
		}
		if p.AcceptanceCriteria != "" {
			fmt.Fprintf(stdout, "Accept:   %s\n", p.AcceptanceCriteria)
		}
		if p.Description != "" {
			fmt.Fprintf(stdout, "Desc:     %s\n", p.Description)
		}
		return nil

	case "update":
		fs := newFlagSet("plan update", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		idFlag := fs.String("id", "", "Plan ID")
		title := fs.String("title", "", "New title")
		description := fs.String("description", "", "New description")
		goal := fs.String("goal", "", "New goal")
		acceptance := fs.String("acceptance", "", "New acceptance criteria")
		acceptanceAlt := fs.String("acceptance-criteria", "", "New acceptance criteria")
		status := fs.String("status", "", "New status")
		priority := fs.String("priority", "", "New priority")
		ownerSession := fs.String("owner-session", "", "New owner session ID")
		force := fs.Bool("force", false, "Force completion despite strict sync warnings")
		sessionID := fs.String("session", "", "Session ID")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		planID := firstNonEmptyStr(*idFlag, fs.Arg(0))
		if planID == "" {
			return errors.New("plan id is required")
		}

		set := visitedFlags(fs)
		in := store.UpdatePlanInput{
			ID:        planID,
			Force:     *force,
			SessionID: defaultSessionID(*sessionID),
			Actor:     defaultActor(*actor, "cli"),
		}
		if set["title"] {
			in.Title = title
		}
		if set["description"] {
			in.Description = description
		}
		if set["goal"] {
			in.Goal = goal
		}
		if set["acceptance"] {
			in.AcceptanceCriteria = acceptance
		} else if set["acceptance-criteria"] {
			in.AcceptanceCriteria = acceptanceAlt
		}
		if set["status"] {
			in.Status = status
		}
		if set["priority"] {
			in.Priority = priority
		}
		if set["owner-session"] {
			in.OwnerSessionID = ownerSession
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		res, err := client.UpdatePlan(ctx, in)
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, res)
		}
		printWarnings(stderr, res.Warnings)
		fmt.Fprintf(stdout, "%s\t%s\t[%s/%s]\n", res.Plan.ID, res.Plan.Title, res.Plan.Status, res.Plan.Priority)
		return nil

	default:
		return fmt.Errorf("unknown plan subcommand %q (expected create, list, get, update)", sub)
	}
}

// --- todo ---

func cmdTodo(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: taskify todo <create|list|get|update|claim|release|depend|next>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "create":
		fs := newFlagSet("todo create", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		planID := fs.String("plan", "", "Plan ID")
		planIDAlt := fs.String("plan-id", "", "Plan ID")
		parentID := fs.String("parent", "", "Parent todo ID")
		parentIDAlt := fs.String("parent-id", "", "Parent todo ID")
		title := fs.String("title", "", "Todo title")
		description := fs.String("description", "", "Todo description")
		verification := fs.String("verification", "", "Verification criteria")
		verificationAlt := fs.String("verification-criteria", "", "Verification criteria")
		status := fs.String("status", "", "Initial status")
		priority := fs.String("priority", "", "Priority")
		sortOrder := fs.Int("sort-order", 0, "Sort order")
		sessionID := fs.String("session", "", "Session ID")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		resolvedTitle := strings.TrimSpace(*title)
		if resolvedTitle == "" && fs.NArg() > 0 {
			resolvedTitle = strings.Join(fs.Args(), " ")
		}
		if resolvedTitle == "" {
			return errors.New("todo title is required (--title or positional arg)")
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		t, err := client.CreateTodo(ctx, store.CreateTodoInput{
			PlanID:               firstNonEmptyStr(*planID, *planIDAlt),
			ParentID:             firstNonEmptyStr(*parentID, *parentIDAlt),
			Title:                resolvedTitle,
			Description:          *description,
			VerificationCriteria: firstNonEmptyStr(*verification, *verificationAlt),
			Status:               *status,
			Priority:             *priority,
			SortOrder:            *sortOrder,
			SessionID:            defaultSessionID(*sessionID),
			Actor:                defaultActor(*actor, "cli"),
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, t)
		}
		fmt.Fprintf(stdout, "%s\t%s\t[%s/%s]\n", t.ID, t.Title, t.Status, t.Priority)
		return nil

	case "list":
		fs := newFlagSet("todo list", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		planID := fs.String("plan", "", "Filter by plan ID")
		planIDAlt := fs.String("plan-id", "", "Filter by plan ID")
		parentID := fs.String("parent", "", "Filter by parent todo ID")
		parentIDAlt := fs.String("parent-id", "", "Filter by parent todo ID")
		status := fs.String("status", "", "Filter by status")
		claimedBy := fs.String("claimed-by", "", "Filter by claiming session ID")
		unclaimed := fs.Bool("unclaimed", false, "Only unclaimed todos")
		limit := fs.Int("limit", 0, "Maximum results")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		todos, err := client.ListTodos(ctx, store.TodoFilter{
			PlanID:             firstNonEmptyStr(*planID, *planIDAlt),
			ParentID:           firstNonEmptyStr(*parentID, *parentIDAlt),
			Status:             *status,
			ClaimedBySessionID: *claimedBy,
			UnclaimedOnly:      *unclaimed,
			Limit:              *limit,
		})
		if err != nil {
			return err
		}
		return printTodos(stdout, todos, *jsonOut)

	case "get":
		fs := newFlagSet("todo get", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		idFlag := fs.String("id", "", "Todo ID")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		todoID := firstNonEmptyStr(*idFlag, fs.Arg(0))
		if todoID == "" {
			return errors.New("todo id is required")
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		t, err := client.GetTodo(ctx, todoID)
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, t)
		}
		fmt.Fprintf(stdout, "ID:       %s\nTitle:    %s\nStatus:   %s\nPriority: %s\n", t.ID, t.Title, t.Status, t.Priority)
		if t.PlanID != "" {
			fmt.Fprintf(stdout, "Plan:     %s\n", t.PlanID)
		}
		if t.ParentID != "" {
			fmt.Fprintf(stdout, "Parent:   %s\n", t.ParentID)
		}
		if t.ClaimedBySessionID != "" {
			fmt.Fprintf(stdout, "Claimed:  %s\n", t.ClaimedBySessionID)
		}
		if t.VerificationCriteria != "" {
			fmt.Fprintf(stdout, "Verify:   %s\n", t.VerificationCriteria)
		}
		return nil

	case "update":
		fs := newFlagSet("todo update", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		idFlag := fs.String("id", "", "Todo ID")
		planID := fs.String("plan", "", "Plan ID")
		planIDAlt := fs.String("plan-id", "", "Plan ID")
		parentID := fs.String("parent", "", "Parent todo ID")
		parentIDAlt := fs.String("parent-id", "", "Parent todo ID")
		title := fs.String("title", "", "Title")
		description := fs.String("description", "", "Description")
		verification := fs.String("verification", "", "Verification criteria")
		verificationAlt := fs.String("verification-criteria", "", "Verification criteria")
		status := fs.String("status", "", "Status")
		priority := fs.String("priority", "", "Priority")
		sortOrder := fs.Int("sort-order", 0, "Sort order")
		force := fs.Bool("force", false, "Force completion despite open subtasks")
		sessionID := fs.String("session", "", "Session ID")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		todoID := firstNonEmptyStr(*idFlag, fs.Arg(0))
		if todoID == "" {
			return errors.New("todo id is required")
		}

		set := visitedFlags(fs)
		in := store.UpdateTodoInput{
			ID:        todoID,
			Force:     *force,
			SessionID: defaultSessionID(*sessionID),
			Actor:     defaultActor(*actor, "cli"),
		}
		if set["plan"] {
			in.PlanID = planID
		} else if set["plan-id"] {
			in.PlanID = planIDAlt
		}
		if set["parent"] {
			in.ParentID = parentID
		} else if set["parent-id"] {
			in.ParentID = parentIDAlt
		}
		if set["title"] {
			in.Title = title
		}
		if set["description"] {
			in.Description = description
		}
		if set["verification"] {
			in.VerificationCriteria = verification
		} else if set["verification-criteria"] {
			in.VerificationCriteria = verificationAlt
		}
		if set["status"] {
			in.Status = status
		}
		if set["priority"] {
			in.Priority = priority
		}
		if set["sort-order"] {
			in.SortOrder = sortOrder
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		res, err := client.UpdateTodo(ctx, in)
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, res)
		}
		printWarnings(stderr, res.Warnings)
		fmt.Fprintf(stdout, "%s\t%s\t[%s/%s]\n", res.Todo.ID, res.Todo.Title, res.Todo.Status, res.Todo.Priority)
		return nil

	case "claim":
		fs := newFlagSet("todo claim", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		idFlag := fs.String("id", "", "Todo ID")
		sessionID := fs.String("session", "", "Session ID (auto-upserts CLI session if omitted)")
		ttl := fs.Int("ttl", 0, "Claim lease TTL in minutes")
		role := fs.String("role", "human", "Agent role label")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		todoID := firstNonEmptyStr(*idFlag, fs.Arg(0))
		if todoID == "" {
			return errors.New("todo id is required")
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		sesID := defaultSessionID(*sessionID)
		if sesID == "" {
			ses, err := client.UpsertSession(ctx, store.UpsertSessionInput{
				Host:              "cli",
				AgentRole:         *role,
				ExternalSessionID: "cli-" + *role,
			})
			if err != nil {
				return fmt.Errorf("create cli session: %w", err)
			}
			sesID = ses.ID
		}

		resolvedActor := defaultActor(*actor, *role)
		t, err := client.ClaimTodo(ctx, store.ClaimTodoInput{
			TodoID:     todoID,
			SessionID:  sesID,
			TTLMinutes: *ttl,
			AgentRole:  *role,
			Actor:      resolvedActor,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, t)
		}
		fmt.Fprintf(stdout, "Claimed %s (%s) for session %s\n", t.ID, t.Title, t.ClaimedBySessionID)
		return nil

	case "release":
		fs := newFlagSet("todo release", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		idFlag := fs.String("id", "", "Todo ID")
		sessionID := fs.String("session", "", "Session ID")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		todoID := firstNonEmptyStr(*idFlag, fs.Arg(0))
		if todoID == "" {
			return errors.New("todo id is required")
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		t, err := client.ReleaseTodo(ctx, store.ReleaseTodoInput{
			TodoID:    todoID,
			SessionID: defaultSessionID(*sessionID),
			Actor:     defaultActor(*actor, "cli"),
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, t)
		}
		fmt.Fprintf(stdout, "Released %s (%s) -> %s\n", t.ID, t.Title, t.Status)
		return nil

	case "depend":
		fs := newFlagSet("todo depend", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		todoIDFlag := fs.String("todo", "", "Dependent todo ID")
		dependsOnFlag := fs.String("on", "", "Prerequisite todo ID")
		dependsOnAlt := fs.String("depends-on", "", "Prerequisite todo ID")
		relType := fs.String("type", "", "Relation type (depends_on|blocks)")
		relTypeAlt := fs.String("relation", "", "Relation type (depends_on|blocks)")
		sessionID := fs.String("session", "", "Session ID")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		todoID := firstNonEmptyStr(*todoIDFlag, fs.Arg(0))
		dependsOn := firstNonEmptyStr(*dependsOnFlag, *dependsOnAlt, fs.Arg(1))
		if todoID == "" || dependsOn == "" {
			return errors.New("todo_id and depends_on_todo_id are required")
		}
		relation := firstNonEmptyStr(*relType, *relTypeAlt, "depends_on")

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		if err := client.AddDependency(ctx, store.AddDependencyInput{
			TodoID:          todoID,
			DependsOnTodoID: dependsOn,
			RelationType:    relation,
			SessionID:       defaultSessionID(*sessionID),
			Actor:           defaultActor(*actor, "cli"),
		}); err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, map[string]string{
				"status":             "ok",
				"todo_id":            todoID,
				"depends_on_todo_id": dependsOn,
				"relation_type":      relation,
			})
		}
		fmt.Fprintf(stdout, "%s %s %s\n", todoID, relation, dependsOn)
		return nil

	case "next":
		fs := newFlagSet("todo next", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		planID := fs.String("plan", "", "Filter by plan ID")
		planIDAlt := fs.String("plan-id", "", "Filter by plan ID")
		limit := fs.Int("limit", 0, "Maximum results")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		todos, err := client.NextReadyTodos(ctx, firstNonEmptyStr(*planID, *planIDAlt), *limit)
		if err != nil {
			return err
		}
		return printTodos(stdout, todos, *jsonOut)

	default:
		return fmt.Errorf("unknown todo subcommand %q (expected create, list, get, update, claim, release, depend, next)", sub)
	}
}

func printTodos(stdout io.Writer, todos []store.Todo, jsonOut bool) error {
	if jsonOut {
		return writeJSONOut(stdout, todos)
	}
	if len(todos) == 0 {
		fmt.Fprintln(stdout, "(no todos)")
		return nil
	}
	tw := newTabWriter(stdout)
	fmt.Fprintln(tw, "ID\tSTATUS\tPRIORITY\tPLAN\tCLAIMED_BY\tTITLE")
	for _, t := range todos {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Status, t.Priority, t.PlanID, t.ClaimedBySessionID, t.Title)
	}
	return tw.Flush()
}

// --- report ---

func cmdReport(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: taskify report <create|list>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "create":
		fs := newFlagSet("report create", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		planID := fs.String("plan", "", "Plan ID")
		planIDAlt := fs.String("plan-id", "", "Plan ID")
		todoID := fs.String("todo", "", "Todo ID")
		todoIDAlt := fs.String("todo-id", "", "Todo ID")
		repType := fs.String("type", "", "Report type (completion|verification|handoff|incident|progress)")
		repTypeAlt := fs.String("report-type", "", "Report type")
		title := fs.String("title", "", "Report title")
		summary := fs.String("summary", "", "Concise summary")
		details := fs.String("details", "", "Markdown details")
		detailsAlt := fs.String("details-md", "", "Markdown details")
		outcome := fs.String("outcome", "", "Outcome (passed|failed|partial|info)")
		sessionID := fs.String("session", "", "Session ID")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		resolvedType := firstNonEmptyStr(*repType, *repTypeAlt, "progress")
		resolvedTitle := strings.TrimSpace(*title)
		if resolvedTitle == "" && fs.NArg() > 0 {
			resolvedTitle = strings.Join(fs.Args(), " ")
		}
		if resolvedTitle == "" {
			return errors.New("report title is required (--title or positional arg)")
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		r, err := client.CreateReport(ctx, store.CreateReportInput{
			PlanID:     firstNonEmptyStr(*planID, *planIDAlt),
			TodoID:     firstNonEmptyStr(*todoID, *todoIDAlt),
			SessionID:  defaultSessionID(*sessionID),
			ReportType: resolvedType,
			Title:      resolvedTitle,
			Summary:    *summary,
			DetailsMD:  firstNonEmptyStr(*details, *detailsAlt),
			Outcome:    *outcome,
			Actor:      defaultActor(*actor, "cli"),
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, r)
		}
		fmt.Fprintf(stdout, "%s\t%s\t[%s/%s]\n", r.ID, r.Title, r.ReportType, r.Outcome)
		return nil

	case "list":
		fs := newFlagSet("report list", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		planID := fs.String("plan", "", "Filter by plan ID")
		planIDAlt := fs.String("plan-id", "", "Filter by plan ID")
		todoID := fs.String("todo", "", "Filter by todo ID")
		todoIDAlt := fs.String("todo-id", "", "Filter by todo ID")
		sessionID := fs.String("session", "", "Filter by session ID")
		repType := fs.String("type", "", "Filter by report type")
		repTypeAlt := fs.String("report-type", "", "Filter by report type")
		outcome := fs.String("outcome", "", "Filter by outcome")
		limit := fs.Int("limit", 0, "Maximum results")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		reports, err := client.ListReports(ctx, store.ReportFilter{
			PlanID:     firstNonEmptyStr(*planID, *planIDAlt),
			TodoID:     firstNonEmptyStr(*todoID, *todoIDAlt),
			SessionID:  *sessionID,
			ReportType: firstNonEmptyStr(*repType, *repTypeAlt),
			Outcome:    *outcome,
			Limit:      *limit,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, reports)
		}
		if len(reports) == 0 {
			fmt.Fprintln(stdout, "(no reports)")
			return nil
		}
		tw := newTabWriter(stdout)
		fmt.Fprintln(tw, "ID\tTYPE\tOUTCOME\tPLAN\tTODO\tTITLE")
		for _, r := range reports {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.ReportType, r.Outcome, r.PlanID, r.TodoID, r.Title)
		}
		return tw.Flush()

	default:
		return fmt.Errorf("unknown report subcommand %q (expected create, list)", sub)
	}
}

// --- decision ---

func cmdDecision(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: taskify decision <create|resolve|list>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "create":
		fs := newFlagSet("decision create", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		planID := fs.String("plan", "", "Plan ID")
		planIDAlt := fs.String("plan-id", "", "Plan ID")
		todoID := fs.String("todo", "", "Todo ID")
		todoIDAlt := fs.String("todo-id", "", "Todo ID")
		kind := fs.String("kind", "", "Kind (decision|finding|open_question|blocker)")
		title := fs.String("title", "", "Decision title")
		body := fs.String("body", "", "Context or rationale")
		resolution := fs.String("resolution", "", "Optional resolution")
		status := fs.String("status", "", "Status (open|resolved|superseded)")
		sessionID := fs.String("session", "", "Session ID")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		resolvedTitle := strings.TrimSpace(*title)
		if resolvedTitle == "" && fs.NArg() > 0 {
			resolvedTitle = strings.Join(fs.Args(), " ")
		}
		if resolvedTitle == "" {
			return errors.New("decision title is required (--title or positional arg)")
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		d, err := client.CreateDecision(ctx, store.CreateDecisionInput{
			PlanID:     firstNonEmptyStr(*planID, *planIDAlt),
			TodoID:     firstNonEmptyStr(*todoID, *todoIDAlt),
			SessionID:  defaultSessionID(*sessionID),
			Kind:       *kind,
			Title:      resolvedTitle,
			Body:       *body,
			Resolution: *resolution,
			Status:     *status,
			Actor:      defaultActor(*actor, "cli"),
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, d)
		}
		fmt.Fprintf(stdout, "%s\t%s\t[%s/%s]\n", d.ID, d.Title, d.Kind, d.Status)
		return nil

	case "resolve":
		fs := newFlagSet("decision resolve", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		idFlag := fs.String("id", "", "Decision ID")
		resolution := fs.String("resolution", "", "Resolution text")
		status := fs.String("status", "", "Status (resolved|superseded)")
		sessionID := fs.String("session", "", "Session ID")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		decID := firstNonEmptyStr(*idFlag, fs.Arg(0))
		if decID == "" {
			return errors.New("decision id is required")
		}
		resText := strings.TrimSpace(*resolution)
		if resText == "" && *idFlag == "" && fs.NArg() > 1 {
			resText = strings.Join(fs.Args()[1:], " ")
		} else if resText == "" && *idFlag != "" && fs.NArg() > 0 {
			resText = strings.Join(fs.Args(), " ")
		}
		if resText == "" {
			return errors.New("resolution is required (--resolution)")
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		d, err := client.ResolveDecision(ctx, store.ResolveDecisionInput{
			ID:         decID,
			Resolution: resText,
			Status:     *status,
			SessionID:  defaultSessionID(*sessionID),
			Actor:      defaultActor(*actor, "cli"),
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, d)
		}
		fmt.Fprintf(stdout, "%s\t%s\t[%s]\t%s\n", d.ID, d.Title, d.Status, d.Resolution)
		return nil

	case "list":
		fs := newFlagSet("decision list", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		planID := fs.String("plan", "", "Filter by plan ID")
		planIDAlt := fs.String("plan-id", "", "Filter by plan ID")
		todoID := fs.String("todo", "", "Filter by todo ID")
		todoIDAlt := fs.String("todo-id", "", "Filter by todo ID")
		sessionID := fs.String("session", "", "Filter by session ID")
		kind := fs.String("kind", "", "Filter by kind")
		status := fs.String("status", "", "Filter by status")
		limit := fs.Int("limit", 0, "Maximum results")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		decisions, err := client.ListDecisions(ctx, store.DecisionFilter{
			PlanID:    firstNonEmptyStr(*planID, *planIDAlt),
			TodoID:    firstNonEmptyStr(*todoID, *todoIDAlt),
			SessionID: *sessionID,
			Kind:      *kind,
			Status:    *status,
			Limit:     *limit,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, decisions)
		}
		if len(decisions) == 0 {
			fmt.Fprintln(stdout, "(no decisions)")
			return nil
		}
		tw := newTabWriter(stdout)
		fmt.Fprintln(tw, "ID\tKIND\tSTATUS\tTITLE\tRESOLUTION")
		for _, d := range decisions {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", d.ID, d.Kind, d.Status, d.Title, d.Resolution)
		}
		return tw.Flush()

	default:
		return fmt.Errorf("unknown decision subcommand %q (expected create, resolve, list)", sub)
	}
}

// --- rule ---

func cmdRule(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: taskify rule <upsert|list>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "upsert":
		fs := newFlagSet("rule upsert", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		idFlag := fs.String("id", "", "Rule ID to update")
		name := fs.String("name", "", "Rule name")
		content := fs.String("content", "", "Rule content")
		scope := fs.String("scope", "project", "Scope (project|path|phase|tool)")
		pattern := fs.String("pattern", "", "Scope pattern")
		patternAlt := fs.String("scope-pattern", "", "Scope pattern")
		priority := fs.Int("priority", 0, "Numeric priority")
		enabled := fs.Bool("enabled", true, "Enabled status")
		source := fs.String("source", "human", "Rule source (human|agent|imported)")
		sessionID := fs.String("session", "", "Session ID")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		if strings.TrimSpace(*name) == "" {
			return errors.New("rule --name is required")
		}
		if strings.TrimSpace(*content) == "" {
			return errors.New("rule --content is required")
		}

		set := visitedFlags(fs)
		var enabledPtr *bool
		if set["enabled"] {
			enabledPtr = enabled
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		r, err := client.UpsertRule(ctx, store.UpsertRuleInput{
			ID:           *idFlag,
			Name:         *name,
			Content:      *content,
			Scope:        *scope,
			ScopePattern: firstNonEmptyStr(*pattern, *patternAlt),
			Priority:     *priority,
			Enabled:      enabledPtr,
			Source:       *source,
			SessionID:    defaultSessionID(*sessionID),
			Actor:        defaultActor(*actor, "cli"),
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, r)
		}
		fmt.Fprintf(stdout, "%s\t%s\t[%s:%s]\tenabled=%v\n", r.ID, r.Name, r.Scope, r.ScopePattern, r.Enabled)
		return nil

	case "list":
		fs := newFlagSet("rule list", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		scope := fs.String("scope", "", "Filter by scope")
		pathFilter := fs.String("path", "", "Match path-scoped rules")
		phase := fs.String("phase", "", "Match phase-scoped rules")
		tool := fs.String("tool", "", "Match tool-scoped rules")
		pattern := fs.String("pattern", "", "Exact scope pattern")
		patternAlt := fs.String("scope-pattern", "", "Exact scope pattern")
		enabled := fs.Bool("enabled", true, "Filter by enabled")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		set := visitedFlags(fs)
		var enabledPtr *bool
		if set["enabled"] {
			enabledPtr = enabled
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		rules, err := client.GetRules(ctx, store.RuleFilter{
			Scope:        *scope,
			Path:         *pathFilter,
			Phase:        *phase,
			Tool:         *tool,
			ScopePattern: firstNonEmptyStr(*pattern, *patternAlt),
			Enabled:      enabledPtr,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, rules)
		}
		if len(rules) == 0 {
			fmt.Fprintln(stdout, "(no rules)")
			return nil
		}
		tw := newTabWriter(stdout)
		fmt.Fprintln(tw, "ID\tNAME\tSCOPE\tPATTERN\tPRIORITY\tENABLED\tCONTENT")
		for _, r := range rules {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%v\t%s\n", r.ID, r.Name, r.Scope, r.ScopePattern, r.Priority, r.Enabled, r.Content)
		}
		return tw.Flush()

	default:
		return fmt.Errorf("unknown rule subcommand %q (expected upsert, list)", sub)
	}
}

// --- audit ---

func cmdAudit(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: taskify audit <list|log>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		fs := newFlagSet("audit list", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		sessionID := fs.String("session", "", "Filter by session ID")
		todoID := fs.String("todo", "", "Filter by todo ID")
		todoIDAlt := fs.String("todo-id", "", "Filter by todo ID")
		toolCallID := fs.String("tool-call-id", "", "Filter by tool call ID")
		toolName := fs.String("tool", "", "Filter by tool name")
		decision := fs.String("decision", "", "Filter by decision")
		limit := fs.Int("limit", 0, "Maximum results")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		audits, err := client.ListPermissionAudits(ctx, store.PermissionAuditFilter{
			SessionID:  *sessionID,
			TodoID:     firstNonEmptyStr(*todoID, *todoIDAlt),
			ToolCallID: *toolCallID,
			ToolName:   *toolName,
			Decision:   *decision,
			Limit:      *limit,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, audits)
		}
		if len(audits) == 0 {
			fmt.Fprintln(stdout, "(no permission audits)")
			return nil
		}
		tw := newTabWriter(stdout)
		fmt.Fprintln(tw, "ID\tTOOL\tDECISION\tTARGET\tSOURCE\tREASON")
		for _, a := range audits {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", a.ID, a.ToolName, a.Decision, a.Target, a.CaptureSource, a.Reason)
		}
		return tw.Flush()

	case "log":
		fs := newFlagSet("audit log", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		toolName := fs.String("tool", "", "Tool name")
		toolNameAlt := fs.String("tool-name", "", "Tool name")
		decision := fs.String("decision", "", "Decision (pending|granted|denied|auto_approved)")
		todoID := fs.String("todo", "", "Todo ID")
		todoIDAlt := fs.String("todo-id", "", "Todo ID")
		toolCallID := fs.String("tool-call-id", "", "Tool call ID")
		summary := fs.String("summary", "", "Action summary")
		summaryAlt := fs.String("action-summary", "", "Action summary")
		target := fs.String("target", "", "Target file/command")
		reason := fs.String("reason", "", "Reason")
		captureSource := fs.String("capture-source", "mcp_tool", "Capture source (hook|mcp_tool)")
		sessionID := fs.String("session", "", "Session ID")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		resolvedTool := firstNonEmptyStr(*toolName, *toolNameAlt)
		if resolvedTool == "" {
			return errors.New("--tool is required")
		}
		if strings.TrimSpace(*decision) == "" {
			return errors.New("--decision is required (pending|granted|denied|auto_approved)")
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		aud, err := client.LogPermissionAudit(ctx, store.LogPermissionAuditInput{
			SessionID:     defaultSessionID(*sessionID),
			TodoID:        firstNonEmptyStr(*todoID, *todoIDAlt),
			ToolCallID:    *toolCallID,
			ToolName:      resolvedTool,
			ActionSummary: firstNonEmptyStr(*summary, *summaryAlt),
			Target:        *target,
			Decision:      *decision,
			Reason:        *reason,
			CaptureSource: *captureSource,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, aud)
		}
		fmt.Fprintf(stdout, "%s\t%s\t%s\t%s\n", aud.ID, aud.ToolName, aud.Decision, aud.Target)
		return nil

	default:
		return fmt.Errorf("unknown audit subcommand %q (expected list, log)", sub)
	}
}

// --- artifact / activity / session ---

func cmdArtifact(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: taskify artifact <attach|list>")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "attach":
		fs := newFlagSet("artifact attach", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		planID := fs.String("plan", "", "Plan ID")
		todoID := fs.String("todo", "", "Todo ID")
		reportID := fs.String("report", "", "Report ID")
		artType := fs.String("type", "", "Artifact type (file|commit|diff|log|url|output)")
		pathOrURI := fs.String("path", "", "Path or URI")
		desc := fs.String("description", "", "Description")
		meta := fs.String("metadata", "", "Metadata JSON")
		sessionID := fs.String("session", "", "Session ID")
		actor := fs.String("actor", "", "Actor label")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		resolvedPath := firstNonEmptyStr(*pathOrURI, fs.Arg(0))
		if resolvedPath == "" || strings.TrimSpace(*artType) == "" {
			return errors.New("--type and --path are required")
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		art, err := client.AttachArtifact(ctx, store.AttachArtifactInput{
			PlanID:       *planID,
			TodoID:       *todoID,
			ReportID:     *reportID,
			ArtifactType: *artType,
			PathOrURI:    resolvedPath,
			Description:  *desc,
			MetadataJSON: *meta,
			SessionID:    defaultSessionID(*sessionID),
			Actor:        defaultActor(*actor, "cli"),
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, art)
		}
		fmt.Fprintf(stdout, "%s\t[%s]\t%s\n", art.ID, art.ArtifactType, art.PathOrURI)
		return nil

	case "list":
		fs := newFlagSet("artifact list", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		planID := fs.String("plan", "", "Filter by plan ID")
		todoID := fs.String("todo", "", "Filter by todo ID")
		reportID := fs.String("report", "", "Filter by report ID")
		artType := fs.String("type", "", "Filter by artifact type")
		limit := fs.Int("limit", 0, "Maximum results")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		arts, err := client.ListArtifacts(ctx, store.ArtifactFilter{
			PlanID:       *planID,
			TodoID:       *todoID,
			ReportID:     *reportID,
			ArtifactType: *artType,
			Limit:        *limit,
		})
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, arts)
		}
		if len(arts) == 0 {
			fmt.Fprintln(stdout, "(no artifacts)")
			return nil
		}
		tw := newTabWriter(stdout)
		fmt.Fprintln(tw, "ID\tTYPE\tPATH_OR_URI\tDESCRIPTION")
		for _, a := range arts {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", a.ID, a.ArtifactType, a.PathOrURI, a.Description)
		}
		return tw.Flush()

	default:
		return fmt.Errorf("unknown artifact subcommand %q (expected attach, list)", sub)
	}
}

func cmdActivity(args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "list" {
		args = args[1:]
	}
	fs := newFlagSet("activity list", stderr)
	projectDir := fs.String("project", "", "Project root directory")
	sessionID := fs.String("session", "", "Filter by session ID")
	entityType := fs.String("entity-type", "", "Filter by entity type")
	entityID := fs.String("entity-id", "", "Filter by entity ID")
	action := fs.String("action", "", "Filter by action")
	limit := fs.Int("limit", 50, "Maximum results")
	jsonOut := fs.Bool("json", false, "Output JSON")
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}

	_, client, err := ensureProjectClient(*projectDir)
	if err != nil {
		return err
	}
	ctx, cancel := defaultContext()
	defer cancel()

	logs, err := client.ListActivity(ctx, store.ActivityFilter{
		SessionID:  *sessionID,
		EntityType: *entityType,
		EntityID:   *entityID,
		Action:     *action,
		Limit:      *limit,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSONOut(stdout, logs)
	}
	if len(logs) == 0 {
		fmt.Fprintln(stdout, "(no activity)")
		return nil
	}
	tw := newTabWriter(stdout)
	fmt.Fprintln(tw, "TIME\tENTITY\tACTION\tACTOR\tDIFF")
	for _, l := range logs {
		fmt.Fprintf(tw, "%s\t%s:%s\t%s\t%s\t%s\n", l.CreatedAt.Format(time.RFC3339), l.EntityType, l.EntityID, l.Action, l.Actor, l.DiffJSON)
	}
	return tw.Flush()
}

func cmdSession(args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "list" {
		args = args[1:]
	}
	fs := newFlagSet("session list", stderr)
	projectDir := fs.String("project", "", "Project root directory")
	host := fs.String("host", "", "Filter by host")
	status := fs.String("status", "", "Filter by status")
	limit := fs.Int("limit", 50, "Maximum results")
	jsonOut := fs.Bool("json", false, "Output JSON")
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}

	_, client, err := ensureProjectClient(*projectDir)
	if err != nil {
		return err
	}
	ctx, cancel := defaultContext()
	defer cancel()

	sessions, err := client.ListSessions(ctx, store.SessionFilter{
		Host:   *host,
		Status: *status,
		Limit:  *limit,
	})
	if err != nil {
		return err
	}
	if *jsonOut {
		return writeJSONOut(stdout, sessions)
	}
	if len(sessions) == 0 {
		fmt.Fprintln(stdout, "(no sessions)")
		return nil
	}
	tw := newTabWriter(stdout)
	fmt.Fprintln(tw, "ID\tHOST\tROLE\tSTATUS\tLAST_SEEN")
	for _, s := range sessions {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", s.ID, s.Host, s.AgentRole, s.Status, s.LastSeenAt.Format(time.RFC3339))
	}
	return tw.Flush()
}

// --- sql ---

func cmdSQL(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("sql", stderr)
	projectDir := fs.String("project", "", "Project root directory")
	write := fs.Bool("write", false, "Allow mutating SQL statements")
	jsonOut := fs.Bool("json", false, "Output JSON")
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}

	query := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if query == "" {
		return errors.New("SQL query is required: taskify sql \"<query>\"")
	}

	_, client, err := ensureProjectClient(*projectDir)
	if err != nil {
		return err
	}
	ctx, cancel := defaultContext()
	defer cancel()

	res, err := client.QuerySQL(ctx, query, !*write)
	if err != nil {
		return err
	}

	if *jsonOut {
		return writeJSONOut(stdout, res)
	}
	if len(res.Columns) == 0 {
		fmt.Fprintf(stdout, "(%d rows)\n", res.RowCount)
		return nil
	}

	tw := newTabWriter(stdout)
	fmt.Fprintln(tw, strings.Join(res.Columns, "\t"))
	seps := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		seps[i] = strings.Repeat("-", len(c))
	}
	fmt.Fprintln(tw, strings.Join(seps, "\t"))
	for _, row := range res.Rows {
		cells := make([]string, len(row))
		for i, v := range row {
			if v == nil {
				cells[i] = "NULL"
			} else {
				cells[i] = fmt.Sprintf("%v", v)
			}
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "(%d row(s))\n", res.RowCount)
	return nil
}

// --- export ---

func cmdExport(args []string, stdout, stderr io.Writer) error {
	fs := newFlagSet("export", stderr)
	projectDir := fs.String("project", "", "Project root directory")
	format := fs.String("format", "md", "Export format (md|json)")
	planID := fs.String("plan", "", "Optional plan ID scope")
	outPath := fs.String("out", "", "Optional output file path (defaults to stdout)")
	if err := parseFlagsPermissive(fs, args); err != nil {
		return err
	}

	_, client, err := ensureProjectClient(*projectDir)
	if err != nil {
		return err
	}
	ctx, cancel := defaultContext()
	defer cancel()

	data, err := export.Export(ctx, client, export.Options{
		Format: *format,
		PlanID: *planID,
	})
	if err != nil {
		return err
	}

	target := strings.TrimSpace(*outPath)
	if target == "" || target == "-" {
		_, err := stdout.Write(data)
		return err
	}

	if dir := filepath.Dir(target); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create export directory: %w", err)
		}
	}
	if err := os.WriteFile(target, data, 0o644); err != nil {
		return fmt.Errorf("write export file: %w", err)
	}
	fmt.Fprintf(stdout, "Exported %s to %s\n", *format, target)
	return nil
}

// --- config ---

func cmdConfig(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: taskify config <get|set> [key] [value]")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "get":
		fs := newFlagSet("config get", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		cfg, err := client.GetConfig(ctx)
		if err != nil {
			return err
		}

		if fs.NArg() == 0 {
			if *jsonOut {
				return writeJSONOut(stdout, cfg)
			}
			fmt.Fprintf(stdout, "permission_audits=%v\n", cfg.PermissionAudits)
			fmt.Fprintf(stdout, "sync_mode=%s\n", cfg.SyncMode)
			fmt.Fprintf(stdout, "idle_timeout_minutes=%d\n", cfg.IdleTimeoutMinutes)
			fmt.Fprintf(stdout, "default_claim_ttl_minutes=%d\n", cfg.DefaultClaimTTLMinutes)
			return nil
		}

		key := fs.Arg(0)
		val, err := configKeyValue(*cfg, key)
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, map[string]any{key: val})
		}
		fmt.Fprintf(stdout, "%v\n", val)
		return nil

	case "set":
		fs := newFlagSet("config set", stderr)
		projectDir := fs.String("project", "", "Project root directory")
		jsonOut := fs.Bool("json", false, "Output JSON")
		if err := parseFlagsPermissive(fs, rest); err != nil {
			return err
		}
		if fs.NArg() < 2 {
			return errors.New("usage: taskify config set <key> <value>")
		}
		key, rawVal := fs.Arg(0), fs.Arg(1)

		patch, err := buildConfigPatch(key, rawVal)
		if err != nil {
			return err
		}

		_, client, err := ensureProjectClient(*projectDir)
		if err != nil {
			return err
		}
		ctx, cancel := defaultContext()
		defer cancel()

		cfg, err := client.UpdateConfig(ctx, patch)
		if err != nil {
			return err
		}
		if *jsonOut {
			return writeJSONOut(stdout, cfg)
		}
		val, _ := configKeyValue(*cfg, key)
		fmt.Fprintf(stdout, "%s=%v\n", key, val)
		return nil

	default:
		return fmt.Errorf("unknown config subcommand %q (expected get, set)", sub)
	}
}

func configKeyValue(cfg config.Config, key string) (any, error) {
	switch key {
	case "permission_audits":
		return cfg.PermissionAudits, nil
	case "sync_mode":
		return cfg.SyncMode, nil
	case "idle_timeout_minutes":
		return cfg.IdleTimeoutMinutes, nil
	case "default_claim_ttl_minutes":
		return cfg.DefaultClaimTTLMinutes, nil
	default:
		return nil, fmt.Errorf("unknown config key %q (valid: permission_audits, sync_mode, idle_timeout_minutes, default_claim_ttl_minutes)", key)
	}
}

func buildConfigPatch(key, rawVal string) (daemon.ConfigPatch, error) {
	var patch daemon.ConfigPatch
	switch key {
	case "permission_audits":
		v, err := strconv.ParseBool(rawVal)
		if err != nil {
			return patch, fmt.Errorf("invalid boolean for permission_audits %q: %w", rawVal, err)
		}
		patch.PermissionAudits = &v
	case "sync_mode":
		v := strings.TrimSpace(rawVal)
		if v != "soft" && v != "strict" {
			return patch, fmt.Errorf("invalid sync_mode %q: must be \"soft\" or \"strict\"", rawVal)
		}
		patch.SyncMode = &v
	case "idle_timeout_minutes":
		v, err := strconv.Atoi(rawVal)
		if err != nil || v <= 0 {
			return patch, fmt.Errorf("invalid integer (> 0) for idle_timeout_minutes %q", rawVal)
		}
		patch.IdleTimeoutMinutes = &v
	case "default_claim_ttl_minutes":
		v, err := strconv.Atoi(rawVal)
		if err != nil || v <= 0 {
			return patch, fmt.Errorf("invalid integer (> 0) for default_claim_ttl_minutes %q", rawVal)
		}
		patch.DefaultClaimTTLMinutes = &v
	default:
		return patch, fmt.Errorf("unknown config key %q (valid: permission_audits, sync_mode, idle_timeout_minutes, default_claim_ttl_minutes)", key)
	}
	return patch, nil
}
