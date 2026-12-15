package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/rishab/taskify/internal/config"
	"github.com/rishab/taskify/internal/store"
)

const baseUnixURL = "http://unix"

// Client communicates with the per-project Taskify daemon over a Unix domain socket.
type Client struct {
	socketPath string
	httpClient *http.Client
}

// NewClient constructs a Client targeting the Unix socket at socketPath.
func NewClient(socketPath string) *Client {
	return newClient(socketPath, nil)
}

// newClient builds a Client; a non-nil reconnect restarts the daemon when a dial finds it stopped.
func newClient(socketPath string, reconnect func() error) *Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, "unix", socketPath)
			if err == nil || reconnect == nil {
				return conn, err
			}
			if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) {
				return nil, err
			}
			// Nothing was sent yet, so restarting and dialling again is safe for writes.
			if rerr := reconnect(); rerr != nil {
				return nil, fmt.Errorf("%w (restart daemon: %w)", err, rerr)
			}
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		// Every request dials, so a stopped daemon is always detected before anything is sent.
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	return &Client{
		socketPath: socketPath,
		httpClient: &http.Client{
			Transport: tr,
			Timeout:   30 * time.Second,
		},
	}
}

// SocketPath returns the configured Unix socket path.
func (c *Client) SocketPath() string {
	return c.socketPath
}

// HTTPClient returns the underlying *http.Client configured to dial the daemon's Unix socket.
func (c *Client) HTTPClient() *http.Client {
	return c.httpClient
}

// DoRaw sends an arbitrary *http.Request over the Unix socket transport.
// Callers (such as internal/webui) may pass requests with empty Scheme/Host.
func (c *Client) DoRaw(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.RequestURI = ""
	if clone.URL == nil {
		clone.URL = &url.URL{}
	} else {
		u := *clone.URL
		clone.URL = &u
	}
	clone.URL.Scheme = "http"
	clone.URL.Host = "unix"
	return c.httpClient.Do(clone)
}

// EnsureDaemon returns a healthy Client for projectRoot, cleaning stale socket/PID
// files and spawning a detached daemon process if one is not already running.
// The returned client restarts the daemon once if a later dial finds it stopped.
func EnsureDaemon(projectRoot, binaryPath string) (*Client, error) {
	paths := config.Paths(projectRoot)
	if _, err := ensureDaemon(projectRoot, binaryPath); err != nil {
		return nil, err
	}
	return newClient(paths.Socket, func() error {
		// A removed project must not be recreated by the socket directory or lock helpers.
		if _, err := os.Stat(paths.DB); err != nil {
			return fmt.Errorf("project database unavailable: %w", err)
		}
		_, err := ensureDaemon(projectRoot, binaryPath)
		return err
	}), nil
}

// ensureDaemon starts the daemon if needed and returns a plain client used for health pings.
func ensureDaemon(projectRoot, binaryPath string) (*Client, error) {
	paths := config.Paths(projectRoot)
	if err := config.EnsureSocketDir(paths.Socket); err != nil {
		return nil, err
	}
	client := NewClient(paths.Socket)

	if err := pingHealth(client, 250*time.Millisecond); err == nil {
		return client, nil
	}

	unlock, err := acquireDaemonLock(paths.Dir)
	if err != nil {
		return nil, err
	}
	defer unlock()

	// Re-check health after acquiring the lock in case a concurrent caller just started it.
	if err := pingHealth(client, 250*time.Millisecond); err == nil {
		return client, nil
	}

	if err := CleanStaleFiles(paths.Socket, paths.PID); err != nil {
		// Socket may have just been bound by an external daemon; poll health briefly.
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if pingErr := pingHealth(client, 150*time.Millisecond); pingErr == nil {
				return client, nil
			}
			time.Sleep(20 * time.Millisecond)
		}
		return nil, err
	}

	if strings.TrimSpace(binaryPath) == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("resolve executable path: %w", err)
		}
		binaryPath = exe
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		cmd := exec.Command(binaryPath, "daemon", "--project", projectRoot)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Stdin = nil
		cmd.Stdout = nil
		cmd.Stderr = nil

		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start daemon: %w", err)
		}

		exitCh := make(chan error, 1)
		go func() {
			exitCh <- cmd.Wait()
		}()

		// An early exit can mean the previous daemon still holds the database; start again.
		var exitErr error
		exited := false
		backoff := 15 * time.Millisecond
		for !exited && time.Now().Before(deadline) {
			if err := pingHealth(client, 200*time.Millisecond); err == nil {
				return client, nil
			}
			select {
			case exitErr = <-exitCh:
				exited = true
			case <-time.After(backoff):
				if backoff < 100*time.Millisecond {
					backoff *= 2
				}
			}
		}
		if !exited {
			return nil, fmt.Errorf("timed out waiting for daemon health at %s", paths.Socket)
		}
		if err := pingHealth(client, 200*time.Millisecond); err == nil {
			return client, nil
		}
		if !time.Now().Before(deadline) {
			if exitErr != nil {
				return nil, fmt.Errorf("daemon exited prematurely: %w", exitErr)
			}
			return nil, errors.New("daemon exited prematurely before becoming healthy")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func acquireDaemonLock(taskifyDir string) (func(), error) {
	if err := os.MkdirAll(taskifyDir, 0o755); err != nil {
		return nil, fmt.Errorf("create daemon lock directory: %w", err)
	}
	lockPath := filepath.Join(taskifyDir, "daemon.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open daemon lock %s: %w", lockPath, err)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = f.Close()
		return nil, fmt.Errorf("flock daemon lock %s: %w", lockPath, err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

func pingHealth(client *Client, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return client.Health(ctx)
}

// --- Lifecycle & Status ---

func (c *Client) Health(ctx context.Context) error {
	_, err := c.HealthStatus(ctx)
	return err
}

func (c *Client) HealthStatus(ctx context.Context) (*HealthResponse, error) {
	var out HealthResponse
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/health", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Stop(ctx context.Context) error {
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/shutdown", nil, nil); err != nil {
		return err
	}
	if c.socketPath == "" {
		return nil
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(c.socketPath); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return nil
}

func (c *Client) Status(ctx context.Context) (*StatusSummary, error) {
	var out StatusSummary
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/status", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- Plans ---

func (c *Client) CreatePlan(ctx context.Context, in store.CreatePlanInput) (*store.Plan, error) {
	var out store.Plan
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/plans", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UpdatePlan(ctx context.Context, in store.UpdatePlanInput) (*store.UpdateResult, error) {
	var out store.UpdateResult
	if err := c.doJSON(ctx, http.MethodPatch, "/api/v1/plans/"+url.PathEscape(in.ID), in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetPlan(ctx context.Context, planID string) (*store.Plan, error) {
	var out store.Plan
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/plans/"+url.PathEscape(planID), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ListPlans(ctx context.Context, filter store.PlanFilter) ([]store.Plan, error) {
	q := url.Values{}
	addQueryStr(q, "status", filter.Status)
	addQueryStr(q, "priority", filter.Priority)
	addQueryStr(q, "owner_session_id", filter.OwnerSessionID)
	addQueryInt(q, "limit", filter.Limit)

	var out []store.Plan
	if err := c.doJSON(ctx, http.MethodGet, withQuery("/api/v1/plans", q), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// --- Todos ---

func (c *Client) CreateTodo(ctx context.Context, in store.CreateTodoInput) (*store.Todo, error) {
	var out store.Todo
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/todos", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UpdateTodo(ctx context.Context, in store.UpdateTodoInput) (*store.UpdateResult, error) {
	var out store.UpdateResult
	if err := c.doJSON(ctx, http.MethodPatch, "/api/v1/todos/"+url.PathEscape(in.ID), in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetTodo(ctx context.Context, todoID string) (*store.Todo, error) {
	var out store.Todo
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/todos/"+url.PathEscape(todoID), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ListTodos(ctx context.Context, filter store.TodoFilter) ([]store.Todo, error) {
	q := url.Values{}
	addQueryStr(q, "plan_id", filter.PlanID)
	addQueryStr(q, "parent_id", filter.ParentID)
	addQueryStr(q, "status", filter.Status)
	addQueryStr(q, "claimed_by_session_id", filter.ClaimedBySessionID)
	if filter.UnclaimedOnly {
		q.Set("unclaimed_only", "true")
	}
	addQueryInt(q, "limit", filter.Limit)

	var out []store.Todo
	if err := c.doJSON(ctx, http.MethodGet, withQuery("/api/v1/todos", q), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) ClaimTodo(ctx context.Context, in store.ClaimTodoInput) (*store.Todo, error) {
	var out store.Todo
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/todos/"+url.PathEscape(in.TodoID)+"/claim", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ReleaseTodo(ctx context.Context, in store.ReleaseTodoInput) (*store.Todo, error) {
	var out store.Todo
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/todos/"+url.PathEscape(in.TodoID)+"/release", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) AddDependency(ctx context.Context, in store.AddDependencyInput) error {
	return c.doJSON(ctx, http.MethodPost, "/api/v1/todos/"+url.PathEscape(in.TodoID)+"/dependencies", in, nil)
}

func (c *Client) ListDependencies(ctx context.Context, todoID string) ([]store.TodoDependency, error) {
	var out []store.TodoDependency
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/todos/"+url.PathEscape(todoID)+"/dependencies", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) NextReadyTodos(ctx context.Context, planID string, limit int) ([]store.Todo, error) {
	q := url.Values{}
	addQueryStr(q, "plan_id", planID)
	addQueryInt(q, "limit", limit)

	var out []store.Todo
	if err := c.doJSON(ctx, http.MethodGet, withQuery("/api/v1/todos/next-ready", q), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) ExpireStaleClaims(ctx context.Context) (int, error) {
	var out struct {
		Released int `json:"released"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/todos/expire-claims", nil, &out); err != nil {
		return 0, err
	}
	return out.Released, nil
}

// --- Reports, Decisions & Artifacts ---

func (c *Client) CreateReport(ctx context.Context, in store.CreateReportInput) (*store.Report, error) {
	var out store.Report
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/reports", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ListReports(ctx context.Context, filter store.ReportFilter) ([]store.Report, error) {
	q := url.Values{}
	addQueryStr(q, "plan_id", filter.PlanID)
	addQueryStr(q, "todo_id", filter.TodoID)
	addQueryStr(q, "session_id", filter.SessionID)
	addQueryStr(q, "report_type", filter.ReportType)
	addQueryStr(q, "outcome", filter.Outcome)
	addQueryInt(q, "limit", filter.Limit)

	var out []store.Report
	if err := c.doJSON(ctx, http.MethodGet, withQuery("/api/v1/reports", q), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) CreateDecision(ctx context.Context, in store.CreateDecisionInput) (*store.Decision, error) {
	var out store.Decision
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/decisions", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ResolveDecision(ctx context.Context, in store.ResolveDecisionInput) (*store.Decision, error) {
	var out store.Decision
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/decisions/"+url.PathEscape(in.ID)+"/resolve", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ListDecisions(ctx context.Context, filter store.DecisionFilter) ([]store.Decision, error) {
	q := url.Values{}
	addQueryStr(q, "plan_id", filter.PlanID)
	addQueryStr(q, "todo_id", filter.TodoID)
	addQueryStr(q, "session_id", filter.SessionID)
	addQueryStr(q, "kind", filter.Kind)
	addQueryStr(q, "status", filter.Status)
	addQueryInt(q, "limit", filter.Limit)

	var out []store.Decision
	if err := c.doJSON(ctx, http.MethodGet, withQuery("/api/v1/decisions", q), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) AttachArtifact(ctx context.Context, in store.AttachArtifactInput) (*store.Artifact, error) {
	var out store.Artifact
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/artifacts", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ListArtifacts(ctx context.Context, filter store.ArtifactFilter) ([]store.Artifact, error) {
	q := url.Values{}
	addQueryStr(q, "plan_id", filter.PlanID)
	addQueryStr(q, "todo_id", filter.TodoID)
	addQueryStr(q, "report_id", filter.ReportID)
	addQueryStr(q, "artifact_type", filter.ArtifactType)
	addQueryInt(q, "limit", filter.Limit)

	var out []store.Artifact
	if err := c.doJSON(ctx, http.MethodGet, withQuery("/api/v1/artifacts", q), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// --- Sessions & Activity ---

func (c *Client) CreateSession(ctx context.Context, in store.CreateSessionInput) (*store.Session, error) {
	var out store.Session
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/sessions", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UpsertSession(ctx context.Context, in store.UpsertSessionInput) (*store.Session, error) {
	var out store.Session
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/sessions/upsert", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) TouchSession(ctx context.Context, sessionID string) error {
	return c.doJSON(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(sessionID)+"/touch", nil, nil)
}

func (c *Client) EndSession(ctx context.Context, sessionID string) error {
	return c.doJSON(ctx, http.MethodPost, "/api/v1/sessions/"+url.PathEscape(sessionID)+"/end", nil, nil)
}

func (c *Client) ListSessions(ctx context.Context, filter store.SessionFilter) ([]store.Session, error) {
	q := url.Values{}
	addQueryStr(q, "host", filter.Host)
	addQueryStr(q, "status", filter.Status)
	addQueryStr(q, "external_session_id", filter.ExternalSessionID)
	addQueryInt(q, "limit", filter.Limit)

	var out []store.Session
	if err := c.doJSON(ctx, http.MethodGet, withQuery("/api/v1/sessions", q), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) ListActivity(ctx context.Context, filter store.ActivityFilter) ([]store.ActivityLog, error) {
	q := url.Values{}
	addQueryStr(q, "session_id", filter.SessionID)
	addQueryStr(q, "entity_type", filter.EntityType)
	addQueryStr(q, "entity_id", filter.EntityID)
	addQueryStr(q, "action", filter.Action)
	addQueryInt(q, "limit", filter.Limit)

	var out []store.ActivityLog
	if err := c.doJSON(ctx, http.MethodGet, withQuery("/api/v1/activity", q), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// --- Rules & Permission Audits ---

func (c *Client) UpsertRule(ctx context.Context, in store.UpsertRuleInput) (*store.AgentRule, error) {
	var out store.AgentRule
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/rules", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetRules(ctx context.Context, filter store.RuleFilter) ([]store.AgentRule, error) {
	q := url.Values{}
	addQueryStr(q, "scope", filter.Scope)
	addQueryStr(q, "path", filter.Path)
	addQueryStr(q, "phase", filter.Phase)
	addQueryStr(q, "tool", filter.Tool)
	addQueryStr(q, "scope_pattern", filter.ScopePattern)
	if filter.Enabled != nil {
		q.Set("enabled", strconv.FormatBool(*filter.Enabled))
	}

	var out []store.AgentRule
	if err := c.doJSON(ctx, http.MethodGet, withQuery("/api/v1/rules", q), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) RecordPermissionPending(ctx context.Context, in store.RecordPermissionPendingInput) (*store.PermissionAudit, error) {
	var out store.PermissionAudit
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/audits/pending", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ResolvePermission(ctx context.Context, in store.ResolvePermissionInput) (*store.PermissionAudit, error) {
	var out store.PermissionAudit
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/audits/resolve", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) LogPermissionAudit(ctx context.Context, in store.LogPermissionAuditInput) (*store.PermissionAudit, error) {
	var out store.PermissionAudit
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/audits", in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ListPermissionAudits(ctx context.Context, filter store.PermissionAuditFilter) ([]store.PermissionAudit, error) {
	q := url.Values{}
	addQueryStr(q, "session_id", filter.SessionID)
	addQueryStr(q, "todo_id", filter.TodoID)
	addQueryStr(q, "tool_call_id", filter.ToolCallID)
	addQueryStr(q, "tool_name", filter.ToolName)
	addQueryStr(q, "decision", filter.Decision)
	addQueryInt(q, "limit", filter.Limit)

	var out []store.PermissionAudit
	if err := c.doJSON(ctx, http.MethodGet, withQuery("/api/v1/audits", q), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// --- SQL & Config ---

func (c *Client) QuerySQL(ctx context.Context, query string, readOnly bool) (*store.SQLResult, error) {
	var out store.SQLResult
	req := SQLRequest{
		Query:    query,
		ReadOnly: &readOnly,
	}
	if err := c.doJSON(ctx, http.MethodPost, "/api/v1/sql", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetConfig(ctx context.Context) (*config.Config, error) {
	var out config.Config
	if err := c.doJSON(ctx, http.MethodGet, "/api/v1/config", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) UpdateConfig(ctx context.Context, patch ConfigPatch) (*config.Config, error) {
	var out config.Config
	if err := c.doJSON(ctx, http.MethodPatch, "/api/v1/config", patch, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- Transport Helpers ---

func (c *Client) doJSON(ctx context.Context, method, path string, in any, out any) error {
	var bodyReader io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(ctx, method, baseUnixURL+path, bodyReader)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode >= 400 {
		return decodeAPIError(resp.StatusCode, respBytes)
	}

	if out != nil && len(bytes.TrimSpace(respBytes)) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

func decodeAPIError(status int, body []byte) error {
	apiErr := &APIError{StatusCode: status}
	if len(bytes.TrimSpace(body)) > 0 {
		_ = json.Unmarshal(body, apiErr)
	}
	if apiErr.Message == "" {
		apiErr.Message = strings.TrimSpace(string(body))
	}
	switch apiErr.Code {
	case "not_found":
		apiErr.Err = store.ErrNotFound
	case "already_claimed":
		apiErr.Err = store.ErrAlreadyClaimed
	case "dependency_cycle":
		apiErr.Err = store.ErrDependencyCycle
	case "sync_violation":
		apiErr.Err = store.ErrSyncViolation
	case "read_only_violation":
		apiErr.Err = store.ErrReadOnlyViolation
	default:
		if status == http.StatusNotFound {
			apiErr.Err = store.ErrNotFound
		}
	}
	return apiErr
}

func addQueryStr(q url.Values, key, val string) {
	if val != "" {
		q.Set(key, val)
	}
}

func addQueryInt(q url.Values, key string, val int) {
	if val > 0 {
		q.Set(key, strconv.Itoa(val))
	}
}

func withQuery(path string, q url.Values) string {
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}
