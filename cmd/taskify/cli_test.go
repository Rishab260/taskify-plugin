package main_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/export"
)

func buildTaskifyBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "taskify")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build taskify failed: %v\n%s", err, string(out))
	}
	return binPath
}

func runCLI(t *testing.T, binPath, dir string, stdin string, args ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, binPath, args...)
	cmd.Dir = dir
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("exec %v failed: %v", args, err)
		}
	}
	return stdout.String(), stderr.String(), exitCode
}

func mustRunCLI(t *testing.T, binPath, dir string, args ...string) string {
	t.Helper()
	stdout, stderr, code := runCLI(t, binPath, dir, "", args...)
	if code != 0 {
		t.Fatalf("taskify %v exited %d\nstdout:\n%s\nstderr:\n%s", args, code, stdout, stderr)
	}
	return stdout
}

func initTempGitRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	cmd := exec.Command("git", "init")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init failed: %v\n%s", err, string(out))
	}
	return repo
}

func TestCLIEndToEnd(t *testing.T) {
	binPath := buildTaskifyBinary(t)
	repoDir := initTempGitRepo(t)

	t.Cleanup(func() {
		_, _, _ = runCLI(t, binPath, repoDir, "", "daemon", "stop")
	})

	// Uninitialized repo hook fast-path: exit 0, "{}\n", no .taskify dir created.
	hookOut, hookErr, hookCode := runCLI(t, binPath, repoDir, `{"conversationId":"conv-uninit","cwd":"`+repoDir+`"}`, "hook", "SessionStart")
	if hookCode != 0 {
		t.Fatalf("uninit hook exited %d: %s", hookCode, hookErr)
	}
	if hookOut != "{}\n" {
		t.Fatalf("expected uninit hook output %q, got %q", "{}\n", hookOut)
	}
	if _, err := os.Stat(filepath.Join(repoDir, ".taskify")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected no .taskify after uninit hook, stat err=%v", err)
	}

	// 1. taskify init
	initOut := mustRunCLI(t, binPath, repoDir, "init")
	if !strings.Contains(initOut, repoDir) {
		t.Fatalf("init output missing repo path %q: %s", repoDir, initOut)
	}
	paths := config.Paths(repoDir)
	if _, err := os.Stat(paths.DB); err != nil {
		t.Fatalf("expected DB at %s: %v", paths.DB, err)
	}
	if _, err := os.Stat(paths.Config); err != nil {
		t.Fatalf("expected config at %s: %v", paths.Config, err)
	}

	// 2. taskify plan create
	planOut := mustRunCLI(t, binPath, repoDir, "plan", "create", "--title", "MVP Launch", "--goal", "Ship Taskify", "--status", "active", "--priority", "high", "--json")
	var createdPlan struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(planOut), &createdPlan); err != nil {
		t.Fatalf("parse plan create JSON: %v\n%s", err, planOut)
	}
	if !strings.HasPrefix(createdPlan.ID, "pln_") || createdPlan.Title != "MVP Launch" {
		t.Fatalf("unexpected plan create result: %+v", createdPlan)
	}

	// 3. taskify todo create
	todoOut := mustRunCLI(t, binPath, repoDir, "todo", "create", "--plan", createdPlan.ID, "--title", "Wire CLI commands", "--priority", "high", "--json")
	var createdTodo struct {
		ID     string `json:"id"`
		PlanID string `json:"plan_id"`
		Title  string `json:"title"`
	}
	if err := json.Unmarshal([]byte(todoOut), &createdTodo); err != nil {
		t.Fatalf("parse todo create JSON: %v\n%s", err, todoOut)
	}
	if !strings.HasPrefix(createdTodo.ID, "tod_") || createdTodo.PlanID != createdPlan.ID {
		t.Fatalf("unexpected todo create result: %+v", createdTodo)
	}

	// 4. taskify status
	statusOut := mustRunCLI(t, binPath, repoDir, "status")
	for _, want := range []string{"MVP Launch", createdPlan.ID, "Wire CLI commands", createdTodo.ID} {
		if !strings.Contains(statusOut, want) {
			t.Fatalf("status output missing %q:\n%s", want, statusOut)
		}
	}

	// 5. taskify sql
	sqlOut := mustRunCLI(t, binPath, repoDir, "sql", "SELECT count(*) FROM plans")
	if !strings.Contains(sqlOut, "1") {
		t.Fatalf("expected count 1 in sql output:\n%s", sqlOut)
	}
	_, _, roCode := runCLI(t, binPath, repoDir, "", "sql", "DELETE FROM plans")
	if roCode == 0 {
		t.Fatalf("expected read-only sql rejection for DELETE without --write")
	}

	// 6. taskify export --format md & --format json
	mdOut := mustRunCLI(t, binPath, repoDir, "export", "--format", "md")
	for _, want := range []string{"# Taskify Export", "## Plans", "MVP Launch", "## Todos", "- [ ] **Wire CLI commands**"} {
		if !strings.Contains(mdOut, want) {
			t.Fatalf("export md missing %q:\n%s", want, mdOut)
		}
	}

	jsonExportPath := filepath.Join(t.TempDir(), "snapshot.json")
	_ = mustRunCLI(t, binPath, repoDir, "export", "--format", "json", "--plan", createdPlan.ID, "--out", jsonExportPath)
	rawExport, err := os.ReadFile(jsonExportPath)
	if err != nil {
		t.Fatalf("read exported json file: %v", err)
	}
	var bundle export.Bundle
	if err := json.Unmarshal(rawExport, &bundle); err != nil {
		t.Fatalf("parse exported json: %v", err)
	}
	if len(bundle.Plans) != 1 || len(bundle.Todos) != 1 {
		t.Fatalf("unexpected exported counts: plans=%d todos=%d", len(bundle.Plans), len(bundle.Todos))
	}

	// 7. taskify config set & get
	_ = mustRunCLI(t, binPath, repoDir, "config", "set", "permission_audits", "true")
	cfgVal := strings.TrimSpace(mustRunCLI(t, binPath, repoDir, "config", "get", "permission_audits"))
	if cfgVal != "true" {
		t.Fatalf("expected permission_audits=true, got %q", cfgVal)
	}
	cfg, err := config.LoadConfig(repoDir)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.PermissionAudits {
		t.Fatalf("expected persisted PermissionAudits=true in config.json")
	}

	// 8. Exercise governance/workflow subcommands (depend, next, claim, release, report, decision, rule, audit, artifact, activity, session, hook)
	todo2Out := mustRunCLI(t, binPath, repoDir, "todo", "create", "--plan", createdPlan.ID, "--title", "Document CLI", "--priority", "medium", "--json")
	var createdTodo2 struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(todo2Out), &createdTodo2); err != nil {
		t.Fatalf("parse todo2 JSON: %v\n%s", err, todo2Out)
	}
	_ = mustRunCLI(t, binPath, repoDir, "todo", "depend", createdTodo2.ID, createdTodo.ID)

	nextBefore := mustRunCLI(t, binPath, repoDir, "todo", "next", "--plan", createdPlan.ID)
	if !strings.Contains(nextBefore, createdTodo.ID) || strings.Contains(nextBefore, createdTodo2.ID) {
		t.Fatalf("expected only %s ready before completion, got:\n%s", createdTodo.ID, nextBefore)
	}

	_ = mustRunCLI(t, binPath, repoDir, "todo", "claim", createdTodo.ID, "--role", "tester")
	_ = mustRunCLI(t, binPath, repoDir, "todo", "release", createdTodo.ID)
	_ = mustRunCLI(t, binPath, repoDir, "todo", "claim", createdTodo.ID, "--role", "tester")
	_ = mustRunCLI(t, binPath, repoDir, "todo", "update", createdTodo.ID, "--status", "completed")

	nextAfter := mustRunCLI(t, binPath, repoDir, "todo", "next", "--plan", createdPlan.ID)
	if !strings.Contains(nextAfter, createdTodo2.ID) {
		t.Fatalf("expected %s ready after dependency completed, got:\n%s", createdTodo2.ID, nextAfter)
	}

	_ = mustRunCLI(t, binPath, repoDir, "plan", "update", createdPlan.ID, "--priority", "critical")
	planGetOut := mustRunCLI(t, binPath, repoDir, "plan", "get", createdPlan.ID)
	if !strings.Contains(planGetOut, "critical") {
		t.Fatalf("expected updated priority critical in plan get:\n%s", planGetOut)
	}
	planListOut := mustRunCLI(t, binPath, repoDir, "plan", "list")
	if !strings.Contains(planListOut, createdPlan.ID) {
		t.Fatalf("expected plan %s in plan list:\n%s", createdPlan.ID, planListOut)
	}

	_ = mustRunCLI(t, binPath, repoDir, "report", "create", "--plan", createdPlan.ID, "--todo", createdTodo.ID, "--type", "completion", "--title", "CLI verified", "--outcome", "passed")
	repListOut := mustRunCLI(t, binPath, repoDir, "report", "list", "--plan", createdPlan.ID)
	if !strings.Contains(repListOut, "CLI verified") {
		t.Fatalf("expected report in report list:\n%s", repListOut)
	}

	decOut := mustRunCLI(t, binPath, repoDir, "decision", "create", "--plan", createdPlan.ID, "--title", "Keep flag parser permissive", "--json")
	var createdDec struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(decOut), &createdDec); err != nil {
		t.Fatalf("parse decision JSON: %v\n%s", err, decOut)
	}
	_ = mustRunCLI(t, binPath, repoDir, "decision", "resolve", createdDec.ID, "--resolution", "Confirmed")
	decListOut := mustRunCLI(t, binPath, repoDir, "decision", "list", "--plan", createdPlan.ID)
	if !strings.Contains(decListOut, "Confirmed") {
		t.Fatalf("expected resolved decision in decision list:\n%s", decListOut)
	}

	_ = mustRunCLI(t, binPath, repoDir, "artifact", "attach", "--plan", createdPlan.ID, "--todo", createdTodo.ID, "--type", "file", "--path", "cmd/taskify/main.go")
	artListOut := mustRunCLI(t, binPath, repoDir, "artifact", "list", "--plan", createdPlan.ID)
	if !strings.Contains(artListOut, "cmd/taskify/main.go") {
		t.Fatalf("expected artifact in artifact list:\n%s", artListOut)
	}

	_ = mustRunCLI(t, binPath, repoDir, "rule", "upsert", "--name", "test-rule", "--scope", "project", "--content", "Always run go test -race.")
	ruleListOut := mustRunCLI(t, binPath, repoDir, "rule", "list")
	if !strings.Contains(ruleListOut, "test-rule") {
		t.Fatalf("expected test-rule in rule list:\n%s", ruleListOut)
	}
	_ = mustRunCLI(t, binPath, repoDir, "audit", "log", "--tool", "run_command", "--decision", "granted", "--target", "go test")
	auditListOut := mustRunCLI(t, binPath, repoDir, "audit", "list")
	if !strings.Contains(auditListOut, "run_command") {
		t.Fatalf("expected run_command in audit list:\n%s", auditListOut)
	}

	actOut := mustRunCLI(t, binPath, repoDir, "activity", "list", "--limit", "5")
	if !strings.Contains(actOut, "rule:") || !strings.Contains(actOut, "decision:") {
		t.Fatalf("expected recent rule/decision activity log entries:\n%s", actOut)
	}
	sesOut := mustRunCLI(t, binPath, repoDir, "session", "list")
	if !strings.Contains(sesOut, "cli") {
		t.Fatalf("expected cli session in session list:\n%s", sesOut)
	}

	// Hook on initialized repo injects project rule + active plan.
	initHookOut, initHookErr, initHookCode := runCLI(t, binPath, repoDir, `{"conversationId":"conv-init-1","cwd":"`+repoDir+`"}`, "hook", "SessionStart")
	if initHookCode != 0 {
		t.Fatalf("init hook exited %d: %s", initHookCode, initHookErr)
	}
	if !strings.Contains(initHookOut, "injectSteps") || !strings.Contains(initHookOut, "MVP Launch") || !strings.Contains(initHookOut, "test-rule") {
		t.Fatalf("unexpected initialized hook output:\n%s", initHookOut)
	}

	// Daemon status, idempotent init while daemon is running, then stop.
	daemonStat := mustRunCLI(t, binPath, repoDir, "daemon", "status")
	if !strings.Contains(daemonStat, "running") {
		t.Fatalf("expected running in daemon status:\n%s", daemonStat)
	}
	reinitLiveOut := mustRunCLI(t, binPath, repoDir, "init")
	if !strings.Contains(reinitLiveOut, "already initialized") {
		t.Fatalf("expected idempotent init notice while daemon running, got: %s", reinitLiveOut)
	}
	_ = mustRunCLI(t, binPath, repoDir, "daemon", "stop")
	if _, err := os.Stat(paths.Socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected daemon socket removed after stop, stat err=%v", err)
	}

	// Idempotent init when daemon is stopped and version check.
	reinitOut := mustRunCLI(t, binPath, repoDir, "init")
	if !strings.Contains(reinitOut, "already initialized") {
		t.Fatalf("expected idempotent init notice, got: %s", reinitOut)
	}
	verOut := mustRunCLI(t, binPath, repoDir, "version")
	if !strings.Contains(verOut, "taskify ") {
		t.Fatalf("unexpected version output: %s", verOut)
	}
}

func TestPluginManifestsValid(t *testing.T) {
	root := filepath.Join("..", "..")

	readJSONMap := func(rel string) map[string]any {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("parse %s JSON: %v", rel, err)
		}
		return m
	}

	// 1. Antigravity plugin.json
	agPlugin := readJSONMap("plugin.json")
	if agPlugin["name"] != "taskify" {
		t.Fatalf("plugin.json expected name=taskify, got %v", agPlugin["name"])
	}

	// 2. Claude Code .claude-plugin/plugin.json
	ccPlugin := readJSONMap(filepath.Join(".claude-plugin", "plugin.json"))
	if ccPlugin["name"] != "taskify" {
		t.Fatalf(".claude-plugin/plugin.json expected name=taskify, got %v", ccPlugin["name"])
	}

	// 3. mcp_config.json and .mcp.json
	for _, rel := range []string{"mcp_config.json", ".mcp.json"} {
		cfg := readJSONMap(rel)
		servers, ok := cfg["mcpServers"].(map[string]any)
		if !ok {
			t.Fatalf("%s missing mcpServers object", rel)
		}
		taskifySrv, ok := servers["taskify"].(map[string]any)
		if !ok {
			t.Fatalf("%s missing mcpServers.taskify object", rel)
		}
		if taskifySrv["command"] != "taskify" {
			t.Fatalf("%s expected command=taskify, got %v", rel, taskifySrv["command"])
		}
		args, ok := taskifySrv["args"].([]any)
		if !ok || len(args) != 1 || args[0] != "mcp" {
			t.Fatalf("%s expected args=[\"mcp\"], got %v", rel, taskifySrv["args"])
		}
	}

	// 4. Antigravity hooks.json
	agHooks := readJSONMap("hooks.json")
	taskifyHook, ok := agHooks["taskify"].(map[string]any)
	if !ok {
		t.Fatalf("hooks.json missing top-level \"taskify\" object")
	}
	for _, flatEvent := range []string{"SessionStart", "Stop"} {
		arr, ok := taskifyHook[flatEvent].([]any)
		if !ok || len(arr) == 0 {
			t.Fatalf("hooks.json missing non-empty flat array for %s", flatEvent)
		}
		handler, ok := arr[0].(map[string]any)
		if !ok {
			t.Fatalf("hooks.json %s[0] must be handler object", flatEvent)
		}
		cmd, _ := handler["command"].(string)
		if !strings.Contains(cmd, "taskify hook "+flatEvent) {
			t.Fatalf("hooks.json %s command %q must invoke taskify hook %s", flatEvent, cmd, flatEvent)
		}
	}
	for _, groupedEvent := range []string{"PreToolUse", "PostToolUse"} {
		arr, ok := taskifyHook[groupedEvent].([]any)
		if !ok || len(arr) == 0 {
			t.Fatalf("hooks.json missing non-empty grouped array for %s", groupedEvent)
		}
		group, ok := arr[0].(map[string]any)
		if !ok || group["matcher"] != "*" {
			t.Fatalf("hooks.json %s[0] expected matcher=\"*\", got %v", groupedEvent, arr[0])
		}
		inner, ok := group["hooks"].([]any)
		if !ok || len(inner) == 0 {
			t.Fatalf("hooks.json %s[0].hooks must be non-empty", groupedEvent)
		}
		handler, _ := inner[0].(map[string]any)
		cmd, _ := handler["command"].(string)
		if !strings.Contains(cmd, "taskify hook "+groupedEvent) {
			t.Fatalf("hooks.json %s command %q must invoke taskify hook %s", groupedEvent, cmd, groupedEvent)
		}
	}

	// 5. Claude Code hooks/hooks.json
	ccHooksRoot := readJSONMap(filepath.Join("hooks", "hooks.json"))
	ccHooks, ok := ccHooksRoot["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("hooks/hooks.json missing \"hooks\" object")
	}
	for _, event := range []string{"SessionStart", "PreToolUse", "PostToolUse", "PostToolUseFailure", "Stop", "SessionEnd"} {
		arr, ok := ccHooks[event].([]any)
		if !ok || len(arr) == 0 {
			t.Fatalf("hooks/hooks.json missing non-empty array for %s", event)
		}
		group, ok := arr[0].(map[string]any)
		if !ok {
			t.Fatalf("hooks/hooks.json %s[0] must be object", event)
		}
		inner, ok := group["hooks"].([]any)
		if !ok || len(inner) == 0 {
			t.Fatalf("hooks/hooks.json %s[0].hooks must be non-empty", event)
		}
		handler, _ := inner[0].(map[string]any)
		cmd, _ := handler["command"].(string)
		if !strings.Contains(cmd, "taskify hook "+event) {
			t.Fatalf("hooks/hooks.json %s command %q must invoke taskify hook %s", event, cmd, event)
		}
	}

	// 6. Rules & Skills
	agentsBytes, err := os.ReadFile(filepath.Join(root, "rules", "AGENTS.md"))
	if err != nil {
		t.Fatalf("read rules/AGENTS.md: %v", err)
	}
	for _, kw := range []string{"todo_claim", "rules_get", "report_create"} {
		if !strings.Contains(string(agentsBytes), kw) {
			t.Fatalf("rules/AGENTS.md missing guidance keyword %q", kw)
		}
	}

	skillBytes, err := os.ReadFile(filepath.Join(root, "skills", "taskify", "SKILL.md"))
	if err != nil {
		t.Fatalf("read skills/taskify/SKILL.md: %v", err)
	}
	if !strings.HasPrefix(string(skillBytes), "---\n") || !strings.Contains(string(skillBytes), "name: taskify") {
		t.Fatalf("skills/taskify/SKILL.md missing YAML frontmatter with name: taskify")
	}
}
