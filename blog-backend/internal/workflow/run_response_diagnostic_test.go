package workflow

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	workflowdomain "github.com/rushairer/blog-backend/internal/workflow/domain"
)

type historicalWorkflowReadModel struct {
	RunReadModel
	runs  []*workflowdomain.WorkflowRun
	steps []*workflowdomain.WorkflowStepRun
}

func (m historicalWorkflowReadModel) ListRuns(context.Context, int64) ([]*workflowdomain.WorkflowRun, error) {
	return m.runs, nil
}

func (m historicalWorkflowReadModel) RunSteps(context.Context, int64) ([]*workflowdomain.WorkflowStepRun, bool, error) {
	return m.steps, true, nil
}

func TestWorkflowHistoryReadRedactsStoredDiagnostics(t *testing.T) {
	const private = "PRIVATE_FIXTURE_DATABASE_CAUSE"
	secret := private
	known := "Agent run 9007199254740993 failed: Provider request timed out."
	spoof := known + " " + private
	cancelled := "cancelled by administrator"
	modelOutput := json.RawMessage(`{"id":9007199254740993,"status":"failed","error_code":"provider_timeout","error_message":"PRIVATE_FIXTURE_DATABASE_CAUSE","input_tokens":9,"extra":{"error":"business data"}}`)
	batchOutput := json.RawMessage(`{"status":"partial_failure","total":2,"items":[{"index":0,"status":"failed","error":"PRIVATE_FIXTURE_DATABASE_CAUSE","item":{"error":"business input"}},{"index":1,"status":"succeeded","output":{"error":"business output","id":9007199254740993}}]}`)
	businessOutput := json.RawMessage(`{"error_message":"business message","id":9007199254740993}`)
	run := &workflowdomain.WorkflowRun{ID: 9007199254740993, Status: "failed", ErrorCode: &secret, ErrorMessage: &spoof, InputTokens: 17}
	cancelledRun := &workflowdomain.WorkflowRun{Status: "cancelled", ErrorCode: &secret, ErrorMessage: &cancelled}
	model := &workflowdomain.WorkflowStepRun{StepType: "model", Output: modelOutput, ErrorMessage: &known}
	batch := &workflowdomain.WorkflowStepRun{StepType: "for_each", Output: batchOutput, ErrorMessage: &secret}
	business := &workflowdomain.WorkflowStepRun{StepType: "output", Output: businessOutput}
	store := historicalWorkflowReadModel{
		runs:  []*workflowdomain.WorkflowRun{run, cancelledRun},
		steps: []*workflowdomain.WorkflowStepRun{model, batch, business},
	}
	svc := &Service{runReads: store}
	runs, err := svc.ListRuns(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := svc.RunSteps(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(struct {
		Runs  []*workflowdomain.WorkflowRun
		Steps []*workflowdomain.WorkflowStepRun
	}{runs, steps})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), private) {
		t.Fatalf("unsafe history response: %s", raw)
	}
	for _, expected := range []string{
		`"id":9007199254740993`, `"input_tokens":17`, `"error_code":"workflow_failed"`,
		`"error_code":"cancelled"`, cancelled, known, `"error_code":"provider_timeout"`,
		"workflow execution failed; inspect server diagnostics",
		"business data", "business input", "business output", "business message",
	} {
		if !strings.Contains(string(raw), expected) {
			t.Fatalf("missing %q in %s", expected, raw)
		}
	}
	if runs[0] == run || steps[0] == model || run.ErrorCode != &secret ||
		run.ErrorMessage != &spoof || batch.ErrorMessage != &secret ||
		!strings.Contains(string(model.Output), private) || !strings.Contains(string(batch.Output), private) ||
		string(steps[2].Output) != string(businessOutput) {
		t.Fatal("read projection mutated evidence or business output")
	}
}

func TestStoredWorkflowDiagnosticRejectsLookalikes(t *testing.T) {
	fallback := "workflow execution failed; inspect server diagnostics"
	for _, message := range []string{
		"Agent run 0 failed: Provider request timed out.",
		"Agent run 01 failed: Provider request timed out.",
		"Agent run 9223372036854775808 failed: Provider request timed out.",
		"Agent run 1 failed: Provider request timed out. private",
		"Agent run 1 succeeded: Provider request timed out.",
		"workflow state conflict: private",
	} {
		if got := storedWorkflowDiagnostic(message); got != fallback {
			t.Fatalf("accepted lookalike %q: %q", message, got)
		}
	}
	if workflowRunResponseSnapshots(nil) != nil || workflowStepResponseSnapshots(nil) != nil {
		t.Fatal("nil collection contract changed")
	}
	raw := json.RawMessage(`{"status":"succeeded","output_summary":"normal output"}`)
	if string(storedModelStepOutput(raw)) != string(raw) {
		t.Fatal("successful model output changed")
	}
}
