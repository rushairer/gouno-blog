package controller_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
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
	"github.com/rushairer/blog-backend/internal/dbtx"
	externalcontroller "github.com/rushairer/blog-backend/internal/externalcapability/controller"
	externaldomain "github.com/rushairer/blog-backend/internal/externalcapability/domain"
	externalrepository "github.com/rushairer/blog-backend/internal/externalcapability/repository"
	externalservice "github.com/rushairer/blog-backend/internal/externalcapability/service"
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
	"github.com/rushairer/blog-backend/internal/tool"
	"github.com/rushairer/blog-backend/middleware"
	"github.com/rushairer/blog-backend/router"
	auth "github.com/rushairer/gouno/auth"
	"go.yaml.in/yaml/v3"
)
type adminRouteRestorer struct{}

func (adminRouteRestorer) RestoreVersion(context.Context, int64, int64, int64) (*postdomain.Post, error) {
	panic("unexpected Post dispatch")
}

// Deliberately stub the business port, not the actual router or Access
// middleware. Denied requests must never call any of these methods.
type adminRouteProbe struct {
	externalcontroller.CapabilityService
	management     *externalservice.ManagementTransactions
	calls          []string
	actor          int64
	clientID       int64
	failCreate     bool
	uncertainRotate bool
}

func (s *adminRouteProbe) ExternalCatalog() []tool.CatalogItem {
	s.calls = append(s.calls, "catalog")
	return []tool.CatalogItem{}
}

func (s *adminRouteProbe) ListClients(context.Context) ([]externaldomain.Client, error) {
	s.calls = append(s.calls, "list")
	return []externaldomain.Client{}, nil
}

func (s *adminRouteProbe) ListAudits(context.Context, int64, int) ([]externaldomain.InvocationAudit, error) {
	s.calls = append(s.calls, "audits")
	return []externaldomain.InvocationAudit{}, nil
}

func (s *adminRouteProbe) CreateClient(ctx context.Context, audit access.SecurityAudit, name string, capabilities []string, enabled bool, limit int, expires *time.Time) (*externaldomain.CreatedClient, error) {
	s.calls = append(s.calls, "create")
	s.actor = audit.ActorPrincipalID
	if s.failCreate {
		return nil, externalservice.ErrInvalid
	}
	item, err := s.management.CreateClient(ctx, audit, name, capabilities, enabled, limit, expires)
	if err == nil {
		s.clientID = item.Client.ID
	}
	return item, err
}

func (s *adminRouteProbe) UpdateClient(ctx context.Context, audit access.SecurityAudit, id int64, name string, capabilities []string, enabled bool, limit int, expires *time.Time) (*externaldomain.Client, error) {
	s.calls = append(s.calls, "update")
	return s.management.UpdateClient(ctx, audit, id, name, capabilities, enabled, limit, expires)
}

func (s *adminRouteProbe) RotateClientKey(ctx context.Context, audit access.SecurityAudit, id int64) (*externaldomain.CreatedClient, error) {
	s.calls = append(s.calls, "rotate")
	if s.uncertainRotate {
		return nil, errors.Join(externalservice.ErrManagementCommitUncertain, externalservice.ErrInvalid, errors.New("private-fixture"))
	}
	return s.management.RotateClientKey(ctx, audit, id)
}

func (s *adminRouteProbe) RevokeClient(ctx context.Context, audit access.SecurityAudit, id int64) error {
	s.calls = append(s.calls, "revoke")
	return s.management.RevokeClient(ctx, audit, id)
}

// A trusted test middleware simulates the already-verified BFF projection.
// This does not test OIDC token verification or session cookie lookup. The
// production router, CSRF, Access service, AAL2, freshness and audit insert
// execute unchanged against a migrated disposable PostgreSQL database.
func TestExternalAdminRouterAuthorizationIntegration(t *testing.T) {
	db := testsupport.OpenTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	accessSvc := access.NewService(db, access.Bootstrap{})
	issuer := "https://router-fixture.invalid"
	suffix := fmt.Sprintf("external-admin-%d", time.Now().UnixNano())
	var ids []int64
	t.Cleanup(func() {
		for _, query := range []string{
			"DELETE FROM external_api_clients WHERE created_by_principal_id=ANY($1)",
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
		var memberID int64
		if err := db.QueryRowContext(ctx, "INSERT INTO blog_memberships(principal_id,status) VALUES($1,$2) RETURNING id", id, status).Scan(&memberID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, "INSERT INTO blog_role_bindings(membership_id,role) VALUES($1,$2)", memberID, role); err != nil {
			t.Fatal(err)
		}
		return sub, id
	}
	admin, adminID := seed(access.RoleAdmin, "active")
	editor, _ := seed(access.RoleEditor, "active")
	suspended, _ := seed(access.RoleAdmin, "suspended")
	externalRepo := externalrepository.New(db)
	externalSvc := externalservice.New(externalRepo, nil, nil, nil)
	management := externalservice.NewManagementTransactions(externalSvc, externalRepo, dbtx.NewTransactor(db, nil), accessSvc)
	probe := &adminRouteProbe{management: management}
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
		PostVersionSvc: postversionservice.New(postversionrepository.New(nil), adminRouteRestorer{}),
		ExternalCtrl: externalcontroller.New(probe, probe),
		Verifier: auth.NewVerifier("http://127.0.0.1:1/jwks"), AccessService: accessSvc,
	})
	const root = "/api/admin/external-api"
	ops := []struct {
		name, method, path, template, body string
		status int
	}{
		{"catalog", "GET", "/capabilities", "/capabilities", "", 200},
		{"list", "GET", "/clients", "/clients", "", 200},
		{"audits", "GET", "/audits", "/audits", "", 200},
		{"create", "POST", "/clients", "/clients", "{\"name\":\"fixture\"}", 201},
		{"update", "PUT", "/clients/17", "/clients/:id", "{\"name\":\"fixture\",\"enabled\":true}", 200},
		{"rotate", "POST", "/clients/17/rotate", "/clients/:id/rotate", "", 200},
		{"revoke", "DELETE", "/clients/17", "/clients/:id", "", 200},
	}
	for _, op := range ops {
		t.Run(op.name, func(t *testing.T) {
			write := op.method != "GET"
			type scenario struct {
				name, subject, acr string
				age time.Duration
				csrf bool
				want int
				message string
			}
			cases := []scenario{
				{"bearer-only", "", "", 0, true, 401, "Blog BFF session required"},
				{"SSO-admin-local-editor", editor, "urn:gouno:aal2", 0, true, 403, "forbidden"},
				{"suspended-admin", suspended, "urn:gouno:aal2", 0, true, 403, "forbidden"},
				{"AAL1", admin, "urn:gouno:aal1", 0, true, 403, "multi-factor authentication required"},
			}
			if write {
				cases = append(cases,
					scenario{"stale", admin, "urn:gouno:aal2", 20*time.Minute, true, 403, "recent multi-factor authentication required"},
					scenario{"missing-csrf", admin, "urn:gouno:aal2", 0, false, 403, "CSRF token mismatch"})
			} else {
				cases = append(cases, scenario{"stale-read", admin, "urn:gouno:aal2", 20*time.Minute, true, op.status, ""})
			}
			cases = append(cases, scenario{"authorized", admin, "urn:gouno:aal2", 0, true, op.status, ""})
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					claims = nil
					if tc.subject != "" {
						claims = jwt.MapClaims{
							"iss": issuer, "sub": tc.subject, "roles": []any{"admin"},
							"acr": tc.acr, "amr": []string{"totp"},
							"auth_time": time.Now().Add(-tc.age).Unix(),
						}
					}
					before := len(probe.calls)
					path := strings.ReplaceAll(op.path, "/17", fmt.Sprintf("/%d", probe.clientID))
					req := httptest.NewRequest(op.method, root+path, strings.NewReader(op.body))
					req.Header.Set("Authorization", "Bearer synthetic-machine-fixture")
					if tc.csrf {
						req.AddCookie(&http.Cookie{Name: middleware.BlogCSRFCookie, Value: "fixture-csrf"})
						req.Header.Set("X-CSRF-Token", "fixture-csrf")
					}
					rec := httptest.NewRecorder()
					engine.ServeHTTP(rec, req)
					if rec.Code != tc.want {
						t.Fatalf("status=%d want=%d", rec.Code, tc.want)
					}
					if tc.want >= 400 {
						if len(probe.calls) != before || !strings.Contains(rec.Body.String(), tc.message) ||
							strings.Contains(rec.Body.String(), "fixture-response-only") {
							t.Fatal("denied request reached the business port or changed the error contract")
						}
						if tc.want == http.StatusUnauthorized || tc.want == http.StatusForbidden {
							assertExternalAdminErrorOpenAPIContract(t, op.method, root, op.template, tc.want, rec.Body.Bytes())
						}
						return
					}
					if len(probe.calls) != before+1 || probe.calls[before] != op.name {
						t.Fatal("authorized request did not reach the expected business port exactly once")
					}
					if op.name == "create" && probe.actor != adminID {
						t.Fatal("create did not receive the resolved Blog-local actor")
					}
				})
			}
		})
	}
	// The four permitted mutations each reach the real audit middleware.
	// No read or rejected request may produce a success audit.
	sum := sha256.Sum256([]byte(session))
	for _, op := range ops {
		var total, matching int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(*) FILTER (
			WHERE result='success' AND session_id=$3 AND acr='urn:gouno:aal2' AND auth_time IS NOT NULL)
			FROM blog_authorization_audits WHERE actor_principal_id=$1 AND action=$2`,
			adminID, op.method+" "+root+op.template, hex.EncodeToString(sum[:])).Scan(&total, &matching); err != nil {
			t.Fatal(err)
		}
		want := 1
		if op.method == "GET" {
			want = 0
		}
		if total != want || matching != want {
			t.Fatalf("%s audit counts total=%d matching=%d want=%d", op.name, total, matching, want)
		}
	}

	// A definitive management failure must retain a separate failed-operation
	// audit because the transaction coordinator has established no commit.
	probe.failCreate = true
	claims = jwt.MapClaims{
		"iss": issuer, "sub": admin, "roles": []any{"admin"},
		"acr": "urn:gouno:aal2", "amr": []string{"totp"}, "auth_time": time.Now().Unix(),
	}
	failedCreate := httptest.NewRequest(http.MethodPost, root+"/clients", strings.NewReader("{\"name\":\"fixture\"}"))
	failedCreate.Header.Set("Authorization", "Bearer synthetic-machine-fixture")
	failedCreate.AddCookie(&http.Cookie{Name: middleware.BlogCSRFCookie, Value: "fixture-csrf"})
	failedCreate.Header.Set("X-CSRF-Token", "fixture-csrf")
	failedCreateResponse := httptest.NewRecorder()
	engine.ServeHTTP(failedCreateResponse, failedCreate)
	if failedCreateResponse.Code != http.StatusBadRequest {
		t.Fatalf("definitive create failure status=%d body=%s", failedCreateResponse.Code, failedCreateResponse.Body.String())
	}
	var failedCreateAudits int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM blog_authorization_audits
		WHERE actor_principal_id=$1 AND action=$2 AND result='failed' AND session_id=$3`,
		adminID, "POST "+root+"/clients", hex.EncodeToString(sum[:])).Scan(&failedCreateAudits); err != nil {
		t.Fatal(err)
	}
	if failedCreateAudits != 1 {
		t.Fatalf("definitive failure audit count=%d want=1", failedCreateAudits)
	}
	probe.failCreate = false

	// An unconfirmed commit must not be followed by a contradictory failure
	// audit. The typed error deliberately wraps another class to test priority.
	probe.uncertainRotate = true
	uncertainRotate := httptest.NewRequest(http.MethodPost, fmt.Sprintf("%s/clients/%d/rotate", root, probe.clientID), nil)
	uncertainRotate.Header.Set("Authorization", "Bearer synthetic-machine-fixture")
	uncertainRotate.AddCookie(&http.Cookie{Name: middleware.BlogCSRFCookie, Value: "fixture-csrf"})
	uncertainRotate.Header.Set("X-CSRF-Token", "fixture-csrf")
	uncertainRotateResponse := httptest.NewRecorder()
	engine.ServeHTTP(uncertainRotateResponse, uncertainRotate)
	if uncertainRotateResponse.Code != http.StatusInternalServerError ||
		uncertainRotateResponse.Header().Get("Cache-Control") != "no-store" ||
		!strings.Contains(uncertainRotateResponse.Body.String(), "outcome unconfirmed; verify state before retrying") ||
		strings.Contains(uncertainRotateResponse.Body.String(), "private-fixture") ||
		strings.Contains(uncertainRotateResponse.Body.String(), "api_key") {
		t.Fatalf("uncertain commit response was unsafe: status=%d body=%s", uncertainRotateResponse.Code, uncertainRotateResponse.Body.String())
	}
	var rotateTotal, rotateFailures int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(*) FILTER (WHERE result='failed')
		FROM blog_authorization_audits WHERE actor_principal_id=$1 AND action=$2 AND session_id=$3`,
		adminID, "POST "+root+"/clients/:id/rotate", hex.EncodeToString(sum[:])).Scan(&rotateTotal, &rotateFailures); err != nil {
		t.Fatal(err)
	}
	if rotateTotal != 1 || rotateFailures != 0 {
		t.Fatalf("uncertain commit audit total=%d failed=%d want total=1 failed=0", rotateTotal, rotateFailures)
	}
}


func assertExternalAdminErrorOpenAPIContract(t *testing.T, method, root, routeTemplate string, status int, body []byte) {
	t.Helper()
	raw, err := os.ReadFile("../../../config/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	type response struct {
		Content map[string]struct {
			Schema struct {
				Ref string `yaml:"$ref"`
			} `yaml:"schema"`
		} `yaml:"content"`
	}
	var spec struct {
		Paths map[string]map[string]struct {
			Responses map[string]response `yaml:"responses"`
		} `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatalf("parse OpenAPI: %v", err)
	}
	path := strings.TrimPrefix(root, "/api") + strings.ReplaceAll(routeTemplate, ":id", "{id}")
	operation, ok := spec.Paths[path][strings.ToLower(method)]
	if !ok {
		t.Fatalf("missing OpenAPI operation %s %s", method, path)
	}
	documented, ok := operation.Responses[strconv.Itoa(status)]
	if !ok {
		t.Fatalf("missing OpenAPI %d response for %s %s", status, method, path)
	}
	if got := documented.Content["application/json"].Schema.Ref; got != "#/components/schemas/ExternalCapabilityErrorResponse" {
		t.Fatalf("unexpected OpenAPI %d response schema for %s %s: %q", status, method, path, got)
	}
	var envelope struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode actual %d response: %v", status, err)
	}
	if envelope.Code != status || strings.TrimSpace(envelope.Message) == "" {
		t.Fatalf("actual %d response does not match shared error envelope: %#v", status, envelope)
	}
}
