package controller_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/lib/pq"
	"github.com/rushairer/blog-backend/internal/access"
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
	"github.com/rushairer/blog-backend/middleware"
	"github.com/rushairer/blog-backend/router"
	auth "github.com/rushairer/gouno/auth"
)

type coreRoleMatrixRestorer struct{}

func (coreRoleMatrixRestorer) RestoreVersion(context.Context, int64, int64, int64) (*postdomain.Post, error) {
	panic("unexpected Post dispatch")
}

// TestCoreRouterRoleMatrixIntegration uses migrated, disposable PostgreSQL
// and real Gin routes with synthetic trusted BFF claims. No business mutation,
// real token verification or session-store lookup is performed.
func TestCoreRouterRoleMatrixIntegration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testsupport.OpenTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	accessSvc := access.NewService(db, access.Bootstrap{})
	issuer := "https://router-fixture.invalid"
	suffix := fmt.Sprintf("core-role-matrix-%d", time.Now().UnixNano())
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
	admin, _ := seed(access.RoleAdmin, "active")
	editor, _ := seed(access.RoleEditor, "active")
	author, _ := seed(access.RoleAuthor, "active")
	moderator, _ := seed(access.RoleModerator, "active")
	roleless, _ := seed("", "active")
	unbound, _ := seed("", "")
	suspended, _ := seed(access.RoleAdmin, "suspended")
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
	postRepo := postrepository.NewPostRepository(db)
	router.RegisterWebRouterWithOptions(engine, router.WebRouterOptions{
		AuthOptions: middleware.AuthOptions{Issuer: issuer, Audience: "blog-bff", ClientID: "blog-bff"},
		VisitorSecret: "test-secret", MediaDir: t.TempDir(), MediaStore: media.NewLocal(t.TempDir()),
		PostSvc: postservice.NewPostService(postRepo),
		PageSvc: pageservice.NewPageService(pagerepository.NewPageRepository(db)),
		MediaSvc: mediaservice.New(mediarepository.New(db)),
		TaxonomySvc: taxonomyservice.New(taxonomyrepository.New(db)),
		SiteSvc: siteservice.New(siterepository.New(db)),
		CommunitySvc: communityservice.NewCommunityService(communityrepository.NewCommunityRepository(db), postRepo),
		AnalyticsSvc: analyticsservice.New(analyticsrepository.New(db)),
		RecommendationSvc: recommendationservice.New(recommendationrepository.New(db)),
		PostVersionSvc: postversionservice.New(postversionrepository.New(db), coreRoleMatrixRestorer{}),
		Verifier: auth.NewVerifier("http://127.0.0.1:1/jwks"), AccessService: accessSvc,
	})

	// The matrix is explicit policy evidence, not derived from the permission
	// implementation. All identities carry the same untrusted SSO admin role.
	type identity struct {
		name, subject, acr string
		age                time.Duration
	}
	identities := []identity{
		{"admin", admin, "urn:gouno:aal2", 0},
		{"editor", editor, "urn:gouno:aal2", 0},
		{"author", author, "urn:gouno:aal2", 0},
		{"moderator", moderator, "urn:gouno:aal2", 0},
		{"roleless", roleless, "urn:gouno:aal2", 0},
		{"unbound", unbound, "urn:gouno:aal2", 0},
		{"suspended", suspended, "urn:gouno:aal2", 0},
		{"admin-AAL1", admin, "urn:gouno:aal1", 0},
		{"admin-stale-AAL2", admin, "urn:gouno:aal2", 20 * time.Minute},
	}
	type operation struct {
		name, path, dataKey string
		allowed             map[string]bool
		requiresAAL2        bool
	}
	active := map[string]bool{"admin": true, "editor": true, "author": true, "moderator": true, "admin-AAL1": true, "admin-stale-AAL2": true}
	content := map[string]bool{"admin": true, "editor": true, "admin-AAL1": true, "admin-stale-AAL2": true}
	authoring := map[string]bool{"admin": true, "editor": true, "author": true, "admin-AAL1": true, "admin-stale-AAL2": true}
	moderation := map[string]bool{"admin": true, "moderator": true, "admin-AAL1": true, "admin-stale-AAL2": true}
	members := map[string]bool{"admin": true, "admin-AAL1": true, "admin-stale-AAL2": true}
	operations := []operation{
		{"session", "/api/me/blog-session", "principal", active, false},
		{"notifications", "/api/me/notifications", "list", active, false},
		{"posts", "/api/admin/posts", "list", authoring, false},
		{"pages", "/api/admin/pages", "list", content, false},
		{"moderation", "/api/admin/comments", "list", moderation, false},
		{"members", "/api/admin/members", "members", members, true},
		{"audits", "/api/admin/members/audits", "audits", members, true},
	}
	for _, id := range identities {
		for _, op := range operations {
			t.Run(id.name+"/"+op.name, func(t *testing.T) {
				claims = jwt.MapClaims{
					"iss": issuer, "sub": id.subject, "roles": []any{"admin"},
					"acr": id.acr, "amr": []string{"totp"},
					"auth_time": time.Now().Add(-id.age).Unix(),
				}
				want, message := http.StatusOK, ""
				if !op.allowed[id.name] {
					want, message = http.StatusForbidden, "forbidden"
				} else if op.requiresAAL2 && id.acr != "urn:gouno:aal2" {
					want, message = http.StatusForbidden, "multi-factor authentication required"
				}
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, op.path, nil))
				if rec.Code != want {
					t.Fatalf("status=%d want=%d", rec.Code, want)
				}
				var envelope struct {
					Code    int             `json:"code"`
					Message string          `json:"message"`
					Data    json.RawMessage `json:"data"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Code != want {
					t.Fatalf("unexpected envelope code=%d error=%v", envelope.Code, err)
				}
				if want != http.StatusOK {
					if envelope.Message != message || (len(envelope.Data) != 0 && string(envelope.Data) != "null") {
						t.Fatal("denial response did not preserve the fixed message or withhold data")
					}
					return
				}
				var data map[string]json.RawMessage
				if err := json.Unmarshal(envelope.Data, &data); err != nil {
					t.Fatalf("invalid success data: %v", err)
				}
				if _, ok := data[op.dataKey]; !ok {
					t.Fatalf("success response missing %q", op.dataKey)
				}
				if op.name == "session" {
					var snapshot access.Snapshot
					if err := json.Unmarshal(envelope.Data, &snapshot); err != nil || snapshot.Principal.Subject != id.subject || snapshot.Principal.Issuer != issuer || snapshot.MembershipStatus != "active" {
						t.Fatal("session response did not preserve the admitted local identity")
					}
				}
			})
		}
	}
}
