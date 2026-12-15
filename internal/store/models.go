package store

import "time"

// Domain entity structs matching DuckDB schema v1.

type Session struct {
	ID                string     `json:"id"`
	Host              string     `json:"host"`
	AgentRole         string     `json:"agent_role,omitempty"`
	ExternalSessionID string     `json:"external_session_id,omitempty"`
	Status            string     `json:"status"`
	StartedAt         time.Time  `json:"started_at"`
	LastSeenAt        time.Time  `json:"last_seen_at"`
	EndedAt           *time.Time `json:"ended_at,omitempty"`
}

type Plan struct {
	ID                 string     `json:"id"`
	Title              string     `json:"title"`
	Description        string     `json:"description"`
	Goal               string     `json:"goal"`
	AcceptanceCriteria string     `json:"acceptance_criteria"`
	Status             string     `json:"status"`
	Priority           string     `json:"priority"`
	OwnerSessionID     string     `json:"owner_session_id,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	CompletedAt        *time.Time `json:"completed_at,omitempty"`
}

type Todo struct {
	ID                   string     `json:"id"`
	PlanID               string     `json:"plan_id,omitempty"`
	ParentID             string     `json:"parent_id,omitempty"`
	Title                string     `json:"title"`
	Description          string     `json:"description"`
	VerificationCriteria string     `json:"verification_criteria"`
	Status               string     `json:"status"`
	Priority             string     `json:"priority"`
	SortOrder            int        `json:"sort_order"`
	ClaimedBySessionID   string     `json:"claimed_by_session_id,omitempty"`
	ClaimedAt            *time.Time `json:"claimed_at,omitempty"`
	ClaimExpiresAt       *time.Time `json:"claim_expires_at,omitempty"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
	CompletedAt          *time.Time `json:"completed_at,omitempty"`
}

type TodoDependency struct {
	TodoID          string    `json:"todo_id"`
	DependsOnTodoID string    `json:"depends_on_todo_id"`
	RelationType    string    `json:"relation_type"`
	CreatedAt       time.Time `json:"created_at"`
}

type Report struct {
	ID         string    `json:"id"`
	PlanID     string    `json:"plan_id,omitempty"`
	TodoID     string    `json:"todo_id,omitempty"`
	SessionID  string    `json:"session_id,omitempty"`
	ReportType string    `json:"report_type"`
	Title      string    `json:"title"`
	Summary    string    `json:"summary"`
	DetailsMD  string    `json:"details_md"`
	Outcome    string    `json:"outcome"`
	CreatedAt  time.Time `json:"created_at"`
}

type ActivityLog struct {
	ID         string    `json:"id"`
	SessionID  string    `json:"session_id,omitempty"`
	EntityType string    `json:"entity_type"`
	EntityID   string    `json:"entity_id"`
	Action     string    `json:"action"`
	Actor      string    `json:"actor"`
	DiffJSON   string    `json:"diff_json"`
	CreatedAt  time.Time `json:"created_at"`
}

type Decision struct {
	ID         string     `json:"id"`
	PlanID     string     `json:"plan_id,omitempty"`
	TodoID     string     `json:"todo_id,omitempty"`
	SessionID  string     `json:"session_id,omitempty"`
	Kind       string     `json:"kind"`
	Title      string     `json:"title"`
	Body       string     `json:"body"`
	Resolution string     `json:"resolution,omitempty"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
}

type Artifact struct {
	ID           string    `json:"id"`
	PlanID       string    `json:"plan_id,omitempty"`
	TodoID       string    `json:"todo_id,omitempty"`
	ReportID     string    `json:"report_id,omitempty"`
	ArtifactType string    `json:"artifact_type"`
	PathOrURI    string    `json:"path_or_uri"`
	Description  string    `json:"description"`
	MetadataJSON string    `json:"metadata_json"`
	CreatedAt    time.Time `json:"created_at"`
}

type AgentRule struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	Content      string    `json:"content"`
	Scope        string    `json:"scope"`
	ScopePattern string    `json:"scope_pattern,omitempty"`
	Priority     int       `json:"priority"`
	Enabled      bool      `json:"enabled"`
	Source       string    `json:"source"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type PermissionAudit struct {
	ID            string    `json:"id"`
	SessionID     string    `json:"session_id,omitempty"`
	TodoID        string    `json:"todo_id,omitempty"`
	ToolCallID    string    `json:"tool_call_id,omitempty"`
	ToolName      string    `json:"tool_name"`
	ActionSummary string    `json:"action_summary"`
	Target        string    `json:"target"`
	Decision      string    `json:"decision"`
	Reason        string    `json:"reason,omitempty"`
	CaptureSource string    `json:"capture_source"`
	CreatedAt     time.Time `json:"created_at"`
}

// UpdateResult wraps plan or todo update outputs along with non-blocking sync warnings.
type UpdateResult struct {
	Plan     *Plan    `json:"plan,omitempty"`
	Todo     *Todo    `json:"todo,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// SQLResult represents tabular output from QuerySQL.
type SQLResult struct {
	Columns  []string `json:"columns"`
	Rows     [][]any  `json:"rows"`
	RowCount int      `json:"row_count"`
}

// Input and filter structs.

type CreateSessionInput struct {
	Host              string `json:"host"`
	AgentRole         string `json:"agent_role,omitempty"`
	ExternalSessionID string `json:"external_session_id,omitempty"`
	Status            string `json:"status,omitempty"`
}

type UpsertSessionInput struct {
	Host              string `json:"host"`
	AgentRole         string `json:"agent_role,omitempty"`
	ExternalSessionID string `json:"external_session_id,omitempty"`
}

type SessionFilter struct {
	Host              string `json:"host,omitempty"`
	Status            string `json:"status,omitempty"`
	ExternalSessionID string `json:"external_session_id,omitempty"`
	Limit             int    `json:"limit,omitempty"`
}

type CreatePlanInput struct {
	Title              string `json:"title"`
	Description        string `json:"description,omitempty"`
	Goal               string `json:"goal,omitempty"`
	AcceptanceCriteria string `json:"acceptance_criteria,omitempty"`
	Status             string `json:"status,omitempty"`
	Priority           string `json:"priority,omitempty"`
	OwnerSessionID     string `json:"owner_session_id,omitempty"`
	SessionID          string `json:"session_id,omitempty"`
	Actor              string `json:"actor,omitempty"`
}

type UpdatePlanInput struct {
	ID                 string  `json:"id"`
	Title              *string `json:"title,omitempty"`
	Description        *string `json:"description,omitempty"`
	Goal               *string `json:"goal,omitempty"`
	AcceptanceCriteria *string `json:"acceptance_criteria,omitempty"`
	Status             *string `json:"status,omitempty"`
	Priority           *string `json:"priority,omitempty"`
	OwnerSessionID     *string `json:"owner_session_id,omitempty"`
	Force              bool    `json:"force,omitempty"`
	SessionID          string  `json:"session_id,omitempty"`
	Actor              string  `json:"actor,omitempty"`
}

type PlanFilter struct {
	Status         string `json:"status,omitempty"`
	Priority       string `json:"priority,omitempty"`
	OwnerSessionID string `json:"owner_session_id,omitempty"`
	Limit          int    `json:"limit,omitempty"`
}

type CreateTodoInput struct {
	PlanID               string `json:"plan_id,omitempty"`
	ParentID             string `json:"parent_id,omitempty"`
	Title                string `json:"title"`
	Description          string `json:"description,omitempty"`
	VerificationCriteria string `json:"verification_criteria,omitempty"`
	Status               string `json:"status,omitempty"`
	Priority             string `json:"priority,omitempty"`
	SortOrder            int    `json:"sort_order,omitempty"`
	SessionID            string `json:"session_id,omitempty"`
	Actor                string `json:"actor,omitempty"`
}

type UpdateTodoInput struct {
	ID                   string  `json:"id"`
	PlanID               *string `json:"plan_id,omitempty"`
	ParentID             *string `json:"parent_id,omitempty"`
	Title                *string `json:"title,omitempty"`
	Description          *string `json:"description,omitempty"`
	VerificationCriteria *string `json:"verification_criteria,omitempty"`
	Status               *string `json:"status,omitempty"`
	Priority             *string `json:"priority,omitempty"`
	SortOrder            *int    `json:"sort_order,omitempty"`
	Force                bool    `json:"force,omitempty"`
	SessionID            string  `json:"session_id,omitempty"`
	Actor                string  `json:"actor,omitempty"`
}

type TodoFilter struct {
	PlanID             string `json:"plan_id,omitempty"`
	ParentID           string `json:"parent_id,omitempty"`
	Status             string `json:"status,omitempty"`
	ClaimedBySessionID string `json:"claimed_by_session_id,omitempty"`
	UnclaimedOnly      bool   `json:"unclaimed_only,omitempty"`
	Limit              int    `json:"limit,omitempty"`
}

type ClaimTodoInput struct {
	TodoID     string `json:"todo_id"`
	SessionID  string `json:"session_id"`
	TTLMinutes int    `json:"ttl_minutes,omitempty"`
	AgentRole  string `json:"agent_role,omitempty"`
	Actor      string `json:"actor,omitempty"`
}

type ReleaseTodoInput struct {
	TodoID    string `json:"todo_id"`
	SessionID string `json:"session_id,omitempty"`
	Actor     string `json:"actor,omitempty"`
}

type AddDependencyInput struct {
	TodoID          string `json:"todo_id"`
	DependsOnTodoID string `json:"depends_on_todo_id"`
	RelationType    string `json:"relation_type,omitempty"`
	SessionID       string `json:"session_id,omitempty"`
	Actor           string `json:"actor,omitempty"`
}

type CreateReportInput struct {
	PlanID     string `json:"plan_id,omitempty"`
	TodoID     string `json:"todo_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	ReportType string `json:"report_type"`
	Title      string `json:"title"`
	Summary    string `json:"summary,omitempty"`
	DetailsMD  string `json:"details_md,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	Actor      string `json:"actor,omitempty"`
}

type ReportFilter struct {
	PlanID     string `json:"plan_id,omitempty"`
	TodoID     string `json:"todo_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	ReportType string `json:"report_type,omitempty"`
	Outcome    string `json:"outcome,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

type CreateDecisionInput struct {
	PlanID     string `json:"plan_id,omitempty"`
	TodoID     string `json:"todo_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Title      string `json:"title"`
	Body       string `json:"body,omitempty"`
	Resolution string `json:"resolution,omitempty"`
	Status     string `json:"status,omitempty"`
	Actor      string `json:"actor,omitempty"`
}

type ResolveDecisionInput struct {
	ID         string `json:"id"`
	Resolution string `json:"resolution"`
	Status     string `json:"status,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	Actor      string `json:"actor,omitempty"`
}

type DecisionFilter struct {
	PlanID    string `json:"plan_id,omitempty"`
	TodoID    string `json:"todo_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Kind      string `json:"kind,omitempty"`
	Status    string `json:"status,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

type AttachArtifactInput struct {
	PlanID       string `json:"plan_id,omitempty"`
	TodoID       string `json:"todo_id,omitempty"`
	ReportID     string `json:"report_id,omitempty"`
	ArtifactType string `json:"artifact_type"`
	PathOrURI    string `json:"path_or_uri"`
	Description  string `json:"description,omitempty"`
	MetadataJSON string `json:"metadata_json,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	Actor        string `json:"actor,omitempty"`
}

type ArtifactFilter struct {
	PlanID       string `json:"plan_id,omitempty"`
	TodoID       string `json:"todo_id,omitempty"`
	ReportID     string `json:"report_id,omitempty"`
	ArtifactType string `json:"artifact_type,omitempty"`
	Limit        int    `json:"limit,omitempty"`
}

type ActivityFilter struct {
	SessionID  string `json:"session_id,omitempty"`
	EntityType string `json:"entity_type,omitempty"`
	EntityID   string `json:"entity_id,omitempty"`
	Action     string `json:"action,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}

type UpsertRuleInput struct {
	ID           string `json:"id,omitempty"`
	Name         string `json:"name"`
	Content      string `json:"content"`
	Scope        string `json:"scope"`
	ScopePattern string `json:"scope_pattern,omitempty"`
	Priority     int    `json:"priority,omitempty"`
	Enabled      *bool  `json:"enabled,omitempty"`
	Source       string `json:"source,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	Actor        string `json:"actor,omitempty"`
}

type RuleFilter struct {
	Scope        string `json:"scope,omitempty"`
	Path         string `json:"path,omitempty"`
	Phase        string `json:"phase,omitempty"`
	Tool         string `json:"tool,omitempty"`
	ScopePattern string `json:"scope_pattern,omitempty"`
	Enabled      *bool  `json:"enabled,omitempty"`
}

type RecordPermissionPendingInput struct {
	SessionID     string `json:"session_id,omitempty"`
	TodoID        string `json:"todo_id,omitempty"`
	ToolCallID    string `json:"tool_call_id"`
	ToolName      string `json:"tool_name"`
	ActionSummary string `json:"action_summary,omitempty"`
	Target        string `json:"target,omitempty"`
	CaptureSource string `json:"capture_source,omitempty"`
}

type ResolvePermissionInput struct {
	ToolCallID string `json:"tool_call_id"`
	SessionID  string `json:"session_id,omitempty"`
	Decision   string `json:"decision"`
	Reason     string `json:"reason,omitempty"`
}

type LogPermissionAuditInput struct {
	SessionID     string `json:"session_id,omitempty"`
	TodoID        string `json:"todo_id,omitempty"`
	ToolCallID    string `json:"tool_call_id,omitempty"`
	ToolName      string `json:"tool_name"`
	ActionSummary string `json:"action_summary,omitempty"`
	Target        string `json:"target,omitempty"`
	Decision      string `json:"decision"`
	Reason        string `json:"reason,omitempty"`
	CaptureSource string `json:"capture_source,omitempty"`
}

type PermissionAuditFilter struct {
	SessionID  string `json:"session_id,omitempty"`
	TodoID     string `json:"todo_id,omitempty"`
	ToolCallID string `json:"tool_call_id,omitempty"`
	ToolName   string `json:"tool_name,omitempty"`
	Decision   string `json:"decision,omitempty"`
	Limit      int    `json:"limit,omitempty"`
}
