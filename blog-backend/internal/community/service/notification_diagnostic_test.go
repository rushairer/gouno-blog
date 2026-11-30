package service

import (
	"context"
	"errors"
	"testing"

	communitydomain "github.com/rushairer/blog-backend/internal/community/domain"
)

type historicalNotificationRepo struct {
	fakeCommunityRepo
	items  []*communitydomain.Notification
	unread int
	err    error
}

func (r *historicalNotificationRepo) ListNotifications(context.Context, int64, int, int) ([]*communitydomain.Notification, int, error) {
	return r.items, r.unread, r.err
}

func TestNotificationReadProjectsHistoricalAIFailureBodies(t *testing.T) {
	const private = "PRIVATE_FIXTURE_PROVIDER_CAUSE"
	items := []*communitydomain.Notification{
		{ID: 9007199254740993, Type: "ai_run_failed", Title: "Agent", Body: private, Href: "/admin/ai-ops?run=9"},
		{ID: 2, Type: "ai_workflow_failed", Body: "workflow operation timed out: " + private},
		{ID: 3, Type: "comment_reply", Body: private},
		{ID: 4, Type: "ai_other", Body: private},
		{ID: 5, Type: "ai_run_failed"},
		nil,
	}
	repo := &historicalNotificationRepo{items: items, unread: 5}
	svc := NewCommunityService(repo, fakePostLookup{})
	got, unread, err := svc.ListNotifications(context.Background(), 7, 1, 20)
	if err != nil || unread != 5 || len(got) != len(items) {
		t.Fatalf("unexpected read: %v %d %v", got, unread, err)
	}
	if got[0].Body != "Agent run failed; inspect run details for diagnostics." ||
		got[1].Body != "Workflow run failed; inspect run details for diagnostics." {
		t.Fatalf("unexpected diagnostics: %q %q", got[0].Body, got[1].Body)
	}
	if got[0] == items[0] || got[0].ID != items[0].ID || got[0].Title != items[0].Title || got[0].Href != items[0].Href ||
		got[2] != items[2] || got[3] != items[3] || got[4].Body != "" || got[5] != nil ||
		items[0].Body != private || items[1].Body != "workflow operation timed out: "+private {
		t.Fatal("source evidence, identity or unrelated notifications changed")
	}
	repo.err = errors.New("storage error")
	if partial, _, err := svc.ListNotifications(context.Background(), 7, 1, 20); !errors.Is(err, repo.err) || partial != nil {
		t.Fatalf("unexpected partial read: %v %v", partial, err)
	}
	repo.err, repo.items, repo.unread = nil, nil, 0
	if empty, unread, err := svc.ListNotifications(context.Background(), 7, 1, 20); err != nil || empty != nil || unread != 0 {
		t.Fatalf("unexpected nil read: %v %d %v", empty, unread, err)
	}
}
