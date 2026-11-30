package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/rushairer/blog-backend/internal/provider"
	workflowdomain "github.com/rushairer/blog-backend/internal/workflow/domain"
)

// Persisted strings are not typed errors. Accept only exact local messages,
// or an exact Agent diagnostic reconstructed from a canonical int64 identity
// and a known fixed Provider message. Never accept arbitrary suffixes.
func storedWorkflowDiagnostic(message string) string {
	for _, cause := range []error{
		errEmptyResourceQuery, ErrInvalid, ErrNotFound, ErrConflict,
		context.DeadlineExceeded, context.Canceled,
	} {
		if message == safeError(cause) {
			return message
		}
	}
	if message == "cancelled by administrator" {
		return message
	}
	if tail, ok := strings.CutPrefix(message, "Agent run "); ok {
		idText, tail, ok := strings.Cut(tail, " ")
		id, err := strconv.ParseInt(idText, 10, 64)
		if ok && err == nil && id > 0 && strconv.FormatInt(id, 10) == idText {
			status, summary, ok := strings.Cut(tail, ": ")
			if ok && (status == "failed" || status == "cancelled") {
				if summary == "Inspect this Agent run's error details for the underlying cause." {
					return message
				}
				for _, code := range []string{
					"provider_stream_incomplete",
					"provider_stream_invalid",
					"provider_stream_failed",
					"provider_response_incomplete",
					"provider_response_invalid",
					"provider_response_rejected",
					"provider_dispatch_audit_start_unconfirmed",
					"provider_dispatch_audit_finish_unconfirmed",
					"provider_dispatch_audit_decode_unconfirmed",
					"provider_stream_disabled",
					"provider_stream_rejected",
					"provider_tool_name_invalid",
					"provider_request_invalid",
					"provider_auth_rejected",
					"provider_endpoint_unavailable",
					"provider_rate_limited",
					"provider_unavailable",
					"provider_timeout",
					"provider_request_cancelled",
					"provider_request_failed",
				} {
					if fixed := provider.TextFailureMessage(code); fixed != "" && summary == fixed {
						return message
					}
				}
			}
		}
	}
	return safeError(errors.New("unclassified stored workflow diagnostic"))
}

func workflowRunResponseSnapshots(runs []*workflowdomain.WorkflowRun) []*workflowdomain.WorkflowRun {
	result := slices.Clone(runs)
	for i, run := range result {
		if run == nil || (run.ErrorCode == nil && run.ErrorMessage == nil) {
			continue
		}
		snapshot := *run
		if run.ErrorCode != nil {
			code := "workflow_failed"
			if run.Status == "cancelled" {
				code = "cancelled"
			}
			snapshot.ErrorCode = &code
		}
		if run.ErrorMessage != nil {
			message := storedWorkflowDiagnostic(*run.ErrorMessage)
			snapshot.ErrorMessage = &message
		}
		result[i] = &snapshot
	}
	return result
}

func workflowStepResponseSnapshots(steps []*workflowdomain.WorkflowStepRun) []*workflowdomain.WorkflowStepRun {
	result := slices.Clone(steps)
	for i, step := range result {
		if step == nil {
			continue
		}
		snapshot := *step
		if step.ErrorMessage != nil {
			message := storedWorkflowDiagnostic(*step.ErrorMessage)
			snapshot.ErrorMessage = &message
		}
		switch step.StepType {
		case "model":
			snapshot.Output = storedModelStepOutput(step.Output)
		case "for_each":
			snapshot.Output = storedForEachStepOutput(step.Output)
		}
		result[i] = &snapshot
	}
	return result
}

// Only project the diagnostic fields in a model checkpoint's known root
// object. RawMessage preserves exact integer IDs and arbitrary business fields
// without coercing numbers through float64 or dropping unknown properties.
func storedModelStepOutput(raw json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return raw
	}
	_, hasCode := fields["error_code"]
	_, hasMessage := fields["error_message"]
	if !hasCode && !hasMessage {
		return raw
	}
	var code, status string
	_ = json.Unmarshal(fields["error_code"], &code)
	_ = json.Unmarshal(fields["status"], &status)
	message := provider.TextFailureMessage(code)
	if message == "" {
		code = "agent_run_failed"
		if status == "cancelled" {
			code = "cancelled"
		}
		message = "Inspect this Agent run's error details for the underlying cause."
	}
	if hasCode && string(fields["error_code"]) != "null" {
		fields["error_code"], _ = json.Marshal(code)
	}
	if hasMessage && string(fields["error_message"]) != "null" {
		fields["error_message"], _ = json.Marshal(message)
	}
	updated, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return updated
}

// ForEach continue-on-error uses an explicit aggregate/items envelope. Only
// redact the wrapper's failed-item diagnostic, not its input or output data.
func storedForEachStepOutput(raw json.RawMessage) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return raw
	}
	var status string
	_ = json.Unmarshal(fields["status"], &status)
	if status != "partial_failure" {
		return raw
	}
	var items []json.RawMessage
	if json.Unmarshal(fields["items"], &items) != nil {
		return raw
	}
	changed := false
	for i, item := range items {
		var wrapper map[string]json.RawMessage
		if json.Unmarshal(item, &wrapper) != nil || wrapper == nil {
			continue
		}
		var status string
		_ = json.Unmarshal(wrapper["status"], &status)
		diagnostic, exists := wrapper["error"]
		if status != "failed" || !exists {
			continue
		}
		var message string
		_ = json.Unmarshal(diagnostic, &message)
		wrapper["error"], _ = json.Marshal(storedWorkflowDiagnostic(message))
		items[i], _ = json.Marshal(wrapper)
		changed = true
	}
	if !changed {
		return raw
	}
	fields["items"], _ = json.Marshal(items)
	updated, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return updated
}
