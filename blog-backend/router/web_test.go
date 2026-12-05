package router

import (
	"context"
	postdomain "github.com/rushairer/blog-backend/internal/post/domain"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/rushairer/blog-backend/internal/access"
	agentcontroller "github.com/rushairer/blog-backend/internal/agent/controller"
	"github.com/rushairer/blog-backend/internal/authbff"
	knowledgecontroller "github.com/rushairer/blog-backend/internal/knowledge/controller"
	operationscontroller "github.com/rushairer/blog-backend/internal/operations/controller"
	workflowcontroller "github.com/rushairer/blog-backend/internal/workflow/controller"
	externalcontroller "github.com/rushairer/blog-backend/internal/externalcapability/controller"
	analyticsrepository "github.com/rushairer/blog-backend/internal/analytics/repository"
	analyticsservice "github.com/rushairer/blog-backend/internal/analytics/service"
	communityrepository "github.com/rushairer/blog-backend/internal/community/repository"
	communityservice "github.com/rushairer/blog-backend/internal/community/service"

	"github.com/rushairer/blog-backend/internal/media"
	mediarepository "github.com/rushairer/blog-backend/internal/media/repository"
	mediaservice "github.com/rushairer/blog-backend/internal/media/service"
	pagerepository "github.com/rushairer/blog-backend/internal/page/repository"
	pageservice "github.com/rushairer/blog-backend/internal/page/service"
	postrepository "github.com/rushairer/blog-backend/internal/post/repository"
	postservice "github.com/rushairer/blog-backend/internal/post/service"
	postversionrepository "github.com/rushairer/blog-backend/internal/postversion/repository"
	postversionservice "github.com/rushairer/blog-backend/internal/postversion/service"
	recommendationrepository "github.com/rushairer/blog-backend/internal/recommendation/repository"
	recommendationservice "github.com/rushairer/blog-backend/internal/recommendation/service"
	siterepository "github.com/rushairer/blog-backend/internal/site/repository"
	siteservice "github.com/rushairer/blog-backend/internal/site/service"
	taxonomyrepository "github.com/rushairer/blog-backend/internal/taxonomy/repository"
	taxonomyservice "github.com/rushairer/blog-backend/internal/taxonomy/service"
	"github.com/rushairer/blog-backend/middleware"
	auth "github.com/rushairer/gouno/auth"
	"go.yaml.in/yaml/v3"
)

type routerPostVersionRestorer struct{}

func (routerPostVersionRestorer) RestoreVersion(context.Context, int64, int64, int64) (*postdomain.Post, error) {
	return nil, nil
}

func coreRouterOptions(t *testing.T) WebRouterOptions {
	t.Helper()
	postRepo := postrepository.NewPostRepository(nil)
	return WebRouterOptions{
		AuthOptions:   middleware.AuthOptions{Issuer: "http://issuer.test", Audience: "blog-bff", ClientID: "blog-bff"},
		VisitorSecret: "test-secret", MediaDir: t.TempDir(), MediaStore: media.NewLocal(t.TempDir()),
		PostSvc:           postservice.NewPostService(postRepo),
		PageSvc:           pageservice.NewPageService(pagerepository.NewPageRepository(nil)),
		MediaSvc:          mediaservice.New(mediarepository.New(nil)),
		TaxonomySvc:       taxonomyservice.New(taxonomyrepository.New(nil)),
		SiteSvc:           siteservice.New(siterepository.New(nil)),
		CommunitySvc:      communityservice.NewCommunityService(communityrepository.NewCommunityRepository(nil), postRepo),
		AnalyticsSvc:      analyticsservice.New(analyticsrepository.New(nil)),
		RecommendationSvc: recommendationservice.New(recommendationrepository.New(nil)),
		PostVersionSvc:    postversionservice.New(postversionrepository.New(nil), routerPostVersionRestorer{}),
		ExternalCtrl:      externalcontroller.New(nil, nil), // Registration only; do not dispatch its service.
		Verifier:          auth.NewVerifier("http://127.0.0.1:1/jwks"), AccessService: access.NewService(nil, access.Bootstrap{}),
	}
}

func TestRegisterWebRouterDoesNotConflictOnPostWildcards(t *testing.T) {
	gin.SetMode(gin.TestMode)
	engine := gin.New()
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("route registration panicked: %v", recovered)
		}
	}()
	RegisterWebRouterWithOptions(engine, coreRouterOptions(t))

	t.Run("ExternalCapabilityOpenAPIContract", func(t *testing.T) {
		assertExternalCapabilityOpenAPIContract(t, engine.Routes())
	})
	t.Run("ContentRouteOpenAPIContract", func(t *testing.T) {
		assertContentRouteOpenAPIContract(t, engine.Routes())
	})

	foundUpdate := false
	foundLike := false
	foundView := false
	viewHandler := ""
	foundRelated := false
	relatedHandler := ""
	foundAnalytics := false
	analyticsHandler := ""
	foundVersions := false
	versionsHandler := ""
	foundRestoreVersion := false
	restoreVersionHandler := ""
	foundMedia := false
	foundAdminMedia := false
	adminMediaHandler := ""
	foundBlogSession := false
	foundHealth := false
	foundCommunityModeration := false
	communityModerationHandler := ""
	foundTaxonomy := false
	taxonomyHandler := ""
	foundSite := false
	siteHandler := ""
	foundPage := false
	pageHandler := ""
	for _, route := range engine.Routes() {
		if route.Method == "PUT" && route.Path == "/api/posts/:slugOrID" {
			foundUpdate = true
		}
		if route.Method == "PUT" && route.Path == "/api/posts/:slugOrID/like" {
			foundLike = true
		}
		if route.Method == "POST" && route.Path == "/api/posts/:slugOrID/view" {
			foundView = true
			viewHandler = route.Handler
		}
		if route.Method == "GET" && route.Path == "/api/posts/:slugOrID/related" {
			foundRelated = true
			relatedHandler = route.Handler
		}
		if route.Method == "GET" && route.Path == "/api/admin/analytics" {
			foundAnalytics = true
			analyticsHandler = route.Handler
		}
		if route.Method == "GET" && route.Path == "/api/admin/posts/:id/versions" {
			foundVersions = true
			versionsHandler = route.Handler
		}
		if route.Method == "POST" && route.Path == "/api/admin/posts/:id/versions/:versionID/restore" {
			foundRestoreVersion = true
			restoreVersionHandler = route.Handler
		}
		if route.Method == "GET" && route.Path == "/media/:filename" {
			foundMedia = true
		}
		if route.Method == "GET" && route.Path == "/api/admin/media" {
			foundAdminMedia = true
			adminMediaHandler = route.Handler
		}
		if route.Method == "GET" && route.Path == "/healthz" {
			foundHealth = true
		}
		if route.Method == "GET" && route.Path == "/api/me/blog-session" {
			foundBlogSession = true
		}
		if route.Method == "GET" && route.Path == "/api/posts/:slugOrID/comments/all" {
			foundCommunityModeration = true
			communityModerationHandler = route.Handler
		}
		if route.Method == "GET" && route.Path == "/api/pages/nav" {
			foundPage = true
			pageHandler = route.Handler
		}
		if route.Method == "GET" && route.Path == "/api/categories" {
			foundTaxonomy = true
			taxonomyHandler = route.Handler
		}
		if route.Method == "GET" && route.Path == "/api/site" {
			foundSite = true
			siteHandler = route.Handler
		}
	}
	if !foundUpdate || !foundLike || !foundView || !foundRelated || !foundAnalytics || !foundVersions || !foundRestoreVersion || !foundMedia || !foundAdminMedia || !foundHealth || !foundBlogSession || !foundCommunityModeration || !foundPage || !foundTaxonomy || !foundSite {
		t.Fatalf("expected routes, update=%v like=%v view=%v related=%v analytics=%v versions=%v restoreVersion=%v media=%v adminMedia=%v health=%v blogSession=%v communityModeration=%v page=%v taxonomy=%v site=%v", foundUpdate, foundLike, foundView, foundRelated, foundAnalytics, foundVersions, foundRestoreVersion, foundMedia, foundAdminMedia, foundHealth, foundBlogSession, foundCommunityModeration, foundPage, foundTaxonomy, foundSite)
	}
	if !strings.Contains(viewHandler, "internal/analytics/controller") {
		t.Fatalf("view tracking must be owned by canonical Analytics controller, handler=%q", viewHandler)
	}
	if !strings.Contains(analyticsHandler, "internal/analytics/controller") {
		t.Fatalf("analytics summary must be owned by canonical Analytics controller, handler=%q", analyticsHandler)
	}
	if !strings.Contains(relatedHandler, "internal/recommendation/controller") {
		t.Fatalf("related posts must be owned by canonical Recommendation controller, handler=%q", relatedHandler)
	}
	if !strings.Contains(versionsHandler, "internal/postversion/controller") {
		t.Fatalf("version listing must be owned by canonical Post Version controller, handler=%q", versionsHandler)
	}
	if !strings.Contains(restoreVersionHandler, "internal/postversion/controller") {
		t.Fatalf("version restore must be owned by canonical Post Version controller, handler=%q", restoreVersionHandler)
	}
	if !strings.Contains(adminMediaHandler, "internal/media/controller") {
		t.Fatalf("admin media must be owned by canonical Media controller, handler=%q", adminMediaHandler)
	}
	if !strings.Contains(communityModerationHandler, "internal/community/controller") {
		t.Fatalf("comments/all must be owned by canonical Community controller, handler=%q", communityModerationHandler)
	}
	if !strings.Contains(pageHandler, "internal/page/controller") {
		t.Fatalf("pages/nav must be owned by canonical Page controller, handler=%q", pageHandler)
	}
	if !strings.Contains(taxonomyHandler, "internal/taxonomy/controller") {
		t.Fatalf("categories must be owned by canonical Taxonomy controller, handler=%q", taxonomyHandler)
	}
	if !strings.Contains(siteHandler, "internal/site/controller") {
		t.Fatalf("site settings must be owned by canonical Site controller, handler=%q", siteHandler)
	}
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("health status=%d, want %d when database is unavailable", response.Code, http.StatusServiceUnavailable)
	}
	assertCoreRouteInventoryClassification(t, engine.Routes())
}

// coreRouteClass is an explicit method/path allowlist for the core fixture.
// It records the registration trust boundary, not a proof of middleware behavior.
// New operations must be reviewed; neither a path prefix nor an HTTP method alone
// establishes authorization.
func coreRouteClass(method, path string) string {
	switch method + " " + path {
	case "GET /api/posts",
		"GET /api/posts/:slugOrID",
		"POST /api/posts/:slugOrID/view",
		"GET /api/posts/:slugOrID/related",
		"GET /api/posts/:slugOrID/community",
		"POST /api/posts/:slugOrID/like",
		"PUT /api/posts/:slugOrID/like",
		"DELETE /api/posts/:slugOrID/like",
		"GET /api/tags",
		"GET /api/tags/summary",
		"GET /api/categories",
		"GET /api/categories/:slug/posts",
		"GET /api/pages/nav",
		"GET /api/pages/:slug",
		"GET /api/site",
		"GET /api/posts/:slugOrID/comments",
		"POST /api/posts/:slugOrID/comments",
		"POST /api/comments/:id/report":
		return "public-blog"
	case "GET /api/me/blog-session",
		"GET /api/me/notifications",
		"PUT /api/me/notifications/read-all",
		"PUT /api/me/notifications/:id/read",
		"DELETE /api/me/notifications/:id",
		"POST /api/me/notifications/batch-delete",
		"DELETE /api/me/notifications",
		"DELETE /api/me/notifications/clear-all":
		return "member-session"
	case "GET /api/admin/members",
		"PUT /api/admin/members/:principalID",
		"POST /api/admin/members/:principalID/transfer-owner",
		"GET /api/admin/members/audits",
		"GET /api/posts/:slugOrID/comments/all",
		"GET /api/admin/comments",
		"PUT /api/admin/comments/:id",
		"DELETE /api/comments/:id",
		"POST /api/posts",
		"GET /api/admin/posts",
		"GET /api/admin/posts/:id",
		"PUT /api/posts/:slugOrID",
		"GET /api/admin/posts/:id/versions",
		"POST /api/admin/posts/:id/versions/:versionID/restore",
		"GET /api/admin/categories",
		"GET /api/admin/tags",
		"GET /api/admin/media",
		"POST /api/admin/media",
		"PUT /api/admin/media/:id",
		"GET /api/admin/media/:id/references",
		"DELETE /api/admin/media/:id",
		"POST /api/admin/posts/batch",
		"DELETE /api/posts/:slugOrID",
		"GET /api/admin/pages",
		"GET /api/admin/pages/:id",
		"POST /api/admin/pages",
		"PUT /api/admin/pages/:id",
		"DELETE /api/admin/pages/:id",
		"POST /api/admin/categories",
		"PUT /api/admin/categories/:id",
		"DELETE /api/admin/categories/:id",
		"PUT /api/admin/tags/:name",
		"POST /api/admin/tags/merge",
		"DELETE /api/admin/tags/:name",
		"GET /api/admin/analytics",
		"GET /api/admin/settings",
		"PUT /api/admin/settings":
		return "staff-session"
	case "GET /api/external/v1/capabilities",
		"POST /api/external/v1/capabilities/:name/invoke":
		return "external-machine"
	case "GET /api/admin/external-api/capabilities",
		"GET /api/admin/external-api/clients",
		"GET /api/admin/external-api/audits",
		"POST /api/admin/external-api/clients",
		"PUT /api/admin/external-api/clients/:id",
		"POST /api/admin/external-api/clients/:id/rotate",
		"DELETE /api/admin/external-api/clients/:id":
		return "external-management"
	case "GET /media/:filename",
		"HEAD /media/:filename":
		return "media-static"
	case "GET /",
		"GET /healthz",
		"GET /feed.xml",
		"GET /rss",
		"GET /sitemap.xml",
		"GET /swagger",
		"GET /swagger/",
		"GET /swagger/openapi.yaml",
		"GET /test/alive":
		return "operational"
	default:
		return ""
	}
}

// Classify the routes registered by the core router configuration used above.
// BFF, AI and Connector controllers are intentionally nil in this fixture;
// their dynamically registered route sets are inventoried separately.
func assertCoreRouteInventoryClassification(t *testing.T, routes gin.RoutesInfo) {
	t.Helper()
	counts := map[string]int{}
	seen := make(map[string]bool, len(routes))
	for _, route := range routes {
		key := route.Method + " " + route.Path
		if seen[key] {
			t.Errorf("duplicate core route registration: %s", key)
			continue
		}
		seen[key] = true
		class := coreRouteClass(route.Method, route.Path)
		if class == "" {
			t.Errorf("unclassified core route: %s", key)
			continue
		}
		counts[class]++
	}
	for _, expected := range []struct {
		class string
		count int
	}{
		{"public-blog", 18},
		{"member-session", 8},
		{"staff-session", 37},
		{"external-machine", 2},
		{"external-management", 7},
		{"media-static", 2},
		{"operational", 9},
	} {
		if counts[expected.class] != expected.count {
			t.Errorf("core %s route count=%d, want %d", expected.class, counts[expected.class], expected.count)
		}
	}
	t.Logf("core Gin route inventory: %#v (total=%d)", counts, len(routes))
}

func TestCoreRouteClassificationRejectsUnknownOperations(t *testing.T) {
	for _, tc := range []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodPost, "/api/posts", "staff-session"},
		{http.MethodPut, "/api/posts/:slugOrID", "staff-session"},
		{http.MethodDelete, "/api/posts/:slugOrID", "staff-session"},
		{http.MethodGet, "/api/posts", "public-blog"},
		{http.MethodGet, "/api/posts/:slugOrID", "public-blog"},
		{http.MethodPost, "/api/posts/:slugOrID/like", "public-blog"},
		{http.MethodGet, "/api/unreviewed", ""},
		{http.MethodGet, "/api/admin/unreviewed", ""},
		{http.MethodPatch, "/api/posts/:slugOrID", ""},
		{http.MethodGet, "/api/me/unreviewed", ""},
		{http.MethodGet, "/api/external/v1/unreviewed", ""},
		{http.MethodGet, "/media/unreviewed", ""},
		{http.MethodGet, "/test/unreviewed", ""},
	} {
		if got := coreRouteClass(tc.method, tc.path); got != tc.want {
			t.Errorf("%s %s: class=%q, want %q", tc.method, tc.path, got, tc.want)
		}
	}
}


// TestOptionalRouteInventory uses the real router composition and registration-only
// zero-value controllers. No handler is dispatched, no external call is made, and
// no Connector is enabled. Class labels describe reviewed registration boundaries;
// they do not certify the middleware or the live production wiring.
func TestOptionalRouteInventory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	type routeContract struct {
		key      string
		boundary string
	}
	modes := []struct {
		name    string
		enable  func(*WebRouterOptions)
		owner   string
		routes  []routeContract
	}{
		{
			name: "bff",
			enable: func(opts *WebRouterOptions) {
				opts.BFFClient = &authbff.Client{}
			},
			owner: "internal/authbff",
			routes: []routeContract{
				{"GET /api/auth/login", "browser-bff"},
				{"GET /api/auth/callback", "browser-bff"},
				{"GET /api/auth/me", "browser-bff"},
				{"POST /api/auth/refresh", "browser-bff"},
				{"POST /api/auth/logout", "browser-bff"},
				{"GET /api/auth/logout/callback", "browser-bff"},
				{"POST /api/auth/backchannel-logout", "oidc-backchannel"},
				{"GET /api/auth/mfa/step-up", "browser-bff"},
			},
		},
		{
			name: "agentCtrl",
			enable: func(opts *WebRouterOptions) {
				opts.AgentCtrl = &agentcontroller.Controller{}
			},
			owner: "internal/agent/controller",
			routes: []routeContract{
				{"POST /api/admin/ai-draft-assist", "content-author"},
				{"POST /api/admin/ai-generate-image", "content-author"},
				{"POST /api/admin/ai-workflows/agent-drafts", "manage-ai"},
				{"GET /api/admin/provider-profiles", "manage-ai"},
				{"GET /api/admin/provider-profiles/export", "manage-ai-recent-mfa"},
				{"POST /api/admin/provider-profiles/import", "manage-ai"},
				{"POST /api/admin/provider-profiles", "manage-ai"},
				{"PUT /api/admin/provider-profiles/:id", "manage-ai"},
				{"DELETE /api/admin/provider-profiles/:id", "manage-ai"},
				{"POST /api/admin/provider-profiles/:id/test", "manage-ai"},
				{"POST /api/admin/provider-profiles/:id/default/:purpose", "manage-ai"},
				{"GET /api/admin/agents", "manage-ai"},
				{"POST /api/admin/agents", "manage-ai"},
				{"GET /api/admin/agents/:id", "manage-ai"},
				{"PUT /api/admin/agents/:id", "manage-ai"},
				{"DELETE /api/admin/agents/:id", "manage-ai"},
				{"POST /api/admin/agents/:id/enable", "manage-ai"},
				{"POST /api/admin/agents/:id/disable", "manage-ai"},
				{"POST /api/admin/agents/:id/run", "manage-ai"},
				{"GET /api/admin/agent-skills", "manage-ai"},
				{"POST /api/admin/agent-skills", "manage-ai"},
				{"GET /api/admin/agent-skills/:id", "manage-ai"},
				{"PUT /api/admin/agent-skills/:id", "manage-ai"},
				{"DELETE /api/admin/agent-skills/:id", "manage-ai"},
				{"GET /api/admin/agent-skills/:id/versions", "manage-ai"},
				{"POST /api/admin/agent-skills/:id/copy", "manage-ai"},
				{"GET /api/admin/agent-skills/:id/export", "manage-ai"},
				{"POST /api/admin/agent-skills/import", "manage-ai"},
				{"GET /api/admin/agent-tools", "manage-ai"},
				{"GET /api/admin/agent-runs", "manage-ai"},
				{"GET /api/admin/agent-runs/:id", "manage-ai"},
				{"DELETE /api/admin/agent-runs/:id", "manage-ai"},
				{"GET /api/admin/agent-approvals", "manage-ai"},
				{"POST /api/admin/agent-approvals/:id/approve", "manage-ai"},
				{"POST /api/admin/agent-approvals/:id/reject", "manage-ai"},
				{"GET /api/admin/ai-workflow-runs/:id/media-candidates", "manage-ai"},
				{"POST /api/admin/ai-workflow-runs/:id/media-candidates/select", "manage-ai"},
				{"POST /api/admin/ai-workflow-runs/:id/media-candidates/apply", "manage-ai"},
				{"POST /api/admin/ai-workflow-runs/:id/media-candidates/reject", "manage-ai"},
				{"GET /api/admin/ai-media-candidates", "manage-ai"},
				{"GET /api/admin/ai-media-generation-reconciliation", "manage-ai"},
				{"POST /api/admin/ai-media-candidates/:id/manual-recovery", "manage-ai-and-site"},
				{"POST /api/admin/ai-media-candidates/:id/review", "manage-ai"},
				{"POST /api/admin/ai-media-candidates/:id/attach-media", "manage-ai"},
				{"POST /api/admin/ai-media-candidates/:id/generate", "manage-ai"},
				{"POST /api/admin/ai-image-tasks/:id/regenerate", "manage-ai"},
				{"POST /api/admin/ai-image-tasks/:id/cancel", "manage-ai"},
				{"POST /api/admin/ai-image-tasks/:id/reject", "manage-ai"},
				{"POST /api/admin/ai-image-tasks/:id/select", "manage-ai"},
				{"POST /api/admin/ai-image-tasks/:id/apply", "manage-ai"},
				{"GET /api/admin/ai-image-tasks/:id/preview", "manage-ai"},
				{"GET /api/admin/ai-image-tasks/:id/events", "manage-ai"},
			},
		},
		{
			name: "workflowCtrl",
			enable: func(opts *WebRouterOptions) {
				opts.WorkflowCtrl = &workflowcontroller.Controller{}
			},
			owner: "internal/workflow/controller",
			routes: []routeContract{
				{"POST /api/ai/webhooks/:event", "inbound-webhook"},
				{"POST /api/admin/ai-workflows/draft", "manage-ai"},
				{"GET /api/admin/ai-workflows", "manage-ai"},
				{"POST /api/admin/ai-workflows", "manage-ai"},
				{"GET /api/admin/ai-workflows/:id", "manage-ai"},
				{"PUT /api/admin/ai-workflows/:id", "manage-ai"},
				{"DELETE /api/admin/ai-workflows/:id", "manage-ai"},
				{"GET /api/admin/ai-workflows/:id/versions", "manage-ai"},
				{"POST /api/admin/ai-workflows/:id/rollback", "manage-ai"},
				{"POST /api/admin/ai-workflows/:id/enable", "manage-ai"},
				{"POST /api/admin/ai-workflows/:id/disable", "manage-ai"},
				{"POST /api/admin/ai-workflows/:id/run", "manage-ai"},
				{"POST /api/admin/ai-workflows/:id/dry-run", "manage-ai"},
				{"POST /api/admin/ai-workflows/:id/preflight", "manage-ai"},
				{"GET /api/admin/ai-workflow-runs", "manage-ai"},
				{"DELETE /api/admin/ai-workflow-runs/:id", "manage-ai"},
				{"POST /api/admin/ai-workflow-runs/:id/cancel", "manage-ai"},
				{"GET /api/admin/ai-workflow-runs/:id/steps", "manage-ai"},
				{"GET /api/admin/ai-workflow-runs/:id/resources", "manage-ai"},
				{"GET /api/admin/ai-workflow-runs/:id/interactions", "manage-ai"},
				{"GET /api/admin/ai-workflow-runs/:id/events", "manage-ai"},
				{"GET /api/admin/ai-interactions/:id", "manage-ai"},
				{"GET /api/admin/ai-interactions", "manage-ai"},
				{"POST /api/admin/ai-interactions/:id/resolve", "manage-ai"},
				{"POST /api/admin/ai-interactions/:id/cancel", "manage-ai"},
				{"POST /api/admin/ai-workflow-runs/:id/retry", "manage-ai"},
				{"POST /api/admin/ai-workflow-events", "manage-ai"},
				{"GET /api/admin/ai-resources/:type", "manage-ai"},
				{"GET /api/admin/ai-workflow-metrics", "manage-ai"},
			},
		},
		{
			name: "operationsCtrl",
			enable: func(opts *WebRouterOptions) {
				opts.OperationsCtrl = &operationscontroller.Controller{}
			},
			owner: "internal/operations/controller",
			routes: []routeContract{
				{"GET /api/admin/ai-suggestions", "manage-ai"},
				{"POST /api/admin/ai-suggestions/refresh", "manage-ai"},
				{"POST /api/admin/ai-suggestions/:id/ignore", "manage-ai"},
				{"POST /api/admin/ai-suggestions/:id/convert", "manage-ai"},
				{"GET /api/admin/ai-editorial-tasks", "manage-ai"},
				{"POST /api/admin/ai-editorial-tasks/:id/status", "manage-ai"},
				{"GET /api/admin/ai-candidates", "manage-ai"},
				{"POST /api/admin/ai-candidates/:id/select", "manage-ai"},
				{"POST /api/admin/ai-feedback", "manage-ai"},
				{"GET /api/admin/ai-outcome-metrics", "manage-ai"},
			},
		},
		{
			name: "knowledgeCtrl",
			enable: func(opts *WebRouterOptions) {
				opts.KnowledgeCtrl = &knowledgecontroller.Controller{}
			},
			owner: "internal/knowledge/controller",
			routes: []routeContract{
				{"GET /api/admin/embedding-profiles", "manage-ai"},
				{"POST /api/admin/embedding-profiles", "manage-ai"},
				{"PUT /api/admin/embedding-profiles/:id", "manage-ai"},
				{"DELETE /api/admin/embedding-profiles/:id", "manage-ai"},
				{"POST /api/admin/embedding-profiles/:id/test", "manage-ai"},
				{"GET /api/admin/ai-index/status", "manage-ai"},
				{"GET /api/admin/ai-index/content", "manage-ai"},
				{"GET /api/admin/ai-index/search", "manage-ai"},
				{"POST /api/admin/ai-index/rebuild", "manage-ai"},
				{"POST /api/admin/ai-index/retry", "manage-ai"},
				{"PUT /api/admin/ai-index/evaluation-cases", "manage-ai"},
				{"POST /api/admin/ai-index/evaluate", "manage-ai"},
			},
		},
	}
	core := gin.New()
	RegisterWebRouterWithOptions(core, coreRouterOptions(t))
	assertCoreRouteInventoryClassification(t, core.Routes())
	coreHandlers := make(map[string]string, len(core.Routes()))
	for _, route := range core.Routes() {
		coreHandlers[route.Method+" "+route.Path] = route.Handler
	}

	type expectedRoute struct {
		owner    string
		boundary string
	}
	for _, selected := range []string{"bff", "agentCtrl", "workflowCtrl", "operationsCtrl", "knowledgeCtrl", "all"} {
		t.Run(selected, func(t *testing.T) {
			opts := coreRouterOptions(t)
			expected := map[string]expectedRoute{}
			for _, mode := range modes {
				if selected != "all" && selected != mode.name {
					continue
				}
				mode.enable(&opts)
				for _, route := range mode.routes {
					if _, exists := expected[route.key]; exists {
						t.Fatalf("duplicate optional contract: %s", route.key)
					}
					if _, exists := coreHandlers[route.key]; exists {
						t.Fatalf("optional contract overlaps core: %s", route.key)
					}
					expected[route.key] = expectedRoute{mode.owner, route.boundary}
				}
			}
			engine := gin.New()
			RegisterWebRouterWithOptions(engine, opts)
			seen := map[string]bool{}
			for _, route := range engine.Routes() {
				key := route.Method + " " + route.Path
				if seen[key] {
					t.Errorf("duplicate registered route: %s", key)
					continue
				}
				seen[key] = true
				if handler, ok := coreHandlers[key]; ok {
					if route.Handler != handler {
						t.Errorf("core route owner changed for %s: %s", key, route.Handler)
					}
					continue
				}
				contract, ok := expected[key]
				if !ok {
					t.Errorf("unreviewed optional route: %s", key)
					continue
				}
				if !strings.Contains(route.Handler, "/"+contract.owner+".") {
					t.Errorf("%s (%s) handler=%q, want owner %s", key, contract.boundary, route.Handler, contract.owner)
				}
			}
			for key := range coreHandlers {
				if !seen[key] {
					t.Errorf("missing core route: %s", key)
				}
			}
			for key, contract := range expected {
				if !seen[key] {
					t.Errorf("missing optional route: %s (%s)", key, contract.boundary)
				}
			}
			t.Logf("registered %d routes (%d core, %d expected optional)", len(seen), len(coreHandlers), len(expected))
		})
	}
}

// Compare actual Gin registrations, not a source regex, against the two
// external capability API families. Internal routes outside these families
// are not automatically promoted to supported external contracts.
func assertExternalCapabilityOpenAPIContract(t *testing.T, routes gin.RoutesInfo) {
	t.Helper()
	raw, err := os.ReadFile("../config/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse OpenAPI: %v", err)
	}
	surface := func(path string) string {
		switch {
		case path == "/external/v1" || strings.HasPrefix(path, "/external/v1/"):
			return "ExternalAPIKey"
		case path == "/admin/external-api" || strings.HasPrefix(path, "/admin/external-api/"):
			return "BlogSessionCookie"
		default:
			return ""
		}
	}
	ginParam := regexp.MustCompile(`:[^/]+`)
	registered := make(map[string]string)
	for _, route := range routes {
		if !strings.HasPrefix(route.Path, "/api/") {
			continue
		}
		path := strings.TrimPrefix(route.Path, "/api")
		security := surface(path)
		if security == "" {
			continue
		}
		path = ginParam.ReplaceAllStringFunc(path, func(param string) string {
			return "{" + strings.TrimPrefix(param, ":") + "}"
		})
		registered[route.Method+" "+path] = security
	}
	if len(registered) < 9 {
		t.Fatalf("external capability registration incomplete: %v", registered)
	}
	documented := make(map[string]bool)
	for path, item := range spec.Paths {
		security := surface(path)
		if security == "" {
			continue
		}
		for method, node := range item {
			switch method {
			case "get", "post", "put", "patch", "delete", "head", "options", "trace":
			default:
				continue
			}
			key := strings.ToUpper(method) + " " + path
			documented[key] = true
			if registered[key] != security {
				t.Errorf("OpenAPI operation not registered: %s", key)
			}
			var operation struct {
				Security []map[string][]string `yaml:"security"`
			}
			if err := node.Decode(&operation); err != nil {
				t.Errorf("%s: invalid operation: %v", key, err)
				continue
			}
			if len(operation.Security) != 1 || len(operation.Security[0]) != 1 {
				t.Errorf("%s: expected exactly one %s security requirement", key, security)
				continue
			}
			if scopes, ok := operation.Security[0][security]; !ok || len(scopes) != 0 {
				t.Errorf("%s: wrong security requirement: %v", key, operation.Security)
			}
		}
	}
	for key := range registered {
		if !documented[key] {
			t.Errorf("registered external capability operation missing from OpenAPI: %s", key)
		}
	}
}

func assertContentRouteOpenAPIContract(t *testing.T, routes gin.RoutesInfo) {
	t.Helper()
	raw, err := os.ReadFile("../config/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse OpenAPI: %v", err)
	}
	// OpenAPI forbids distinct templated paths that have the same hierarchy,
	// even when their parameter names differ (e.g. {id} versus {slugOrID}).
	templated := regexp.MustCompile(`\{[^{}]+\}`)
	shapes := make(map[string]string)
	for path := range spec.Paths {
		shape := templated.ReplaceAllString(path, "{}")
		if previous, ok := shapes[shape]; ok {
			t.Errorf("duplicate OpenAPI path hierarchy: %s and %s", previous, path)
		}
		shapes[shape] = path
	}

	ginParam := regexp.MustCompile(`:[^/]+`)
	registered := make(map[string]bool)
	for _, route := range routes {
		if !strings.HasPrefix(route.Path, "/api/") {
			continue
		}
		path := ginParam.ReplaceAllStringFunc(strings.TrimPrefix(route.Path, "/api"), func(param string) string {
			return "{" + strings.TrimPrefix(param, ":") + "}"
		})
		registered[route.Method+" "+path] = true
	}
	for _, op := range []struct {
		method string
		path   string
	}{
		{"get", "/tags/summary"},
		{"get", "/pages/nav"},
		{"get", "/pages/{slug}"},
		{"get", "/posts/{slugOrID}"},
		{"put", "/posts/{slugOrID}"},
		{"delete", "/posts/{slugOrID}"},
	} {
		key := strings.ToUpper(op.method) + " " + op.path
		if !registered[key] {
			t.Errorf("content operation not registered: %s", key)
		}
		node, ok := spec.Paths[op.path][op.method]
		if !ok || node.Kind != yaml.MappingNode {
			t.Errorf("content operation missing or invalid in OpenAPI: %s", key)
		}
	}
}
