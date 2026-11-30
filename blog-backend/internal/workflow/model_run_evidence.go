package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	agentservice "github.com/rushairer/blog-backend/internal/agent"
	"github.com/rushairer/blog-backend/internal/agent/domain"
	workflowdomain "github.com/rushairer/blog-backend/internal/workflow/domain"
)

// workflowModelRunner is the narrow child-run admission and observation port.
type workflowModelRunner interface {
	QueueWorkflow(context.Context, int64, *int64, json.RawMessage, int64, int64, string, int) (*domain.AgentRun, error)
	Execute(context.Context, int64)
	ExecutePreview(context.Context, int64)
	GetRun(context.Context, int64) (*domain.AgentRun, error)
}

func matchesWorkflowModelCoordinate(run *domain.AgentRun, parent *workflowdomain.WorkflowRun, agentID int64, stepID string, iteration int) bool {
	return matchesWorkflowModel(run, parent, agentID) && run.WorkflowStepID != nil && *run.WorkflowStepID == stepID && run.WorkflowIteration != nil && *run.WorkflowIteration == iteration
}

func matchesWorkflowModel(run *domain.AgentRun, parent *workflowdomain.WorkflowRun, agentID int64) bool {
	return run != nil && run.ID > 0 && run.AgentID == agentID &&
		run.WorkflowRunID != nil && *run.WorkflowRunID == parent.ID &&
		run.WorkflowVersionID != nil && *run.WorkflowVersionID == parent.WorkflowVersionID
}

// A definitive admission rejection is not an uncertain insert. Keep the
// existing partial-batch behavior for known validation, budget and uniqueness
// rejections; unknown persistence/transport errors may follow a committed row.
func definitiveModelAdmissionRejection(err error) bool {
	return errors.Is(err, agentservice.ErrInvalid) || errors.Is(err, agentservice.ErrNotFound) ||
		errors.Is(err, agentservice.ErrRunLimit) || errors.Is(err, agentservice.ErrTokenBudget) ||
		errors.Is(err, agentservice.ErrAlreadyRunning)
}

func runWorkflowModel(ctx context.Context, runner workflowModelRunner, parent *workflowdomain.WorkflowRun, agentID int64, stepID string, iteration int, input json.RawMessage) (*domain.AgentRun, error) {
	queued, err := runner.QueueWorkflow(ctx, agentID, parent.TriggeredByPrincipalID, input, parent.WorkflowVersionID, parent.ID, stepID, iteration)
	if err != nil {
		if definitiveModelAdmissionRejection(err) {
			return nil, err
		}
		return nil, unconfirmedWorkflowEvidence(err)
	}
	if !matchesWorkflowModelCoordinate(queued, parent, agentID, stepID, iteration) || queued.Status != domain.AgentRunQueued {
		return nil, unconfirmedWorkflowEvidence(fmt.Errorf("Agent admission identity not confirmed"))
	}
	runID := queued.ID
	if parent.DryRun {
		runner.ExecutePreview(ctx, runID)
	} else {
		runner.Execute(ctx, runID)
	}
	observed, err := runner.GetRun(ctx, runID)
	if err != nil {
		return nil, unconfirmedWorkflowEvidence(err)
	}
	if !matchesWorkflowModelCoordinate(observed, parent, agentID, stepID, iteration) || observed.ID != runID {
		return nil, unconfirmedWorkflowEvidence(fmt.Errorf("Agent outcome identity not confirmed"))
	}
	return observed, agentRunOutcomeError(observed)
}

// A cached model output is also used as authority for importing executed
// approval targets. Parse its identifiers as int64, not generic JSON floats,
// and verify the live child belongs to the same immutable parent and Agent.
// This read does not authorize any Provider replay.
func confirmedWorkflowModelCheckpoint(ctx context.Context, reader interface {
	GetRun(context.Context, int64) (*domain.AgentRun, error)
}, parent *workflowdomain.WorkflowRun, agentID int64, stepID string, iteration int, raw json.RawMessage) (int64, error) {
	var snapshot domain.AgentRun
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return 0, unconfirmedWorkflowEvidence(err)
	}
	if !matchesWorkflowModel(&snapshot, parent, agentID) ||
		(snapshot.Status != domain.AgentRunSucceeded && snapshot.Status != domain.AgentRunAwaitingApproval) {
		return 0, unconfirmedWorkflowEvidence(fmt.Errorf("model checkpoint identity or completion not confirmed"))
	}
	observed, err := reader.GetRun(ctx, snapshot.ID)
	if err != nil {
		return 0, unconfirmedWorkflowEvidence(err)
	}
	if !matchesWorkflowModelCoordinate(observed, parent, agentID, stepID, iteration) || observed.ID != snapshot.ID {
		return 0, unconfirmedWorkflowEvidence(fmt.Errorf("model checkpoint child identity not confirmed"))
	}
	return snapshot.ID, nil
}
