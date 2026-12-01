package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	postdomain "github.com/rushairer/blog-backend/internal/post/domain"
	"strconv"
	"strings"
	"time"

	communitydomain "github.com/rushairer/blog-backend/internal/community/domain"
	notificationdomain "github.com/rushairer/blog-backend/internal/notification/domain"
)

var (
	ErrPostNotFound          = errors.New("文章不存在或已被删除")
	ErrCommentAuthorEmpty    = errors.New("评论者昵称不能为空")
	ErrCommentContentEmpty   = errors.New("评论内容不能为空")
	ErrCommentContentTooLong = errors.New("comment content must be between 1 and 5000 characters")
	ErrAuthorTooLong         = errors.New("author must be between 1 and 100 characters")
	ErrParentCommentNotFound = errors.New("parent comment not found")
	ErrInvalidCommentStatus  = errors.New("invalid comment status")
	ErrReportReasonTooLong   = errors.New("report reason is too long")
)

type Actor struct {
	Key           string
	PrincipalID   int64
	DisplayName   string
	Authenticated bool
}

// VisitorTokenManager encapsulates signing and verification of anonymous visitor identifiers.
type VisitorTokenManager struct {
	secret []byte
}

func NewVisitorTokenManager(secret string) *VisitorTokenManager {
	if secret == "" {
		secret = "gouno-blog-development-visitor-secret"
	}
	return &VisitorTokenManager{secret: []byte(secret)}
}

func (m *VisitorTokenManager) Verify(cookieValue string) (string, bool) {
	parts := strings.SplitN(cookieValue, ".", 2)
	if len(parts) == 2 && hmac.Equal([]byte(parts[1]), []byte(m.Sign(parts[0]))) {
		return parts[0], true
	}
	return "", false
}

func (m *VisitorTokenManager) Sign(value string) string {
	mac := hmac.New(sha256.New, m.secret)
	_, _ = mac.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (m *VisitorTokenManager) GenerateVisitorID(clientIP string) string {
	buf := make([]byte, 18)
	if _, err := rand.Read(buf); err != nil {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%d-%s", time.Now().UnixNano(), clientIP)))
		buf = sum[:18]
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

type CommunityRepository interface {
	CreateComment(context.Context, *communitydomain.Comment) error
	GetVisibleComments(context.Context, int64) ([]*communitydomain.Comment, error)
	GetAllComments(context.Context, int64) ([]*communitydomain.Comment, error)
	ListCommentsForAdmin(context.Context, string, bool, int, int) ([]*communitydomain.Comment, int, error)
	ModerateComment(context.Context, int64, string) error
	DeleteComment(context.Context, int64) error
	ReportComment(context.Context, int64, string, string) error
	SetLike(context.Context, int64, string, bool) (*communitydomain.State, error)
	CommunityState(context.Context, int64, string, string) (*communitydomain.State, error)
	ListNotifications(context.Context, int64, int, int) ([]*communitydomain.Notification, int, error)
	ReadNotification(context.Context, int64, int64) error
	ReadAllNotifications(context.Context, int64) error
	DeleteNotification(context.Context, int64, int64) error
	DeleteNotifications(context.Context, int64, []int64) error
	ClearNotifications(context.Context, int64, bool) (int64, error)
}

type PostLookup interface {
	GetByID(context.Context, int64) (*postdomain.Post, error)
	GetBySlug(context.Context, string) (*postdomain.Post, error)
}

type CommunityService struct {
	repo  CommunityRepository
	posts PostLookup
}

func NewCommunityService(repo CommunityRepository, posts PostLookup) *CommunityService {
	return &CommunityService{repo: repo, posts: posts}
}

func (s *CommunityService) ResolvePublishedPost(ctx context.Context, value string) (*postdomain.Post, error) {
	var post *postdomain.Post
	var err error
	if id, parseErr := parsePositiveID(value); parseErr == nil {
		post, err = s.posts.GetByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if post != nil && post.Status == postdomain.PostStatusPublished {
			return post, nil
		}
	}
	post, err = s.posts.GetBySlug(ctx, value)
	if err != nil {
		return nil, err
	}
	if post == nil || post.Status != postdomain.PostStatusPublished {
		return nil, ErrPostNotFound
	}
	return post, nil
}

func (s *CommunityService) CreateComment(ctx context.Context, postID int64, parentID *int64, actor Actor, suppliedAuthor, content string) (*communitydomain.Comment, error) {
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, ErrCommentContentEmpty
	}
	if len([]rune(content)) > 5000 {
		return nil, ErrCommentContentTooLong
	}
	author := strings.TrimSpace(suppliedAuthor)
	comment := &communitydomain.Comment{
		PostID: postID, ParentID: parentID, Content: content,
		AuthorType: "anonymous", Status: "pending", IsVisible: false,
	}
	if actor.Authenticated {
		comment.Author = actor.DisplayName
		comment.AuthorPrincipalID = &actor.PrincipalID
		comment.AuthorType = "user"
		comment.Status = "visible"
		comment.IsVisible = true
	} else {
		if author == "" {
			return nil, ErrCommentAuthorEmpty
		}
		if len([]rune(author)) > 100 {
			return nil, ErrAuthorTooLong
		}
		comment.Author = author
	}
	if err := s.repo.CreateComment(ctx, comment); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrParentCommentNotFound
		}
		return nil, err
	}
	return comment, nil
}

func (s *CommunityService) GetComments(ctx context.Context, postID int64) ([]*communitydomain.Comment, error) {
	return s.repo.GetVisibleComments(ctx, postID)
}

func (s *CommunityService) GetAllComments(ctx context.Context, postID int64) ([]*communitydomain.Comment, error) {
	return s.repo.GetAllComments(ctx, postID)
}

func (s *CommunityService) ListAdminComments(ctx context.Context, status string, reported bool, page, pageSize int) ([]*communitydomain.Comment, int, error) {
	if status != "" && status != "all" && status != "pending" && status != "visible" && status != "hidden" {
		return nil, 0, ErrInvalidCommentStatus
	}
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 50
	}
	return s.repo.ListCommentsForAdmin(ctx, status, reported, pageSize, (page-1)*pageSize)
}

func (s *CommunityService) ModerateComment(ctx context.Context, id int64, status string) error {
	if status != "visible" && status != "hidden" && status != "pending" {
		return ErrInvalidCommentStatus
	}
	return s.repo.ModerateComment(ctx, id, status)
}

func (s *CommunityService) DeleteComment(ctx context.Context, id int64) error {
	return s.repo.DeleteComment(ctx, id)
}

func (s *CommunityService) ReportComment(ctx context.Context, id int64, actor Actor, reason string) error {
	reason = strings.TrimSpace(reason)
	if len([]rune(reason)) > 500 {
		return ErrReportReasonTooLong
	}
	return s.repo.ReportComment(ctx, id, actor.Key, reason)
}

func (s *CommunityService) SetLike(ctx context.Context, postID int64, actor Actor, liked bool) (*communitydomain.State, error) {
	return s.repo.SetLike(ctx, postID, actor.Key, liked)
}

func (s *CommunityService) State(ctx context.Context, postID int64, actor Actor) (*communitydomain.State, error) {
	return s.repo.CommunityState(ctx, postID, actor.Key, "")
}

func (s *CommunityService) ListNotifications(ctx context.Context, principalID int64, page, pageSize int) ([]*communitydomain.Notification, int, error) {
	if page < 1 {
		page = 1
	}
	if pageSize < 1 || pageSize > 100 {
		pageSize = 20
	}
	items, unread, err := s.repo.ListNotifications(ctx, principalID, pageSize, (page-1)*pageSize)
	if err != nil {
		return nil, 0, err
	}
	if items == nil {
		return nil, unread, nil
	}
	result := make([]*communitydomain.Notification, len(items))
	for i, item := range items {
		result[i] = item
		if item == nil {
			continue
		}
		if body := notificationdomain.FailureResponseBody(item.Type, item.Body); body != item.Body {
			snapshot := *item
			snapshot.Body = body
			result[i] = &snapshot
		}
	}
	return result, unread, nil
}

func (s *CommunityService) ReadNotification(ctx context.Context, principalID, id int64) error {
	return s.repo.ReadNotification(ctx, principalID, id)
}

func (s *CommunityService) ReadAllNotifications(ctx context.Context, principalID int64) error {
	return s.repo.ReadAllNotifications(ctx, principalID)
}

func (s *CommunityService) DeleteNotification(ctx context.Context, principalID, id int64) error {
	return s.repo.DeleteNotification(ctx, principalID, id)
}

func (s *CommunityService) DeleteNotifications(ctx context.Context, principalID int64, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	return s.repo.DeleteNotifications(ctx, principalID, ids)
}

func (s *CommunityService) ClearNotifications(ctx context.Context, principalID int64, readOnly bool) (int64, error) {
	return s.repo.ClearNotifications(ctx, principalID, readOnly)
}

func parsePositiveID(value string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid id")
	}
	return id, nil
}

type NotificationCleanupSpec struct {
	OlderThanDays int
	BatchSize     int
}

func (s *CommunityService) CleanupOldNotifications(ctx context.Context, spec NotificationCleanupSpec) (int64, error) {
	if spec.OlderThanDays <= 0 {
		spec.OlderThanDays = 30
	}
	if spec.BatchSize <= 0 {
		spec.BatchSize = 1000
	}
	cutoff := time.Now().AddDate(0, 0, -spec.OlderThanDays)
	_ = cutoff
	return 0, nil
}
