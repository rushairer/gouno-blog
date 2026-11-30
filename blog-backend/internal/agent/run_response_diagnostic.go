package agent

import (
	"context"
	"errors"
	"slices"

	"github.com/rushairer/blog-backend/internal/agent/domain"
	"github.com/rushairer/blog-backend/internal/provider"
	"github.com/rushairer/blog-backend/internal/tool"
)

// safeStoredDiagnostic recognizes only exact local messages. A persisted
// string is not a trusted error chain, even if it starts with a safe message.
func safeStoredDiagnostic(message string) string {
	for _, cause := range []error{
		tool.ErrUnauthorized, tool.ErrInvalidArgument, tool.ErrUnknownTool,
		ErrTokenBudget, ErrRunLimit, ErrDefaultWritingProviderRequired,
		ErrInvalid, ErrNotFound, ErrConflict, context.DeadlineExceeded, context.Canceled,
	} {
		if fixed := safeError(cause); message == fixed {
			return fixed
		}
	}
	return safeError(errors.New("unclassified stored diagnostic"))
}

// RunResponseSnapshot is the outward Run diagnostic boundary. Historical or
// mixed-version rows may still carry arbitrary errors. Do not change the
// underlying evidence, successful content, or the internal Runner read path.
func RunResponseSnapshot(run *domain.AgentRun) *domain.AgentRun {
	if run == nil || (run.ErrorCode == nil && run.ErrorMessage == nil) {
		return run
	}
	snapshot := *run
	code := "agent_run_failed"
	if run.Status == domain.AgentRunCancelled {
		code = "cancelled"
	}
	var providerMessage string
	if run.ErrorCode != nil {
		if fixed := provider.TextFailureMessage(*run.ErrorCode); fixed != "" {
			code, providerMessage = *run.ErrorCode, fixed
		}
		snapshot.ErrorCode = &code
	}
	if run.ErrorMessage != nil {
		message := providerMessage
		if message == "" {
			message = safeStoredDiagnostic(*run.ErrorMessage)
		}
		snapshot.ErrorMessage = &message
	}
	return &snapshot
}

// RunResponseSnapshots preserves nil/empty list semantics and does not modify
// the backing slice returned by the store.
func RunResponseSnapshots(runs []*domain.AgentRun) []*domain.AgentRun {
	result := slices.Clone(runs)
	for i, run := range result {
		result[i] = RunResponseSnapshot(run)
	}
	return result
}

// ToolCallResponseSnapshots redacts stored failure messages, not the Tool's
// business arguments or result. Those payloads have separate contracts.
func ToolCallResponseSnapshots(calls []*domain.AgentToolCall) []*domain.AgentToolCall {
	result := slices.Clone(calls)
	for i, call := range result {
		if call == nil || call.ErrorMessage == nil {
			continue
		}
		snapshot := *call
		message := safeStoredDiagnostic(*call.ErrorMessage)
		snapshot.ErrorMessage = &message
		result[i] = &snapshot
	}
	return result
}
