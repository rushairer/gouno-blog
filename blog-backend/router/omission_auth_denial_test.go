package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	agentcontroller "github.com/rushairer/blog-backend/internal/agent/controller"
	"github.com/rushairer/blog-backend/internal/authbff"
	knowledgecontroller "github.com/rushairer/blog-backend/internal/knowledge/controller"
	operationscontroller "github.com/rushairer/blog-backend/internal/operations/controller"
	workflowcontroller "github.com/rushairer/blog-backend/internal/workflow/controller"
	"github.com/rushairer/blog-backend/middleware"
)

// Exercise the real router and middleware for reviewed protected omissions.
// The zero-value controllers are registration fixtures, not business mocks.
// No session cookie or BFF claims are provided; no provider or database
// operation is expected. This does not establish authenticated permissions.
func TestReviewedOmissionAnonymousDenial(t *testing.T) {
	gin.SetMode(gin.TestMode)
	opts := coreRouterOptions(t)
	opts.BFFClient = &authbff.Client{}
	opts.AgentCtrl = &agentcontroller.Controller{}
	opts.WorkflowCtrl = &workflowcontroller.Controller{}
	opts.OperationsCtrl = &operationscontroller.Controller{}
	opts.KnowledgeCtrl = &knowledgecontroller.Controller{}
	engine := gin.New()
	RegisterWebRouterWithOptions(engine, opts)

	// Obtain a genuine CSRF token from the actual middleware so unsafe
	// requests with valid CSRF reach the session gate rather than a 403.
	seed := httptest.NewRecorder()
	engine.ServeHTTP(seed, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var csrf *http.Cookie
	for _, cookie := range seed.Result().Cookies() {
		if cookie.Name == middleware.BlogCSRFCookie {
			csrf = cookie
			break
		}
	}
	if csrf == nil || csrf.Value == "" {
		t.Fatal("CSRF middleware did not issue a token")
	}

	core := reviewedCoreOmissions(t, engine.Routes())
	ai := reviewedAIOmissions(t, engine.Routes())
	var protected []string
	for _, key := range core {
		// The only reviewed public omission is the view interaction.
		if key == "POST /api/posts/:slugOrID/view" {
			continue
		}
		protected = append(protected, key)
	}
	if len(protected) != 17 || len(ai) != 68 {
		t.Fatalf("reviewed protected omissions changed: core=%d AI=%d", len(protected), len(ai))
	}
	protected = append(protected, ai...)
	for _, key := range protected {
		t.Run(key, func(t *testing.T) {
			method, template, ok := strings.Cut(key, " ")
			if !ok {
				t.Fatalf("invalid operation key %q", key)
			}
			segments := strings.Split(template, "/")
			for i, segment := range segments {
				if strings.HasPrefix(segment, ":") {
					segments[i] = "1"
				}
			}
			path := strings.Join(segments, "/")
			check := func(name string, validCSRF, bearer bool, status int, message string) {
				t.Helper()
				t.Run(name, func(t *testing.T) {
					req := httptest.NewRequest(method, path, nil)
					if validCSRF {
						req.AddCookie(csrf)
						req.Header.Set("X-CSRF-Token", csrf.Value)
					}
					if bearer {
						req.Header.Set("Authorization", "Bearer fixture-not-a-session")
					}
					rec := httptest.NewRecorder()
					engine.ServeHTTP(rec, req)
					if rec.Code != status {
						t.Fatalf("status=%d, want %d", rec.Code, status)
					}
					var envelope struct {
						Code    int    `json:"code"`
						Message string `json:"message"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
						t.Fatalf("decode denial envelope: %v", err)
					}
					if envelope.Code != status || envelope.Message != message {
						t.Fatalf("unexpected denial envelope: %#v", envelope)
					}
				})
			}
			check("no-session", true, false, http.StatusUnauthorized, "Blog BFF session required")
			check("bearer-is-not-session", true, true, http.StatusUnauthorized, "Blog BFF session required")
			if method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
				check("missing-csrf", false, false, http.StatusForbidden, "CSRF token mismatch")
			}
		})
	}
}
