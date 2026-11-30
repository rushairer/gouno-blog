package domain

import (
	"encoding/json"
	providerdomain "github.com/rushairer/blog-backend/internal/provider/domain"
	tooldomain "github.com/rushairer/blog-backend/internal/tool/domain"
	"time"
)

type AgentCitation struct {
	CitationID    string  `json:"citation_id"`
	PostID        int64   `json:"post_id,omitempty"`
	Title         string  `json:"title,omitempty"`
	Slug          string  `json:"slug,omitempty"`
	ChunkID       int64   `json:"chunk_id,omitempty"`
	StartOffset   int     `json:"start_offset,omitempty"`
	EndOffset     int     `json:"end_offset,omitempty"`
	Snippet       string  `json:"snippet,omitempty"`
	LexicalScore  float64 `json:"lexical_score,omitempty"`
	SemanticScore float64 `json:"semantic_score,omitempty"`
	Score         float64 `json:"score,omitempty"`
	Status        string  `json:"status"`
}

type AgentTriggerType string

const (
	AgentTriggerManual AgentTriggerType = "manual"
	AgentTriggerCron   AgentTriggerType = "cron"
)

type AgentExecutionMode string

const (
	AgentModeAdvisory AgentExecutionMode = "advisory"
	AgentModeApproval AgentExecutionMode = "approval"
)

// ContentPublishMode is a Skill-owned execution policy. A model may request
// content.create_post, but neither the model nor an Agent can select or escalate it.
type ContentPublishMode string

const (
	ContentPublishDraft    ContentPublishMode = "draft"
	ContentPublishApproval ContentPublishMode = "approval"
	ContentPublishPublish  ContentPublishMode = "publish"
)

type Agent struct {
	ID                      int64                            `json:"id"`
	SystemKey               *string                         `json:"system_key,omitempty"`
	Name                    string                          `json:"name"`
	Description             string                          `json:"description"`
	ProviderProfileID       *int64                          `json:"provider_profile_id,omitempty"`
	SkillVersionID          *int64                          `json:"skill_version_id,omitempty"`
	Skill                   *AgentSkill                     `json:"skill,omitempty"`
	ProviderProfile         *providerdomain.ProviderProfile `json:"provider_profile,omitempty"`
	Enabled                 bool                            `json:"enabled"`
	TriggerType             AgentTriggerType                `json:"trigger_type"`
	CronExpression          *string                         `json:"cron_expression,omitempty"`
	Timezone                string                          `json:"timezone"`
	MaxStepsOverride        *int                            `json:"max_steps_override,omitempty"`
	MaxInputTokensOverride  *int                            `json:"max_input_tokens_override,omitempty"`
	MaxOutputTokensOverride *int                            `json:"max_output_tokens_override,omitempty"`
	DailyRunLimit           int                             `json:"daily_run_limit"`
	MonthlyTokenBudget      int64                           `json:"monthly_token_budget"`
	LastRunAt               *time.Time                      `json:"last_run_at,omitempty"`
	NextRunAt               *time.Time                      `json:"next_run_at,omitempty"`
	CreatedByPrincipalID    *int64                          `json:"created_by_principal_id,omitempty"`
	CreationOrigin          string                          `json:"creation_origin,omitempty"`
	CreatedAt               time.Time                       `json:"created_at"`
	UpdatedAt               time.Time                       `json:"updated_at"`
}

// AgentSkill is a versioned, non-executable template for safe Agent
// configuration. It deliberately contains no provider credential or arbitrary
// code: an Agent chooses its Provider and remains subject to normal approval.
type AgentSkill struct {
	ID                        int64              `json:"id"`
	SystemKey                 *string            `json:"system_key,omitempty"`
	Name                      string             `json:"name"`
	Description               string             `json:"description"`
	SystemPrompt              string             `json:"system_prompt"`
	Capabilities              []string           `json:"capabilities"`
	ToolBindings              json.RawMessage    `json:"tool_bindings"`
	ExecutionMode             AgentExecutionMode `json:"execution_mode"`
	ContentPublishMode        ContentPublishMode `json:"content_publish_mode"`
	MaxSteps                  int                `json:"max_steps"`
	MaxInputTokens            int                `json:"max_input_tokens"`
	MaxOutputTokens           int                `json:"max_output_tokens"`
	DefaultDailyRunLimit      int                `json:"default_daily_run_limit"`
	DefaultMonthlyTokenBudget int64              `json:"default_monthly_token_budget"`
	Version                   int                `json:"version"`
	VersionID                 int64              `json:"version_id"`
	InputSchema               json.RawMessage    `json:"input_schema"`
	AllowedTriggers           []AgentTriggerType `json:"allowed_triggers"`
	CreatedByPrincipalID      *int64             `json:"created_by_principal_id,omitempty"`
	CreationOrigin            string             `json:"creation_origin,omitempty"`
	CreatedAt                 time.Time          `json:"created_at"`
	UpdatedAt                 time.Time          `json:"updated_at"`
}

type AgentRunStatus string

const (
	AgentRunQueued           AgentRunStatus = "queued"
	AgentRunRunning          AgentRunStatus = "running"
	AgentRunAwaitingApproval AgentRunStatus = "awaiting_approval"
	AgentRunSucceeded        AgentRunStatus = "succeeded"
	AgentRunFailed           AgentRunStatus = "failed"
	AgentRunCancelled        AgentRunStatus = "cancelled"
)

type AgentRun struct {
	ID                     int64                       `json:"id"`
	AgentID                int64                       `json:"agent_id"`
	AgentName              string                      `json:"agent_name,omitempty"`
	TriggerType            AgentTriggerType            `json:"trigger_type"`
	TriggeredByPrincipalID *int64                      `json:"triggered_by_principal_id,omitempty"`
	ScheduleKey            *string                     `json:"-"`
	Status                 AgentRunStatus              `json:"status"`
	Input                  json.RawMessage             `json:"input"`
	OutputSummary          string                      `json:"output_summary"`
	Provider               providerdomain.ProviderType `json:"provider"`
	Model                  string                      `json:"model"`
	InputTokens            int64                       `json:"input_tokens"`
	OutputTokens           int64                       `json:"output_tokens"`
	ErrorCode              *string                     `json:"error_code,omitempty"`
	ErrorMessage           *string                     `json:"error_message,omitempty"`
	StartedAt              *time.Time                  `json:"started_at,omitempty"`
	FinishedAt             *time.Time                  `json:"finished_at,omitempty"`
	CreatedAt              time.Time                   `json:"created_at"`
	Citations              []AgentCitation             `json:"citations"`
	SkillVersionID         *int64                      `json:"skill_version_id,omitempty"`
	WorkflowVersionID      *int64                      `json:"workflow_version_id,omitempty"`
	WorkflowRunID          *int64                      `json:"workflow_run_id,omitempty"`
	// Internal execution evidence; never expose through the Run API.
	WorkflowStepID         *string                     `json:"-"`
	WorkflowIteration      *int                        `json:"-"`
}

type ToolCallStatus string

const (
	ToolCallRequested ToolCallStatus = "requested"
	ToolCallExecuted  ToolCallStatus = "executed"
	ToolCallRejected  ToolCallStatus = "rejected"
	ToolCallFailed    ToolCallStatus = "failed"
)

type AgentToolCall struct {
	ID             int64                    `json:"id"`
	RunID          int64                    `json:"run_id"`
	ProviderCallID *string                  `json:"provider_call_id,omitempty"`
	ToolName       string                   `json:"tool_name"`
	RiskLevel      tooldomain.ToolRiskLevel `json:"risk_level"`
	Arguments      json.RawMessage          `json:"arguments"`
	Result         json.RawMessage          `json:"result,omitempty"`
	Status         ToolCallStatus           `json:"status"`
	ErrorMessage   *string                  `json:"error_message,omitempty"`
	StartedAt      *time.Time               `json:"started_at,omitempty"`
	FinishedAt     *time.Time               `json:"finished_at,omitempty"`
	CreatedAt      time.Time                `json:"created_at"`
}

type ApprovalStatus string

const (
	ApprovalPending  ApprovalStatus = "pending"
	ApprovalApproved ApprovalStatus = "approved"
	ApprovalRejected ApprovalStatus = "rejected"
	ApprovalExpired  ApprovalStatus = "expired"
	ApprovalExecuted ApprovalStatus = "executed"
	ApprovalFailed   ApprovalStatus = "failed"
)

type AgentApproval struct {
	ID                    int64           `json:"id"`
	RunID                 int64           `json:"run_id"`
	ToolCallID            int64           `json:"tool_call_id"`
	AgentName             string          `json:"agent_name,omitempty"`
	ActionType            string          `json:"action_type"`
	TargetType            string          `json:"target_type"`
	TargetID              *int64          `json:"target_id,omitempty"`
	ProposedPayload       json.RawMessage `json:"proposed_payload"`
	BeforeSnapshot        json.RawMessage `json:"before_snapshot,omitempty"`
	Status                ApprovalStatus  `json:"status"`
	ReviewedByPrincipalID *int64          `json:"reviewed_by_principal_id,omitempty"`
	ReviewNote            *string         `json:"review_note,omitempty"`
	ReviewedAt            *time.Time      `json:"reviewed_at,omitempty"`
	ExpiresAt             time.Time       `json:"expires_at"`
	CreatedAt             time.Time       `json:"created_at"`
}

// MediaCandidate is a governed hand-off from either an approved proposal or
// an internal image task. Generation and publication remain separate actions.
// MediaGenerationOutcomeUncertainCode means an external provider may have
// accepted/charged the request even though its result was not acknowledged.
// Retain the current attempt in generating until an authorized human checks it.
const MediaGenerationOutcomeUncertainCode = "outcome_uncertain"

// MediaGenerationReconciliation is a bounded read-only operational snapshot.
// LatestAudit fields may describe a historical or uncorrelated attempt. Only
// CurrentAttemptAudit is matched by candidate ID AND persisted attempt number.
// Neither missing nor failed audit evidence proves the provider did not bill.
type MediaGenerationReconciliation struct {
	CandidateID                      int64                         `json:"candidate_id"`
	PostID                           int64                         `json:"post_id"`
	SourceRunID                      int64                         `json:"source_run_id"`
	WorkflowRunID                    *int64                        `json:"workflow_run_id,omitempty"`
	GenerationAttempt                int                           `json:"generation_attempt"`
	GenerationStartedAt              *time.Time                    `json:"generation_started_at,omitempty"`
	GenerationDeadlineAt             *time.Time                    `json:"generation_deadline_at,omitempty"`
	MediaAssetID                     *int64                        `json:"media_asset_id,omitempty"`
	ErrorCode                        string                        `json:"error_code,omitempty"`
	LatestAuditID                    *int64                        `json:"latest_audit_id,omitempty"`
	LatestAuditStatus                string                        `json:"latest_audit_status,omitempty"`
	LatestAuditErrorCode             string                        `json:"latest_audit_error_code,omitempty"`
	LatestAuditMediaAssetID          *int64                        `json:"latest_audit_media_asset_id,omitempty"`
	LatestAuditAt                    *time.Time                    `json:"latest_audit_at,omitempty"`
	LatestAuditGenerationAttempt     *int                          `json:"latest_audit_generation_attempt,omitempty"`
	LatestAuditMatchesCurrentAttempt bool                          `json:"latest_audit_matches_current_attempt"`
	CurrentAttemptAudit              *MediaGenerationAuditEvidence `json:"current_attempt_audit,omitempty"`
}

// MediaGenerationAuditEvidence identifies one result audit, not a provider
// idempotency guarantee or permission to retry, attach, publish or delete media.
type MediaGenerationAuditEvidence struct {
	ID                        int64      `json:"id"`
	CandidateID               int64      `json:"candidate_id"`
	GenerationAttempt         int        `json:"generation_attempt"`
	Status                    string     `json:"status"`
	ErrorCode                 string     `json:"error_code,omitempty"`
	MediaAssetID              *int64     `json:"media_asset_id,omitempty"`
	ProviderProfileID         *int64     `json:"provider_profile_id,omitempty"`
	ProviderVendor            string     `json:"provider_vendor,omitempty"`
	ProviderConfigFingerprint string     `json:"provider_config_fingerprint,omitempty"`
	DispatchID                string     `json:"dispatch_id,omitempty"`
	StorageName               string     `json:"storage_name,omitempty"`
	StorageURL                string     `json:"storage_url,omitempty"`
	UpstreamRequestID         string     `json:"upstream_request_id,omitempty"`
	UpstreamAccountID         string     `json:"upstream_account_id,omitempty"`
	UpstreamWorkspaceID       string     `json:"upstream_workspace_id,omitempty"`
	ClientRequestIDSent       bool       `json:"client_request_id_sent"`
	CreatedAt                 time.Time  `json:"created_at"`
}

// MediaGenerationRecoveryDecision records a human attestation, NOT provider
// idempotency or verified non-billing. Its immutable database record is created
// atomically with releasing only one exact previously uncertain attempt.
// Do not put prompts, tokens, API keys or raw provider error bodies in the
// evidence reference; it is a short external support/incident reference.
type MediaGenerationRecoveryDecision struct {
	CandidateID               int64
	GenerationAttempt         int
	ReviewerPrincipalID       int64
	EvidenceReference         string
	VerifiedProviderOutcome   bool
	VerifiedObjectStorage    bool
	AcknowledgedPossibleBilling bool
}

type MediaCandidate struct {
	ID                      int64                       `json:"id"`
	PostID                  int64                       `json:"post_id"`
	SourceRunID             int64                       `json:"source_run_id"`
	SourceApprovalID        *int64                      `json:"source_approval_id,omitempty"`
	Headline                string                      `json:"headline"`
	Brief                   string                      `json:"brief"`
	Platform                string                      `json:"platform,omitempty"`
	Provider                providerdomain.ProviderType `json:"provider"`
	Model                   string                      `json:"model"`
	InputTokens             int64                       `json:"input_tokens"`
	OutputTokens            int64                       `json:"output_tokens"`
	GenerationStatus        string                      `json:"generation_status"`
	SafetyStatus            string                      `json:"safety_status"`
	CopyrightStatus         string                      `json:"copyright_status"`
	AltText                 string                      `json:"alt_text"`
	MediaAssetID            *int64                      `json:"media_asset_id,omitempty"`
	MediaAssetURL           string                      `json:"media_asset_url,omitempty"`
	ReviewedByPrincipalID   *int64                      `json:"reviewed_by_principal_id,omitempty"`
	ReviewNote              string                      `json:"review_note,omitempty"`
	ReviewedAt              *time.Time                  `json:"reviewed_at,omitempty"`
	CreatedAt               time.Time                   `json:"created_at"`
	WorkflowRunID           *int64                      `json:"workflow_run_id,omitempty"`
	WorkflowStepID          string                      `json:"workflow_step_id,omitempty"`
	InteractionTaskID       *int64                      `json:"interaction_task_id,omitempty"`
	PostVersionToken        string                      `json:"post_version_token,omitempty"`
	GenerationAttempt       int                         `json:"generation_attempt"`
	SelectedAt              *time.Time                  `json:"selected_at,omitempty"`
	AppliedVersionID        *int64                      `json:"applied_version_id,omitempty"`
	ErrorCode               string                      `json:"error_code,omitempty"`
	ErrorMessage            string                      `json:"error_message,omitempty"`
	Placement               string                      `json:"placement"`
	Anchor                  string                      `json:"anchor,omitempty"`
	Selected                bool                        `json:"selected"`
	AppliedAt               *time.Time                  `json:"applied_at,omitempty"`
	GenerationStartedAt     *time.Time                  `json:"generation_started_at,omitempty"`
	GenerationDeadlineAt    *time.Time                  `json:"generation_deadline_at,omitempty"`
	CancelledAt             *time.Time                  `json:"cancelled_at,omitempty"`
	RegenerationInstruction string                      `json:"regeneration_instruction,omitempty"`
}

// GenerationAudit captures minimal, non-sensitive execution evidence for AI
// generation initiated outside an Agent Run as well as governed media tasks.
// GenerationAttempt is absent for editor/legacy audits; never infer or backfill
// it from the current candidate, timestamps, filenames, or the latest audit.
type GenerationAudit struct {
	ID                        int64
	Source                    string
	Operation                 string
	TemplateVersion           int
	Provider                  string
	Model                     string
	InputTokens               int64
	OutputTokens              int64
	Status                    string
	ErrorCode                 string
	AgentRunID                *int64
	WorkflowRunID             *int64
	MediaCandidateID          *int64
	MediaAssetID              *int64
	GenerationAttempt         *int
	ProviderProfileID         *int64
	ProviderVendor            string
	ProviderConfigFingerprint string
	DispatchID                string
	StorageName               string
	StorageURL                string
	UpstreamRequestID         string
	UpstreamAccountID         string
	UpstreamWorkspaceID       string
	ClientRequestIDSent       bool
}

// MediaCandidateSelection is the user-authored placement for one generated
// image in a workflow run. It is intentionally separate from MediaCandidate
// so a run can validate and apply several candidates as one article version.
type MediaCandidateSelection struct {
	ID        int64  `json:"id"`
	Placement string `json:"placement"`
	Anchor    string `json:"anchor,omitempty"`
}

type UsageEvent struct {
	ID           int64                       `json:"id"`
	RunID        int64                       `json:"run_id"`
	RequestID    string                      `json:"request_id"`
	Provider     providerdomain.ProviderType `json:"provider"`
	Model        string                      `json:"model"`
	InputTokens  int64                       `json:"input_tokens"`
	OutputTokens int64                       `json:"output_tokens"`
	CompletedAt  time.Time                   `json:"completed_at"`
}
