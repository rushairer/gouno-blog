package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rushairer/blog-backend/internal/access"
	"github.com/rushairer/blog-backend/middleware"
	externaldomain "github.com/rushairer/blog-backend/internal/externalcapability/domain"
	externalservice "github.com/rushairer/blog-backend/internal/externalcapability/service"
	"github.com/rushairer/blog-backend/internal/tool"
)

type fakeCapabilityService struct {
	client          *externaldomain.Client
	created         *externaldomain.CreatedClient
	invoked         string
	authFailureErr  error
	authAttemptErr  error
	authAttempts    int
	authCalls       int
	authFailures    int
	clientLimits    int
	invokeErr       error
}

func (s *fakeCapabilityService) ExternalCatalog() []tool.CatalogItem {
	return []tool.CatalogItem{{Name: "content.list_published_posts"}}
}
func (s *fakeCapabilityService) CatalogForClient(*externaldomain.Client) []tool.CatalogItem {
	return []tool.CatalogItem{{Name: "content.list_published_posts"}}
}
func (s *fakeCapabilityService) CreateClient(context.Context, access.SecurityAudit, string, []string, bool, int, *time.Time) (*externaldomain.CreatedClient, error) {
	return s.created, nil
}
func (s *fakeCapabilityService) ListClients(context.Context) ([]externaldomain.Client, error) {
	return []externaldomain.Client{*s.client}, nil
}
func (s *fakeCapabilityService) ListAudits(context.Context, int64, int) ([]externaldomain.InvocationAudit, error) {
	return []externaldomain.InvocationAudit{{ID: 1, ClientID: s.client.ID, Capability: "content.list_published_posts", Result: "success"}}, nil
}
func (s *fakeCapabilityService) UpdateClient(context.Context, access.SecurityAudit, int64, string, []string, bool, int, *time.Time) (*externaldomain.Client, error) {
	return s.client, nil
}
func (s *fakeCapabilityService) RotateClientKey(context.Context, access.SecurityAudit, int64) (*externaldomain.CreatedClient, error) {
	return s.created, nil
}
func (s *fakeCapabilityService) RevokeClient(context.Context, access.SecurityAudit, int64) error {
	return nil
}
func (s *fakeCapabilityService) Authenticate(_ context.Context, key string) (*externaldomain.Client, error) {
	s.authCalls++
	if key != "gouno_live_valid" {
		return nil, externalservice.ErrUnauthorized
	}
	return s.client, nil
}
func (s *fakeCapabilityService) AllowAuthenticationAttempt(context.Context, string) error {
	s.authAttempts++
	return s.authAttemptErr
}
func (s *fakeCapabilityService) AllowAuthenticationFailure(context.Context, string) error {
	s.authFailures++
	return s.authFailureErr
}
func (s *fakeCapabilityService) Allow(context.Context, *externaldomain.Client) error {
	s.clientLimits++
	return nil
}
func (s *fakeCapabilityService) RecordRateLimited(context.Context, *externaldomain.Client, string, string, string) {}
func (s *fakeCapabilityService) Invoke(_ context.Context, _ *externaldomain.Client, name string, arguments json.RawMessage, _, _ string) (json.RawMessage, error) {
	s.invoked = name + ":" + string(arguments)
	return json.RawMessage(`{"ok":true}`), s.invokeErr
}

func setFixtureAccess(c *gin.Context, id int64) {
	var snapshot access.Snapshot
	snapshot.Principal.ID = id
	c.Set(middleware.BlogAccessContextKey, snapshot)
}

func TestExternalBearerBoundaryAndInvocation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &fakeCapabilityService{
		client: &externaldomain.Client{
			ID: 1, Name: "client", Capabilities: []string{"content.list_published_posts"},
			Enabled: true, RateLimitPerMinute: 60,
		},
	}
	ctrl := New(service)
	router := gin.New()
	group := router.Group("/api/external/v1")
	group.Use(ctrl.RejectBrowserOrigin(), ctrl.Authenticate(), ctrl.RateLimit())
	group.GET("/capabilities", ctrl.Catalog)
	group.POST("/capabilities/:name/invoke", ctrl.Invoke)

	unauthorized := httptest.NewRecorder()
	router.ServeHTTP(
		unauthorized,
		httptest.NewRequest(http.MethodGet, "/api/external/v1/capabilities", nil),
	)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d", unauthorized.Code)
	}

	req := httptest.NewRequest(
		http.MethodPost,
		"/api/external/v1/capabilities/content.list_published_posts/invoke",
		strings.NewReader(`{"arguments":{"page":1}}`),
	)
	req.Header.Set("Authorization", "Bearer gouno_live_valid")
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("invoke status=%d body=%s", response.Code, response.Body.String())
	}
	if service.invoked != `content.list_published_posts:{"page":1}` {
		t.Fatalf("invoked = %q", service.invoked)
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("cache control = %q", response.Header().Get("Cache-Control"))
	}
}

func TestExternalInvalidBearerIsFailureRateLimited(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &fakeCapabilityService{
		client: &externaldomain.Client{ID: 1, Enabled: true, RateLimitPerMinute: 60},
		authFailureErr: externalservice.ErrRateLimited,
	}
	ctrl := New(service)
	router := gin.New()
	group := router.Group("/api/external/v1")
	group.Use(ctrl.RejectBrowserOrigin(), ctrl.Authenticate(), ctrl.RateLimit())
	group.GET("/capabilities", ctrl.Catalog)

	req := httptest.NewRequest(http.MethodGet, "/api/external/v1/capabilities", nil)
	req.Header.Set("Authorization", "Bearer gouno_live_invalid-key-material")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestExternalInvocationRejectsUnknownJSONFields(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &fakeCapabilityService{
		client: &externaldomain.Client{ID: 1, Enabled: true, RateLimitPerMinute: 60},
	}
	ctrl := New(service)
	router := gin.New()
	group := router.Group("/api/external/v1")
	group.Use(ctrl.RejectBrowserOrigin(), ctrl.Authenticate(), ctrl.RateLimit())
	group.POST("/capabilities/:name/invoke", ctrl.Invoke)

	req := httptest.NewRequest(
		http.MethodPost,
		"/api/external/v1/capabilities/content.list_published_posts/invoke",
		strings.NewReader(`{"arguments":{},"unexpected":true}`),
	)
	req.Header.Set("Authorization", "Bearer gouno_live_valid")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if service.invoked != "" {
		t.Fatalf("unexpected invocation %q", service.invoked)
	}
}

func TestAdminCreateReturnsSecretWithNoStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &fakeCapabilityService{
		client: &externaldomain.Client{ID: 1, Name: "client"},
		created: &externaldomain.CreatedClient{
			Client: externaldomain.Client{ID: 1, Name: "client"},
			APIKey: "gouno_live_secret-once",
		},
	}
	ctrl := New(service, service)
	router := gin.New()
	router.POST("/admin/clients", func(c *gin.Context) {
		setFixtureAccess(c, 9)
		ctrl.CreateClient(c)
	})

	req := httptest.NewRequest(
		http.MethodPost,
		"/admin/clients",
		strings.NewReader(`{"name":"SDK","capabilities":["content.list_published_posts"]}`),
	)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusCreated {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("cache control = %q", response.Header().Get("Cache-Control"))
	}
	if !strings.Contains(response.Body.String(), "gouno_live_secret-once") {
		t.Fatalf("secret missing from one-time create response: %s", response.Body.String())
	}
}


func TestExternalAPIRejectsBrowserOriginBeforeCredentialUse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &fakeCapabilityService{
		client: &externaldomain.Client{ID: 1, Enabled: true, RateLimitPerMinute: 60},
	}
	ctrl := New(service)
	router := gin.New()
	group := router.Group("/api/external/v1")
	group.Use(ctrl.RejectBrowserOrigin(), ctrl.Authenticate(), ctrl.RateLimit())
	group.GET("/capabilities", ctrl.Catalog)

	req := httptest.NewRequest(http.MethodGet, "/api/external/v1/capabilities", nil)
	req.Header.Set("Origin", "https://blog.dev.local")
	req.Header.Set("Authorization", "Bearer gouno_live_valid")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusForbidden {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestAdminAuditListIsNoStore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &fakeCapabilityService{
		client: &externaldomain.Client{ID: 1, Enabled: true, RateLimitPerMinute: 60},
	}
	ctrl := New(service)
	router := gin.New()
	router.GET("/admin/audits", ctrl.ListAudits)

	response := httptest.NewRecorder()
	router.ServeHTTP(
		response,
		httptest.NewRequest(http.MethodGet, "/admin/audits?client_id=1&limit=50", nil),
	)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	if response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("cache control = %q", response.Header().Get("Cache-Control"))
	}
}


func TestAdminUpdateRequiresExplicitEnabledState(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &fakeCapabilityService{
		client: &externaldomain.Client{ID: 1, Name: "client", Enabled: false, RateLimitPerMinute: 60},
	}
	ctrl := New(service)
	router := gin.New()
	router.PUT("/admin/clients/:id", ctrl.UpdateClient)

	req := httptest.NewRequest(
		http.MethodPut,
		"/admin/clients/1",
		strings.NewReader(`{"name":"client","capabilities":[],"rate_limit_per_minute":60}`),
	)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
}

func TestExternalInvocationAuditFailureReturnsRedacted500WithoutResult(t *testing.T) {
	gin.SetMode(gin.TestMode)
	service := &fakeCapabilityService{
		client: &externaldomain.Client{ID: 1, Enabled: true, RateLimitPerMinute: 60},
		invokeErr: errors.Join(externalservice.ErrAuditUnavailable, errors.New("private-storage-detail")),
	}
	ctrl := New(service)
	router := gin.New()
	group := router.Group("/api/external/v1")
	group.Use(ctrl.RejectBrowserOrigin(), ctrl.Authenticate(), ctrl.RateLimit())
	group.POST("/capabilities/:name/invoke", ctrl.Invoke)
	req := httptest.NewRequest(http.MethodPost, "/api/external/v1/capabilities/content.list_published_posts/invoke", strings.NewReader(`{"arguments":{}}`))
	req.Header.Set("Authorization", "Bearer gouno_live_valid")
	response := httptest.NewRecorder()
	router.ServeHTTP(response, req)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if string(body["message"]) != `"external capability operation failed"` || len(body["data"]) != 0 ||
		strings.Contains(response.Body.String(), "private-storage-detail") || strings.Contains(response.Body.String(), "gouno_live_valid") {
		t.Fatalf("unsafe or changed audit failure response: %s", response.Body.String())
	}
}

func TestExternalInvocationRequiresJSONObjectBeforeDispatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name string
		body string
		want int
		invoked string
	}{
		{name: "null envelope", body: "null", want: http.StatusBadRequest},
		{name: "array envelope", body: "[]", want: http.StatusBadRequest},
		{name: "null arguments", body: `{"arguments":null}`, want: http.StatusBadRequest},
		{name: "array arguments", body: `{"arguments":[]}`, want: http.StatusBadRequest},
		{name: "string arguments", body: `{"arguments":"private-fixture"}`, want: http.StatusBadRequest},
		{name: "boolean arguments", body: `{"arguments":true}`, want: http.StatusBadRequest},
		{name: "number arguments", body: `{"arguments":1}`, want: http.StatusBadRequest},
		{name: "trailing object", body: `{} {}`, want: http.StatusBadRequest},
		{name: "omitted arguments", body: `{}`, want: http.StatusOK, invoked: "content.list_published_posts:"},
		{name: "object arguments", body: `{"arguments":{"id":9007199254740993}}`, want: http.StatusOK, invoked: `content.list_published_posts:{"id":9007199254740993}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := &fakeCapabilityService{
				client: &externaldomain.Client{ID: 1, Enabled: true, RateLimitPerMinute: 60},
			}
			ctrl := New(service)
			router := gin.New()
			group := router.Group("/api/external/v1")
			group.Use(ctrl.RejectBrowserOrigin(), ctrl.Authenticate(), ctrl.RateLimit())
			group.POST("/capabilities/:name/invoke", ctrl.Invoke)
			req := httptest.NewRequest(http.MethodPost, "/api/external/v1/capabilities/content.list_published_posts/invoke", strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer gouno_live_valid")
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			if response.Code != tc.want || service.invoked != tc.invoked {
				t.Fatalf("status=%d invoked=%q body=%s", response.Code, service.invoked, response.Body.String())
			}
			if tc.want == http.StatusBadRequest {
				var body map[string]json.RawMessage
				if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if string(body["message"]) != `"invalid external capability request"` || strings.Contains(response.Body.String(), "private-fixture") {
					t.Fatalf("unexpected error envelope: %s", response.Body.String())
				}
			}
		})
	}
}

func TestAuthenticationAdmissionPrecedesCredentialLookup(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name, header, origin string
		admissionErr, failureErr error
		status, attempts, lookups, failures, clientLimits int
	}{
		{name: "limited", header: "Bearer gouno_live_valid", admissionErr: externalservice.ErrRateLimited, status: 429, attempts: 1},
		{name: "uncertain", header: "Bearer gouno_live_valid", admissionErr: errors.New("private-redis-cause"), status: 500, attempts: 1},
		{name: "missing", status: 401},
		{name: "browser", header: "Bearer gouno_live_valid", origin: "https://example.com", status: 403},
		{name: "valid", header: "Bearer gouno_live_valid", status: 200, attempts: 1, lookups: 1, clientLimits: 1},
		{name: "invalid", header: "Bearer gouno_live_invalid", status: 401, attempts: 1, lookups: 1, failures: 1},
		{name: "failure quota", header: "Bearer gouno_live_invalid", failureErr: externalservice.ErrRateLimited, status: 429, attempts: 1, lookups: 1, failures: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeCapabilityService{
				client: &externaldomain.Client{ID: 1, Enabled: true, RateLimitPerMinute: 60},
				authAttemptErr: tc.admissionErr, authFailureErr: tc.failureErr,
			}
			ctrl := New(svc)
			router := gin.New()
			group := router.Group("/api/external/v1")
			group.Use(ctrl.RejectBrowserOrigin(), ctrl.Authenticate(), ctrl.RateLimit())
			group.GET("/capabilities", ctrl.Catalog)
			req := httptest.NewRequest(http.MethodGet, "/api/external/v1/capabilities", nil)
			req.Header.Set("Authorization", tc.header)
			req.Header.Set("Origin", tc.origin)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status || svc.authAttempts != tc.attempts || svc.authCalls != tc.lookups ||
				svc.authFailures != tc.failures || svc.clientLimits != tc.clientLimits {
				t.Fatalf("status=%d admission=%d lookup=%d failure=%d client=%d", rec.Code, svc.authAttempts, svc.authCalls, svc.authFailures, svc.clientLimits)
			}
			if strings.Contains(rec.Body.String(), "private-redis-cause") {
				t.Fatal("raw infrastructure diagnostic escaped")
			}
			if tc.status == 429 && rec.Header().Get("Retry-After") != "60" {
				t.Fatal("rate-limit response lost Retry-After")
			}
		})
	}
}
