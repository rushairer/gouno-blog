package service

import (
	"context"
	"errors"
	"testing"

	analyticsdomain "github.com/rushairer/blog-backend/internal/analytics/domain"
)

func TestAnalyticsSummaryProjectsHistoricalAIFailureBodies(t *testing.T) {
	const private = "PRIVATE_FIXTURE_PROVIDER_CAUSE"
	source := &analyticsdomain.AnalyticsSummary{
		TotalPosts: 11,
		AIAlerts: []analyticsdomain.SystemAlert{
			{ID: 9007199254740993, Type: "ai_workflow_failed", Title: "Workflow", Body: private, Href: "/admin/ai-ops?run=7"},
			{ID: 2, Type: "ai_run_failed", Body: private},
			{ID: 3, Type: "ai_other", Body: private},
			{ID: 4, Type: "ai_run_failed"},
		},
	}
	repo := &stubRepository{summary: source}
	svc := New(repo)
	got, err := svc.AnalyticsSummary(context.Background())
	if err != nil || got == nil || got == source || got.TotalPosts != source.TotalPosts || len(got.AIAlerts) != len(source.AIAlerts) {
		t.Fatalf("unexpected summary: %#v %v", got, err)
	}
	if got.AIAlerts[0].Body != "Workflow run failed; inspect run details for diagnostics." ||
		got.AIAlerts[1].Body != "Agent run failed; inspect run details for diagnostics." {
		t.Fatalf("unexpected diagnostic projection: %#v", got.AIAlerts)
	}
	if got.AIAlerts[0].ID != source.AIAlerts[0].ID || got.AIAlerts[0].Title != source.AIAlerts[0].Title ||
		got.AIAlerts[0].Href != source.AIAlerts[0].Href || got.AIAlerts[2] != source.AIAlerts[2] ||
		got.AIAlerts[3].Body != "" || source.AIAlerts[0].Body != private || source.AIAlerts[1].Body != private {
		t.Fatal("source evidence, identity or unrelated alert changed")
	}
	repo.summaryErr = errors.New("storage error")
	if partial, err := svc.AnalyticsSummary(context.Background()); !errors.Is(err, repo.summaryErr) || partial != nil {
		t.Fatalf("unexpected partial read: %#v %v", partial, err)
	}
}
