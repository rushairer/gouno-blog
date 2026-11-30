package workflow

import (
	"fmt"

	"github.com/rushairer/blog-backend/internal/agent/domain"
	"github.com/rushairer/blog-backend/internal/provider"
)

var errEmptyResourceQuery = fmt.Errorf("%w: resource query returned no matching resources", ErrInvalid)

// Only this locally constructed diagnostic can carry a detailed Agent failure
// into persisted Workflow messages. The raw child error is not copied here.
type agentExecutionDiagnostic string

func (e agentExecutionDiagnostic) Error() string { return string(e) }

func agentRunExecutionError(run *domain.AgentRun) error {
	message := "Inspect this Agent run's error details for the underlying cause."
	if run.ErrorCode != nil {
		if summary := provider.TextFailureMessage(*run.ErrorCode); summary != "" {
			message = summary
		}
	}
	status := domain.AgentRunFailed
	if run.Status == domain.AgentRunCancelled {
		status = domain.AgentRunCancelled
	}
	return agentExecutionDiagnostic(fmt.Sprintf("Agent run %d %s: %s", run.ID, status, message))
}

// failedModelCheckpointOutput preserves the child snapshot's identity and usage
// without copying legacy or mixed-version failure diagnostics into a new
// Workflow checkpoint. Never mutate the observed Agent Run or its source row.
func failedModelCheckpointOutput(run *domain.AgentRun) *domain.AgentRun {
	if run == nil || (run.Status != domain.AgentRunFailed && run.Status != domain.AgentRunCancelled) {
		return run
	}
	snapshot := *run
	code := "agent_run_failed"
	if run.Status == domain.AgentRunCancelled {
		code = "cancelled"
	}
	message := "Inspect this Agent run's error details for the underlying cause."
	if run.ErrorCode != nil {
		if summary := provider.TextFailureMessage(*run.ErrorCode); summary != "" {
			code, message = *run.ErrorCode, summary
		}
	}
	snapshot.ErrorCode, snapshot.ErrorMessage = &code, &message
	return &snapshot
}

// A returned worker is not evidence of a completed Agent run. In particular,
// a lost claim/finalization acknowledgement may leave a nonterminal row.
func agentRunOutcomeError(run *domain.AgentRun) error {
	if run == nil {
		return unconfirmedWorkflowEvidence(fmt.Errorf("missing Agent run outcome"))
	}
	switch run.Status {
	case domain.AgentRunSucceeded, domain.AgentRunAwaitingApproval:
		return nil
	case domain.AgentRunFailed, domain.AgentRunCancelled:
		return agentRunExecutionError(run)
	default:
		return unconfirmedWorkflowEvidence(fmt.Errorf("Agent run %d did not reach confirmed completion", run.ID))
	}
}
