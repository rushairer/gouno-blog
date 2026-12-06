package controller_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/lib/pq"
	"github.com/rushairer/blog-backend/internal/access"
	agentservice "github.com/rushairer/blog-backend/internal/agent"
	agentcontroller "github.com/rushairer/blog-backend/internal/agent/controller"
	analyticsrepository "github.com/rushairer/blog-backend/internal/analytics/repository"
	analyticsservice "github.com/rushairer/blog-backend/internal/analytics/service"
	communityrepository "github.com/rushairer/blog-backend/internal/community/repository"
	communityservice "github.com/rushairer/blog-backend/internal/community/service"
	"github.com/rushairer/blog-backend/internal/media"
	mediarepository "github.com/rushairer/blog-backend/internal/media/repository"
	mediaservice "github.com/rushairer/blog-backend/internal/media/service"
	pagerepository "github.com/rushairer/blog-backend/internal/page/repository"
	pageservice "github.com/rushairer/blog-backend/internal/page/service"
	postdomain "github.com/rushairer/blog-backend/internal/post/domain"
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
	"github.com/rushairer/blog-backend/internal/testsupport"
	providerdomain "github.com/rushairer/blog-backend/internal/provider/domain"
	"github.com/rushairer/blog-backend/middleware"
	"github.com/rushairer/blog-backend/router"
	auth "github.com/rushairer/gouno/auth"
)

type sensitiveRouteRestorer struct{}

func (sensitiveRouteRestorer) RestoreVersion(context.Context, int64, int64, int64) (*postdomain.Post, error) {
	panic("unexpected Post dispatch")
}

type sensitiveProviderProbe struct {
	agentservice.ManagementProviderStore
	reads int
}

func (p *sensitiveProviderProbe) ListProviders(context.Context) ([]*providerdomain.ProviderProfile, error) {
	p.reads++
	return []*providerdomain.ProviderProfile{}, nil
}

// Use the real Gin router and migrated Blog Access persistence, with trusted
// synthetic session claims. The Provider store is a read-only empty probe;
// manual recovery must stop at payload validation, not execute any decision.
func TestAISensitiveRouterAuthorizationIntegration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testsupport.OpenTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	accessSvc := access.NewService(db, access.Bootstrap{})
	issuer := "https://router-fixture.invalid"
	suffix := fmt.Sprintf("ai-sensitive-%d", time.Now().UnixNano())
	var ids []int64
	t.Cleanup(func() {
		for _, query := range []string{
			"DELETE FROM blog_authorization_audits WHERE actor_principal_id=ANY($1) OR target_principal_id=ANY($1)",
			"DELETE FROM blog_role_bindings WHERE membership_id IN (SELECT id FROM blog_memberships WHERE principal_id=ANY($1))",
			"DELETE FROM blog_memberships WHERE principal_id=ANY($1)",
			"DELETE FROM blog_principal_identities WHERE principal_id=ANY($1)",
			"DELETE FROM blog_principals WHERE id=ANY($1)",
		} {
			if _, err := db.ExecContext(context.Background(), query, pq.Array(ids)); err != nil {
				t.Errorf("fixture cleanup: %v", err)
			}
		}
	})
	seed := func(role, status string) (string, int64) {
		t.Helper()
		sub := suffix + "-" + role + "-" + status
		snapshot, err := accessSvc.Resolve(ctx, jwt.MapClaims{"iss": issuer, "sub": sub})
		if err != nil {
			t.Fatal(err)
		}
		id := snapshot.Principal.ID
		ids = append(ids, id)
		if status == "" {
			return sub, id
		}
		var memberID int64
		if err := db.QueryRowContext(ctx, "INSERT INTO blog_memberships(principal_id,status) VALUES($1,$2) RETURNING id", id, status).Scan(&memberID); err != nil {
			t.Fatal(err)
		}
		if role != "" {
			if _, err := db.ExecContext(ctx, "INSERT INTO blog_role_bindings(membership_id,role) VALUES($1,$2)", memberID, role); err != nil {
				t.Fatal(err)
			}
		}
		return sub, id
	}
	admin, adminID := seed(access.RoleAdmin, "active")
	editor, _ := seed(access.RoleEditor, "active")
	author, _ := seed(access.RoleAuthor, "active")
	moderator, _ := seed(access.RoleModerator, "active")
	roleless, _ := seed("", "active")
	unbound, _ := seed("", "")
	suspended, _ := seed(access.RoleAdmin, "suspended")
	probe := &sensitiveProviderProbe{}
	management := agentservice.NewManagementService(agentservice.ManagementServiceDependencies{Providers: probe}, nil, nil, nil, nil)
	engine := gin.New()
	var claims jwt.MapClaims
	const session = "synthetic-session-handle"
	engine.Use(func(c *gin.Context) {
		if claims != nil {
			c.Set("claims", claims)
			c.Set("blog_bff_session_id", session)
		}
		c.Next()
	})
	postRepo := postrepository.NewPostRepository(nil)
	router.RegisterWebRouterWithOptions(engine, router.WebRouterOptions{
		AuthOptions: middleware.AuthOptions{Issuer: issuer, Audience: "blog-bff", ClientID: "blog-bff"},
		VisitorSecret: "test-secret", MediaDir: t.TempDir(), MediaStore: media.NewLocal(t.TempDir()),
		PostSvc: postservice.NewPostService(postRepo),
		PageSvc: pageservice.NewPageService(pagerepository.NewPageRepository(nil)),
		MediaSvc: mediaservice.New(mediarepository.New(nil)),
		TaxonomySvc: taxonomyservice.New(taxonomyrepository.New(nil)),
		SiteSvc: siteservice.New(siterepository.New(nil)),
		CommunitySvc: communityservice.NewCommunityService(communityrepository.NewCommunityRepository(nil), postRepo),
		AnalyticsSvc: analyticsservice.New(analyticsrepository.New(nil)),
		RecommendationSvc: recommendationservice.New(recommendationrepository.New(nil)),
		PostVersionSvc: postversionservice.New(postversionrepository.New(nil), sensitiveRouteRestorer{}),
		AgentCtrl: agentcontroller.New(agentcontroller.Options{Management: management}),
		Verifier: auth.NewVerifier("http://127.0.0.1:1/jwks"), AccessService: accessSvc,
	})

	seedResponse := httptest.NewRecorder()
	engine.ServeHTTP(seedResponse, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	var csrf *http.Cookie
	for _, cookie := range seedResponse.Result().Cookies() {
		if cookie.Name == middleware.BlogCSRFCookie {
			csrf = cookie
			break
		}
	}
	if csrf == nil || csrf.Value == "" {
		t.Fatal("CSRF middleware did not issue a token")
	}

	const exportPath = "/api/admin/provider-profiles/export"
	const listPath = "/api/admin/provider-profiles"
	const recoveryPath = "/api/admin/ai-media-candidates/1/manual-recovery"
	type scenario struct {
		name, method, path, subject, acr string
		age                              time.Duration
		csrf, navigation                 bool
		status, reads                    int
		message                          string
	}
	cases := []scenario{
		{"export-local-editor", "GET", exportPath, editor, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"list-local-editor", "GET", listPath, editor, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"export-local-author", "GET", exportPath, author, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"list-local-author", "GET", listPath, author, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"export-local-moderator", "GET", exportPath, moderator, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"list-local-moderator", "GET", listPath, moderator, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"export-active-without-role", "GET", exportPath, roleless, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"list-active-without-role", "GET", listPath, roleless, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"export-without-membership", "GET", exportPath, unbound, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"list-without-membership", "GET", listPath, unbound, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"list-suspended-admin", "GET", listPath, suspended, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"export-suspended-admin", "GET", exportPath, suspended, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"export-AAL1", "GET", exportPath, admin, "urn:gouno:aal1", 0, true, false, 403, 0, "multi-factor authentication required"},
		{"export-stale-XHR", "GET", exportPath, admin, "urn:gouno:aal2", 20*time.Minute, true, false, 403, 0, "recent multi-factor authentication required"},
		{"export-stale-navigation", "GET", exportPath, admin, "urn:gouno:aal2", 20*time.Minute, true, true, 303, 0, ""},
		{"list-stale-AAL2", "GET", listPath, admin, "urn:gouno:aal2", 20*time.Minute, true, false, 200, 1, ""},
		{"export-fresh-AAL2", "GET", exportPath, admin, "urn:gouno:aal2", 0, true, false, 200, 1, ""},
		{"recovery-local-editor", "POST", recoveryPath, editor, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"recovery-suspended-admin", "POST", recoveryPath, suspended, "urn:gouno:aal2", 0, true, false, 403, 0, "forbidden"},
		{"recovery-AAL1", "POST", recoveryPath, admin, "urn:gouno:aal1", 0, true, false, 403, 0, "multi-factor authentication required"},
		{"recovery-stale", "POST", recoveryPath, admin, "urn:gouno:aal2", 20*time.Minute, true, false, 403, 0, "recent multi-factor authentication required"},
		{"recovery-no-CSRF", "POST", recoveryPath, admin, "urn:gouno:aal2", 0, false, false, 403, 0, "CSRF token mismatch"},
		{"recovery-fresh-invalid-evidence", "POST", recoveryPath, admin, "urn:gouno:aal2", 0, true, false, 400, 0, "invalid manual recovery evidence"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims = jwt.MapClaims{
				"iss": issuer, "sub": tc.subject, "roles": []any{"admin"},
				"acr": tc.acr, "amr": []string{"totp"},
				"auth_time": time.Now().Add(-tc.age).Unix(),
			}
			before := probe.reads
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			if tc.csrf {
				req.AddCookie(csrf)
				req.Header.Set("X-CSRF-Token", csrf.Value)
			}
			if tc.navigation {
				req.Header.Set("Sec-Fetch-Mode", "navigate")
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			if rec.Code != tc.status || probe.reads-before != tc.reads {
				t.Fatalf("status=%d want=%d provider reads=%d want=%d", rec.Code, tc.status, probe.reads-before, tc.reads)
			}
			if tc.message != "" {
				var envelope struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Code != tc.status || envelope.Message != tc.message {
					t.Fatalf("unexpected denial envelope: %#v (decode error: %v)", envelope, err)
				}
			}
			if tc.navigation && rec.Header().Get("Location") != "/admin/ai-ops?mfa_step_up=1" {
				t.Fatal("stale export navigation did not request step-up")
			}
			if tc.path == exportPath && tc.status == 200 {
				if rec.Header().Get("Content-Disposition") != `attachment; filename="model-connections.json"` || strings.TrimSpace(rec.Body.String()) != "[]" {
					t.Fatal("fresh export did not return the empty fixture download")
				}
			} else if rec.Header().Get("Content-Disposition") != "" {
				t.Fatal("non-export response unexpectedly contains a download header")
			}
		})
	}

	// Only the admitted, malformed recovery may generate a failed audit.
	// No request can execute a recovery decision or record a success.
	var total, failed int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE result='failed')
		FROM blog_authorization_audits WHERE actor_principal_id=$1 AND action=$2`,
		adminID, "POST /api/admin/ai-media-candidates/:id/manual-recovery").Scan(&total, &failed); err != nil {
		t.Fatal(err)
	}
	if total != 1 || failed != 1 {
		t.Fatalf("manual recovery audit total=%d failed=%d, want one failed audit only", total, failed)
	}

	// Keep the same trusted session projection across requests, with no SSO
	// role claim. Change only disposable local authorization fixture rows.
	// This exercises fresh request-time resolution, not role-management
	// mutation or concurrent in-flight revocation semantics.
	t.Run("same-session-local-role-refresh", func(t *testing.T) {
		claims = jwt.MapClaims{
			"iss": issuer, "sub": admin,
			"acr": "urn:gouno:aal2", "amr": []string{"totp"},
			"auth_time": time.Now().Unix(),
		}
		check := func(want int) {
			t.Helper()
			for _, path := range []string{listPath, exportPath} {
				before := probe.reads
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				wantReads := 0
				if want == http.StatusOK {
					wantReads = 1
				}
				if rec.Code != want || probe.reads-before != wantReads {
					t.Fatalf("%s status=%d want=%d provider reads=%d want=%d", path, rec.Code, want, probe.reads-before, wantReads)
				}
				if want == http.StatusForbidden {
					var envelope struct {
						Code    int    `json:"code"`
						Message string `json:"message"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Code != want || envelope.Message != "forbidden" {
						t.Fatalf("%s unexpected denial envelope: %#v (decode error: %v)", path, envelope, err)
					}
					if rec.Header().Get("Content-Disposition") != "" {
						t.Fatal("denied request returned a download header")
					}
				}
			}
		}
		change := func(query string, args ...any) {
			t.Helper()
			result, err := db.ExecContext(ctx, query, args...)
			if err != nil {
				t.Fatal(err)
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				t.Fatalf("fixture change affected %d rows, error=%v; want exactly one", n, err)
			}
		}
		const changeRole = `UPDATE blog_role_bindings SET role=$2
			WHERE membership_id=(SELECT id FROM blog_memberships WHERE principal_id=$1) AND role=$3`
		const bumpVersion = `UPDATE blog_memberships SET authorization_version=authorization_version+1 WHERE principal_id=$1`
		const changeStatus = `UPDATE blog_memberships SET status=$2, authorization_version=authorization_version+1 WHERE principal_id=$1`

		check(http.StatusOK)
		change(changeRole, adminID, access.RoleEditor, access.RoleAdmin)
		change(bumpVersion, adminID)
		check(http.StatusForbidden)
		change(changeRole, adminID, access.RoleAdmin, access.RoleEditor)
		change(bumpVersion, adminID)
		check(http.StatusOK)
		change(changeStatus, adminID, "suspended")
		check(http.StatusForbidden)
		change(changeStatus, adminID, "active")
		check(http.StatusOK)
	})
}
