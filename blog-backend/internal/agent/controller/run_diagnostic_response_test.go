package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	agentservice "github.com/rushairer/blog-backend/internal/agent"
	"github.com/rushairer/blog-backend/internal/agent/domain"
)

type historicalDiagnosticStore struct {
	agentservice.RunnerRunStore
	runs  []*domain.AgentRun
	calls []*domain.AgentToolCall
}

func (s *historicalDiagnosticStore) GetRun(context.Context, int64) (*domain.AgentRun, error) {
	return s.runs[0], nil
}

func (s *historicalDiagnosticStore) ListRuns(context.Context, int64, int, int) ([]*domain.AgentRun, int, error) {
	return s.runs, len(s.runs), nil
}

func (s *historicalDiagnosticStore) ListToolCalls(context.Context, int64) ([]*domain.AgentToolCall, error) {
	return s.calls, nil
}

func TestAgentRunHTTPRedactsHistoricalDiagnostics(t *testing.T) {
	gin.SetMode(gin.TestMode)
	private := "PRIVATE_FIXTURE_DB_CAUSE"
	typed := "provider_timeout"
	known := "invalid tool arguments"
	lookalike := known + ": " + private
	child := &domain.AgentRun{
		ID: 9007199254740993, Status: domain.AgentRunFailed,
		ErrorCode: &typed, ErrorMessage: &private, InputTokens: 7,
	}
	legacy := &domain.AgentRun{ID: 12, Status: domain.AgentRunFailed, ErrorCode: &private, ErrorMessage: &lookalike}
	success := &domain.AgentRun{ID: 13, Status: domain.AgentRunSucceeded, OutputSummary: "successful content"}
	rejected := &domain.AgentToolCall{ID: 21, Status: domain.ToolCallRejected, ErrorMessage: &lookalike}
	fixed := &domain.AgentToolCall{ID: 22, Status: domain.ToolCallRejected, ErrorMessage: &known}
	executed := &domain.AgentToolCall{ID: 23, Status: domain.ToolCallExecuted, Result: json.RawMessage(`{"content":"tool result"}`)}
	store := &historicalDiagnosticStore{
		runs:  []*domain.AgentRun{child, legacy, success},
		calls: []*domain.AgentToolCall{rejected, fixed, executed},
	}
	ctrl := &Controller{runner: agentservice.NewRunner(agentservice.RunnerDependencies{Runs: store}, nil, nil, nil)}
	router := gin.New()
	router.GET("/runs", ctrl.ListRuns)
	router.GET("/runs/:id", ctrl.GetRun)
	for _, tc := range []struct {
		path string
		want []string
	}{
		{"/runs", []string{`"id":9007199254740993`, `"input_tokens":7`, `"error_code":"provider_timeout"`, "Provider request timed out.", `"error_code":"agent_run_failed"`, "successful content"}},
		{"/runs/9007199254740993", []string{`"id":9007199254740993`, `"input_tokens":7`, "Provider request timed out.", "invalid tool arguments", "operation failed; inspect configuration and server diagnostics", "tool result"}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			body := rec.Body.String()
			if rec.Code != http.StatusOK || strings.Contains(body, private) {
				t.Fatalf("status=%d unsafe response=%s", rec.Code, body)
			}
			for _, expected := range tc.want {
				if !strings.Contains(body, expected) {
					t.Fatalf("missing %q in %s", expected, body)
				}
			}
		})
	}
	if store.runs[0] != child || store.runs[1] != legacy || store.calls[0] != rejected ||
		child.ErrorMessage != &private || legacy.ErrorCode != &private || rejected.ErrorMessage != &lookalike {
		t.Fatal("HTTP projection mutated stored evidence")
	}
	raw, err := ctrl.runner.GetRun(context.Background(), child.ID)
	if err != nil || raw.ErrorMessage != &private {
		t.Fatal("internal Runner read path no longer retains original evidence")
	}
}
