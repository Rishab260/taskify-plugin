package hooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/daemon"
	"github.com/rishab/taskify/internal/store"
)

const (
	hostAntigravity = "antigravity"
	hostClaude      = "claude"
)

type normalizedPayload struct {
	Host              string
	Event             string
	CWD               string
	ExternalSessionID string
	ToolCallID        string
	ToolName          string
	ToolArgs          any
	ErrorReason       string
	HasError          bool
}

type antigravitySessionStartOutput struct {
	InjectSteps []antigravityInjectStep `json:"injectSteps"`
}

type antigravityInjectStep struct {
	SystemMessage antigravitySystemMessage `json:"systemMessage"`
}

type antigravitySystemMessage struct {
	SystemMessage string `json:"systemMessage"`
}

type claudeSessionStartOutput struct {
	HookSpecificOutput claudeHookSpecificOutput `json:"hookSpecificOutput"`
}

type claudeHookSpecificOutput struct {
	HookEventName     string `json:"hookEventName"`
	AdditionalContext string `json:"additionalContext"`
}

// Handle normalizes Antigravity and Claude Code lifecycle hook payloads,
// short-circuits uninitialized repositories without calling clientFactory,
// updates daemon state, and writes the host-specific JSON response to stdout.
func Handle(
	ctx context.Context,
	event string,
	stdin io.Reader,
	stdout io.Writer,
	clientFactory func(projectRoot string) (*daemon.Client, error),
) error {
	payload, err := parsePayload(event, stdin)
	if err != nil {
		return err
	}

	cwd := strings.TrimSpace(payload.CWD)
	if cwd == "" {
		wd, wdErr := os.Getwd()
		if wdErr != nil {
			return fmt.Errorf("resolve working directory: %w", wdErr)
		}
		cwd = wd
	}

	projectRoot, ok := config.FindProjectRoot(cwd)
	if !ok {
		return writeJSONLine(stdout, struct{}{})
	}

	if clientFactory == nil {
		clientFactory = func(root string) (*daemon.Client, error) {
			return daemon.EnsureDaemon(root, "")
		}
	}
	client, err := clientFactory(projectRoot)
	if err != nil {
		return fmt.Errorf("create daemon client: %w", err)
	}

	switch payload.Event {
	case "SessionStart":
		return handleSessionStart(ctx, client, stdout, payload)
	case "PreToolUse":
		return handlePreToolUse(ctx, client, stdout, payload)
	case "PostToolUse":
		return handlePostToolUse(ctx, client, stdout, payload, false)
	case "PostToolUseFailure":
		return handlePostToolUse(ctx, client, stdout, payload, true)
	case "Stop":
		return handleStop(ctx, client, stdout, payload)
	case "SessionEnd":
		return handleSessionEnd(ctx, client, stdout, payload)
	default:
		return writeJSONLine(stdout, struct{}{})
	}
}

func parsePayload(event string, stdin io.Reader) (normalizedPayload, error) {
	var raw map[string]any
	if stdin != nil {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return normalizedPayload{}, fmt.Errorf("read hook stdin: %w", err)
		}
		if len(strings.TrimSpace(string(data))) > 0 {
			if err := json.Unmarshal(data, &raw); err != nil {
				return normalizedPayload{}, fmt.Errorf("parse hook stdin JSON: %w", err)
			}
		}
	}
	if raw == nil {
		raw = make(map[string]any)
	}

	host := detectHost(raw)
	resolvedEvent := strings.TrimSpace(event)
	if resolvedEvent == "" {
		resolvedEvent = firstNonEmpty(getString(raw, "hookEventName"), getString(raw, "hook_event_name"))
	}

	out := normalizedPayload{
		Host:  host,
		Event: resolvedEvent,
		CWD:   getString(raw, "cwd"),
	}

	if host == hostAntigravity {
		out.ExternalSessionID = firstNonEmpty(getString(raw, "conversationId"), getString(raw, "session_id"))
		if tc := getMap(raw, "toolCall"); tc != nil {
			out.ToolCallID = getString(tc, "id")
			out.ToolName = getString(tc, "name")
			out.ToolArgs = tc["args"]
		}
	} else {
		out.ExternalSessionID = firstNonEmpty(getString(raw, "session_id"), getString(raw, "conversationId"))
		out.ToolCallID = getString(raw, "tool_use_id")
		out.ToolName = getString(raw, "tool_name")
		out.ToolArgs = raw["tool_input"]
	}

	out.ErrorReason, out.HasError = extractErrorReason(raw["error"])
	return out, nil
}

func detectHost(raw map[string]any) string {
	if hasKey(raw, "conversationId") || hasKey(raw, "toolCall") {
		return hostAntigravity
	}
	if hasKey(raw, "session_id") || hasKey(raw, "tool_name") {
		return hostClaude
	}
	if hasKey(raw, "hookEventName") {
		return hostAntigravity
	}
	return hostClaude
}

func handleSessionStart(ctx context.Context, client *daemon.Client, stdout io.Writer, p normalizedPayload) error {
	ses, err := client.UpsertSession(ctx, store.UpsertSessionInput{
		Host:              p.Host,
		ExternalSessionID: p.ExternalSessionID,
	})
	if err != nil {
		return fmt.Errorf("upsert session: %w", err)
	}

	if _, err := client.ExpireStaleClaims(ctx); err != nil {
		return fmt.Errorf("expire stale claims: %w", err)
	}

	enabled := true
	rules, err := client.GetRules(ctx, store.RuleFilter{
		Scope:   "project",
		Enabled: &enabled,
	})
	if err != nil {
		return fmt.Errorf("get project rules: %w", err)
	}

	plans, err := client.ListPlans(ctx, store.PlanFilter{
		Status: "active",
	})
	if err != nil {
		return fmt.Errorf("list active plans: %w", err)
	}

	inProgressTodos, err := client.ListTodos(ctx, store.TodoFilter{
		Status: "in_progress",
	})
	if err != nil {
		return fmt.Errorf("list in_progress todos: %w", err)
	}

	blockedTodos, err := client.ListTodos(ctx, store.TodoFilter{
		Status: "blocked",
	})
	if err != nil {
		return fmt.Errorf("list blocked todos: %w", err)
	}

	summary := formatSessionContext(ses, rules, plans, inProgressTodos, blockedTodos)

	if p.Host == hostAntigravity {
		return writeJSONLine(stdout, antigravitySessionStartOutput{
			InjectSteps: []antigravityInjectStep{
				{
					SystemMessage: antigravitySystemMessage{
						SystemMessage: summary,
					},
				},
			},
		})
	}

	return writeJSONLine(stdout, claudeSessionStartOutput{
		HookSpecificOutput: claudeHookSpecificOutput{
			HookEventName:     "SessionStart",
			AdditionalContext: summary,
		},
	})
}

func handlePreToolUse(ctx context.Context, client *daemon.Client, stdout io.Writer, p normalizedPayload) error {
	sessionID, err := touchActiveSession(ctx, client, p.Host, p.ExternalSessionID)
	if err != nil {
		return err
	}

	cfg, err := client.GetConfig(ctx)
	if err != nil {
		return fmt.Errorf("get config: %w", err)
	}

	if cfg.PermissionAudits && p.ToolCallID != "" && p.ToolName != "" {
		if _, err := client.RecordPermissionPending(ctx, store.RecordPermissionPendingInput{
			SessionID:     sessionID,
			ToolCallID:    p.ToolCallID,
			ToolName:      p.ToolName,
			ActionSummary: summarizeToolArgs(p.ToolName, p.ToolArgs),
			Target:        extractToolTarget(p.ToolArgs),
			CaptureSource: "hook",
		}); err != nil {
			return fmt.Errorf("record pending permission audit: %w", err)
		}
	}

	return writeJSONLine(stdout, struct{}{})
}

func handlePostToolUse(ctx context.Context, client *daemon.Client, stdout io.Writer, p normalizedPayload, failed bool) error {
	sessionID, err := touchActiveSession(ctx, client, p.Host, p.ExternalSessionID)
	if err != nil {
		return err
	}

	cfg, err := client.GetConfig(ctx)
	if err != nil {
		return fmt.Errorf("get config: %w", err)
	}

	if cfg.PermissionAudits {
		decision := "granted"
		reason := p.ErrorReason
		if failed || p.HasError {
			decision = "denied"
			if reason == "" {
				reason = "tool use failed"
			}
		}

		if err := resolveOrLogPermission(ctx, client, sessionID, p, decision, reason); err != nil {
			return err
		}
	}

	return writeJSONLine(stdout, struct{}{})
}

func handleStop(ctx context.Context, client *daemon.Client, stdout io.Writer, p normalizedPayload) error {
	if _, err := touchActiveSession(ctx, client, p.Host, p.ExternalSessionID); err != nil {
		return err
	}
	return writeJSONLine(stdout, struct{}{})
}

func handleSessionEnd(ctx context.Context, client *daemon.Client, stdout io.Writer, p normalizedPayload) error {
	if p.ExternalSessionID != "" {
		sessions, err := client.ListSessions(ctx, store.SessionFilter{
			Host:              p.Host,
			ExternalSessionID: p.ExternalSessionID,
			Status:            "active",
		})
		if err != nil {
			return fmt.Errorf("list active sessions: %w", err)
		}
		for _, ses := range sessions {
			if err := client.EndSession(ctx, ses.ID); err != nil {
				return fmt.Errorf("end session %s: %w", ses.ID, err)
			}
		}
	}
	return writeJSONLine(stdout, struct{}{})
}

func touchActiveSession(ctx context.Context, client *daemon.Client, host, externalSessionID string) (string, error) {
	if externalSessionID == "" {
		return "", nil
	}
	sessions, err := client.ListSessions(ctx, store.SessionFilter{
		Host:              host,
		ExternalSessionID: externalSessionID,
		Status:            "active",
		Limit:             1,
	})
	if err != nil {
		return "", fmt.Errorf("list active sessions: %w", err)
	}
	if len(sessions) == 0 {
		return "", nil
	}
	sesID := sessions[0].ID
	if err := client.TouchSession(ctx, sesID); err != nil {
		return "", fmt.Errorf("touch session %s: %w", sesID, err)
	}
	return sesID, nil
}

func resolveOrLogPermission(ctx context.Context, client *daemon.Client, sessionID string, p normalizedPayload, decision, reason string) error {
	if p.ToolCallID != "" {
		_, err := client.ResolvePermission(ctx, store.ResolvePermissionInput{
			ToolCallID: p.ToolCallID,
			SessionID:  sessionID,
			Decision:   decision,
			Reason:     reason,
		})
		if err == nil {
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("resolve permission audit: %w", err)
		}
	}

	if p.ToolName != "" {
		if _, err := client.LogPermissionAudit(ctx, store.LogPermissionAuditInput{
			SessionID:     sessionID,
			ToolCallID:    p.ToolCallID,
			ToolName:      p.ToolName,
			ActionSummary: summarizeToolArgs(p.ToolName, p.ToolArgs),
			Target:        extractToolTarget(p.ToolArgs),
			Decision:      decision,
			Reason:        reason,
			CaptureSource: "hook",
		}); err != nil {
			return fmt.Errorf("log permission audit: %w", err)
		}
	}
	return nil
}

func formatSessionContext(
	ses *store.Session,
	rules []store.AgentRule,
	plans []store.Plan,
	inProgressTodos []store.Todo,
	blockedTodos []store.Todo,
) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Taskify Session\n")
	fmt.Fprintf(&b, "- session_id: `%s` (host: %s)\n", ses.ID, ses.Host)

	if len(rules) > 0 {
		b.WriteString("\n### Project Rules\n")
		for _, r := range rules {
			fmt.Fprintf(&b, "- **%s**: %s\n", r.Name, r.Content)
		}
	}

	if len(plans) > 0 {
		b.WriteString("\n### Active Plans\n")
		for _, p := range plans {
			fmt.Fprintf(&b, "- `%s` **%s** (priority: %s)\n", p.ID, p.Title, p.Priority)
		}
	}

	todos := make([]store.Todo, 0, len(inProgressTodos)+len(blockedTodos))
	todos = append(todos, inProgressTodos...)
	todos = append(todos, blockedTodos...)
	if len(todos) > 0 {
		b.WriteString("\n### In-Progress & Blocked Todos\n")
		for _, t := range todos {
			if t.ClaimedBySessionID != "" {
				fmt.Fprintf(&b, "- `%s` [%s] **%s** (claimed by `%s`)\n", t.ID, t.Status, t.Title, t.ClaimedBySessionID)
			} else {
				fmt.Fprintf(&b, "- `%s` [%s] **%s**\n", t.ID, t.Status, t.Title)
			}
		}
	}

	return strings.TrimRight(b.String(), "\n")
}

func writeJSONLine(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func hasKey(m map[string]any, key string) bool {
	_, ok := m[key]
	return ok
}

func getString(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return s
}

func getMap(m map[string]any, key string) map[string]any {
	v, ok := m[key]
	if !ok || v == nil {
		return nil
	}
	sub, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	return sub
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func extractErrorReason(v any) (string, bool) {
	if v == nil {
		return "", false
	}
	switch val := v.(type) {
	case bool:
		if !val {
			return "", false
		}
		return "error", true
	case string:
		s := strings.TrimSpace(val)
		if s == "" {
			return "", false
		}
		return s, true
	case map[string]any:
		if len(val) == 0 {
			return "", false
		}
		for _, k := range []string{"message", "error", "reason", "detail"} {
			if s := strings.TrimSpace(getString(val, k)); s != "" {
				return s, true
			}
		}
		b, err := json.Marshal(val)
		if err != nil {
			return "error", true
		}
		return string(b), true
	default:
		b, err := json.Marshal(val)
		if err != nil {
			return "error", true
		}
		s := strings.TrimSpace(string(b))
		if s == "" || s == "null" {
			return "", false
		}
		return s, true
	}
}

func extractToolTarget(args any) string {
	m, ok := args.(map[string]any)
	if !ok || len(m) == 0 {
		return ""
	}
	for _, k := range []string{
		"file_path", "path", "TargetFile", "AbsolutePath",
		"command", "CommandLine", "url", "Url", "SearchPath", "DirectoryPath",
	} {
		if s := strings.TrimSpace(getString(m, k)); s != "" {
			return truncate(s, 200)
		}
	}
	return ""
}

func summarizeToolArgs(toolName string, args any) string {
	m, ok := args.(map[string]any)
	if !ok || len(m) == 0 {
		if s, ok := args.(string); ok && strings.TrimSpace(s) != "" {
			return truncate(strings.TrimSpace(s), 256)
		}
		return toolName
	}

	b, err := json.Marshal(m)
	if err != nil {
		return toolName
	}
	return truncate(string(b), 256)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	if max <= 3 {
		return s[:max]
	}
	return s[:max-3] + "..."
}
