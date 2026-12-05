package router

import (
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	agentcontroller "github.com/rushairer/blog-backend/internal/agent/controller"
	"github.com/rushairer/blog-backend/internal/authbff"
	knowledgecontroller "github.com/rushairer/blog-backend/internal/knowledge/controller"
	operationscontroller "github.com/rushairer/blog-backend/internal/operations/controller"
	workflowcontroller "github.com/rushairer/blog-backend/internal/workflow/controller"
	"go.yaml.in/yaml/v3"
)

// This baseline tracks existing documentation debt, not a public SDK contract.
// Registration-only fixture: Connector is intentionally not enabled.
func TestOpenAPIRouteDriftLedger(t *testing.T) {
	gin.SetMode(gin.TestMode)
	opts := coreRouterOptions(t)
	opts.BFFClient = &authbff.Client{}
	opts.AgentCtrl = &agentcontroller.Controller{}
	opts.WorkflowCtrl = &workflowcontroller.Controller{}
	opts.OperationsCtrl = &operationscontroller.Controller{}
	opts.KnowledgeCtrl = &knowledgecontroller.Controller{}
	engine := gin.New()
	RegisterWebRouterWithOptions(engine, opts)
	registered := map[string]bool{}
	for _, route := range engine.Routes() {
		key := route.Method + " " + route.Path
		if registered[key] {
			t.Fatalf("duplicate registration: %s", key)
		}
		registered[key] = true
	}

	raw, err := os.ReadFile("../config/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	documented := documentedRouteKeys(t, raw)
	// Infrastructure and BFF are not external capability operations.
	// Compatibility aliases are deliberately tracked separately.
	infrastructure := []string{
		"GET /",
		"GET /healthz",
		"GET /media/:filename",
		"GET /swagger",
		"GET /swagger/",
		"GET /swagger/openapi.yaml",
		"GET /test/alive",
		"HEAD /media/:filename",
	}
	browser := []string{
		"GET /api/auth/callback",
		"GET /api/auth/login",
		"GET /api/auth/logout/callback",
		"GET /api/auth/me",
		"GET /api/auth/mfa/step-up",
		"GET /api/me/blog-session",
		"POST /api/auth/backchannel-logout",
		"POST /api/auth/logout",
		"POST /api/auth/refresh",
	}
	compatibility := []string{
		"DELETE /api/me/notifications/clear-all",
		"POST /api/posts/:slugOrID/like",
	}
	// Reviewed core omissions remain part of the drift ledger. Ownership is
	// checked against actual Gin handlers and the explicit core trust inventory;
	// schema/response acceptance is a separate task.
	reviewedCore := reviewedCoreOmissions(t, engine.Routes())
	// Reviewed AI omissions are internal Blog browser contracts, not machine APIs.
	reviewedAI := reviewedAIOmissions(t, engine.Routes())
	// These documented operations belong to the frozen Connector surface.
	// No claim is made about their runtime registration in this fixture.
	heldConnector := []string{
		"GET /api/admin/ai-connector-outbox",
		"GET /api/admin/ai-connectors",
		"POST /api/admin/ai-connector-outbox",
		"POST /api/admin/ai-connector-outbox/:id/approve",
		"POST /api/admin/ai-connector-outbox/:id/deliver-mock",
		"POST /api/admin/ai-connector-outbox/:id/retry",
		"POST /api/admin/ai-connector-outbox/:id/revoke",
		"POST /api/admin/ai-connectors",
	}
	// The old visibility operation has no matching registration in this
	// fixture. Review consumers before removing or replacing its contract.
	stale := []string{
		"PUT /api/comments/:id/visibility",
	}
	expectedMissing := routeLedgerSet(t, infrastructure, browser, compatibility, reviewedCore, reviewedAI)
	expectedDocumentOnly := routeLedgerSet(t, heldConnector, stale)
	for _, issue := range routeSetDifferences(expectedMissing, routeSetSubtract(registered, documented)) {
		t.Error("runtime-only: " + issue)
	}
	for _, issue := range routeSetDifferences(expectedDocumentOnly, routeSetSubtract(documented, registered)) {
		t.Error("document-only: " + issue)
	}
	t.Logf("route ledger: %d registered, %d documented, %d matched, %d runtime-only, %d document-only",
		len(registered), len(documented), len(registered)-len(routeSetSubtract(registered, documented)),
		len(routeSetSubtract(registered, documented)), len(routeSetSubtract(documented, registered)))
}

func documentedRouteKeys(t *testing.T, raw []byte) map[string]bool {
	t.Helper()
	type server struct {
		URL string `yaml:"url"`
	}
	var spec struct {
		Servers []server                       `yaml:"servers"`
		Paths   map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse OpenAPI: %v", err)
	}
	if len(spec.Servers) != 1 || spec.Servers[0].URL != "https://blog.dev.local/api" {
		t.Fatal("review changed default OpenAPI server before reconciling route paths")
	}
	parameter := regexp.MustCompile(`\{([^{}]+)\}`)
	result := map[string]bool{}
	for path, item := range spec.Paths {
		if !strings.HasPrefix(path, "/") {
			t.Fatalf("invalid OpenAPI path: %q", path)
		}
		for method, node := range item {
			switch method {
			case "parameters", "summary", "description":
				continue
			case "get", "post", "put", "delete", "patch", "head", "options", "trace":
			default:
				t.Fatalf("unreviewed OpenAPI path item field: %s %s", path, method)
			}
			if node.Kind != yaml.MappingNode {
				t.Fatalf("invalid operation: %s %s", method, path)
			}
			var operation struct {
				Servers []server `yaml:"servers"`
			}
			if err := node.Decode(&operation); err != nil {
				t.Fatalf("decode operation %s %s: %v", method, path, err)
			}
			prefix := "/api"
			if len(operation.Servers) != 0 {
				if len(operation.Servers) != 1 || operation.Servers[0].URL != "https://blog.dev.local" ||
					method != "get" || (path != "/feed.xml" && path != "/rss" && path != "/sitemap.xml") {
					t.Fatalf("unreviewed operation server: %s %s", method, path)
				}
				prefix = ""
			}
			key := strings.ToUpper(method) + " " + prefix + parameter.ReplaceAllString(path, ":$1")
			if result[key] {
				t.Fatalf("duplicate OpenAPI operation: %s", key)
			}
			result[key] = true
		}
	}
	return result
}

func routeLedgerSet(t *testing.T, groups ...[]string) map[string]bool {
	t.Helper()
	result := map[string]bool{}
	for _, group := range groups {
		for _, key := range group {
			if result[key] {
				t.Fatalf("duplicate ledger entry: %s", key)
			}
			result[key] = true
		}
	}
	return result
}

func routeSetSubtract(left, right map[string]bool) map[string]bool {
	result := map[string]bool{}
	for key := range left {
		if !right[key] {
			result[key] = true
		}
	}
	return result
}

func routeSetDifferences(expected, actual map[string]bool) []string {
	var issues []string
	for key := range routeSetSubtract(actual, expected) {
		issues = append(issues, "unreviewed operation: "+key)
	}
	for key := range routeSetSubtract(expected, actual) {
		issues = append(issues, "obsolete ledger entry: "+key)
	}
	sort.Strings(issues)
	return issues
}

func TestRouteDriftLedgerRejectsNewAndObsoleteEntries(t *testing.T) {
	old := http.MethodGet + " /api/old"
	newKey := http.MethodPost + " /api/new"
	issues := routeSetDifferences(map[string]bool{old: true}, map[string]bool{newKey: true})
	if len(issues) != 2 || issues[0] != "obsolete ledger entry: "+old || issues[1] != "unreviewed operation: "+newKey {
		t.Fatalf("drift not detected in both directions: %v", issues)
	}
	if issues := routeSetDifferences(map[string]bool{old: true}, map[string]bool{old: true}); len(issues) != 0 {
		t.Fatalf("unchanged ledger rejected: %v", issues)
	}
}

// These are existing Blog browser operations, not External Capability v1
// operations. The public view counter is an interactive Blog operation.
func reviewedCoreOmissions(t *testing.T, routes gin.RoutesInfo) []string {
	t.Helper()
	groups := []struct {
		owner string
		class string
		keys  []string
	}{
		{"access", "staff-session", []string{
			"GET /api/admin/members",
			"GET /api/admin/members/audits",
			"PUT /api/admin/members/:principalID",
			"POST /api/admin/members/:principalID/transfer-owner",
		}},
		{"page", "staff-session", []string{
			"GET /api/admin/pages",
			"GET /api/admin/pages/:id",
			"POST /api/admin/pages",
			"PUT /api/admin/pages/:id",
			"DELETE /api/admin/pages/:id",
		}},
		{"post", "staff-session", []string{
			"GET /api/admin/posts/:id",
			"POST /api/admin/posts/batch",
		}},
		{"taxonomy", "staff-session", []string{
			"PUT /api/admin/tags/:name",
			"POST /api/admin/tags/merge",
			"DELETE /api/admin/tags/:name",
		}},
		{"community", "member-session", []string{
			"DELETE /api/me/notifications",
			"DELETE /api/me/notifications/:id",
			"POST /api/me/notifications/batch-delete",
		}},
		{"analytics", "public-blog", []string{
			"POST /api/posts/:slugOrID/view",
		}},
	}
	handlers := make(map[string]string, len(routes))
	for _, route := range routes {
		handlers[route.Method+" "+route.Path] = route.Handler
	}
	var reviewed []string
	for _, group := range groups {
		for _, key := range group.keys {
			method, path, ok := strings.Cut(key, " ")
			if !ok || coreRouteClass(method, path) != group.class {
				t.Errorf("reviewed core omission %s no longer has trust class %s", key, group.class)
			}
			if !strings.Contains(handlers[key], "/internal/"+group.owner+"/controller.") {
				t.Errorf("reviewed core omission %s has unexpected handler %q (want %s)", key, handlers[key], group.owner)
			}
			reviewed = append(reviewed, key)
		}
	}
	return reviewed
}

// The explicit ownership and handler baseline is reviewed against web.go.
// Boundary labels describe the existing route groups, not middleware execution.
func reviewedAIOmissions(t *testing.T, routes gin.RoutesInfo) []string {
	t.Helper()
	type operation struct {
		key    string
		method string
	}
	groups := []struct {
		owner    string
		boundary string
		ops      []operation
	}{
		{"agent", "content-author", []operation{
			{"POST /api/admin/ai-draft-assist", "DraftAssist"},
			{"POST /api/admin/ai-generate-image", "GenerateImage"},
		}},
		{"agent", "manage-ai", []operation{
			{"DELETE /api/admin/agent-runs/:id", "DeleteRun"},
			{"GET /api/admin/agent-skills/:id/export", "ExportSkill"},
			{"GET /api/admin/agent-skills/:id/versions", "ListSkillVersions"},
			{"GET /api/admin/ai-image-tasks/:id/events", "ImageTaskEvents"},
			{"GET /api/admin/ai-image-tasks/:id/preview", "PreviewImageTask"},
			{"GET /api/admin/ai-media-candidates", "ListMediaCandidates"},
			{"GET /api/admin/ai-media-generation-reconciliation", "ListMediaGenerationReconciliation"},
			{"GET /api/admin/ai-workflow-runs/:id/media-candidates", "WorkflowRunMediaCandidates"},
			{"POST /api/admin/agent-skills/import", "ImportSkill"},
			{"POST /api/admin/ai-image-tasks/:id/apply", "ApplyImageTask"},
			{"POST /api/admin/ai-image-tasks/:id/cancel", "CancelImageTask"},
			{"POST /api/admin/ai-image-tasks/:id/regenerate", "RegenerateImageTask"},
			{"POST /api/admin/ai-image-tasks/:id/reject", "RejectImageTask"},
			{"POST /api/admin/ai-image-tasks/:id/select", "SelectImageTask"},
			{"POST /api/admin/ai-media-candidates/:id/attach-media", "AttachMediaAsset"},
			{"POST /api/admin/ai-media-candidates/:id/generate", "GenerateMediaCandidate"},
			{"POST /api/admin/ai-media-candidates/:id/review", "ReviewMediaCandidate"},
			{"POST /api/admin/ai-workflow-runs/:id/media-candidates/apply", "ApplyWorkflowImageTasks"},
			{"POST /api/admin/ai-workflow-runs/:id/media-candidates/reject", "RejectWorkflowImageTasks"},
			{"POST /api/admin/ai-workflow-runs/:id/media-candidates/select", "SelectWorkflowImageTasks"},
			{"POST /api/admin/ai-workflows/agent-drafts", "DraftWorkflowAgents"},
			{"POST /api/admin/provider-profiles/:id/default/:purpose", "SetDefaultProvider"},
			{"POST /api/admin/provider-profiles/import", "ImportProviders"},
		}},
		{"agent", "manage-ai-and-site", []operation{
			{"POST /api/admin/ai-media-candidates/:id/manual-recovery", "ReleaseUncertainImageTask"},
		}},
		{"agent", "manage-ai-recent-mfa", []operation{
			{"GET /api/admin/provider-profiles/export", "ExportProviders"},
		}},
		{"knowledge", "manage-ai", []operation{
			{"DELETE /api/admin/embedding-profiles/:id", "DeleteEmbeddingProfile"},
			{"GET /api/admin/ai-index/content", "ListIndexContent"},
			{"GET /api/admin/ai-index/search", "SearchIndex"},
			{"GET /api/admin/ai-index/status", "IndexStatus"},
			{"GET /api/admin/embedding-profiles", "ListEmbeddingProfiles"},
			{"POST /api/admin/ai-index/evaluate", "EvaluateIndex"},
			{"POST /api/admin/ai-index/rebuild", "RebuildIndex"},
			{"POST /api/admin/ai-index/retry", "RetryIndex"},
			{"POST /api/admin/embedding-profiles", "CreateEmbeddingProfile"},
			{"POST /api/admin/embedding-profiles/:id/test", "TestEmbeddingProfile"},
			{"PUT /api/admin/ai-index/evaluation-cases", "ReplaceIndexEvaluation"},
			{"PUT /api/admin/embedding-profiles/:id", "UpdateEmbeddingProfile"},
		}},
		{"operations", "manage-ai", []operation{
			{"GET /api/admin/ai-candidates", "ListCandidateSets"},
			{"GET /api/admin/ai-editorial-tasks", "ListEditorialTasks"},
			{"GET /api/admin/ai-outcome-metrics", "OutcomeMetrics"},
			{"GET /api/admin/ai-suggestions", "ListSuggestions"},
			{"POST /api/admin/ai-candidates/:id/select", "SelectCandidate"},
			{"POST /api/admin/ai-editorial-tasks/:id/status", "UpdateEditorialTaskStatus"},
			{"POST /api/admin/ai-feedback", "SaveFeedback"},
			{"POST /api/admin/ai-suggestions/:id/convert", "ConvertSuggestion"},
			{"POST /api/admin/ai-suggestions/:id/ignore", "IgnoreSuggestion"},
			{"POST /api/admin/ai-suggestions/refresh", "RefreshSuggestions"},
		}},
		{"workflow", "manage-ai", []operation{
			{"DELETE /api/admin/ai-workflow-runs/:id", "DeleteWorkflowRun"},
			{"DELETE /api/admin/ai-workflows/:id", "DeleteWorkflow"},
			{"GET /api/admin/ai-interactions", "ListPendingInteractions"},
			{"GET /api/admin/ai-interactions/:id", "GetInteraction"},
			{"GET /api/admin/ai-workflow-metrics", "WorkflowMetrics"},
			{"GET /api/admin/ai-workflow-runs", "ListWorkflowRuns"},
			{"GET /api/admin/ai-workflow-runs/:id/events", "WorkflowRunEvents"},
			{"GET /api/admin/ai-workflow-runs/:id/interactions", "WorkflowRunInteractions"},
			{"GET /api/admin/ai-workflow-runs/:id/steps", "WorkflowRunSteps"},
			{"GET /api/admin/ai-workflows/:id", "GetWorkflow"},
			{"GET /api/admin/ai-workflows/:id/versions", "ListWorkflowVersions"},
			{"POST /api/admin/ai-interactions/:id/cancel", "CancelInteraction"},
			{"POST /api/admin/ai-interactions/:id/resolve", "ResolveInteraction"},
			{"POST /api/admin/ai-workflow-runs/:id/cancel", "CancelWorkflowRun"},
			{"POST /api/admin/ai-workflows/:id/disable", "DisableWorkflow"},
			{"POST /api/admin/ai-workflows/:id/enable", "EnableWorkflow"},
			{"POST /api/admin/ai-workflows/:id/preflight", "PreflightWorkflow"},
			{"POST /api/admin/ai-workflows/:id/rollback", "RollbackWorkflow"},
			{"POST /api/admin/ai-workflows/draft", "DraftWorkflow"},
		}},
	}
	handlers := make(map[string]string, len(routes))
	for _, route := range routes {
		handlers[route.Method+" "+route.Path] = route.Handler
	}
	var reviewed []string
	for _, group := range groups {
		for _, op := range group.ops {
			if !aiOmissionHandlerMatches(handlers[op.key], group.owner, op.method) {
				t.Errorf("reviewed AI omission %s (%s) handler=%q, want %s.%s", op.key, group.boundary, handlers[op.key], group.owner, op.method)
			}
			reviewed = append(reviewed, op.key)
		}
	}
	return reviewed
}

func aiOmissionHandlerMatches(handler, owner, method string) bool {
	return strings.Contains(handler, "/internal/"+owner+"/controller.") && strings.HasSuffix(handler, "."+method+"-fm")
}

func TestAIOmissionHandlerIdentity(t *testing.T) {
	const prefix = "github.com/rushairer/blog-backend/internal/"
	for _, tc := range []struct {
		name    string
		handler string
		want    bool
	}{
		{"correct", prefix + "agent/controller.(*Controller).ReleaseUncertainImageTask-fm", true},
		{"missing", "", false},
		{"wrong owner", prefix + "workflow/controller.(*Controller).ReleaseUncertainImageTask-fm", false},
		{"wrong method", prefix + "agent/controller.(*Controller).GenerateMediaCandidate-fm", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := aiOmissionHandlerMatches(tc.handler, "agent", "ReleaseUncertainImageTask"); got != tc.want {
				t.Fatalf("handler match=%v, want %v", got, tc.want)
			}
		})
	}
}
