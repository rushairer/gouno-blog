package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rushairer/blog-backend/internal/agent/domain"
	workflowdomain "github.com/rushairer/blog-backend/internal/workflow/domain"
)

func TestAgentExecutionFailureReportsSafeCauseNotInvalidWorkflow(t *testing.T) {
	for _, test := range []struct {
		code string
		want string
	}{
		{"provider_tool_name_invalid", "Provider rejected a tool name"},
		{"provider_auth_rejected", "HTTP 401/403"},
		{"provider_timeout", "timed out"},
		{"provider_rate_limited", "HTTP 429"},
		{"provider_stream_rejected", "already sent stream=true"},
		{"agent_run_failed", "Inspect this Agent run's error details"},
		{"untrusted bearer secret", "Inspect this Agent run's error details"},
	} {
		t.Run(test.code, func(t *testing.T) {
			raw := `secret prompt, bearer token, https://private.example/`
			run := &domain.AgentRun{ID: 73, Status: domain.AgentRunFailed, ErrorCode: &test.code, ErrorMessage: &raw}
			err := agentRunExecutionError(run)
			message := safeError(err)
			if !strings.Contains(message, "Agent run 73 failed") || !strings.Contains(message, test.want) || errors.Is(err, ErrInvalid) {
				t.Fatalf("misleading execution diagnostic: %v", err)
			}
			for _, forbidden := range []string{"invalid workflow", "secret", "bearer", "private.example", "Stream must be set to true"} {
				if strings.Contains(message, forbidden) {
					t.Fatalf("diagnostic contains %q: %s", forbidden, message)
				}
			}
			store := &failureStepStore{failure: err}
			service := &Service{execution: &ExecutionCoordinator{store: store}}
			service.recordStep(context.Background(), 58, workflowdomain.WorkflowStep{ID: "write_article", Type: "model"}, nil, nil, nil, time.Now(), err)
			if store.step == nil || store.step.Status != "failed" || store.step.ErrorMessage == nil || *store.step.ErrorMessage != message {
				t.Fatalf("step diagnostic differs from run diagnostic: %#v", store.step)
			}
			// A failed claim is not an execution failure owned by this worker.
			service.Execute(context.Background(), 58)
			if store.runCode != "" || store.runMessage != "" {
				t.Fatalf("unconfirmed claim wrote a run diagnostic: %q / %q", store.runCode, store.runMessage)
			}
			// Exercise failure finalization separately, after execution ownership
			// has been established by the caller.
			if finishErr := service.finishExecution(context.Background(), 58, workflowExecutionOutcome{inputTokens: 7, outputTokens: 11}, err); !errors.Is(finishErr, err) {
				t.Fatalf("finalization lost the execution error: %v", finishErr)
			}
			if store.runCode != "workflow_failed" || store.runMessage != message {
				t.Fatalf("run diagnostic differs from step diagnostic: %q / %q", store.runCode, store.runMessage)
			}
			if store.inputTokens != 7 || store.outputTokens != 11 {
				t.Fatalf("failure usage=%d/%d want=7/11", store.inputTokens, store.outputTokens)
			}
		})
	}
}

func TestCancelledAndLegacyAgentFailuresRemainActionable(t *testing.T) {
	for _, status := range []domain.AgentRunStatus{domain.AgentRunFailed, domain.AgentRunCancelled} {
		err := agentRunExecutionError(&domain.AgentRun{ID: 73, Status: status})
		if errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), string(status)) || !strings.Contains(err.Error(), "Inspect this Agent run") {
			t.Fatalf("incorrect legacy diagnostic: %v", err)
		}
	}
}

type failureStepStore struct {
	ExecutionStore
	step         *workflowdomain.WorkflowStepRun
	failure      error
	runCode      string
	runMessage   string
	inputTokens  int64
	outputTokens int64
}

func (store *failureStepStore) RecordStep(_ context.Context, step *workflowdomain.WorkflowStepRun) error {
	store.step = step
	return nil
}

func (store *failureStepStore) ClaimRun(context.Context, int64) (*workflowdomain.WorkflowRun, error) {
	return nil, store.failure
}

func (store *failureStepStore) FailRun(_ context.Context, _ int64, code, message string, inputTokens, outputTokens int64) (bool, error) {
	store.runCode, store.runMessage = code, message
	store.inputTokens, store.outputTokens = inputTokens, outputTokens
	return true, nil
}

func (store *failureStepStore) FailureNotificationTarget(context.Context, int64) (*int64, string, int64, error) {
	return nil, "", 0, nil
}

func TestAgentRunOutcomeRequiresConfirmedCompletion(t *testing.T) {
	for _, status := range []domain.AgentRunStatus{
		domain.AgentRunQueued, domain.AgentRunRunning, domain.AgentRunFailed,
		domain.AgentRunCancelled, domain.AgentRunSucceeded, domain.AgentRunAwaitingApproval,
	} {
		err := agentRunOutcomeError(&domain.AgentRun{ID: 73, Status: status})
		wantSuccess := status == domain.AgentRunSucceeded || status == domain.AgentRunAwaitingApproval
		if (err == nil) != wantSuccess {
			t.Fatalf("status %s: err=%v", status, err)
		}
		wantUnconfirmed := status == domain.AgentRunQueued || status == domain.AgentRunRunning
		if errors.Is(err, errWorkflowEvidenceUnconfirmed) != wantUnconfirmed {
			t.Fatalf("status %s: unexpected evidence classification: %v", status, err)
		}
	}
}

// A database/provider error may be wrapped in a domain sentinel. Neither its
// raw text nor a spoofed Agent diagnostic is suitable for persisted messages.
func TestWorkflowFailureDiagnosticRedactsUntrustedCauses(t *testing.T) {
	const marker = "private database path /srv/private.sql bearer fixture-secret"
	raw := errors.New(marker)
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"storage", raw, "workflow execution failed; inspect server diagnostics"},
		{"wrapped invalid", fmt.Errorf("%w: %v", ErrInvalid, raw), "invalid workflow: check the run input and step configuration"},
		{"spoofed agent", fmt.Errorf("Agent run 73 failed: %w", raw), "workflow execution failed; inspect server diagnostics"},
		{"timeout", fmt.Errorf("%w: %v", context.DeadlineExceeded, raw), "workflow operation timed out"},
		{"empty query", errEmptyResourceQuery, "invalid workflow: resource query returned no matching resources"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := safeError(tc.err); got != tc.want || strings.Contains(got, marker) {
				t.Fatalf("unsafe diagnostic: %q", got)
			}
			store := &failureStepStore{}
			service := &Service{execution: &ExecutionCoordinator{store: store}}
			if err := service.recordStep(context.Background(), 58, workflowdomain.WorkflowStep{ID: "query", Type: "resource_query"}, nil, nil, nil, time.Now(), tc.err); err != nil {
				t.Fatal(err)
			}
			if store.step == nil || store.step.ErrorMessage == nil || *store.step.ErrorMessage != tc.want {
				t.Fatalf("unexpected persisted step diagnostic: %#v", store.step)
			}
			if err := service.finishExecution(context.Background(), 58, workflowExecutionOutcome{}, tc.err); !errors.Is(err, tc.err) {
				t.Fatalf("original execution error was lost: %v", err)
			}
			if store.runMessage != tc.want {
				t.Fatalf("unsafe persisted run diagnostic: %q", store.runMessage)
			}
		})
	}
}

// A redacted Step error alone is insufficient: its JSON output also contains
// the observed child Run, which can originate from an older worker.
func TestFailedModelCheckpointRedactsNestedAgentDiagnostics(t *testing.T) {
	const marker = "private-provider-fixture"
	raw := marker + ": raw storage or upstream response"
	known := "provider_timeout"
	for _, tc := range []struct {
		name   string
		status domain.AgentRunStatus
		code   *string
		want   string
	}{
		{"typed provider", domain.AgentRunFailed, &known, known},
		{"untrusted code", domain.AgentRunFailed, &raw, "agent_run_failed"},
		{"legacy missing code", domain.AgentRunFailed, nil, "agent_run_failed"},
		{"cancelled", domain.AgentRunCancelled, &raw, "cancelled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parentID, versionID := int64(58), int64(21)
			child := &domain.AgentRun{
				ID: 9007199254740993, AgentID: 9, Status: tc.status,
				WorkflowRunID: &parentID, WorkflowVersionID: &versionID,
				InputTokens: 7, OutputTokens: 11, ErrorCode: tc.code, ErrorMessage: &raw,
			}
			store := &failureStepStore{}
			service := &Service{execution: &ExecutionCoordinator{store: store}}
			executionErr := agentRunExecutionError(child)
			if err := service.recordStep(context.Background(), parentID, workflowdomain.WorkflowStep{ID: "model", Type: "model"}, nil, nil, child, time.Now(), executionErr); err != nil {
				t.Fatal(err)
			}
			if store.step == nil || store.step.Status != "failed" || store.step.ErrorMessage == nil || *store.step.ErrorMessage != safeError(executionErr) {
				t.Fatalf("failed checkpoint evidence changed: %#v", store.step)
			}
			if strings.Contains(string(store.step.Output), marker) {
				t.Fatalf("raw nested diagnostic persisted: %s", store.step.Output)
			}
			var snapshot domain.AgentRun
			if err := json.Unmarshal(store.step.Output, &snapshot); err != nil {
				t.Fatal(err)
			}
			if snapshot.ID != child.ID || snapshot.AgentID != child.AgentID || snapshot.Status != child.Status ||
				snapshot.WorkflowRunID == nil || *snapshot.WorkflowRunID != parentID ||
				snapshot.WorkflowVersionID == nil || *snapshot.WorkflowVersionID != versionID ||
				snapshot.InputTokens != 7 || snapshot.OutputTokens != 11 ||
				snapshot.ErrorCode == nil || *snapshot.ErrorCode != tc.want || snapshot.ErrorMessage == nil || *snapshot.ErrorMessage == "" {
				t.Fatalf("incorrect checkpoint snapshot: %#v", snapshot)
			}
			if child.ErrorCode != tc.code || child.ErrorMessage != &raw {
				t.Fatal("source Agent evidence was mutated")
			}
		})
	}
}

func TestSuccessfulModelCheckpointPreservesOutput(t *testing.T) {
	child := &domain.AgentRun{ID: 73, Status: domain.AgentRunSucceeded, OutputSummary: "generated content", InputTokens: 7}
	want, err := json.Marshal(child)
	if err != nil {
		t.Fatal(err)
	}
	store := &failureStepStore{}
	service := &Service{execution: &ExecutionCoordinator{store: store}}
	if err := service.recordStep(context.Background(), 58, workflowdomain.WorkflowStep{ID: "model", Type: "model"}, nil, nil, child, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if store.step == nil || store.step.Status != "succeeded" || string(store.step.Output) != string(want) {
		t.Fatalf("successful checkpoint contract changed: %#v", store.step)
	}
}
