package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/daemon"
	"github.com/rishab/taskify/internal/db"
	"github.com/rishab/taskify/internal/store"
)

var errNotInitialized = errors.New("taskify repository is not initialized")

// Server exposes Taskify's 22 coordination, governance, and query tools over MCP stdio.
type Server struct {
	cwd           string
	clientFactory func(projectRoot string) (*daemon.Client, error)
	mcp           *server.MCPServer

	mu          sync.Mutex
	projectRoot string
	client      *daemon.Client
	sessionID   string
	closed      bool
}

// New constructs a Taskify MCP Server rooted at cwd using clientFactory to connect
// to (or auto-start) the per-project daemon once initialized.
func New(cwd string, clientFactory func(projectRoot string) (*daemon.Client, error)) *Server {
	if strings.TrimSpace(cwd) == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}
	if clientFactory == nil {
		clientFactory = func(projectRoot string) (*daemon.Client, error) {
			return daemon.EnsureDaemon(projectRoot, "")
		}
	}

	s := &Server{
		cwd:           cwd,
		clientFactory: clientFactory,
		mcp: server.NewMCPServer(
			"taskify",
			"0.1.0",
			server.WithToolCapabilities(false),
			server.WithRecovery(),
		),
	}
	s.registerTools()
	return s
}

// MCPServer returns the underlying mcp-go server instance.
func (s *Server) MCPServer() *server.MCPServer {
	return s.mcp
}

// ServeStdio serves MCP JSON-RPC over os.Stdin and os.Stdout, closing the MCP
// session (and releasing its claims) upon stdio EOF or shutdown signal.
func (s *Server) ServeStdio() error {
	serveErr := server.ServeStdio(s.mcp)
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	closeErr := s.Close(closeCtx)
	if serveErr != nil {
		return serveErr
	}
	return closeErr
}

// Close ends the registered MCP session (if any) and releases any active todo claims it holds.
func (s *Server) Close(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	client := s.client
	sessionID := s.sessionID
	s.mu.Unlock()

	if client == nil || sessionID == "" {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := client.EndSession(ctx, sessionID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

func (s *Server) ensureClientAndSession(ctx context.Context) (*daemon.Client, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return nil, "", errors.New("mcp server is closed")
	}

	projectRoot := s.projectRoot
	if projectRoot == "" {
		root, ok := config.FindProjectRoot(s.cwd)
		if !ok {
			return nil, "", errNotInitialized
		}
		projectRoot = root
		s.projectRoot = projectRoot
	}

	if s.client == nil {
		client, err := s.clientFactory(projectRoot)
		if err != nil {
			return nil, "", fmt.Errorf("connect to taskify daemon: %w", err)
		}
		s.client = client
	}

	if s.sessionID == "" {
		if envSes := strings.TrimSpace(os.Getenv("TASKIFY_SESSION_ID")); envSes != "" {
			_ = s.client.TouchSession(ctx, envSes)
			s.sessionID = envSes
		} else {
			host := strings.TrimSpace(os.Getenv("TASKIFY_HOST"))
			if host == "" {
				host = "mcp"
			}
			role := strings.TrimSpace(os.Getenv("TASKIFY_AGENT_ROLE"))
			ses, err := s.client.CreateSession(ctx, store.CreateSessionInput{
				Host:      host,
				AgentRole: role,
			})
			if err != nil {
				return nil, "", fmt.Errorf("register mcp session: %w", err)
			}
			s.sessionID = ses.ID
		}
	}

	return s.client, s.sessionID, nil
}

func (s *Server) withDaemon(
	ctx context.Context,
	fn func(ctx context.Context, client *daemon.Client, sessionID string) (any, error),
) (*mcp.CallToolResult, error) {
	client, sessionID, err := s.ensureClientAndSession(ctx)
	if err != nil {
		if errors.Is(err, errNotInitialized) {
			return notInitializedError(s.cwd), nil
		}
		return toolError("daemon_error", err.Error()), nil
	}

	out, err := fn(ctx, client, sessionID)
	if err != nil {
		return apiOrToolError(err), nil
	}
	return jsonResult(out)
}

func (s *Server) registerTools() {
	s.registerSetupTools()
	s.registerPlanTools()
	s.registerTodoTools()
	s.registerReportAndArtifactTools()
	s.registerDecisionTools()
	s.registerGovernanceAndQueryTools()
}

func (s *Server) registerSetupTools() {
	s.mcp.AddTool(
		mcp.NewTool("taskify_init",
			mcp.WithDescription("Initialize .taskify/ and tasks.duckdb in the repository if not already initialized."),
			mcp.WithString("path", mcp.Description("Optional directory to initialize (defaults to server working directory).")),
		),
		s.handleInit,
	)
}

func (s *Server) registerPlanTools() {
	s.mcp.AddTool(
		mcp.NewTool("plan_create",
			mcp.WithDescription("Create a new plan in Taskify."),
			mcp.WithString("title", mcp.Required(), mcp.Description("Plan title.")),
			mcp.WithString("description", mcp.Description("Detailed plan description.")),
			mcp.WithString("goal", mcp.Description("High-level plan goal.")),
			mcp.WithString("acceptance_criteria", mcp.Description("Plan acceptance criteria.")),
			mcp.WithString("status", mcp.Enum("draft", "active", "paused", "completed", "archived", "cancelled"), mcp.Description("Initial plan status (default: draft).")),
			mcp.WithString("priority", mcp.Enum("low", "medium", "high", "critical"), mcp.Description("Plan priority (default: medium).")),
			mcp.WithString("owner_session_id", mcp.Description("Optional owner session ID.")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override (defaults to MCP server session).")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label for activity log.")),
		),
		s.handlePlanCreate,
	)

	s.mcp.AddTool(
		mcp.NewTool("plan_update",
			mcp.WithDescription("Update fields or status on an existing plan."),
			mcp.WithString("id", mcp.Required(), mcp.Description("Plan ID.")),
			mcp.WithString("title", mcp.Description("Updated plan title.")),
			mcp.WithString("description", mcp.Description("Updated plan description.")),
			mcp.WithString("goal", mcp.Description("Updated plan goal.")),
			mcp.WithString("acceptance_criteria", mcp.Description("Updated acceptance criteria.")),
			mcp.WithString("status", mcp.Enum("draft", "active", "paused", "completed", "archived", "cancelled"), mcp.Description("Updated plan status.")),
			mcp.WithString("priority", mcp.Enum("low", "medium", "high", "critical"), mcp.Description("Updated plan priority.")),
			mcp.WithString("owner_session_id", mcp.Description("Updated owner session ID.")),
			mcp.WithBoolean("force", mcp.Description("Force completion despite strict sync warnings.")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label.")),
		),
		s.handlePlanUpdate,
	)

	s.mcp.AddTool(
		mcp.NewTool("plan_get",
			mcp.WithDescription("Get a single plan by ID."),
			mcp.WithString("id", mcp.Required(), mcp.Description("Plan ID.")),
		),
		s.handlePlanGet,
	)

	s.mcp.AddTool(
		mcp.NewTool("plan_list",
			mcp.WithDescription("List plans with optional filters."),
			mcp.WithString("status", mcp.Description("Filter by plan status.")),
			mcp.WithString("priority", mcp.Description("Filter by plan priority.")),
			mcp.WithString("owner_session_id", mcp.Description("Filter by owner session ID.")),
			mcp.WithNumber("limit", mcp.Description("Maximum number of plans to return.")),
		),
		s.handlePlanList,
	)
}

func (s *Server) registerTodoTools() {
	s.mcp.AddTool(
		mcp.NewTool("todo_create",
			mcp.WithDescription("Create a new todo or subtask."),
			mcp.WithString("title", mcp.Required(), mcp.Description("Todo title.")),
			mcp.WithString("plan_id", mcp.Description("Associated plan ID.")),
			mcp.WithString("parent_id", mcp.Description("Optional parent todo ID for subtasks.")),
			mcp.WithString("description", mcp.Description("Detailed todo description.")),
			mcp.WithString("verification_criteria", mcp.Description("Verification criteria for completing this todo.")),
			mcp.WithString("status", mcp.Enum("pending", "in_progress", "blocked", "completed", "skipped", "failed"), mcp.Description("Initial status (default: pending).")),
			mcp.WithString("priority", mcp.Enum("low", "medium", "high", "critical"), mcp.Description("Priority (default: medium).")),
			mcp.WithNumber("sort_order", mcp.Description("Numeric sort order.")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label.")),
		),
		s.handleTodoCreate,
	)

	s.mcp.AddTool(
		mcp.NewTool("todo_update",
			mcp.WithDescription("Update fields or status on an existing todo."),
			mcp.WithString("id", mcp.Required(), mcp.Description("Todo ID.")),
			mcp.WithString("plan_id", mcp.Description("Updated plan ID.")),
			mcp.WithString("parent_id", mcp.Description("Updated parent todo ID.")),
			mcp.WithString("title", mcp.Description("Updated title.")),
			mcp.WithString("description", mcp.Description("Updated description.")),
			mcp.WithString("verification_criteria", mcp.Description("Updated verification criteria.")),
			mcp.WithString("status", mcp.Enum("pending", "in_progress", "blocked", "completed", "skipped", "failed"), mcp.Description("Updated status.")),
			mcp.WithString("priority", mcp.Enum("low", "medium", "high", "critical"), mcp.Description("Updated priority.")),
			mcp.WithNumber("sort_order", mcp.Description("Updated sort order.")),
			mcp.WithBoolean("force", mcp.Description("Force completion despite open subtasks in strict sync mode.")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label.")),
		),
		s.handleTodoUpdate,
	)

	s.mcp.AddTool(
		mcp.NewTool("todo_list",
			mcp.WithDescription("List todos with optional filters."),
			mcp.WithString("plan_id", mcp.Description("Filter by plan ID.")),
			mcp.WithString("parent_id", mcp.Description("Filter by parent todo ID.")),
			mcp.WithString("status", mcp.Description("Filter by todo status.")),
			mcp.WithString("claimed_by_session_id", mcp.Description("Filter by claiming session ID.")),
			mcp.WithBoolean("unclaimed_only", mcp.Description("Return only unclaimed todos.")),
			mcp.WithNumber("limit", mcp.Description("Maximum number of todos to return.")),
		),
		s.handleTodoList,
	)

	s.mcp.AddTool(
		mcp.NewTool("todo_claim",
			mcp.WithDescription("Atomically claim a todo for the current or specified session."),
			mcp.WithString("todo_id", mcp.Required(), mcp.Description("Todo ID to claim.")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override (defaults to MCP server session).")),
			mcp.WithNumber("ttl_minutes", mcp.Description("Optional claim lease duration in minutes.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label.")),
		),
		s.handleTodoClaim,
	)

	s.mcp.AddTool(
		mcp.NewTool("todo_release",
			mcp.WithDescription("Release an active claim on a todo."),
			mcp.WithString("todo_id", mcp.Required(), mcp.Description("Todo ID to release.")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label.")),
		),
		s.handleTodoRelease,
	)

	s.mcp.AddTool(
		mcp.NewTool("todo_add_dependency",
			mcp.WithDescription("Add a dependency edge between two todos (rejecting cycles)."),
			mcp.WithString("todo_id", mcp.Required(), mcp.Description("Dependent todo ID.")),
			mcp.WithString("depends_on_todo_id", mcp.Required(), mcp.Description("Prerequisite todo ID.")),
			mcp.WithString("relation_type", mcp.Enum("depends_on", "blocks"), mcp.Description("Dependency relation type (default: depends_on).")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label.")),
		),
		s.handleTodoAddDependency,
	)

	s.mcp.AddTool(
		mcp.NewTool("todo_next_ready",
			mcp.WithDescription("Return pending, unclaimed todos in draft or active plans (or no plan) whose dependencies are all completed or skipped."),
			mcp.WithString("plan_id", mcp.Description("Optional plan ID filter.")),
			mcp.WithNumber("limit", mcp.Description("Maximum number of ready todos to return.")),
		),
		s.handleTodoNextReady,
	)
}

func (s *Server) registerReportAndArtifactTools() {
	s.mcp.AddTool(
		mcp.NewTool("report_create",
			mcp.WithDescription("Create a completion, verification, handoff, incident, or progress report."),
			mcp.WithString("report_type", mcp.Required(), mcp.Enum("completion", "verification", "handoff", "incident", "progress"), mcp.Description("Type of report.")),
			mcp.WithString("title", mcp.Required(), mcp.Description("Report title.")),
			mcp.WithString("plan_id", mcp.Description("Associated plan ID.")),
			mcp.WithString("todo_id", mcp.Description("Associated todo ID.")),
			mcp.WithString("summary", mcp.Description("Concise summary.")),
			mcp.WithString("details_md", mcp.Description("Markdown details.")),
			mcp.WithString("outcome", mcp.Enum("passed", "failed", "partial", "info"), mcp.Description("Report outcome (default: info).")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label.")),
		),
		s.handleReportCreate,
	)

	s.mcp.AddTool(
		mcp.NewTool("report_list",
			mcp.WithDescription("List reports with optional filters."),
			mcp.WithString("plan_id", mcp.Description("Filter by plan ID.")),
			mcp.WithString("todo_id", mcp.Description("Filter by todo ID.")),
			mcp.WithString("session_id", mcp.Description("Filter by session ID.")),
			mcp.WithString("report_type", mcp.Description("Filter by report type.")),
			mcp.WithString("outcome", mcp.Description("Filter by outcome.")),
			mcp.WithNumber("limit", mcp.Description("Maximum number of reports to return.")),
		),
		s.handleReportList,
	)

	s.mcp.AddTool(
		mcp.NewTool("artifact_attach",
			mcp.WithDescription("Attach a file, commit, diff, log, url, or output artifact to a plan, todo, or report."),
			mcp.WithString("artifact_type", mcp.Required(), mcp.Enum("file", "commit", "diff", "log", "url", "output"), mcp.Description("Artifact type.")),
			mcp.WithString("path_or_uri", mcp.Required(), mcp.Description("File path, commit SHA, or URI.")),
			mcp.WithString("plan_id", mcp.Description("Associated plan ID.")),
			mcp.WithString("todo_id", mcp.Description("Associated todo ID.")),
			mcp.WithString("report_id", mcp.Description("Associated report ID.")),
			mcp.WithString("description", mcp.Description("Artifact description.")),
			mcp.WithString("metadata_json", mcp.Description("Optional JSON metadata string.")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label.")),
		),
		s.handleArtifactAttach,
	)
}

func (s *Server) registerDecisionTools() {
	s.mcp.AddTool(
		mcp.NewTool("decision_create",
			mcp.WithDescription("Record a decision, finding, open question, or blocker."),
			mcp.WithString("title", mcp.Required(), mcp.Description("Decision title.")),
			mcp.WithString("plan_id", mcp.Description("Associated plan ID.")),
			mcp.WithString("todo_id", mcp.Description("Associated todo ID.")),
			mcp.WithString("kind", mcp.Enum("decision", "finding", "open_question", "blocker"), mcp.Description("Kind (default: decision).")),
			mcp.WithString("body", mcp.Description("Detailed context or rationale.")),
			mcp.WithString("resolution", mcp.Description("Optional resolution if already decided.")),
			mcp.WithString("status", mcp.Enum("open", "resolved", "superseded"), mcp.Description("Status (default: open).")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label.")),
		),
		s.handleDecisionCreate,
	)

	s.mcp.AddTool(
		mcp.NewTool("decision_resolve",
			mcp.WithDescription("Resolve or supersede an open decision, question, or blocker."),
			mcp.WithString("id", mcp.Required(), mcp.Description("Decision ID.")),
			mcp.WithString("resolution", mcp.Required(), mcp.Description("Resolution summary.")),
			mcp.WithString("status", mcp.Enum("resolved", "superseded"), mcp.Description("New status (default: resolved).")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label.")),
		),
		s.handleDecisionResolve,
	)

	s.mcp.AddTool(
		mcp.NewTool("decision_list",
			mcp.WithDescription("List decisions, findings, open questions, and blockers."),
			mcp.WithString("plan_id", mcp.Description("Filter by plan ID.")),
			mcp.WithString("todo_id", mcp.Description("Filter by todo ID.")),
			mcp.WithString("session_id", mcp.Description("Filter by session ID.")),
			mcp.WithString("kind", mcp.Description("Filter by kind.")),
			mcp.WithString("status", mcp.Description("Filter by status.")),
			mcp.WithNumber("limit", mcp.Description("Maximum number of decisions to return.")),
		),
		s.handleDecisionList,
	)
}

func (s *Server) registerGovernanceAndQueryTools() {
	s.mcp.AddTool(
		mcp.NewTool("rules_get",
			mcp.WithDescription("Fetch agent rules filtered by scope, path, phase, tool, or enabled status."),
			mcp.WithString("scope", mcp.Enum("project", "path", "phase", "tool"), mcp.Description("Filter by rule scope.")),
			mcp.WithString("path", mcp.Description("Target file path to match against path-scoped rules.")),
			mcp.WithString("phase", mcp.Description("Workflow phase to match against phase-scoped rules.")),
			mcp.WithString("tool", mcp.Description("Tool name to match against tool-scoped rules.")),
			mcp.WithString("scope_pattern", mcp.Description("Exact scope pattern filter.")),
			mcp.WithBoolean("enabled", mcp.Description("Filter by enabled status.")),
		),
		s.handleRulesGet,
	)

	s.mcp.AddTool(
		mcp.NewTool("rule_upsert",
			mcp.WithDescription("Create or update a governance rule."),
			mcp.WithString("name", mcp.Required(), mcp.Description("Rule name.")),
			mcp.WithString("content", mcp.Required(), mcp.Description("Rule markdown/text content.")),
			mcp.WithString("scope", mcp.Required(), mcp.Enum("project", "path", "phase", "tool"), mcp.Description("Rule scope.")),
			mcp.WithString("id", mcp.Description("Optional rule ID to update.")),
			mcp.WithString("scope_pattern", mcp.Description("Optional glob/pattern for path, phase, or tool scopes.")),
			mcp.WithNumber("priority", mcp.Description("Numeric rule priority (higher wins).")),
			mcp.WithBoolean("enabled", mcp.Description("Whether rule is enabled (default: true).")),
			mcp.WithString("source", mcp.Enum("human", "agent", "imported"), mcp.Description("Rule source.")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
			mcp.WithString("actor", mcp.Description("Optional actor label.")),
		),
		s.handleRuleUpsert,
	)

	s.mcp.AddTool(
		mcp.NewTool("permission_audit_log",
			mcp.WithDescription("Explicitly log a tool permission grant or denial event."),
			mcp.WithString("tool_name", mcp.Required(), mcp.Description("Name of the tool.")),
			mcp.WithString("decision", mcp.Required(), mcp.Enum("pending", "granted", "denied", "auto_approved"), mcp.Description("Permission decision.")),
			mcp.WithString("todo_id", mcp.Description("Associated todo ID.")),
			mcp.WithString("tool_call_id", mcp.Description("Optional host tool call ID.")),
			mcp.WithString("action_summary", mcp.Description("Short summary of the tool action.")),
			mcp.WithString("target", mcp.Description("Target file, command, or resource.")),
			mcp.WithString("reason", mcp.Description("Optional denial or approval reason.")),
			mcp.WithString("capture_source", mcp.Enum("hook", "mcp_tool"), mcp.Description("Capture source (default: mcp_tool).")),
			mcp.WithString("session_id", mcp.Description("Optional session ID override.")),
			mcp.WithString("agent_role", mcp.Description("Optional agent role label.")),
		),
		s.handlePermissionAuditLog,
	)

	s.mcp.AddTool(
		mcp.NewTool("query_sql",
			mcp.WithDescription("Execute a read-only SQL query against Taskify's DuckDB tables."),
			mcp.WithString("query", mcp.Required(), mcp.Description("Read-only SQL statement (SELECT, WITH, DESCRIBE, SHOW, EXPLAIN, or PRAGMA).")),
		),
		s.handleQuerySQL,
	)
}

// --- Tool Handlers ---

func (s *Server) handleInit(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	targetDir := strings.TrimSpace(req.GetString("path", ""))
	if targetDir == "" {
		targetDir = s.cwd
	}

	if existingRoot, ok := config.FindProjectRoot(targetDir); ok {
		paths := config.Paths(existingRoot)
		return jsonResult(map[string]any{
			"project_root":        existingRoot,
			"db_path":             paths.DB,
			"config_path":         paths.Config,
			"already_initialized": true,
		})
	}

	projectRoot, err := config.InitProject(targetDir)
	if err != nil {
		return toolError("init_failed", err.Error()), nil
	}
	paths := config.Paths(projectRoot)
	database, err := db.Open(paths.DB)
	if err != nil {
		return toolError("init_failed", err.Error()), nil
	}
	if err := database.Close(); err != nil {
		return toolError("init_failed", err.Error()), nil
	}

	s.mu.Lock()
	if s.projectRoot == "" {
		if _, ok := config.FindProjectRoot(s.cwd); ok {
			s.projectRoot = projectRoot
		}
	}
	s.mu.Unlock()

	return jsonResult(map[string]any{
		"project_root":        projectRoot,
		"db_path":             paths.DB,
		"config_path":         paths.Config,
		"already_initialized": false,
	})
}

func (s *Server) handlePlanCreate(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	title, err := req.RequireString("title")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, actor := reqSessionAndActor(req, mcpSessionID)
		return client.CreatePlan(ctx, store.CreatePlanInput{
			Title:              title,
			Description:        req.GetString("description", ""),
			Goal:               req.GetString("goal", ""),
			AcceptanceCriteria: req.GetString("acceptance_criteria", ""),
			Status:             req.GetString("status", ""),
			Priority:           req.GetString("priority", ""),
			OwnerSessionID:     req.GetString("owner_session_id", ""),
			SessionID:          sesID,
			Actor:              actor,
		})
	})
}

func (s *Server) handlePlanUpdate(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := req.RequireString("id")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, actor := reqSessionAndActor(req, mcpSessionID)
		return client.UpdatePlan(ctx, store.UpdatePlanInput{
			ID:                 id,
			Title:              optionalStringPtr(req, "title"),
			Description:        optionalStringPtr(req, "description"),
			Goal:               optionalStringPtr(req, "goal"),
			AcceptanceCriteria: optionalStringPtr(req, "acceptance_criteria"),
			Status:             optionalStringPtr(req, "status"),
			Priority:           optionalStringPtr(req, "priority"),
			OwnerSessionID:     optionalStringPtr(req, "owner_session_id"),
			Force:              req.GetBool("force", false),
			SessionID:          sesID,
			Actor:              actor,
		})
	})
}

func (s *Server) handlePlanGet(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := req.RequireString("id")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, _ string) (any, error) {
		return client.GetPlan(ctx, id)
	})
}

func (s *Server) handlePlanList(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, _ string) (any, error) {
		plans, err := client.ListPlans(ctx, store.PlanFilter{
			Status:         req.GetString("status", ""),
			Priority:       req.GetString("priority", ""),
			OwnerSessionID: req.GetString("owner_session_id", ""),
			Limit:          req.GetInt("limit", 0),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"plans": plans, "count": len(plans)}, nil
	})
}

func (s *Server) handleTodoCreate(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	title, err := req.RequireString("title")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, actor := reqSessionAndActor(req, mcpSessionID)
		return client.CreateTodo(ctx, store.CreateTodoInput{
			PlanID:               req.GetString("plan_id", ""),
			ParentID:             req.GetString("parent_id", ""),
			Title:                title,
			Description:          req.GetString("description", ""),
			VerificationCriteria: req.GetString("verification_criteria", ""),
			Status:               req.GetString("status", ""),
			Priority:             req.GetString("priority", ""),
			SortOrder:            req.GetInt("sort_order", 0),
			SessionID:            sesID,
			Actor:                actor,
		})
	})
}

func (s *Server) handleTodoUpdate(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := req.RequireString("id")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, actor := reqSessionAndActor(req, mcpSessionID)
		return client.UpdateTodo(ctx, store.UpdateTodoInput{
			ID:                   id,
			PlanID:               optionalStringPtr(req, "plan_id"),
			ParentID:             optionalStringPtr(req, "parent_id"),
			Title:                optionalStringPtr(req, "title"),
			Description:          optionalStringPtr(req, "description"),
			VerificationCriteria: optionalStringPtr(req, "verification_criteria"),
			Status:               optionalStringPtr(req, "status"),
			Priority:             optionalStringPtr(req, "priority"),
			SortOrder:            optionalIntPtr(req, "sort_order"),
			Force:                req.GetBool("force", false),
			SessionID:            sesID,
			Actor:                actor,
		})
	})
}

func (s *Server) handleTodoList(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, _ string) (any, error) {
		todos, err := client.ListTodos(ctx, store.TodoFilter{
			PlanID:             req.GetString("plan_id", ""),
			ParentID:           req.GetString("parent_id", ""),
			Status:             req.GetString("status", ""),
			ClaimedBySessionID: req.GetString("claimed_by_session_id", ""),
			UnclaimedOnly:      req.GetBool("unclaimed_only", false),
			Limit:              req.GetInt("limit", 0),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"todos": todos, "count": len(todos)}, nil
	})
}

func (s *Server) handleTodoClaim(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	todoID, err := req.RequireString("todo_id")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, role, actor := reqSessionAndActor(req, mcpSessionID)
		return client.ClaimTodo(ctx, store.ClaimTodoInput{
			TodoID:     todoID,
			SessionID:  sesID,
			TTLMinutes: req.GetInt("ttl_minutes", 0),
			AgentRole:  role,
			Actor:      actor,
		})
	})
}

func (s *Server) handleTodoRelease(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	todoID, err := req.RequireString("todo_id")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, actor := reqSessionAndActor(req, mcpSessionID)
		return client.ReleaseTodo(ctx, store.ReleaseTodoInput{
			TodoID:    todoID,
			SessionID: sesID,
			Actor:     actor,
		})
	})
}

func (s *Server) handleTodoAddDependency(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	todoID, err := req.RequireString("todo_id")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	dependsOnID, err := req.RequireString("depends_on_todo_id")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	relType := req.GetString("relation_type", "")
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, actor := reqSessionAndActor(req, mcpSessionID)
		if err := client.AddDependency(ctx, store.AddDependencyInput{
			TodoID:          todoID,
			DependsOnTodoID: dependsOnID,
			RelationType:    relType,
			SessionID:       sesID,
			Actor:           actor,
		}); err != nil {
			return nil, err
		}
		if relType == "" {
			relType = "depends_on"
		}
		return map[string]any{
			"status":             "ok",
			"todo_id":            todoID,
			"depends_on_todo_id": dependsOnID,
			"relation_type":      relType,
		}, nil
	})
}

func (s *Server) handleTodoNextReady(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, _ string) (any, error) {
		todos, err := client.NextReadyTodos(ctx, req.GetString("plan_id", ""), req.GetInt("limit", 0))
		if err != nil {
			return nil, err
		}
		return map[string]any{"todos": todos, "count": len(todos)}, nil
	})
}

func (s *Server) handleReportCreate(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	reportType, err := req.RequireString("report_type")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	title, err := req.RequireString("title")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, actor := reqSessionAndActor(req, mcpSessionID)
		return client.CreateReport(ctx, store.CreateReportInput{
			PlanID:     req.GetString("plan_id", ""),
			TodoID:     req.GetString("todo_id", ""),
			SessionID:  sesID,
			ReportType: reportType,
			Title:      title,
			Summary:    req.GetString("summary", ""),
			DetailsMD:  req.GetString("details_md", ""),
			Outcome:    req.GetString("outcome", ""),
			Actor:      actor,
		})
	})
}

func (s *Server) handleReportList(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, _ string) (any, error) {
		reports, err := client.ListReports(ctx, store.ReportFilter{
			PlanID:     req.GetString("plan_id", ""),
			TodoID:     req.GetString("todo_id", ""),
			SessionID:  req.GetString("session_id", ""),
			ReportType: req.GetString("report_type", ""),
			Outcome:    req.GetString("outcome", ""),
			Limit:      req.GetInt("limit", 0),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"reports": reports, "count": len(reports)}, nil
	})
}

func (s *Server) handleArtifactAttach(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	artifactType, err := req.RequireString("artifact_type")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	pathOrURI, err := req.RequireString("path_or_uri")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, actor := reqSessionAndActor(req, mcpSessionID)
		return client.AttachArtifact(ctx, store.AttachArtifactInput{
			PlanID:       req.GetString("plan_id", ""),
			TodoID:       req.GetString("todo_id", ""),
			ReportID:     req.GetString("report_id", ""),
			ArtifactType: artifactType,
			PathOrURI:    pathOrURI,
			Description:  req.GetString("description", ""),
			MetadataJSON: req.GetString("metadata_json", ""),
			SessionID:    sesID,
			Actor:        actor,
		})
	})
}

func (s *Server) handleDecisionCreate(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	title, err := req.RequireString("title")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, actor := reqSessionAndActor(req, mcpSessionID)
		return client.CreateDecision(ctx, store.CreateDecisionInput{
			PlanID:     req.GetString("plan_id", ""),
			TodoID:     req.GetString("todo_id", ""),
			SessionID:  sesID,
			Kind:       req.GetString("kind", ""),
			Title:      title,
			Body:       req.GetString("body", ""),
			Resolution: req.GetString("resolution", ""),
			Status:     req.GetString("status", ""),
			Actor:      actor,
		})
	})
}

func (s *Server) handleDecisionResolve(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	id, err := req.RequireString("id")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	resolution, err := req.RequireString("resolution")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, actor := reqSessionAndActor(req, mcpSessionID)
		return client.ResolveDecision(ctx, store.ResolveDecisionInput{
			ID:         id,
			Resolution: resolution,
			Status:     req.GetString("status", ""),
			SessionID:  sesID,
			Actor:      actor,
		})
	})
}

func (s *Server) handleDecisionList(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, _ string) (any, error) {
		decisions, err := client.ListDecisions(ctx, store.DecisionFilter{
			PlanID:    req.GetString("plan_id", ""),
			TodoID:    req.GetString("todo_id", ""),
			SessionID: req.GetString("session_id", ""),
			Kind:      req.GetString("kind", ""),
			Status:    req.GetString("status", ""),
			Limit:     req.GetInt("limit", 0),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"decisions": decisions, "count": len(decisions)}, nil
	})
}

func (s *Server) handleRulesGet(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, _ string) (any, error) {
		rules, err := client.GetRules(ctx, store.RuleFilter{
			Scope:        req.GetString("scope", ""),
			Path:         req.GetString("path", ""),
			Phase:        req.GetString("phase", ""),
			Tool:         req.GetString("tool", ""),
			ScopePattern: req.GetString("scope_pattern", ""),
			Enabled:      optionalBoolPtr(req, "enabled"),
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"rules": rules, "count": len(rules)}, nil
	})
}

func (s *Server) handleRuleUpsert(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	name, err := req.RequireString("name")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	content, err := req.RequireString("content")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	scope, err := req.RequireString("scope")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, actor := reqSessionAndActor(req, mcpSessionID)
		return client.UpsertRule(ctx, store.UpsertRuleInput{
			ID:           req.GetString("id", ""),
			Name:         name,
			Content:      content,
			Scope:        scope,
			ScopePattern: req.GetString("scope_pattern", ""),
			Priority:     req.GetInt("priority", 0),
			Enabled:      optionalBoolPtr(req, "enabled"),
			Source:       req.GetString("source", ""),
			SessionID:    sesID,
			Actor:        actor,
		})
	})
}

func (s *Server) handlePermissionAuditLog(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	toolName, err := req.RequireString("tool_name")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	decision, err := req.RequireString("decision")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, mcpSessionID string) (any, error) {
		sesID, _, _ := reqSessionAndActor(req, mcpSessionID)
		return client.LogPermissionAudit(ctx, store.LogPermissionAuditInput{
			SessionID:     sesID,
			TodoID:        req.GetString("todo_id", ""),
			ToolCallID:    req.GetString("tool_call_id", ""),
			ToolName:      toolName,
			ActionSummary: req.GetString("action_summary", ""),
			Target:        req.GetString("target", ""),
			Decision:      decision,
			Reason:        req.GetString("reason", ""),
			CaptureSource: req.GetString("capture_source", ""),
		})
	})
}

func (s *Server) handleQuerySQL(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	query, err := req.RequireString("query")
	if err != nil {
		return toolError("invalid_arguments", err.Error()), nil
	}
	return s.withDaemon(ctx, func(ctx context.Context, client *daemon.Client, _ string) (any, error) {
		return client.QuerySQL(ctx, query, true)
	})
}

// --- Helpers ---

func reqSessionAndActor(req mcp.CallToolRequest, defaultSessionID string) (sessionID, agentRole, actor string) {
	sessionID = strings.TrimSpace(req.GetString("session_id", ""))
	if sessionID == "" {
		sessionID = defaultSessionID
	}
	agentRole = strings.TrimSpace(req.GetString("agent_role", ""))
	actor = strings.TrimSpace(req.GetString("actor", ""))
	if actor == "" {
		actor = agentRole
	}
	return sessionID, agentRole, actor
}

func optionalStringPtr(req mcp.CallToolRequest, key string) *string {
	args := req.GetArguments()
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil
	}
	s, ok := raw.(string)
	if !ok {
		return nil
	}
	return &s
}

func optionalIntPtr(req mcp.CallToolRequest, key string) *int {
	args := req.GetArguments()
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil
	}
	v := req.GetInt(key, 0)
	return &v
}

func optionalBoolPtr(req mcp.CallToolRequest, key string) *bool {
	args := req.GetArguments()
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil
	}
	b, ok := raw.(bool)
	if !ok {
		return nil
	}
	return &b
}

func jsonResult(v any) (*mcp.CallToolResult, error) {
	res, err := mcp.NewToolResultJSON(v)
	if err != nil {
		return toolError("marshal_error", err.Error()), nil
	}
	return res, nil
}

func notInitializedError(cwd string) *mcp.CallToolResult {
	return toolErrorPayload(map[string]any{
		"error":   "not_initialized",
		"message": "Taskify is not initialized in this repository (.taskify/tasks.duckdb not found). Run `taskify init` or call the `taskify_init` MCP tool first.",
		"cwd":     cwd,
	})
}

func apiOrToolError(err error) *mcp.CallToolResult {
	var apiErr *daemon.APIError
	if errors.As(err, &apiErr) {
		code := apiErr.Code
		if code == "" {
			code = "api_error"
		}
		return toolError(code, apiErr.Error())
	}
	return toolError("tool_error", err.Error())
}

func toolError(code, msg string) *mcp.CallToolResult {
	return toolErrorPayload(map[string]any{
		"error":   code,
		"message": msg,
	})
}

func toolErrorPayload(payload map[string]any) *mcp.CallToolResult {
	b, err := json.Marshal(payload)
	if err != nil {
		return mcp.NewToolResultError(fmt.Sprintf("%v", payload))
	}
	return mcp.NewToolResultError(string(b))
}
