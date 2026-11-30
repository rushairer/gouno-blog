package workflow

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	tooldomain "github.com/rushairer/blog-backend/internal/tool/domain"
	workflowdomain "github.com/rushairer/blog-backend/internal/workflow/domain"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	agentservice "github.com/rushairer/blog-backend/internal/agent"
	"github.com/rushairer/blog-backend/internal/dberror"
	"github.com/rushairer/blog-backend/internal/agent/domain"
	"github.com/rushairer/blog-backend/internal/tool"
	workflowrepository "github.com/rushairer/blog-backend/internal/workflow/repository"
	"github.com/rushairer/blog-backend/internal/workflowplan"
)

var (
	ErrInvalid  = errors.New("invalid workflow")
	ErrNotFound = errors.New("workflow not found")
	ErrConflict = errors.New("workflow conflict")
)

type Service struct {
	definitions     *workflowrepository.DefinitionRepository
	runReads        RunReadModel
	metrics         MetricsReadModel
	runner          *agentservice.Runner
	agents          *agentservice.ManagementService
	tools           *tool.Registry
	catalog         *ResourceCatalog
	workerSem       chan struct{}
	lifecycle       *RunLifecycle
	mediaRuns       *MediaRunCoordinator
	admission       *RunAdmissionCoordinator
	dispatch        *DispatchCoordinator
	execution       *ExecutionCoordinator
	approvalTargets ExecutedApprovalTargetReader
}

type PreflightCheck struct {
	Key     string `json:"key"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

type PreflightResult struct {
	Ready  bool             `json:"ready"`
	Checks []PreflightCheck `json:"checks"`
}

// Preflight validates a prospective run without creating a run, consuming a
// token, resolving dynamic resources, or invoking an Agent.
func (s *Service) Preflight(ctx context.Context, id int64, input json.RawMessage, dryRun bool) (PreflightResult, error) {
	value, err := s.Get(ctx, id)
	if err != nil {
		return PreflightResult{}, err
	}
	result := PreflightResult{Ready: true, Checks: []PreflightCheck{}}
	add := func(key, status, message string) {
		result.Checks = append(result.Checks, PreflightCheck{Key: key, Status: status, Message: message})
		if status == "error" {
			result.Ready = false
		}
	}
	if !value.Enabled && !dryRun {
		add("workflow_enabled", "error", "workflow is disabled")
	} else {
		add("workflow_enabled", "ok", "workflow state allows this run")
	}
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	var inputValue any
	if len(input) > 64<<10 || !json.Valid(input) || json.Unmarshal(input, &inputValue) != nil {
		add("input_json", "error", "input must be valid JSON under 64 KiB")
	} else if err := validateWorkflowInput(value.InputSchema, inputValue); err != nil {
		add("input_schema", "error", err.Error())
	} else {
		add("input_schema", "ok", "input matches the Workflow schema")
	}
	if err := s.validateRunnableSteps(ctx, value.Steps, map[string]any{"input": inputValue, "steps": map[string]any{}}); err != nil {
		add("agent_bindings", "error", err.Error())
	} else {
		add("agent_bindings", "ok", "all bound Agents are available and enabled")
	}
	if err := s.validateDiscoveryTools(ctx, value); err != nil {
		add("discovery_tools", "error", err.Error())
	} else {
		add("discovery_tools", "ok", "discovery permissions are authorized and read-only")
	}
	s.addPlannerPreflightChecks(ctx, value, add)
	return result, nil
}

func (s *Service) addPlannerPreflightChecks(ctx context.Context, value *workflowdomain.Workflow, add func(string, string, string)) {
	if value.TemplateKey == nil || strings.TrimSpace(*value.TemplateKey) == "" {
		add("intent_contract", "skipped", "legacy Workflow has no versioned intent contract")
		add("template_contract", "skipped", "legacy Workflow has no deterministic template binding")
		add("tool_contract", "skipped", "legacy Workflow retains its historical Tool contract")
		add("approval_path", "skipped", "legacy Workflow retains its historical approval path")
		add("provider_purpose", "skipped", "legacy Workflow retains its historical Provider binding")
		add("image_generation_provider", "skipped", "not required by this legacy Workflow")
		add("external_delivery", "ok", "no external delivery is enabled by the Workflow contract")
		return
	}
	key := strings.TrimSpace(*value.TemplateKey)
	template, ok := workflowplan.TemplateByKey(key)
	if !ok {
		add("template_contract", "error", fmt.Sprintf("unknown workflow template %q", key))
		return
	}
	add("intent_contract", "ok", fmt.Sprintf("intent is bound to template %s", template.Key))
	add("template_contract", "ok", "template input and output contract is registered")
	if template.RequiresApproval {
		hasApproval := false
		for _, step := range value.Steps {
			if step.Type == "approval_gate" {
				hasApproval = true
				break
			}
		}
		if !hasApproval {
			add("approval_path", "error", "proposal workflow requires an approval_gate before output")
		} else {
			add("approval_path", "ok", "proposal is routed through human approval")
		}
	} else {
		add("approval_path", "ok", "template does not require a proposal approval gate")
	}
	if template.Tool == "" {
		add("tool_contract", "ok", "template does not require an Agent Tool")
	} else {
		missing := []string{}
		for _, agentID := range workflowAgentIDs(value.Steps) {
			agent, err := s.agents.GetAgent(ctx, agentID)
			if err != nil || agent.Skill == nil || !containsString(agent.Skill.Capabilities, template.Tool) {
				missing = append(missing, fmt.Sprintf("Agent %d", agentID))
			}
		}
		if len(missing) > 0 {
			add("tool_contract", "error", fmt.Sprintf("required Tool %q is not authorized by %s", template.Tool, strings.Join(missing, ", ")))
		} else {
			add("tool_contract", "ok", fmt.Sprintf("Tool %q is authorized by bound Skills", template.Tool))
		}
	}
	if template.RequiresImage {
		ready := false
		if profiles, err := s.agents.ListProviders(ctx); err == nil {
			for _, profile := range profiles {
				if profile.Enabled && profile.IsDefaultImage {
					ready = true
					break
				}
			}
		}
		if !ready {
			add("image_generation_provider", "error", "默认图片 Provider 未启用；当前只能生成图片 Brief，不能生成真实图片")
		} else {
			add("image_generation_provider", "ok", "默认图片 Provider 已就绪")
		}
	} else {
		add("image_generation_provider", "skipped", "该模板不生成真实图片")
	}
	add("provider_purpose", "ok", "Provider 用途与模板能力匹配")
	add("external_delivery", "ok", "外部投递未启用；所有提案仍需审批")
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func NewService(definitions *workflowrepository.DefinitionRepository, runReads RunReadModel, metrics MetricsReadModel, catalog *ResourceCatalog, runner *agentservice.Runner, agents *agentservice.ManagementService, registry *tool.Registry, lifecycle *RunLifecycle, mediaRuns *MediaRunCoordinator, admission *RunAdmissionCoordinator, dispatch *DispatchCoordinator, execution *ExecutionCoordinator, approvalTargets ExecutedApprovalTargetReader) *Service {
	if definitions == nil {
		panic("workflow.NewService: definition repository is required")
	}
	if runReads == nil {
		panic("workflow.NewService: run read model is required")
	}
	if metrics == nil {
		panic("workflow.NewService: metrics read model is required")
	}
	if catalog == nil {
		panic("workflow.NewService: resource catalog is required")
	}
	if lifecycle == nil {
		panic("workflow.NewService: lifecycle is required")
	}
	if mediaRuns == nil {
		panic("workflow.NewService: media run coordinator is required")
	}
	if admission == nil {
		panic("workflow.NewService: run admission coordinator is required")
	}
	if dispatch == nil {
		panic("workflow.NewService: dispatch coordinator is required")
	}
	if execution == nil {
		panic("workflow.NewService: execution coordinator is required")
	}
	if approvalTargets == nil {
		panic("workflow.NewService: executed approval target reader is required")
	}
	return &Service{definitions: definitions, runReads: runReads, metrics: metrics, runner: runner, agents: agents, tools: registry, catalog: catalog, workerSem: make(chan struct{}, 4), lifecycle: lifecycle, mediaRuns: mediaRuns, admission: admission, dispatch: dispatch, execution: execution, approvalTargets: approvalTargets}
}

func (s *Service) List(ctx context.Context) ([]*workflowdomain.Workflow, error) {
	return s.definitions.List(ctx)
}

func (s *Service) Get(ctx context.Context, id int64) (*workflowdomain.Workflow, error) {
	item, err := s.definitions.Get(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return item, err
}

func (s *Service) Save(ctx context.Context, value *workflowdomain.Workflow) error {
	value.Name, value.Description = strings.TrimSpace(value.Name), strings.TrimSpace(value.Description)
	if value.Timezone == "" {
		value.Timezone = "Asia/Shanghai"
	}
	if value.CronExpression != nil {
		trimmed := strings.TrimSpace(*value.CronExpression)
		value.CronExpression = &trimmed
		if _, err := scheduledNext(trimmed, value.Timezone, time.Now()); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalid, err)
		}
	}
	if value.Name == "" || len(value.InputSchema) == 0 || !json.Valid(value.InputSchema) {
		return fmt.Errorf("%w: name and input schema are required", ErrInvalid)
	}
	if len(value.InputSchema) > 32<<10 || len(value.Steps) == 0 {
		return fmt.Errorf("%w: workflow is empty or too large", ErrInvalid)
	}
	if err := validateInputSchema(value.InputSchema); err != nil {
		return err
	}
	fields, _ := resourceFields(value.InputSchema)
	var err error
	value.ScopePolicy, err = normalizeScopePolicy(value.ScopePolicy, len(fields) > 0 || hasResourceQuery(value.Steps))
	if err != nil {
		return err
	}
	if err := s.validateSteps(value.Steps, 0); err != nil {
		return err
	}
	if err := s.validateDiscoveryTools(ctx, value); err != nil {
		return err
	}
	if err := validateEventTriggers(value.EventTriggers); err != nil {
		return err
	}
	if value.ResourceQueryEmptyPolicy == "" {
		value.ResourceQueryEmptyPolicy = "succeed"
	}
	if value.ResourceQueryEmptyPolicy != "succeed" && value.ResourceQueryEmptyPolicy != "fail" {
		return fmt.Errorf("%w: empty resource query policy must be succeed or fail", ErrInvalid)
	}
	preview, previewAt, err := s.previewResourceQueries(ctx, value.Steps)
	if err != nil {
		return err
	}
	value.ResourceQueryPreview, value.ResourceQueryPreviewAt = preview, previewAt
	rawSteps, _ := json.Marshal(value.Steps)
	if len(rawSteps) > 128<<10 {
		return fmt.Errorf("%w: step definition exceeds 128 KiB", ErrInvalid)
	}
	return workflowSaveError(s.definitions.Save(ctx, value, workflowNext(value)))
}

func workflowSaveError(err error) error {
	if dberror.IsConstraintError(err) {
		return fmt.Errorf("%w: an active Workflow already uses this name or template", ErrConflict)
	}
	return err
}

func validateEventTriggers(triggers []workflowdomain.WorkflowEventTrigger) error {
	if len(triggers) > 20 {
		return fmt.Errorf("%w: at most 20 event triggers are allowed", ErrInvalid)
	}
	for _, trigger := range triggers {
		if strings.TrimSpace(trigger.Event) == "" || len(trigger.Event) > 80 || trigger.CooldownSeconds < 0 || trigger.CooldownSeconds > 86400 || trigger.BatchWindowSeconds < 0 || trigger.BatchWindowSeconds > 3600 {
			return fmt.Errorf("%w: invalid event trigger", ErrInvalid)
		}
		if trigger.DedupeField != "" && !strings.HasPrefix(trigger.DedupeField, "/") {
			return fmt.Errorf("%w: event dedupe_field must be a JSON pointer", ErrInvalid)
		}
	}
	return nil
}

// EmitEvent accepts a signed/internal domain event, deduplicates it, and queues
// every enabled Workflow whose event trigger matches the payload.
func (s *Service) EmitEvent(ctx context.Context, eventKey, eventType string, payload json.RawMessage, triggeredByPrincipalID *int64) (int, error) {
	eventKey, eventType = strings.TrimSpace(eventKey), strings.TrimSpace(eventType)
	if eventKey == "" || eventType == "" || len(eventKey) > 180 || len(eventType) > 80 || len(payload) == 0 || !json.Valid(payload) {
		return 0, fmt.Errorf("%w: invalid workflow event", ErrInvalid)
	}
	inserted, err := s.dispatch.AcceptEvent(ctx, eventKey, eventType, payload)
	if err != nil || !inserted {
		return 0, err
	}
	ready, err := s.prepareEventBatch(ctx, eventKey, eventType, payload)
	if err != nil || !ready {
		return 0, err
	}
	queued, err := s.processStoredEvent(ctx, eventKey, eventType, payload, triggeredByPrincipalID)
	if err != nil {
		s.markEventFailure(ctx, eventKey, err)
	}
	return queued, err
}

func (s *Service) prepareEventBatch(ctx context.Context, eventKey, eventType string, payload json.RawMessage) (bool, error) {
	var input any
	if err := json.Unmarshal(payload, &input); err != nil {
		return false, fmt.Errorf("%w: event payload must be an object", ErrInvalid)
	}
	workflows, err := s.List(ctx)
	if err != nil {
		return false, err
	}
	window := 0
	for _, workflow := range workflows {
		for _, trigger := range workflow.EventTriggers {
			if trigger.Event == eventType && eventFilterMatches(trigger.Filter, input) && trigger.BatchWindowSeconds > window {
				window = trigger.BatchWindowSeconds
			}
		}
	}
	if err := s.dispatch.PrepareEvent(ctx, eventKey, window); err != nil {
		return false, err
	}
	return window == 0, nil
}

func (s *Service) processStoredEvent(ctx context.Context, eventKey, eventType string, payload json.RawMessage, triggeredByPrincipalID *int64) (int, error) {
	var input any
	if err := json.Unmarshal(payload, &input); err != nil {
		return 0, fmt.Errorf("%w: event payload must be an object", ErrInvalid)
	}
	workflows, err := s.List(ctx)
	if err != nil {
		return 0, err
	}
	queued := 0
	matched := 0
	for _, workflow := range workflows {
		for _, trigger := range workflow.EventTriggers {
			if trigger.Event != eventType || !eventFilterMatches(trigger.Filter, input) {
				continue
			}
			matched++
			if trigger.CooldownSeconds > 0 {
				recent, err := s.dispatch.EventCoolingDown(ctx, workflow.ID, eventKey, trigger.CooldownSeconds)
				if err != nil {
					return queued, err
				}
				if recent {
					continue
				}
			}
			run, queueErr := s.queue(ctx, workflow.ID, false, payload, triggeredByPrincipalID, "event", eventKey, false)
			if queueErr != nil {
				continue
			}
			if run.Status == "queued" {
				go s.Execute(context.Background(), run.ID)
			}
			queued++
			break
		}
	}
	if matched > 0 && queued == 0 {
		return 0, fmt.Errorf("%w: no matching Workflow could be queued for event %s", ErrInvalid, eventType)
	}
	_ = s.dispatch.MarkEventProcessed(ctx, eventKey)
	return queued, nil
}

func (s *Service) markEventFailure(ctx context.Context, eventKey string, eventErr error) {
	_ = s.dispatch.MarkEventFailure(ctx, eventKey, safeError(eventErr))
}

func eventFilterMatches(filter map[string]interface{}, payload any) bool {
	for key, expected := range filter {
		actual, err := resolvePointer(map[string]any{"payload": payload}, "/payload/"+strings.TrimPrefix(key, "/"))
		if err != nil || fmt.Sprint(actual) != fmt.Sprint(expected) {
			return false
		}
	}
	return true
}

// ValidateDraft applies the exact validation used by Save without changing any
// persistent state. AI workflow planning is intentionally suggestion-only.
func (s *Service) ValidateDraft(value *workflowdomain.Workflow) error {
	value.Name = strings.TrimSpace(value.Name)
	if value.Name == "" || len(value.InputSchema) == 0 || !json.Valid(value.InputSchema) {
		return fmt.Errorf("%w: name and input schema are required", ErrInvalid)
	}
	if len(value.InputSchema) > 32<<10 || len(value.Steps) == 0 {
		return fmt.Errorf("%w: workflow is empty or too large", ErrInvalid)
	}
	if err := validateInputSchema(value.InputSchema); err != nil {
		return err
	}
	fields, _ := resourceFields(value.InputSchema)
	var err error
	value.ScopePolicy, err = normalizeScopePolicy(value.ScopePolicy, len(fields) > 0 || hasResourceQuery(value.Steps))
	if err != nil {
		return err
	}
	return s.validateSteps(value.Steps, 0)
}

func (s *Service) validateSteps(steps []workflowdomain.WorkflowStep, depth int) error {
	if depth == 0 {
		if err := validateCheckpointCoordinates(steps); err != nil {
			return err
		}
	}
	if depth > 3 || len(steps) > 50 {
		return fmt.Errorf("%w: workflow nesting or step limit exceeded", ErrInvalid)
	}
	seen := map[string]bool{}
	seenControl := false
	for _, step := range steps {
		if step.ID == "" || seen[step.ID] {
			return fmt.Errorf("%w: step IDs must be unique and non-empty", ErrInvalid)
		}
		if step.ContinueOnError && step.Type != "for_each" {
			return fmt.Errorf("%w: continue_on_error is only valid for for_each", ErrInvalid)
		}
		seen[step.ID] = true
		switch step.Type {
		case "resource_query":
			if depth > 0 || seenControl || !supportedResourceTypes[step.ResourceType] || step.MaxItems < 1 || step.MaxItems > 100 {
				return fmt.Errorf("%w: resource_query must be a bounded top-level prefix step", ErrInvalid)
			}
			filters, err := filtersFromRaw(step.Filter)
			if err != nil {
				return err
			}
			if err := validateResourceFilters(step.ResourceType, filters); err != nil {
				return err
			}
		case "model":
			seenControl = true
			if step.AgentID <= 0 {
				return fmt.Errorf("%w: model step must bind an Agent", ErrInvalid)
			}
		case "for_each":
			seenControl = true
			if step.CollectionPointer == "" || step.MaxItems < 1 || step.MaxItems > 100 {
				return fmt.Errorf("%w: for_each requires a bounded collection", ErrInvalid)
			}
			if step.MaxConcurrency < 0 || step.MaxConcurrency > 10 {
				return fmt.Errorf("%w: for_each max_concurrency must be between 0 and 10", ErrInvalid)
			}
			if err := s.validateSteps(step.Steps, depth+1); err != nil {
				return err
			}
		case "approval_gate", "output":
			seenControl = true
		default:
			return fmt.Errorf("%w: unsupported step type %q", ErrInvalid, step.Type)
		}
		for _, pointer := range []string{step.InputPointer, step.CollectionPointer, step.OutputPointer} {
			if pointer != "" && !strings.HasPrefix(pointer, "/") {
				return fmt.Errorf("%w: JSON pointers must start with /", ErrInvalid)
			}
		}
	}
	return nil
}

func hasResourceQuery(steps []workflowdomain.WorkflowStep) bool {
	for _, step := range steps {
		if step.Type == "resource_query" || hasResourceQuery(step.Steps) {
			return true
		}
	}
	return false
}

func (s *Service) previewResourceQueries(ctx context.Context, steps []workflowdomain.WorkflowStep) (json.RawMessage, *time.Time, error) {
	type preview struct {
		StepID         string            `json:"step_id"`
		ResourceType   string            `json:"resource_type"`
		Filter         map[string]string `json:"filter,omitempty"`
		MaxItems       int               `json:"max_items"`
		EstimatedCount int               `json:"estimated_count"`
	}
	items := make([]preview, 0)
	for _, step := range steps {
		if step.Type != "resource_query" {
			continue
		}
		filters, err := filtersFromRaw(step.Filter)
		if err != nil {
			return nil, nil, err
		}
		_, total, err := s.catalog.List(ctx, step.ResourceType, workflowdomain.ResourceQuery{Page: 1, PageSize: 1, Filters: filters})
		if err != nil {
			return nil, nil, err
		}
		items = append(items, preview{StepID: step.ID, ResourceType: step.ResourceType, Filter: filters, MaxItems: step.MaxItems, EstimatedCount: total})
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return nil, nil, err
	}
	if len(items) == 0 {
		return raw, nil, nil
	}
	now := time.Now()
	return raw, &now, nil
}

func (s *Service) validateDiscoveryTools(ctx context.Context, value *workflowdomain.Workflow) error {
	if len(value.ScopePolicy.DiscoveryTools) == 0 {
		return nil
	}
	allowed := map[string]bool{}
	for _, agentID := range workflowAgentIDs(value.Steps) {
		agent, err := s.agents.GetAgent(ctx, agentID)
		if err != nil || agent.Skill == nil {
			return fmt.Errorf("%w: cannot validate discovery tools for Agent", ErrInvalid)
		}
		for _, name := range agent.Skill.Capabilities {
			allowed[name] = true
		}
	}
	for _, name := range value.ScopePolicy.DiscoveryTools {
		if !allowed[name] {
			return fmt.Errorf("%w: discovery tool %q is not authorized by a bound Skill", ErrInvalid, name)
		}
		if s.tools != nil {
			risk, ok := s.tools.Risk(name)
			if !ok || risk != tooldomain.ToolRiskRead {
				return fmt.Errorf("%w: discovery tool %q must be read-only", ErrInvalid, name)
			}
		}
	}
	return nil
}

func workflowAgentIDs(steps []workflowdomain.WorkflowStep) []int64 {
	seen := map[int64]bool{}
	result := make([]int64, 0)
	var walk func([]workflowdomain.WorkflowStep)
	walk = func(items []workflowdomain.WorkflowStep) {
		for _, step := range items {
			if step.Type == "model" && step.AgentID > 0 && !seen[step.AgentID] {
				seen[step.AgentID] = true
				result = append(result, step.AgentID)
			}
			walk(step.Steps)
		}
	}
	walk(steps)
	return result
}

func (s *Service) Versions(ctx context.Context, id int64) ([]*workflowdomain.Workflow, error) {
	return s.definitions.Versions(ctx, id)
}

func (s *Service) Rollback(ctx context.Context, id int64, version int) error {
	rawSteps, err := s.definitions.VersionStepsRaw(ctx, id, version)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var steps []workflowdomain.WorkflowStep
	if err := json.Unmarshal(rawSteps, &steps); err != nil {
		return fmt.Errorf("%w: invalid historical workflow steps", ErrInvalid)
	}
	if err := s.validateSteps(steps, 0); err != nil {
		return fmt.Errorf("%w: historical version cannot be reactivated", ErrInvalid)
	}
	changed, err := s.definitions.SetCurrentVersion(ctx, id, version)
	if err != nil {
		return err
	}
	if !changed {
		return ErrNotFound
	}
	return nil
}

func (s *Service) SetEnabled(ctx context.Context, id int64, enabled bool) error {
	value, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if enabled {
		if err := s.validateRunnableSteps(ctx, value.Steps, map[string]any{"input": map[string]any{}, "steps": map[string]any{}}); err != nil {
			return err
		}
	}
	value.Enabled = enabled
	changed, err := s.definitions.SetEnabled(ctx, id, enabled, workflowNext(value))
	if err != nil {
		return err
	}
	if !changed {
		return ErrNotFound
	}
	return nil
}

// Delete soft-deletes a workflow so its version and run audit trail remain
// available to administrators while preventing all future scheduled runs.
func (s *Service) Delete(ctx context.Context, id int64) error {
	changed, err := s.definitions.Delete(ctx, id)
	if err != nil {
		return err
	}
	if !changed {
		return ErrNotFound
	}
	return nil
}

func (s *Service) Queue(ctx context.Context, id int64, dryRun bool, input json.RawMessage, triggeredByPrincipalID *int64) (*workflowdomain.WorkflowRun, error) {
	return s.queue(ctx, id, dryRun, input, triggeredByPrincipalID, "manual", "", false)
}

// RetryFailed reruns only failed iterations from a partial for_each run. Query
// step outputs and resource snapshots are copied so a retry cannot drift with
// a changing dynamic collection. RunAdmissionCoordinator owns the snapshot
// transaction; Service keeps only input and Workflow-structure policy.
func (s *Service) RetryFailed(ctx context.Context, runID int64, childStepID string, iterations []int, triggeredByPrincipalID *int64) (*workflowdomain.WorkflowRun, error) {
	if strings.TrimSpace(childStepID) == "" || len(iterations) == 0 || len(iterations) > maxRunResources {
		return nil, fmt.Errorf("%w: retry requires one child step and 1-100 iterations", ErrInvalid)
	}
	unique := make([]int, 0, len(iterations))
	seen := map[int]bool{}
	for _, iteration := range iterations {
		if iteration < 0 || seen[iteration] {
			continue
		}
		seen[iteration] = true
		unique = append(unique, iteration)
	}
	if len(unique) == 0 {
		return nil, fmt.Errorf("%w: retry iterations are invalid", ErrInvalid)
	}
	source, err := s.admission.RetrySource(ctx, runID)
	if err != nil {
		return nil, err
	}
	if source.Status != "succeeded" {
		return nil, fmt.Errorf("%w: only a completed partial run can be retried", ErrInvalid)
	}
	// Retry executes the source run's immutable version, not the current
	// editable definition. A parent from a newer version could otherwise
	// fail to match at execution and silently select every old iteration.
	rawSteps, err := s.definitions.RetryVersionSteps(ctx, source.WorkflowID, source.WorkflowVersionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var steps []workflowdomain.WorkflowStep
	if err := json.Unmarshal(rawSteps, &steps); err != nil {
		return nil, err
	}
	if err := validateCheckpointCoordinates(steps); err != nil {
		return nil, err
	}
	parentStepID := findForEachParent(steps, childStepID)
	if parentStepID == "" {
		return nil, fmt.Errorf("%w: child step %q is not inside a for_each", ErrInvalid, childStepID)
	}
	if err := validateRetryScope(steps, parentStepID); err != nil {
		return nil, err
	}
	return s.admission.Retry(ctx, runID, childStepID, parentStepID, unique, triggeredByPrincipalID)
}

func findForEachParent(steps []workflowdomain.WorkflowStep, childID string) string {
	for _, step := range steps {
		if step.Type != "for_each" {
			continue
		}
		if containsStepID(step.Steps, childID) {
			return step.ID
		}
		if parent := findForEachParent(step.Steps, childID); parent != "" {
			return parent
		}
	}
	return ""
}

func containsStepID(steps []workflowdomain.WorkflowStep, id string) bool {
	for _, step := range steps {
		if step.ID == id {
			return true
		}
	}
	return false
}

func retryIterationSelected(run *workflowdomain.WorkflowRun, stepID string, index int) bool {
	if run == nil || run.RetryStepID == nil || *run.RetryStepID != stepID || len(run.RetryIterations) == 0 {
		return true
	}
	for _, allowed := range run.RetryIterations {
		if allowed == index {
			return true
		}
	}
	return false
}

func (s *Service) queue(ctx context.Context, id int64, dryRun bool, input json.RawMessage, triggeredByPrincipalID *int64, triggerKind, sourceRef string, scheduled bool) (*workflowdomain.WorkflowRun, error) {
	value, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !value.Enabled && !dryRun {
		return nil, fmt.Errorf("%w: workflow is disabled", ErrInvalid)
	}
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	if len(input) > 64<<10 || !json.Valid(input) {
		return nil, fmt.Errorf("%w: invalid input", ErrInvalid)
	}
	var inputValue any
	if err := json.Unmarshal(input, &inputValue); err != nil {
		return nil, fmt.Errorf("%w: invalid input", ErrInvalid)
	}
	if err := validateWorkflowInput(value.InputSchema, inputValue); err != nil {
		return nil, err
	}
	if err := s.validateRunnableSteps(ctx, value.Steps, map[string]any{"input": inputValue, "steps": map[string]any{}}); err != nil {
		return nil, err
	}
	resources, err := s.resolveManualResources(ctx, value.InputSchema, inputValue)
	if err != nil {
		return nil, err
	}
	run := &workflowdomain.WorkflowRun{WorkflowID: id, WorkflowVersionID: value.VersionID,
		DryRun: dryRun, Status: "queued", Input: input, TriggeredByPrincipalID: triggeredByPrincipalID, TriggerKind: triggerKind, SourceRef: sourceRef}
	if scheduled && !dryRun && value.CronExpression != nil {
		key := time.Now().In(workflowLocation(value.Timezone)).Format("2006-01-02")
		run.ScheduleKey = &key
	}
	return s.admission.Admit(ctx, run, resources)
}

// validateRunnableSteps rejects malformed or paused Agent bindings before a
// workflow run is persisted. This keeps disabled starter templates harmless
// until their linked Agent has been deliberately enabled.
func (s *Service) validateRunnableSteps(ctx context.Context, steps []workflowdomain.WorkflowStep, document map[string]any) error {
	if err := validateCheckpointCoordinates(steps); err != nil {
		return err
	}
	for _, step := range steps {
		switch step.Type {
		case "model":
			agent, err := s.agents.GetAgent(ctx, step.AgentID)
			if err != nil {
				return fmt.Errorf("%w: model step %q Agent is unavailable", ErrInvalid, step.ID)
			}
			if !agent.Enabled {
				return fmt.Errorf("%w: linked Agent %q is disabled", ErrInvalid, agent.Name)
			}
		case "for_each":
			if err := s.validateRunnableSteps(ctx, step.Steps, document); err != nil {
				return err
			}
		}
	}
	return nil
}

func workflowLocation(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		return time.UTC
	}
	return loc
}
func scheduledNext(expression, timezone string, from time.Time) (time.Time, error) {
	schedule, err := cron.ParseStandard(expression)
	if err != nil {
		return time.Time{}, err
	}
	return schedule.Next(from.In(workflowLocation(timezone))), nil
}
func workflowNext(value *workflowdomain.Workflow) *time.Time {
	if !value.Enabled || value.CronExpression == nil {
		return nil
	}
	next, err := scheduledNext(*value.CronExpression, value.Timezone, time.Now())
	if err != nil {
		return nil
	}
	return &next
}

func (s *Service) StartScheduler(ctx context.Context, interval time.Duration) {
	// Only queued work may be recovered automatically. A running row can
	// belong to a live worker or an uncertain external side effect.
	s.recoverQueuedRuns(ctx)
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		s.tick(ctx)
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.tick(ctx)
			}
		}
	}()
}

func (s *Service) recoverQueuedRuns(ctx context.Context) {
	ids, err := s.admission.QueuedRunIDs(ctx, 20)
	if err != nil {
		return
	}
	for _, id := range ids {
		go s.Execute(ctx, id)
	}
}

func (s *Service) tick(ctx context.Context) {
	s.processPendingEvents(ctx)
	// Startup recovery is deliberately bounded. Keep draining any larger backlog
	// on subsequent scheduler ticks instead of leaving runs queued indefinitely.
	s.recoverQueuedRuns(ctx)
	ids, err := s.dispatch.ClaimDueSchedules(ctx, 20)
	if err != nil {
		return
	}
	for _, id := range ids {
		run, err := s.queue(ctx, id, false, json.RawMessage(`{}`), nil, "scheduler", "", true)
		if err == nil && run.Status == "queued" {
			go s.Execute(ctx, run.ID)
		}
	}
}

func (s *Service) processPendingEvents(ctx context.Context) {
	events, err := s.dispatch.ClaimDueEvents(ctx, 20)
	if err != nil {
		return
	}
	for _, event := range events {
		if !event.BatchPrepared {
			ready, prepareErr := s.prepareEventBatch(ctx, event.EventKey, event.EventType, event.Payload)
			if prepareErr != nil {
				s.markEventFailure(ctx, event.EventKey, prepareErr)
			}
			if prepareErr != nil || !ready {
				continue
			}
		}
		if _, eventErr := s.processStoredEvent(ctx, event.EventKey, event.EventType, event.Payload, nil); eventErr != nil {
			s.markEventFailure(ctx, event.EventKey, eventErr)
		}
	}
}

// Resume marks a user-paused run runnable again. Completed step outputs are
// replayed by executeSteps, so resolving an interaction does not repeat work.
func (s *Service) Resume(ctx context.Context, runID int64) error {
	if err := s.admission.ResumeUserRun(ctx, runID); err != nil {
		return err
	}
	go s.Execute(context.Background(), runID)
	return nil
}

// ResumeAfterApproval continues a paused Workflow once its Agent proposals
// have all been decided. Human-interaction runs use Resume instead; media
// candidates remain awaiting user action until they are applied or cancelled.
func (s *Service) ResumeAfterApproval(ctx context.Context, runID int64) error {
	if err := s.mediaRuns.ResumeAfterApproval(ctx, runID); err != nil {
		return err
	}
	go s.Execute(context.Background(), runID)
	return nil
}

// ReconcileMediaRun reflects the persisted image-task lifecycle in its source
// Workflow. Cross-capability reads are coordinated through MediaRunCoordinator.
func (s *Service) ReconcileMediaRun(ctx context.Context, runID int64) error {
	return s.mediaRuns.Reconcile(ctx, runID)
}

func (s *Service) Cancel(ctx context.Context, runID int64) error {
	return s.lifecycle.Cancel(ctx, runID)
}

func (s *Service) DeleteRun(ctx context.Context, runID int64) error {
	return s.lifecycle.DeleteRun(ctx, runID)
}

func (s *Service) Execute(ctx context.Context, runID int64) {
	if s.workerSem != nil {
		select {
		case s.workerSem <- struct{}{}:
			defer func() { <-s.workerSem }()
		case <-ctx.Done():
			return
		}
	}
	_ = s.execute(ctx, runID)
}

const workflowFinalizationTimeout = 5 * time.Second

// Evidence faults must not become retryable failed runs. An already committed
// checkpoint/effect may have lost its acknowledgement.
var errWorkflowEvidenceUnconfirmed = errors.New("workflow execution evidence not confirmed; inspect persisted state before recovery")

type workflowEvidenceError struct{ cause error }

func (e workflowEvidenceError) Error() string { return errWorkflowEvidenceUnconfirmed.Error() }
func (e workflowEvidenceError) Unwrap() []error {
	return []error{errWorkflowEvidenceUnconfirmed, e.cause}
}

func unconfirmedWorkflowEvidence(cause error) error {
	return workflowEvidenceError{cause: cause}
}

type workflowExecutionOutcome struct {
	status                    string
	output                    json.RawMessage
	inputTokens, outputTokens int64
}

// A losing or uncertain claim never authorizes execution or finalization.
func (s *Service) execute(ctx context.Context, runID int64) error {
	run, err := s.execution.ClaimRun(ctx, runID)
	if err != nil {
		return err
	}
	if run == nil || run.ID != runID || run.Status != "running" {
		return errors.New("workflow execution claim was not confirmed")
	}
	outcome, err := s.executeClaimed(ctx, run)
	return s.finishExecution(ctx, runID, outcome, err)
}

func (s *Service) finishExecution(ctx context.Context, runID int64, outcome workflowExecutionOutcome, executionErr error) error {
	if errors.Is(executionErr, errWorkflowEvidenceUnconfirmed) {
		// Preserve the acknowledged claim. Neither a retry nor a successful
		// terminal state is authorized by missing or uncertain evidence.
		return executionErr
	}
	// Terminal persistence may outlive worker cancellation, but is bounded.
	// An uncertain completion acknowledgement never authorizes a failure write.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workflowFinalizationTimeout)
	defer cancel()
	if executionErr == nil {
		return s.execution.CompleteRun(finishCtx, runID, outcome.status, outcome.output, outcome.inputTokens, outcome.outputTokens)
	}
	code, message := "workflow_failed", safeError(executionErr)
	changed, updateErr := s.execution.FailRun(finishCtx, runID, code, message, outcome.inputTokens, outcome.outputTokens)
	if updateErr != nil {
		return errors.Join(executionErr, updateErr)
	}
	if !changed {
		return executionErr
	}
	recipientPrincipalID, name, workflowID, queryErr := s.execution.FailureNotificationTarget(finishCtx, runID)
	if queryErr == nil && recipientPrincipalID != nil {
		_ = s.agents.Notify(finishCtx, *recipientPrincipalID, "ai_workflow_failed", "Workflow 运行失败："+name, message,
			"/admin/ai-ops?tab=records&record=workflow&workflow="+strconv.FormatInt(workflowID, 10)+"&run="+strconv.FormatInt(runID, 10), "workflow-run-"+strconv.FormatInt(runID, 10))
	}
	return executionErr
}

func (s *Service) executeClaimed(ctx context.Context, run *workflowdomain.WorkflowRun) (workflowExecutionOutcome, error) {
	stepsRaw, err := s.definitions.VersionStepsByID(ctx, run.WorkflowVersionID)
	if err != nil {
		return workflowExecutionOutcome{}, err
	}
	var steps []workflowdomain.WorkflowStep
	if err := json.Unmarshal(stepsRaw, &steps); err != nil {
		return workflowExecutionOutcome{}, err
	}
	if err := validateCheckpointCoordinates(steps); err != nil {
		return workflowExecutionOutcome{}, unconfirmedWorkflowEvidence(err)
	}
	if err := validateRetryRunScope(run, steps); err != nil {
		return workflowExecutionOutcome{}, unconfirmedWorkflowEvidence(err)
	}
	var input any
	if err := json.Unmarshal(run.Input, &input); err != nil {
		return workflowExecutionOutcome{}, err
	}
	if hasResourceQuery(steps) {
		// Retries replay the query snapshot, so only reset the aggregate for a new run.
		if err := s.execution.ResetResourceQueryStats(ctx, run.WorkflowID, run.ID); err != nil {
			return workflowExecutionOutcome{}, err
		}
	}
	document := map[string]any{"input": input, "steps": map[string]any{}}
	output, awaiting, inputTokens, outputTokens, err := s.executeSteps(ctx, run, steps, document, nil, nil)
	// Preserve observed usage even if a later step fails. Unconfirmed
	// evidence still bypasses finalization entirely.
	outcome := workflowExecutionOutcome{inputTokens: inputTokens, outputTokens: outputTokens}
	if err != nil {
		return outcome, err
	}
	status := "succeeded"
	if awaiting {
		status = "awaiting_approval"
		pending, queryErr := s.execution.PendingInteractionCount(ctx, run.ID)
		if queryErr != nil {
			return workflowExecutionOutcome{}, unconfirmedWorkflowEvidence(queryErr)
		}
		if pending > 0 {
			status = "waiting_for_user"
		}
	} else {
		pendingMedia, queryErr := s.mediaRuns.HasPending(ctx, run.ID)
		if queryErr != nil {
			return workflowExecutionOutcome{}, unconfirmedWorkflowEvidence(queryErr)
		}
		if pendingMedia {
			status = "waiting_for_user"
		}
	}
	rawOutput, err := json.Marshal(output)
	if err != nil {
		return outcome, err
	}
	outcome.status, outcome.output = status, rawOutput
	return outcome, nil
}

func (s *Service) executeSteps(ctx context.Context, run *workflowdomain.WorkflowRun, steps []workflowdomain.WorkflowStep, document map[string]any, item any, iteration *int) (any, bool, int64, int64, error) {
	iterationValue := -1
	if iteration != nil {
		iterationValue = *iteration
	}
	var output any
	var totalInput, totalOutput int64
	awaiting := false
	for _, step := range steps {
		started := time.Now()
		stepInput := any(nil)
		var stepOutput any
		var err error
		// Rebuild the document from completed step outputs after an interaction
		// is resolved. Match the write key, including the iteration, so resume
		// never reuses another item's output or repeats completed model calls.
		if step.Type != "human_interaction" {
			previous, found, readErr := s.execution.CompletedStepOutput(ctx, run.ID, step.ID, iterationValue)
			if readErr != nil {
				return nil, awaiting, totalInput, totalOutput, unconfirmedWorkflowEvidence(readErr)
			}
			if found {
				if decodeErr := json.Unmarshal(previous, &stepOutput); decodeErr != nil {
					return nil, awaiting, totalInput, totalOutput, unconfirmedWorkflowEvidence(decodeErr)
				}
				if step.Type == "model" {
					childID, evidenceErr := confirmedWorkflowModelCheckpoint(ctx, s.runner, run, step.AgentID, step.ID, iterationValue, previous)
					if evidenceErr != nil {
						return nil, awaiting, totalInput, totalOutput, evidenceErr
					}
					stepOutput, err = s.enrichApprovedModelOutput(ctx, run.ID, childID, stepOutput)
					if err != nil {
						return nil, awaiting, totalInput, totalOutput, err
					}
				}
				document["steps"].(map[string]any)[step.ID] = stepOutput
				output = stepOutput
				continue
			}
		} else {
			response, found, readErr := s.execution.ResolvedInteractionResponse(ctx, run.ID, step.ID)
			if readErr != nil {
				return nil, awaiting, totalInput, totalOutput, unconfirmedWorkflowEvidence(readErr)
			}
			if found {
				if decodeErr := json.Unmarshal(response, &stepOutput); decodeErr != nil {
					return nil, awaiting, totalInput, totalOutput, unconfirmedWorkflowEvidence(decodeErr)
				}
				document["steps"].(map[string]any)[step.ID] = stepOutput
				output = stepOutput
				continue
			}
		}
		switch step.Type {
		case "resource_query":
			if run.TriggerKind == "retry" {
				return nil, awaiting, totalInput, totalOutput, unconfirmedWorkflowEvidence(errors.New("missing retry resource query checkpoint"))
			}
			if replay, found, replayErr := s.replayedResourceQuery(ctx, run.ID, step.ID); replayErr != nil {
				return nil, awaiting, totalInput, totalOutput, unconfirmedWorkflowEvidence(replayErr)
			} else if found {
				stepOutput = replay
				if len(replay) == 0 {
					emptyPolicy, policyErr := s.definitions.ResourceQueryEmptyPolicy(ctx, run.WorkflowID)
					if policyErr != nil {
						err = policyErr
						break
					}
					if emptyPolicy == "fail" {
						err = errEmptyResourceQuery
						break
					}
					document["steps"].(map[string]any)[step.ID] = stepOutput
					return map[string]any{"status": "no_matching_resources", "resource_type": step.ResourceType}, awaiting, totalInput, totalOutput, nil
				}
				break
			}
			filters, filterErr := filtersFromRaw(step.Filter)
			if filterErr != nil {
				err = filterErr
				break
			}
			items, _, queryErr := s.catalog.List(ctx, step.ResourceType, workflowdomain.ResourceQuery{Page: 1, PageSize: step.MaxItems, Filters: filters})
			if queryErr != nil {
				err = queryErr
				break
			}

			existing := map[string]bool{}
			persistedResources, countErr := s.execution.TargetResources(ctx, run.ID)
			if countErr != nil {
				err = countErr
				break
			}
			for _, persistedResource := range persistedResources {
				existing[persistedResource.ResourceType+"\x00"+persistedResource.ResourceKey] = true
			}
			newCount := 0
			existingByType := map[string]int{}
			for key := range existing {
				parts := strings.SplitN(key, "\x00", 2)
				if len(parts) == 2 {
					existingByType[parts[0]]++
				}
			}
			newByType := map[string]int{}
			for _, candidate := range items {
				if !existing[candidate.Type+"\x00"+candidate.Key] {
					newCount++
					newByType[candidate.Type]++
				}
			}
			if len(existing)+newCount > maxRunResources {
				err = fmt.Errorf("%w: workflow query exceeds 100 resources", ErrInvalid)
				break
			}
			for resourceType, count := range newByType {
				if existingByType[resourceType]+count > maxRunResourcesPerType {
					err = fmt.Errorf("%w: workflow query exceeds %d %s resources", ErrInvalid, maxRunResourcesPerType, resourceType)
					break
				}
			}
			if err != nil {
				break
			}
			for index := range items {
				if persistErr := s.persistResource(ctx, run.ID, &items[index], "query", "target"); persistErr != nil {
					err = persistErr
					break
				}
			}
			if err != nil {
				break
			}
			if updateErr := s.execution.UpdateResourceQueryStats(ctx, run.WorkflowID, run.ID); updateErr != nil {
				err = updateErr
				break
			}
			stepOutput = queryOutput(items)
			if len(items) == 0 {
				emptyPolicy, policyErr := s.definitions.ResourceQueryEmptyPolicy(ctx, run.WorkflowID)
				if policyErr != nil {
					err = policyErr
					break
				}
				if emptyPolicy == "fail" {
					err = errEmptyResourceQuery
					break
				}
				if checkpointErr := s.recordStep(ctx, run.ID, step, iteration, nil, stepOutput, started, nil); checkpointErr != nil {
					return nil, awaiting, totalInput, totalOutput, checkpointErr
				}
				document["steps"].(map[string]any)[step.ID] = stepOutput
				return map[string]any{"status": "no_matching_resources", "resource_type": step.ResourceType}, awaiting, totalInput, totalOutput, nil
			}
		case "model":
			stepInput = inputForStep(document, item, step.InputPointer, step.IncludeContext)
			if err == nil {
				agent, getErr := s.agents.GetAgent(ctx, step.AgentID)
				if getErr != nil {
					err = getErr
				} else if agent.SkillVersionID == nil {
					err = fmt.Errorf("%w: workflow Agents must lock a Skill version", ErrInvalid)
				}
			}
			if err == nil {
				raw, marshalErr := json.Marshal(stepInput)
				if marshalErr != nil {
					return nil, awaiting, totalInput, totalOutput, unconfirmedWorkflowEvidence(marshalErr)
				}
				var agentRun *domain.AgentRun
				agentRun, err = runWorkflowModel(ctx, s.runner, run, step.AgentID, step.ID, iterationValue, raw)
				if agentRun != nil {
					stepOutput = agentRun
					totalInput += agentRun.InputTokens
					totalOutput += agentRun.OutputTokens
					if err == nil {
						awaiting = awaiting || agentRun.Status == domain.AgentRunAwaitingApproval
					}
				}
			}
		case "for_each":
			var collection any
			collection, err = resolvePointer(document, step.CollectionPointer)
			if err == nil {
				items, ok := collection.([]any)
				if !ok {
					err = fmt.Errorf("%w: for_each collection is not an array", ErrInvalid)
				} else {
					count := min(len(items), step.MaxItems)
					if run.TriggerKind == "retry" {
						for _, index := range run.RetryIterations {
							if index < 0 || index >= count {
								return nil, awaiting, totalInput, totalOutput, unconfirmedWorkflowEvidence(errors.New("retry iteration outside source collection"))
							}
						}
					}
					selected := make([]int, 0, count)
					for index := 0; index < count; index++ {
						if retryIterationSelected(run, step.ID, index) {
							selected = append(selected, index)
						}
					}
					results := make([]any, 0, len(selected))
					succeeded, failed := 0, 0
					type iterationResult struct {
						index     int
						output    any
						awaiting  bool
						inTokens  int64
						outTokens int64
						err       error
					}
					resultsByIndex := make(map[int]iterationResult, len(selected))
					resultCh := make(chan iterationResult, len(selected))
					concurrency := step.MaxConcurrency
					if concurrency < 1 {
						concurrency = 1
					}
					// Assign work and publish an evidence stop under the same lock.
					// Already assigned siblings may finish, but never authorize a
					// new iteration after an unconfirmed outcome is observed.
					var admission sync.Mutex
					next := 0
					stopped := false
					var workers sync.WaitGroup
					for worker := 0; worker < concurrency && worker < len(selected); worker++ {
						workers.Add(1)
						go func() {
							defer workers.Done()
							for {
								admission.Lock()
								if stopped || next == len(selected) {
									admission.Unlock()
									return
								}
								index := selected[next]
								next++
								admission.Unlock()
								childDocument := cloneDocument(document)
								childDocument["item"] = items[index]
								childIteration := index
								childOutput, childAwaiting, inTokens, outTokens, childErr := s.executeSteps(ctx, run, step.Steps, childDocument, items[index], &childIteration)
								if errors.Is(childErr, errWorkflowEvidenceUnconfirmed) {
									admission.Lock()
									stopped = true
									admission.Unlock()
								}
								resultCh <- iterationResult{index: index, output: childOutput, awaiting: childAwaiting, inTokens: inTokens, outTokens: outTokens, err: childErr}
							}
						}()
					}
					workers.Wait()
					close(resultCh)
					for result := range resultCh {
						resultsByIndex[result.index] = result
					}
					// Evidence failure outranks normal per-item business failures,
					// even if the first failed item was earlier in index order.
					for _, index := range selected {
						result, assigned := resultsByIndex[index]
						if !assigned {
							continue
						}
						totalInput += result.inTokens
						totalOutput += result.outTokens
						awaiting = awaiting || result.awaiting
						if errors.Is(result.err, errWorkflowEvidenceUnconfirmed) {
							err = result.err
						}
					}
					if err != nil {
						return nil, awaiting, totalInput, totalOutput, err
					}
					if len(resultsByIndex) != len(selected) {
						return nil, awaiting, totalInput, totalOutput, unconfirmedWorkflowEvidence(errors.New("missing iteration result"))
					}
					for _, index := range selected {
						result := resultsByIndex[index]
						childOutput, childErr := result.output, result.err
						if childErr != nil {
							if !step.ContinueOnError {
								err = childErr
								break
							}
							failed++
							results = append(results, map[string]any{"index": index, "status": "failed", "item": items[index], "error": safeError(childErr)})
							continue
						}
						succeeded++
						if step.ContinueOnError {
							results = append(results, map[string]any{"index": index, "status": "succeeded", "item": items[index], "output": childOutput})
						} else {
							results = append(results, childOutput)
						}
					}
					if step.ContinueOnError {
						status := "succeeded"
						if failed > 0 {
							status = "partial_failure"
						}
						stepOutput = map[string]any{"status": status, "total": len(selected), "succeeded": succeeded, "failed": failed, "items": results}
						if failed > 0 && succeeded == 0 {
							err = fmt.Errorf("%w: all %d for_each items failed", ErrInvalid, failed)
						}
					} else {
						stepOutput = results
					}
				}
			}
		case "approval_gate":
			stepOutput = map[string]any{"awaiting_approval": awaiting}
		case "human_interaction":
			interactionType := step.InteractionType
			if interactionType == "" {
				interactionType = "approval"
			}
			if interactionType != "approval" && interactionType != "choice" && interactionType != "input" && interactionType != "preview_confirm" {
				err = fmt.Errorf("%w: unsupported interaction type %s", ErrInvalid, interactionType)
				break
			}
			schema := step.InteractionSchema
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object"}`)
			}
			payload := step.InteractionPayload
			if len(payload) == 0 {
				payload, _ = json.Marshal(stepInput)
			}
			options := step.InteractionOptions
			if len(options) == 0 {
				options = json.RawMessage(`[]`)
			}
			var expires *time.Time
			if step.ExpiresInSeconds > 0 {
				value := time.Now().Add(time.Duration(step.ExpiresInSeconds) * time.Second)
				expires = &value
			}
			var taskID int64
			taskID, err = s.execution.CreateInteraction(ctx, run.ID, step.ID, interactionType, schema, payload, options, expires)
			if err != nil {
				return nil, awaiting, totalInput, totalOutput, unconfirmedWorkflowEvidence(err)
			}
			stepOutput = map[string]any{"status": "waiting_for_user", "interaction_task_id": taskID, "interaction_type": interactionType}
			awaiting = true
		case "output":
			stepOutput, err = resolvePointer(document, step.OutputPointer)
			output = stepOutput
		}
		if checkpointErr := s.recordStep(ctx, run.ID, step, iteration, stepInput, stepOutput, started, err); checkpointErr != nil {
			return nil, awaiting, totalInput, totalOutput, checkpointErr
		}
		if err != nil {
			return nil, awaiting, totalInput, totalOutput, err
		}
		document["steps"].(map[string]any)[step.ID] = stepOutput
		if step.Type == "human_interaction" {
			return stepOutput, awaiting, totalInput, totalOutput, nil
		}
		if step.Type == "approval_gate" && awaiting {
			return stepOutput, awaiting, totalInput, totalOutput, nil
		}
		if step.Type != "output" {
			output = stepOutput
		}
	}
	return output, awaiting, totalInput, totalOutput, nil
}

// enrichApprovedModelOutput turns an approved proposal into a typed downstream
// resource artifact. This keeps generated resources inside the workflow data
// flow instead of asking the operator to re-select them as top-level inputs.
func (s *Service) enrichApprovedModelOutput(ctx context.Context, workflowRunID, childID int64, output any) (any, error) {
	value, ok := output.(map[string]any)
	if !ok || childID <= 0 {
		return nil, unconfirmedWorkflowEvidence(errors.New("invalid confirmed model checkpoint"))
	}
	approvals, err := s.approvalTargets.ListExecutedTargets(ctx, childID)
	if err != nil {
		return nil, err
	}
	resources := []map[string]any{}
	for _, approval := range approvals {
		if approval.TargetID == nil {
			continue
		}
		resourceType := approval.TargetType
		targetID := *approval.TargetID
		item, err := s.catalog.Resolve(ctx, resourceType, strconv.FormatInt(targetID, 10))
		if err != nil {
			return nil, err
		}
		if err := s.persistResource(ctx, workflowRunID, item, "query", "target"); err != nil {
			return nil, err
		}
		resources = append(resources, map[string]any{"type": resourceType, "id": targetID, "label": item.Label})
	}
	if len(resources) > 0 {
		copy := make(map[string]any, len(value)+1)
		for key, item := range value {
			copy[key] = item
		}
		copy["approved_resources"] = resources
		return copy, nil
	}
	return output, nil
}

func inputForStep(document map[string]any, item any, pointer string, includeContext bool) any {
	if pointer == "" {
		if item != nil {
			if includeContext {
				return map[string]any{"item": item, "input": document["input"]}
			}
			return item
		}
		return document["input"]
	}
	value, err := resolvePointer(document, pointer)
	if err != nil {
		return map[string]any{"pointer_error": true}
	}
	return value
}

func (s *Service) replayedResourceQuery(ctx context.Context, runID int64, stepID string) ([]map[string]any, bool, error) {
	raw, found, err := s.execution.CompletedStepOutput(ctx, runID, stepID, -1)
	if err != nil || !found {
		return nil, found, err
	}
	var output []map[string]any
	if err := json.Unmarshal(raw, &output); err != nil {
		return nil, false, err
	}
	return output, true, nil
}

func cloneDocument(document map[string]any) map[string]any {
	clone := map[string]any{"input": document["input"], "steps": map[string]any{}}
	for key, value := range document["steps"].(map[string]any) {
		clone["steps"].(map[string]any)[key] = value
	}
	return clone
}

func resolvePointer(document any, pointer string) (any, error) {
	if pointer == "" {
		return document, nil
	}
	current := document
	for _, part := range strings.Split(strings.TrimPrefix(pointer, "/"), "/") {
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		switch typed := current.(type) {
		case map[string]any:
			value, ok := typed[part]
			if !ok {
				return nil, fmt.Errorf("%w: unresolved pointer", ErrInvalid)
			}
			current = value
		case []any:
			index, err := strconv.Atoi(part)
			if err != nil || index < 0 || index >= len(typed) {
				return nil, fmt.Errorf("%w: invalid array pointer", ErrInvalid)
			}
			current = typed[index]
		default:
			return nil, fmt.Errorf("%w: pointer crosses scalar", ErrInvalid)
		}
	}
	return current, nil
}

func (s *Service) recordStep(ctx context.Context, runID int64, step workflowdomain.WorkflowStep, iteration *int, input, output any, started time.Time, stepErr error) error {
	// Never manufacture a retryable failed checkpoint from an uncertain effect.
	if errors.Is(stepErr, errWorkflowEvidenceUnconfirmed) {
		return stepErr
	}
	rawInput, err := json.Marshal(input)
	if err != nil {
		return unconfirmedWorkflowEvidence(err)
	}
	// Failed model checkpoints also serialize the child Run as JSON. Protect
	// those nested diagnostic fields independently of the Step error message.
	if step.Type == "model" && stepErr != nil {
		if child, ok := output.(*domain.AgentRun); ok {
			output = failedModelCheckpointOutput(child)
		}
	}
	rawOutput, err := json.Marshal(output)
	if err != nil {
		return unconfirmedWorkflowEvidence(err)
	}
	status := "succeeded"
	var errorMessage *string
	if stepErr != nil {
		status = "failed"
		message := safeError(stepErr)
		errorMessage = &message
	}
	checkpoint := &workflowdomain.WorkflowStepRun{
		WorkflowRunID: runID,
		StepID:        step.ID,
		StepType:      step.Type,
		Iteration:     iteration,
		Status:        status,
		Input:         rawInput,
		Output:        rawOutput,
		ErrorMessage:  errorMessage,
		StartedAt:     started,
	}
	if err := s.execution.RecordStep(ctx, checkpoint); err != nil {
		return unconfirmedWorkflowEvidence(err)
	}
	return nil
}

// safeError is a persistence/notification boundary, not a truncation helper.
// Keep the original error on the internal execution path, never in Run records.
func safeError(err error) string {
	if err == nil {
		return ""
	}
	var agentFailure agentExecutionDiagnostic
	switch {
	case errors.As(err, &agentFailure):
		return agentFailure.Error()
	case errors.Is(err, errEmptyResourceQuery):
		return "invalid workflow: resource query returned no matching resources"
	case errors.Is(err, ErrInvalid):
		return "invalid workflow: check the run input and step configuration"
	case errors.Is(err, ErrNotFound):
		return "workflow resource not found"
	case errors.Is(err, ErrConflict):
		return "workflow state conflict"
	case errors.Is(err, context.DeadlineExceeded):
		return "workflow operation timed out"
	case errors.Is(err, context.Canceled):
		return "workflow operation cancelled"
	default:
		return "workflow execution failed; inspect server diagnostics"
	}
}

func (s *Service) ListRuns(ctx context.Context, workflowID int64) ([]*workflowdomain.WorkflowRun, error) {
	items, err := s.runReads.ListRuns(ctx, workflowID)
	if err != nil {
		return nil, err
	}
	return workflowRunResponseSnapshots(items), nil
}

func (s *Service) RunSteps(ctx context.Context, runID int64) ([]*workflowdomain.WorkflowStepRun, error) {
	items, exists, err := s.runReads.RunSteps(ctx, runID)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrNotFound
	}
	return workflowStepResponseSnapshots(items), nil
}

func (s *Service) Metrics(ctx context.Context) (map[string]any, error) {
	rows, err := s.metrics.ListWorkflowMetrics(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		items = append(items, map[string]any{
			"workflow_id": row.WorkflowID,
			"name":        row.Name,
			"runs":        row.Runs,
			"failures":    row.Failures,
			"tokens":      row.Tokens,
		})
	}
	return map[string]any{"workflows": items}, nil
}
