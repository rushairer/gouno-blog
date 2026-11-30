package service

import (
	"context"
	"errors"

	analyticsdomain "github.com/rushairer/blog-backend/internal/analytics/domain"
	analyticsrepository "github.com/rushairer/blog-backend/internal/analytics/repository"
	notificationdomain "github.com/rushairer/blog-backend/internal/notification/domain"
)

var ErrInvalidPostID = errors.New("invalid post id")

// Service owns analytics business behavior. Persistence remains in the
// capability repository and HTTP/tool adapters remain outside this package.
type Service interface {
	RecordView(context.Context, int64, string) error
	AnalyticsSummary(context.Context) (*analyticsdomain.AnalyticsSummary, error)
}

type analyticsService struct {
	repo analyticsrepository.Repository
}

func New(repo analyticsrepository.Repository) Service {
	return &analyticsService{repo: repo}
}

func (s *analyticsService) RecordView(ctx context.Context, postID int64, actorKey string) error {
	if postID <= 0 {
		return ErrInvalidPostID
	}
	return s.repo.RecordEvent(ctx, postID, "view", actorKey)
}

func (s *analyticsService) AnalyticsSummary(ctx context.Context) (*analyticsdomain.AnalyticsSummary, error) {
	summary, err := s.repo.AnalyticsSummary(ctx)
	if err != nil {
		return nil, err
	}
	if summary == nil {
		return nil, nil
	}
	var snapshot *analyticsdomain.AnalyticsSummary
	for i, alert := range summary.AIAlerts {
		body := notificationdomain.FailureResponseBody(alert.Type, alert.Body)
		if body == alert.Body {
			continue
		}
		if snapshot == nil {
			copySummary := *summary
			copySummary.AIAlerts = append([]analyticsdomain.SystemAlert(nil), summary.AIAlerts...)
			snapshot = &copySummary
		}
		snapshot.AIAlerts[i].Body = body
	}
	if snapshot != nil {
		return snapshot, nil
	}
	return summary, nil
}
