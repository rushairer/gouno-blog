package controller_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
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
	communitydomain "github.com/rushairer/blog-backend/internal/community/domain"
	communityrepository "github.com/rushairer/blog-backend/internal/community/repository"
	communityservice "github.com/rushairer/blog-backend/internal/community/service"
	"github.com/rushairer/blog-backend/internal/dbtx"
	"github.com/rushairer/blog-backend/internal/media"
	mediarepository "github.com/rushairer/blog-backend/internal/media/repository"
	mediaservice "github.com/rushairer/blog-backend/internal/media/service"
	pagedomain "github.com/rushairer/blog-backend/internal/page/domain"
	pagerepository "github.com/rushairer/blog-backend/internal/page/repository"
	pageservice "github.com/rushairer/blog-backend/internal/page/service"
	postdomain "github.com/rushairer/blog-backend/internal/post/domain"
	postrepository "github.com/rushairer/blog-backend/internal/post/repository"
	postservice "github.com/rushairer/blog-backend/internal/post/service"
	"github.com/rushairer/blog-backend/internal/postversion"
	postversiondomain "github.com/rushairer/blog-backend/internal/postversion/domain"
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
	"github.com/santhosh-tekuri/jsonschema/v5"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v3"
)

// coreResponseContract checks the documented response selected by method, path
// and actual HTTP status. Only the reviewed Core schemas are compiled; external
// references are forbidden. The fixture retains separate persisted-state and
// exact error-message assertions.
func coreResponseContract(t *testing.T) func(*testing.T, string, string, *httptest.ResponseRecorder, string) {
	t.Helper()
	raw, err := os.ReadFile("../../../config/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]struct {
			Responses map[string]struct {
				Content map[string]struct {
					Schema struct {
						Ref string `yaml:"$ref"`
					}
				}
			}
		}
		Components struct {
			Schemas map[string]any
		}
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	schemas := map[string]any{}
	for _, name := range []string{"BlogCoreErrorResponse", "BlogEmptySuccessResponse", "BlogSiteSettingsResponse", "BlogNotification", "BlogNotificationListResponse", "BlogPostVersion", "BlogPostVersionListResponse", "BlogRestoredPost", "BlogRestoredPostResponse", "BlogModeratedComment", "BlogModeratedCommentListResponse"} {
		if spec.Components.Schemas[name] == nil {
			t.Fatalf("missing Core response schema %s", name)
		}
		schemas[name] = spec.Components.Schemas[name]
	}
	compiled := map[string]*jsonschema.Schema{}
	return func(t *testing.T, method, path string, rec *httptest.ResponseRecorder, wantSchema string) {
		t.Helper()
		const prefix = "#/components/schemas/"
		if rec.Code >= 400 {
			wantSchema = "BlogCoreErrorResponse"
		}
		response, ok := spec.Paths[path][strings.ToLower(method)].Responses[strconv.Itoa(rec.Code)]
		ref := response.Content["application/json"].Schema.Ref
		if !ok || ref != prefix+wantSchema || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("Core response contract: %s %s status=%d ref=%q", method, path, rec.Code, ref)
		}
		schema := compiled[ref]
		if schema == nil {
			resource, err := json.Marshal(map[string]any{"$ref": ref, "components": map[string]any{"schemas": schemas}})
			if err != nil {
				t.Fatal(err)
			}
			compiler := jsonschema.NewCompiler()
			compiler.Draft = jsonschema.Draft2020
			compiler.LoadURL = func(string) (io.ReadCloser, error) {
				return nil, errors.New("external schema loading disabled")
			}
			const schemaURL = "https://example.invalid/core-response.json"
			if err := compiler.AddResource(schemaURL, bytes.NewReader(resource)); err != nil {
				t.Fatal(err)
			}
			schema, err = compiler.Compile(schemaURL)
			if err != nil {
				t.Fatal(err)
			}
			compiled[ref] = schema
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(body); err != nil {
			t.Fatal(err)
		}
		if body["code"] != float64(rec.Code) {
			t.Fatal("Core envelope code differs from HTTP status")
		}
		if (rec.Code >= 400 || wantSchema == "BlogEmptySuccessResponse") && body["data"] != nil {
			t.Fatal("unexpected Core result payload")
		}
		if wantSchema == "BlogNotificationListResponse" {
			data := body["data"].(map[string]any)
			if data["page_size"] != data["pageSize"] {
				t.Fatal("notification pagination aliases differ")
			}
		}
	}
}

// TestCoreRouterRoleMatrixIntegration uses migrated, disposable PostgreSQL
// and real Gin routes with synthetic trusted BFF claims. No business mutation,
// real token verification or session-store lookup is performed by the read matrix.
// Mutation subtests operate only on their own disposable fixtures.
func TestCoreRouterRoleMatrixIntegration(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testsupport.OpenTestDB(t)
	validateResponse := coreResponseContract(t)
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
	admin, adminID := seed(access.RoleAdmin, "active")
	editor, editorID := seed(access.RoleEditor, "active")
	author, authorID := seed(access.RoleAuthor, "active")
	moderator, _ := seed(access.RoleModerator, "active")
	roleless, rolelessID := seed("", "active")
	unbound, _ := seed("", "")
	suspended, suspendedID := seed(access.RoleAdmin, "suspended")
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
	versionRepo := postversionrepository.New(db)
	versionRestorer := postversion.NewRestoreCoordinator(dbtx.NewTransactor(db, zap.NewNop()), versionRepo, postRepo)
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
		PostVersionSvc: postversionservice.New(versionRepo, versionRestorer),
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

	t.Run("PostScope", func(t *testing.T) {
		postSvc := postservice.NewPostService(postRepo)
		var postIDs []int64
		t.Cleanup(func() {
			if _, err := db.ExecContext(context.Background(), "DELETE FROM posts WHERE id=ANY($1)", pq.Array(postIDs)); err != nil {
				t.Errorf("Post fixture cleanup: %v", err)
			}
		})
		seedPost := func(name string, creator *int64, status postdomain.PostStatus) *postdomain.Post {
			t.Helper()
			post := &postdomain.Post{
				Title: suffix + "-" + name, Slug: suffix + "-" + name,
				Content: "isolated router fixture", Status: status,
				CreatedByPrincipalID: creator, UpdatedByPrincipalID: creator,
			}
			if err := postSvc.CreatePost(ctx, post); err != nil {
				t.Fatal(err)
			}
			postIDs = append(postIDs, post.ID)
			if post.ID <= 0 || post.Revision <= 0 {
				t.Fatal("fixture missing persisted identity/revision")
			}
			return post
		}
		own := seedPost("own-draft", &authorID, postdomain.PostStatusDraft)
		other := seedPost("other-draft", &editorID, postdomain.PostStatusDraft)
		legacy := seedPost("legacy-draft", nil, postdomain.PostStatusDraft)
		published := seedPost("published", &editorID, postdomain.PostStatusPublished)
		setIdentity := func(subject string) {
			if subject == "" {
				claims = nil
				return
			}
			claims = jwt.MapClaims{
				"iss": issuer, "sub": subject, "roles": []any{"admin"},
				"acr": "urn:gouno:aal1", "auth_time": time.Now().Unix(),
			}
		}
		read := func(t *testing.T, id int64) *postdomain.Post {
			t.Helper()
			post, err := postRepo.GetByID(ctx, id)
			if err != nil || post == nil {
				t.Fatalf("fixture read failed: %v", err)
			}
			return post
		}
		type responseEnvelope struct {
			Code      int             `json:"code"`
			Message   string          `json:"message"`
			ErrorCode string          `json:"error_code"`
			Data      json.RawMessage `json:"data"`
		}
		checkResponse := func(t *testing.T, rec *httptest.ResponseRecorder, want int, message string) responseEnvelope {
			t.Helper()
			if rec.Code != want {
				t.Fatalf("status=%d want=%d", rec.Code, want)
			}
			var envelope responseEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Code != want {
				t.Fatalf("invalid envelope code=%d err=%v", envelope.Code, err)
			}
			if want >= 400 && (envelope.Message != message || (len(envelope.Data) != 0 && string(envelope.Data) != "null")) {
				t.Fatal("denied response did not preserve fixed message or withhold data")
			}
			return envelope
		}
		// Administrative collaboration reads intentionally differ from public
		// draft preview; the latter must conceal unowned or authorless drafts.
		reads := []struct {
			name, subject string
			post          *postdomain.Post
			admin, bySlug bool
			want          int
			message       string
		}{
			{"anonymous-published", "", published, false, true, 200, ""},
			{"anonymous-draft", "", own, false, false, 404, "post not found"},
			{"author-own-id", author, own, false, false, 200, ""},
			{"author-own-slug", author, own, false, true, 200, ""},
			{"author-other-id", author, other, false, false, 404, "post not found"},
			{"author-other-slug", author, other, false, true, 404, "post not found"},
			{"author-legacy", author, legacy, false, false, 404, "post not found"},
			{"editor-other", editor, own, false, true, 200, ""},
			{"editor-legacy", editor, legacy, false, true, 200, ""},
			{"moderator-draft", moderator, own, false, false, 404, "post not found"},
			{"suspended-draft", suspended, own, false, true, 404, "post not found"},
			{"author-admin-other", author, other, true, false, 200, ""},
			{"author-admin-legacy", author, legacy, true, true, 200, ""},
			{"moderator-admin", moderator, own, true, false, 403, "forbidden"},
		}
		for _, tc := range reads {
			t.Run(tc.name, func(t *testing.T) {
				setIdentity(tc.subject)
				path := "/api/posts/"
				if tc.admin {
					path = "/api/admin/posts/"
				}
				if tc.bySlug {
					path += tc.post.Slug
				} else {
					path += fmt.Sprint(tc.post.ID)
				}
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				envelope := checkResponse(t, rec, tc.want, tc.message)
				if tc.want == http.StatusOK {
					var got postdomain.Post
					if err := json.Unmarshal(envelope.Data, &got); err != nil || got.ID != tc.post.ID || got.Slug != tc.post.Slug || got.Content != tc.post.Content {
						t.Fatal("read did not return the admitted Post fixture")
					}
				}
			})
		}
		writes := []struct {
			name, subject, method string
			post                  *postdomain.Post
			csrf, stale           bool
			want                  int
			message               string
			actorID               int64
		}{
			{"author-other-update", author, http.MethodPut, other, true, false, 403, "您仅能编辑自己创建的文章（他人文章仅供只读查看）", 0},
			{"author-legacy-update", author, http.MethodPut, legacy, true, false, 403, "您仅能编辑自己创建的文章（他人文章仅供只读查看）", 0},
			{"moderator-update", moderator, http.MethodPut, own, true, false, 403, "forbidden", 0},
			{"suspended-update", suspended, http.MethodPut, own, true, false, 403, "forbidden", 0},
			{"anonymous-update", "", http.MethodPut, own, true, false, 401, "Blog BFF session required", 0},
			{"author-missing-csrf", author, http.MethodPut, own, false, false, 403, "CSRF token mismatch", 0},
			{"author-delete-own", author, http.MethodDelete, own, true, false, 403, "forbidden", 0},
			{"author-update-own", author, http.MethodPut, own, true, false, 200, "", authorID},
			{"author-stale-revision", author, http.MethodPut, own, true, true, 409, "request conflict", 0},
			{"editor-update-other", editor, http.MethodPut, own, true, false, 200, "", editorID},
		}
		for _, tc := range writes {
			t.Run(tc.name, func(t *testing.T) {
				setIdentity(tc.subject)
				before := read(t, tc.post.ID)
				revision := before.Revision
				if tc.stale {
					revision--
					if revision <= 0 {
						t.Fatal("expected a prior successful revision increment")
					}
				}
				title := suffix + "-" + tc.name
				payload, err := json.Marshal(map[string]any{
					"title": title, "slug": before.Slug, "content": before.Content,
					"status": before.Status, "expected_revision": revision,
				})
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(tc.method, fmt.Sprintf("/api/posts/%d", before.ID), bytes.NewReader(payload))
				req.Header.Set("Content-Type", "application/json")
				if tc.csrf {
					tokenRec := httptest.NewRecorder()
					engine.ServeHTTP(tokenRec, httptest.NewRequest(http.MethodGet, "/api/posts/"+published.Slug, nil))
					var token *http.Cookie
					for _, cookie := range tokenRec.Result().Cookies() {
						if cookie.Name == middleware.BlogCSRFCookie {
							token = cookie
							break
						}
					}
					if tokenRec.Code != http.StatusOK || token == nil || token.Value == "" {
						t.Fatal("CSRF issuance control failed")
					}
					req.AddCookie(token)
					req.Header.Set("X-CSRF-Token", token.Value)
				}
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)
				envelope := checkResponse(t, rec, tc.want, tc.message)
				after := read(t, before.ID)
				if tc.want != http.StatusOK {
					if !reflect.DeepEqual(before, after) {
						t.Fatal("rejected request changed persisted Post")
					}
					if tc.stale && envelope.ErrorCode != "POST_REVISION_CONFLICT" {
						t.Fatal("revision conflict error code drift")
					}
					return
				}
				var got postdomain.Post
				if err := json.Unmarshal(envelope.Data, &got); err != nil || got.ID != after.ID || got.Title != title || got.Revision != after.Revision {
					t.Fatal("success response does not match persisted update")
				}
				if after.Title != title || after.Revision != before.Revision+1 || after.Status != before.Status ||
					!reflect.DeepEqual(after.CreatedByPrincipalID, before.CreatedByPrincipalID) ||
					after.UpdatedByPrincipalID == nil || *after.UpdatedByPrincipalID != tc.actorID {
					t.Fatal("admitted update violated revision, status or author attribution")
				}
			})
		}
	})

	t.Run("PageScope", func(t *testing.T) {
		pageSvc := pageservice.NewPageService(pagerepository.NewPageRepository(db))
		draftSlug := suffix + "-page-draft"
		publicSlug := suffix + "-page-public"
		createdSlug := suffix + "-page-create"
		t.Cleanup(func() {
			if _, err := db.ExecContext(context.Background(), "DELETE FROM pages WHERE slug=ANY($1)", pq.Array([]string{draftSlug, publicSlug, createdSlug})); err != nil {
				t.Errorf("Page fixture cleanup: %v", err)
			}
		})
		draft := &pagedomain.Page{Title: "Draft fixture", Slug: draftSlug, Content: "private fixture", Template: "default", Status: pagedomain.PageStatusDraft, ShowInNav: true}
		published := &pagedomain.Page{Title: "Public fixture", Slug: publicSlug, Content: "public fixture", Template: "default", Status: pagedomain.PageStatusPublished, ShowInNav: true}
		for _, p := range []*pagedomain.Page{draft, published} {
			if err := pageSvc.CreatePage(ctx, p); err != nil {
				t.Fatal(err)
			}
		}
		type envelope struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		}
		request := func(t *testing.T, subject, method, path string, payload []byte, csrf bool, want int, message string) envelope {
			t.Helper()
			claims = nil
			if subject != "" {
				claims = jwt.MapClaims{"iss": issuer, "sub": subject, "roles": []any{"admin"}, "acr": "urn:gouno:aal1", "auth_time": time.Now().Unix()}
			}
			req := httptest.NewRequest(method, path, bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			if csrf {
				tokenRec := httptest.NewRecorder()
				engine.ServeHTTP(tokenRec, httptest.NewRequest(http.MethodGet, "/api/pages/"+publicSlug, nil))
				var token *http.Cookie
				for _, cookie := range tokenRec.Result().Cookies() {
					if cookie.Name == middleware.BlogCSRFCookie {
						token = cookie
						break
					}
				}
				if tokenRec.Code != http.StatusOK || token == nil || token.Value == "" {
					t.Fatal("CSRF issuance control failed")
				}
				req.AddCookie(token)
				req.Header.Set("X-CSRF-Token", token.Value)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			var got envelope
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != want {
				t.Fatalf("Page response status=%d want=%d decode=%v", rec.Code, want, err)
			}
			if want >= 400 && (got.Code != want || got.Message != message || (len(got.Data) != 0 && string(got.Data) != "null")) {
				t.Fatal("Page denial envelope drift")
			}
			return got
		}
		for _, tc := range []struct {
			name, subject string
			want          int
		}{
			{"anonymous", "", 404},
			{"author", author, 404},
			{"moderator", moderator, 404},
			{"suspended", suspended, 404},
			{"roleless", roleless, 404},
			{"unbound", unbound, 404},
			{"editor", editor, 200},
			{"admin", admin, 200},
		} {
			t.Run("preview-"+tc.name, func(t *testing.T) {
				got := request(t, tc.subject, http.MethodGet, "/api/pages/"+draftSlug, nil, false, tc.want, "page not found")
				if tc.want == http.StatusOK {
					var p pagedomain.Page
					if err := json.Unmarshal(got.Data, &p); err != nil || p.ID != draft.ID || p.Content != draft.Content {
						t.Fatal("draft preview does not match persisted fixture")
					}
				}
			})
		}
		t.Run("anonymous-navigation", func(t *testing.T) {
			got := request(t, "", http.MethodGet, "/api/pages/nav", nil, false, 200, "")
			var pages []pagedomain.Page
			if err := json.Unmarshal(got.Data, &pages); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, p := range pages {
				if p.ID == draft.ID {
					t.Fatal("draft leaked into public navigation")
				}
				if p.ID == published.ID {
					found = true
					if p.Content != "" || p.Status != pagedomain.PageStatusPublished {
						t.Fatal("navigation exposed unexpected fixture data")
					}
				}
			}
			if !found {
				t.Fatal("published navigation control missing")
			}
		})
		payload := func(t *testing.T, slug string) []byte {
			t.Helper()
			body, err := json.Marshal(map[string]any{"title": "Updated fixture", "slug": slug, "content": "updated content", "status": "draft", "show_in_nav": true})
			if err != nil {
				t.Fatal(err)
			}
			return body
		}
		read := func(t *testing.T) *pagedomain.Page {
			t.Helper()
			p, err := pageSvc.GetPage(ctx, draft.ID)
			if err != nil || p == nil {
				t.Fatalf("Page fixture read: %v", err)
			}
			return p
		}
		detail := fmt.Sprintf("/api/admin/pages/%d", draft.ID)
		for _, tc := range []struct {
			name, subject string
			csrf          bool
			want          int
			message       string
		}{
			{"author", author, true, 403, "forbidden"},
			{"moderator", moderator, true, 403, "forbidden"},
			{"suspended", suspended, true, 403, "forbidden"},
			{"anonymous", "", true, 401, "Blog BFF session required"},
			{"editor-no-csrf", editor, false, 403, "CSRF token mismatch"},
		} {
			for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
				t.Run(tc.name+"/"+method, func(t *testing.T) {
					before := read(t)
					path, slug := detail, draftSlug
					if method == http.MethodPost {
						path, slug = "/api/admin/pages", createdSlug
					}
					request(t, tc.subject, method, path, payload(t, slug), tc.csrf, tc.want, tc.message)
					if !reflect.DeepEqual(before, read(t)) {
						t.Fatal("denied write changed the persisted Page")
					}
					var count int
					if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pages WHERE slug=$1", createdSlug).Scan(&count); err != nil || count != 0 {
						t.Fatalf("denied write created a Page: count=%d err=%v", count, err)
					}
				})
			}
		}
		t.Run("editor-create", func(t *testing.T) {
			got := request(t, editor, http.MethodPost, "/api/admin/pages", payload(t, createdSlug), true, 201, "")
			p, err := pageSvc.GetPageBySlug(ctx, createdSlug)
			var response pagedomain.Page
			if err != nil || p == nil || json.Unmarshal(got.Data, &response) != nil || response.ID != p.ID || p.Status != pagedomain.PageStatusDraft || p.Content != "updated content" {
				t.Fatal("admitted create did not persist matching draft")
			}
		})
		t.Run("editor-update", func(t *testing.T) {
			before := read(t)
			got := request(t, editor, http.MethodPut, detail, payload(t, draftSlug), true, 200, "")
			after := read(t)
			var response pagedomain.Page
			if err := json.Unmarshal(got.Data, &response); err != nil || response.ID != after.ID || response.Title != after.Title || after.Title != "Updated fixture" || after.Content != "updated content" || after.Status != before.Status || !after.UpdatedAt.After(before.UpdatedAt) {
				t.Fatal("admitted update did not preserve Page identity/status or advance timestamp")
			}
		})
		t.Run("editor-delete", func(t *testing.T) {
			request(t, editor, http.MethodDelete, detail, nil, true, 200, "")
			var count int
			if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pages WHERE id=$1", draft.ID).Scan(&count); err != nil || count != 0 {
				t.Fatalf("admitted delete did not remove fixture: count=%d err=%v", count, err)
			}
			request(t, "", http.MethodGet, "/api/pages/"+draftSlug, nil, false, 404, "page not found")
		})
	})

	t.Run("NotificationScope", func(t *testing.T) {
		post := &postdomain.Post{Title: suffix + "-notifications", Slug: suffix + "-notifications", Content: "isolated notification fixture", Status: postdomain.PostStatusPublished}
		if err := postservice.NewPostService(postRepo).CreatePost(ctx, post); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := db.ExecContext(context.Background(), "DELETE FROM notifications WHERE post_id=$1", post.ID); err != nil {
				t.Errorf("notification cleanup: %v", err)
			}
			if _, err := db.ExecContext(context.Background(), "DELETE FROM posts WHERE id=$1", post.ID); err != nil {
				t.Errorf("notification Post cleanup: %v", err)
			}
		})
		repo := communityrepository.NewCommunityRepository(db)
		seedNotification := func(recipient, sender int64) int64 {
			t.Helper()
			parent := &communitydomain.Comment{PostID: post.ID, Author: "Recipient", AuthorPrincipalID: &recipient, AuthorType: "user", Content: "parent", Status: "visible", IsVisible: true}
			if err := repo.CreateComment(ctx, parent); err != nil {
				t.Fatal(err)
			}
			reply := &communitydomain.Comment{PostID: post.ID, ParentID: &parent.ID, Author: "Sender", AuthorPrincipalID: &sender, AuthorType: "user", Content: "reply", Status: "visible", IsVisible: true}
			if err := repo.CreateComment(ctx, reply); err != nil {
				t.Fatal(err)
			}
			var id int64
			if err := db.QueryRowContext(ctx, "SELECT id FROM notifications WHERE recipient_principal_id=$1 AND comment_id=$2", recipient, reply.ID).Scan(&id); err != nil || id <= 0 {
				t.Fatalf("notification fixture: id=%d err=%v", id, err)
			}
			return id
		}
		own := seedNotification(authorID, editorID)
		own2 := seedNotification(authorID, editorID)
		own3 := seedNotification(authorID, editorID)
		foreign := seedNotification(editorID, authorID)
		const root = "/api/me/notifications"
		type envelope struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		}
		request := func(t *testing.T, subject, method, path string, body []byte, csrf bool, want int, message string) envelope {
			t.Helper()
			claims = nil
			if subject != "" {
				claims = jwt.MapClaims{"iss": issuer, "sub": subject, "roles": []any{"admin"}, "acr": "urn:gouno:aal1", "auth_time": time.Now().Unix()}
			}
			req := httptest.NewRequest(method, path, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			if csrf {
				tokenRec := httptest.NewRecorder()
				engine.ServeHTTP(tokenRec, httptest.NewRequest(http.MethodGet, "/api/posts/"+post.Slug, nil))
				var token *http.Cookie
				for _, cookie := range tokenRec.Result().Cookies() {
					if cookie.Name == middleware.BlogCSRFCookie {
						token = cookie
						break
					}
				}
				if tokenRec.Code != http.StatusOK || token == nil || token.Value == "" {
					t.Fatal("CSRF issuance control failed")
				}
				req.AddCookie(token)
				req.Header.Set("X-CSRF-Token", token.Value)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			var got envelope
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != want {
				t.Fatalf("notification response status=%d want=%d decode=%v", rec.Code, want, err)
			}
			if want >= 400 && (got.Code != want || got.Message != message || (len(got.Data) != 0 && string(got.Data) != "null")) {
				t.Fatal("notification denial envelope drift")
			}
			switch {
			case method == http.MethodGet && path == root:
				validateResponse(t, method, "/me/notifications", rec, "BlogNotificationListResponse")
			case method == http.MethodPut && path == root+"/read-all":
				validateResponse(t, method, "/me/notifications/read-all", rec, "BlogEmptySuccessResponse")
			case method == http.MethodPut && strings.HasPrefix(path, root+"/") && strings.HasSuffix(path, "/read"):
				validateResponse(t, method, "/me/notifications/{id}/read", rec, "BlogEmptySuccessResponse")
			}
			return got
		}
		state := func(t *testing.T, principalID int64) map[int64]bool {
			t.Helper()
			items, unread, err := repo.ListNotifications(ctx, principalID, 100, 0)
			if err != nil {
				t.Fatal(err)
			}
			result := make(map[int64]bool, len(items))
			unreadCount := 0
			for _, item := range items {
				result[item.ID] = item.ReadAt != nil
				if item.ReadAt == nil {
					unreadCount++
				}
			}
			if unread != unreadCount {
				t.Fatal("unread count differs from fixture rows")
			}
			return result
		}
		assertState := func(t *testing.T, expected map[int64]bool) {
			t.Helper()
			if !reflect.DeepEqual(state(t, authorID), expected) || !reflect.DeepEqual(state(t, editorID), map[int64]bool{foreign: false}) {
				t.Fatal("notification operation violated persisted recipient scope or read state")
			}
		}
		allUnread := map[int64]bool{own: false, own2: false, own3: false}
		assertState(t, allUnread)
		for _, tc := range []struct {
			name, subject string
			expected      map[int64]bool
		}{
			{"author-list", author, allUnread},
			{"editor-list", editor, map[int64]bool{foreign: false}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := request(t, tc.subject, http.MethodGet, root, nil, false, 200, "")
				var data struct {
					List   []*communitydomain.Notification `json:"list"`
					Unread int                             `json:"unread"`
				}
				if err := json.Unmarshal(got.Data, &data); err != nil {
					t.Fatal(err)
				}
				actual := make(map[int64]bool, len(data.List))
				for _, item := range data.List {
					if item == nil {
						t.Fatal("nil notification")
					}
					actual[item.ID] = item.ReadAt != nil
				}
				if len(data.List) != len(tc.expected) || !reflect.DeepEqual(actual, tc.expected) || data.Unread != len(tc.expected) {
					t.Fatal("list exposed another recipient or lost own notification")
				}
			})
		}
		for _, tc := range []struct {
			name, subject, method, path, message string
			csrf                                 bool
			want                                 int
		}{
			{"anonymous-list", "", http.MethodGet, root, "Blog BFF session required", false, 401},
			{"suspended-list", suspended, http.MethodGet, root, "forbidden", false, 403},
			{"invalid-id", author, http.MethodPut, root + "/0/read", "invalid id", true, 400},
			{"anonymous-read-all", "", http.MethodPut, root + "/read-all", "Blog BFF session required", true, 401},
			{"roleless-read-all", roleless, http.MethodPut, root + "/read-all", "forbidden", true, 403},
			{"foreign-read", author, http.MethodPut, fmt.Sprintf("%s/%d/read", root, foreign), "resource not found", true, 404},
			{"foreign-delete", author, http.MethodDelete, fmt.Sprintf("%s/%d", root, foreign), "resource not found", true, 404},
			{"anonymous-read", "", http.MethodPut, fmt.Sprintf("%s/%d/read", root, own), "Blog BFF session required", true, 401},
			{"suspended-read", suspended, http.MethodPut, fmt.Sprintf("%s/%d/read", root, own), "forbidden", true, 403},
			{"roleless-delete", roleless, http.MethodDelete, fmt.Sprintf("%s/%d", root, own), "forbidden", true, 403},
			{"no-csrf-read-all", author, http.MethodPut, root + "/read-all", "CSRF token mismatch", false, 403},
			{"no-csrf-clear", author, http.MethodDelete, root, "CSRF token mismatch", false, 403},
		} {
			t.Run(tc.name, func(t *testing.T) {
				request(t, tc.subject, tc.method, tc.path, nil, tc.csrf, tc.want, tc.message)
				assertState(t, allUnread)
			})
		}
		t.Run("read-own", func(t *testing.T) {
			request(t, author, http.MethodPut, fmt.Sprintf("%s/%d/read", root, own), nil, true, 200, "")
			assertState(t, map[int64]bool{own: true, own2: false, own3: false})
		})
		t.Run("clear-only-read", func(t *testing.T) {
			got := request(t, author, http.MethodDelete, root+"?only_read=true", nil, true, 200, "")
			var data struct {
				Deleted int `json:"deleted_count"`
			}
			if err := json.Unmarshal(got.Data, &data); err != nil || data.Deleted != 1 {
				t.Fatal("clear-only-read count drift")
			}
			assertState(t, map[int64]bool{own2: false, own3: false})
		})
		t.Run("mixed-batch-delete", func(t *testing.T) {
			body, err := json.Marshal(map[string][]int64{"ids": {own2, foreign}})
			if err != nil {
				t.Fatal(err)
			}
			request(t, author, http.MethodPost, root+"/batch-delete", body, true, 200, "")
			assertState(t, map[int64]bool{own3: false})
		})
		t.Run("read-all", func(t *testing.T) {
			request(t, author, http.MethodPut, root+"/read-all", nil, true, 200, "")
			assertState(t, map[int64]bool{own3: true})
		})
		t.Run("delete-own", func(t *testing.T) {
			request(t, author, http.MethodDelete, fmt.Sprintf("%s/%d", root, own3), nil, true, 200, "")
			assertState(t, map[int64]bool{})
		})
		t.Run("clear-all-alias", func(t *testing.T) {
			id := seedNotification(authorID, editorID)
			assertState(t, map[int64]bool{id: false})
			got := request(t, author, http.MethodDelete, root+"/clear-all", nil, true, 200, "")
			var data struct {
				Deleted int `json:"deleted_count"`
			}
			if err := json.Unmarshal(got.Data, &data); err != nil || data.Deleted != 1 {
				t.Fatal("clear-all count drift")
			}
			assertState(t, map[int64]bool{})
		})
		t.Run("empty-list", func(t *testing.T) {
			got := request(t, author, http.MethodGet, root, nil, false, 200, "")
			var data struct {
				List   []*communitydomain.Notification `json:"list"`
				Unread int                             `json:"unread"`
			}
			if err := json.Unmarshal(got.Data, &data); err != nil || data.List == nil || len(data.List) != 0 || data.Unread != 0 {
				t.Fatal("empty notification page must retain an empty array and zero unread count")
			}
		})
	})

	t.Run("CommentModeration", func(t *testing.T) {
		post := &postdomain.Post{Title: suffix + "-moderation", Slug: suffix + "-moderation", Content: "isolated moderation fixture", Status: postdomain.PostStatusPublished}
		if err := postservice.NewPostService(postRepo).CreatePost(ctx, post); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			for _, query := range []string{"DELETE FROM notifications WHERE post_id=$1", "DELETE FROM posts WHERE id=$1"} {
				if _, err := db.ExecContext(context.Background(), query, post.ID); err != nil {
					t.Errorf("moderation cleanup: %v", err)
				}
			}
		})
		repo := communityrepository.NewCommunityRepository(db)
		parent := &communitydomain.Comment{PostID: post.ID, Author: "Recipient", AuthorPrincipalID: &authorID, AuthorType: "user", Content: "parent", Status: "visible", IsVisible: true}
		if err := repo.CreateComment(ctx, parent); err != nil {
			t.Fatal(err)
		}
		reply := &communitydomain.Comment{PostID: post.ID, ParentID: &parent.ID, Author: "Sender", AuthorPrincipalID: &editorID, AuthorType: "user", Content: "pending reply", Status: "pending"}
		if err := repo.CreateComment(ctx, reply); err != nil {
			t.Fatal(err)
		}
		publicPath := "/api/posts/" + post.Slug + "/comments"
		moderatePath := fmt.Sprintf("/api/admin/comments/%d", reply.ID)
		deletePath := fmt.Sprintf("/api/comments/%d", reply.ID)
		type envelope struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		}
		request := func(t *testing.T, subject, method, path, body string, csrf bool, want int, message string) envelope {
			t.Helper()
			claims = nil
			if subject != "" {
				claims = jwt.MapClaims{"iss": issuer, "sub": subject, "roles": []any{"admin"}, "acr": "urn:gouno:aal1", "auth_time": time.Now().Unix()}
			}
			req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
			req.Header.Set("Content-Type", "application/json")
			if csrf {
				tokenRec := httptest.NewRecorder()
				engine.ServeHTTP(tokenRec, httptest.NewRequest(http.MethodGet, publicPath, nil))
				var token *http.Cookie
				for _, cookie := range tokenRec.Result().Cookies() {
					if cookie.Name == middleware.BlogCSRFCookie {
						token = cookie
						break
					}
				}
				if tokenRec.Code != http.StatusOK || token == nil || token.Value == "" {
					t.Fatal("CSRF issuance control failed")
				}
				req.AddCookie(token)
				req.Header.Set("X-CSRF-Token", token.Value)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			var got envelope
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != want {
				t.Fatalf("moderation status=%d want=%d decode=%v", rec.Code, want, err)
			}
			if want >= 400 && (got.Code != want || got.Message != message || (len(got.Data) != 0 && string(got.Data) != "null")) {
				t.Fatal("moderation denial envelope drift")
			}
			switch method {
			case http.MethodGet:
				template := "/posts/{slugOrID}/comments"
				if strings.HasSuffix(path, "/all") {
					template += "/all"
				}
				validateResponse(t, method, template, rec, "BlogModeratedCommentListResponse")
			case http.MethodPut:
				validateResponse(t, method, "/admin/comments/{id}", rec, "BlogEmptySuccessResponse")
			case http.MethodDelete:
				validateResponse(t, method, "/comments/{id}", rec, "BlogEmptySuccessResponse")
			default:
				t.Fatalf("unexpected moderation method %s", method)
			}
			return got
		}
		assertState := func(t *testing.T, status string, notifications int) {
			t.Helper()
			var actual string
			var visible bool
			if err := db.QueryRowContext(ctx, "SELECT status,is_visible FROM comments WHERE id=$1", reply.ID).Scan(&actual, &visible); err != nil || actual != status || visible != (status == "visible") {
				t.Fatalf("unexpected persisted reply state: status=%q visible=%v err=%v", actual, visible, err)
			}
			var total, intended int
			if err := db.QueryRowContext(ctx, "SELECT COUNT(*),COUNT(*) FILTER (WHERE recipient_principal_id=$2 AND type='comment_reply') FROM notifications WHERE post_id=$1 AND comment_id=$3", post.ID, authorID, reply.ID).Scan(&total, &intended); err != nil || total != notifications || intended != notifications {
				t.Fatalf("unexpected moderation notification effect: total=%d intended=%d err=%v", total, intended, err)
			}
		}
		checkList := func(t *testing.T, got envelope, wantReply bool) {
			t.Helper()
			var items []*communitydomain.Comment
			if err := json.Unmarshal(got.Data, &items); err != nil {
				t.Fatal(err)
			}
			expected := map[int64]bool{parent.ID: true}
			if wantReply {
				expected[reply.ID] = true
			}
			actual := make(map[int64]bool, len(items))
			for _, item := range items {
				if item == nil {
					t.Fatal("nil comment")
				}
				actual[item.ID] = true
			}
			if len(items) != len(expected) || !reflect.DeepEqual(actual, expected) {
				t.Fatal("comment visibility boundary drift")
			}
		}
		assertState(t, "pending", 0)
		t.Run("public-pending-hidden", func(t *testing.T) {
			checkList(t, request(t, "", http.MethodGet, publicPath, "", false, 200, ""), false)
		})
		t.Run("moderator-all", func(t *testing.T) {
			checkList(t, request(t, moderator, http.MethodGet, publicPath+"/all", "", false, 200, ""), true)
		})
		t.Run("author-all-denied", func(t *testing.T) {
			request(t, author, http.MethodGet, publicPath+"/all", "", false, 403, "forbidden")
		})
		t.Run("anonymous-all-denied", func(t *testing.T) {
			request(t, "", http.MethodGet, publicPath+"/all", "", false, 401, "Blog BFF session required")
		})
		const approve = `{"status":"visible"}`
		for _, tc := range []struct {
			name, subject, message string
			want                   int
			csrf                   bool
		}{
			{"anonymous", "", "Blog BFF session required", 401, true},
			{"author", author, "forbidden", 403, true},
			{"editor", editor, "forbidden", 403, true},
			{"suspended", suspended, "forbidden", 403, true},
			{"missing-csrf", moderator, "CSRF token mismatch", 403, false},
		} {
			t.Run(tc.name+"-moderate", func(t *testing.T) {
				request(t, tc.subject, http.MethodPut, moderatePath, approve, tc.csrf, tc.want, tc.message)
				assertState(t, "pending", 0)
			})
			t.Run(tc.name+"-delete", func(t *testing.T) {
				request(t, tc.subject, http.MethodDelete, deletePath, "", tc.csrf, tc.want, tc.message)
				assertState(t, "pending", 0)
			})
		}
		t.Run("invalid-id", func(t *testing.T) {
			request(t, moderator, http.MethodPut, "/api/admin/comments/0", approve, true, 400, "invalid id")
			request(t, moderator, http.MethodDelete, "/api/comments/0", "", true, 400, "invalid id")
			assertState(t, "pending", 0)
		})
		t.Run("missing-post", func(t *testing.T) {
			path := "/api/posts/" + suffix + "-missing/comments"
			request(t, "", http.MethodGet, path, "", false, 404, "resource not found")
			request(t, moderator, http.MethodGet, path+"/all", "", false, 404, "resource not found")
			assertState(t, "pending", 0)
		})
		t.Run("invalid-status", func(t *testing.T) {
			request(t, moderator, http.MethodPut, moderatePath, `{"status":"invalid"}`, true, 400, "invalid request")
			assertState(t, "pending", 0)
		})
		t.Run("approve", func(t *testing.T) {
			request(t, moderator, http.MethodPut, moderatePath, approve, true, 200, "")
			assertState(t, "visible", 1)
			checkList(t, request(t, "", http.MethodGet, publicPath, "", false, 200, ""), true)
		})
		t.Run("repeat-approval", func(t *testing.T) {
			request(t, moderator, http.MethodPut, moderatePath, approve, true, 200, "")
			assertState(t, "visible", 1)
		})
		t.Run("hide", func(t *testing.T) {
			request(t, moderator, http.MethodPut, moderatePath, `{"status":"hidden"}`, true, 200, "")
			assertState(t, "hidden", 1)
			checkList(t, request(t, "", http.MethodGet, publicPath, "", false, 200, ""), false)
		})
		t.Run("delete", func(t *testing.T) {
			request(t, moderator, http.MethodDelete, deletePath, "", true, 200, "")
			var count int
			if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM comments WHERE id=$1", reply.ID).Scan(&count); err != nil || count != 0 {
				t.Fatalf("admitted delete did not remove reply: count=%d err=%v", count, err)
			}
			checkList(t, request(t, moderator, http.MethodGet, publicPath+"/all", "", false, 200, ""), false)
			request(t, moderator, http.MethodDelete, deletePath, "", true, 404, "resource not found")
			request(t, moderator, http.MethodPut, moderatePath, approve, true, 404, "resource not found")
		})
	})

	t.Run("PostVersionScope", func(t *testing.T) {
		var postIDs []int64
		t.Cleanup(func() {
			if _, err := db.ExecContext(context.Background(), "DELETE FROM posts WHERE id=ANY($1)", pq.Array(postIDs)); err != nil {
				t.Errorf("version fixture cleanup: %v", err)
			}
		})
		read := func(t *testing.T, id int64) *postdomain.Post {
			t.Helper()
			p, err := postRepo.GetByID(ctx, id)
			if err != nil || p == nil {
				t.Fatalf("version fixture read: %v", err)
			}
			return p
		}
		history := func(t *testing.T, id int64) []*postversiondomain.PostVersion {
			t.Helper()
			items, err := versionRepo.ListVersions(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			return items
		}
		seedVersion := func(name string, creator *int64) (*postdomain.Post, *postversiondomain.PostVersion) {
			t.Helper()
			p := &postdomain.Post{
				Title: suffix + "-" + name, Slug: suffix + "-" + name,
				Content: "original version fixture", Status: postdomain.PostStatusDraft,
				CreatedByPrincipalID: creator, UpdatedByPrincipalID: creator,
			}
			if err := postservice.NewPostService(postRepo).CreatePost(ctx, p); err != nil {
				t.Fatal(err)
			}
			postIDs = append(postIDs, p.ID)
			// The existing PostgreSQL history trigger captures the old content.
			if _, err := db.ExecContext(ctx, "UPDATE posts SET title=$2, content=$3 WHERE id=$1", p.ID, p.Title+"-edited", "edited version fixture"); err != nil {
				t.Fatal(err)
			}
			items := history(t, p.ID)
			current := read(t, p.ID)
			if len(items) != 1 || items[0].ID <= 0 || items[0].PostID != p.ID || items[0].Title != p.Title ||
				items[0].Content != p.Content || current.Revision <= 1 || current.Title == p.Title {
				t.Fatal("history fixture did not capture the prior revision")
			}
			return current, items[0]
		}
		own, ownVersion := seedVersion("version-own", &authorID)
		other, otherVersion := seedVersion("version-other", &editorID)
		legacy, legacyVersion := seedVersion("version-legacy", nil)
		type envelope struct {
			Code      int             `json:"code"`
			Message   string          `json:"message"`
			ErrorCode string          `json:"error_code"`
			Data      json.RawMessage `json:"data"`
		}
		request := func(t *testing.T, subject, method, path, payload string, csrf bool, want int, message string) envelope {
			t.Helper()
			claims = nil
			if subject != "" {
				claims = jwt.MapClaims{"iss": issuer, "sub": subject, "roles": []any{"admin"},
					"acr": "urn:gouno:aal1", "auth_time": time.Now().Unix()}
			}
			req := httptest.NewRequest(method, path, bytes.NewBufferString(payload))
			req.Header.Set("Content-Type", "application/json")
			if csrf {
				tokenRec := httptest.NewRecorder()
				engine.ServeHTTP(tokenRec, httptest.NewRequest(http.MethodGet, "/test/alive", nil))
				var token *http.Cookie
				for _, cookie := range tokenRec.Result().Cookies() {
					if cookie.Name == middleware.BlogCSRFCookie {
						token = cookie
						break
					}
				}
				if tokenRec.Code != http.StatusOK || token == nil || token.Value == "" {
					t.Fatal("CSRF issuance control failed")
				}
				req.AddCookie(token)
				req.Header.Set("X-CSRF-Token", token.Value)
			}
			rec := httptest.NewRecorder()
			engine.ServeHTTP(rec, req)
			var got envelope
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != want || got.Code != want {
				t.Fatalf("status=%d envelope=%d want=%d decode=%v", rec.Code, got.Code, want, err)
			}
			if want >= 400 && (got.Message != message || (len(got.Data) != 0 && string(got.Data) != "null")) {
				t.Fatal("denial did not preserve fixed error or withhold data")
			}
			if method == http.MethodGet {
				validateResponse(t, method, "/admin/posts/{id}/versions", rec, "BlogPostVersionListResponse")
			} else {
				validateResponse(t, method, "/admin/posts/{id}/versions/{versionID}/restore", rec, "BlogRestoredPostResponse")
			}
			return got
		}
		// Author collaboration reads include other and legacy Post histories.
		for _, tc := range []struct {
			name, subject string
			version       *postversiondomain.PostVersion
			want          int
			message       string
		}{
			{"author-own-list", author, ownVersion, 200, ""},
			{"author-other-list", author, otherVersion, 200, ""},
			{"author-legacy-list", author, legacyVersion, 200, ""},
			{"editor-list", editor, ownVersion, 200, ""},
			{"anonymous-list", "", ownVersion, 401, "Blog BFF session required"},
			{"moderator-list", moderator, ownVersion, 403, "forbidden"},
			{"suspended-list", suspended, ownVersion, 403, "forbidden"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := request(t, tc.subject, http.MethodGet, fmt.Sprintf("/api/admin/posts/%d/versions", tc.version.PostID), "", false, tc.want, tc.message)
				if tc.want == http.StatusOK {
					var items []*postversiondomain.PostVersion
					if err := json.Unmarshal(got.Data, &items); err != nil || len(items) != 1 || items[0] == nil ||
						items[0].ID != tc.version.ID || items[0].PostID != tc.version.PostID || items[0].Title != tc.version.Title ||
						items[0].Content != tc.version.Content || items[0].Slug != tc.version.Slug || items[0].Status != tc.version.Status ||
						!items[0].CreatedAt.Equal(tc.version.CreatedAt) {
						t.Fatal("list did not return exactly the requested Post history")
					}
				}
			})
		}
		t.Run("empty-history", func(t *testing.T) {
			p := &postdomain.Post{Title: suffix + "-version-empty", Slug: suffix + "-version-empty", Content: "empty history fixture", Status: postdomain.PostStatusDraft, CreatedByPrincipalID: &authorID}
			if err := postservice.NewPostService(postRepo).CreatePost(ctx, p); err != nil {
				t.Fatal(err)
			}
			postIDs = append(postIDs, p.ID)
			got := request(t, author, http.MethodGet, fmt.Sprintf("/api/admin/posts/%d/versions", p.ID), "", false, 200, "")
			if string(got.Data) != "[]" {
				t.Fatal("existing Post without history must return an empty array")
			}
		})
		t.Run("invalid-identifiers", func(t *testing.T) {
			request(t, author, http.MethodGet, "/api/admin/posts/0/versions", "", false, 400, "invalid id")
			request(t, author, http.MethodPost, fmt.Sprintf("/api/admin/posts/%d/versions/0/restore", own.ID), `{"expected_revision":1}`, true, 400, "invalid versionID")
		})
		t.Run("invalid-revision", func(t *testing.T) {
			before := read(t, own.ID)
			beforeHistory := history(t, own.ID)
			request(t, author, http.MethodPost, fmt.Sprintf("/api/admin/posts/%d/versions/%d/restore", own.ID, ownVersion.ID), `{"expected_revision":0}`, true, 400, "请求参数校验失败，请检查填写内容")
			if !reflect.DeepEqual(before, read(t, own.ID)) || !reflect.DeepEqual(beforeHistory, history(t, own.ID)) {
				t.Fatal("invalid revision changed Post or its history")
			}
		})
		for _, tc := range []struct {
			name, subject string
			target        *postdomain.Post
			version       *postversiondomain.PostVersion
			csrf, stale   bool
			want          int
			message       string
		}{
			{"author-other-restore", author, other, otherVersion, true, false, 403, "您仅能编辑自己创建的文章（他人文章仅供只读查看）"},
			{"author-legacy-restore", author, legacy, legacyVersion, true, false, 403, "您仅能编辑自己创建的文章（他人文章仅供只读查看）"},
			{"moderator-restore", moderator, own, ownVersion, true, false, 403, "forbidden"},
			{"suspended-restore", suspended, own, ownVersion, true, false, 403, "forbidden"},
			{"anonymous-restore", "", own, ownVersion, true, false, 401, "Blog BFF session required"},
			{"missing-csrf", author, own, ownVersion, false, false, 403, "CSRF token mismatch"},
			{"cross-post-version", author, own, otherVersion, true, false, 404, "resource not found"},
			{"stale-revision", author, own, ownVersion, true, true, 409, "request conflict"},
			{"author-own-restore", author, own, ownVersion, true, false, 200, ""},
			{"editor-other-restore", editor, other, otherVersion, true, false, 200, ""},
			{"editor-legacy-restore", editor, legacy, legacyVersion, true, false, 200, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				before := read(t, tc.target.ID)
				beforeHistory := history(t, before.ID)
				rev := before.Revision
				if tc.stale {
					rev--
				}
				got := request(t, tc.subject, http.MethodPost,
					fmt.Sprintf("/api/admin/posts/%d/versions/%d/restore", before.ID, tc.version.ID),
					fmt.Sprintf(`{"expected_revision":%d}`, rev), tc.csrf, tc.want, tc.message)
				after := read(t, before.ID)
				afterHistory := history(t, before.ID)
				if tc.want != http.StatusOK {
					if !reflect.DeepEqual(before, after) || !reflect.DeepEqual(beforeHistory, afterHistory) {
						t.Fatal("rejected restore changed Post or its history")
					}
					if tc.stale && got.ErrorCode != "POST_REVISION_CONFLICT" {
						t.Fatal("restore revision conflict code drift")
					}
					if tc.version.PostID != before.ID && !reflect.DeepEqual(history(t, tc.version.PostID), []*postversiondomain.PostVersion{tc.version}) {
						t.Fatal("foreign history changed")
					}
					return
				}
				var restored postdomain.Post
				if err := json.Unmarshal(got.Data, &restored); err != nil || restored.ID != after.ID || restored.Revision != after.Revision ||
					restored.Title != after.Title || restored.Content != after.Content {
					t.Fatal("restore response diverged from persisted Post")
				}
				if after.Revision != before.Revision+1 || after.Title != tc.version.Title || after.Content != tc.version.Content ||
					after.Status != tc.version.Status || !reflect.DeepEqual(before.CreatedByPrincipalID, after.CreatedByPrincipalID) {
					t.Fatal("restore violated snapshot, revision or original ownership")
				}
				if len(afterHistory) != len(beforeHistory)+1 || afterHistory[0].Title != before.Title ||
					afterHistory[0].Content != before.Content || afterHistory[0].PostID != before.ID ||
					!reflect.DeepEqual(afterHistory[1:], beforeHistory) {
					t.Fatal("restore did not retain the replaced revision and immutable history")
				}
			})
		}
	})

	// Add the Owner only after the earlier independent resource subtests.
	owner, ownerID := seed(access.RoleOwner, "active")
	t.Run("SiteSettingsScope", func(t *testing.T) {
		// The CI harness creates a database per package. Site settings are a
		// singleton, so restore the original JSON and timestamp before exit.
		type siteState struct {
			JSON string
			UpdatedAt time.Time
		}
		readState := func(t *testing.T) siteState {
			t.Helper()
			var state siteState
			if err := db.QueryRowContext(ctx, "SELECT settings::text, updated_at FROM site_settings WHERE id=1").Scan(&state.JSON, &state.UpdatedAt); err != nil {
				t.Fatal(err)
			}
			return state
		}
		original := readState(t)
		t.Cleanup(func() {
			res, err := db.ExecContext(context.Background(), "UPDATE site_settings SET settings=$1::jsonb, updated_at=$2 WHERE id=1", original.JSON, original.UpdatedAt)
			if err != nil {
				t.Errorf("restore site fixture: %v", err)
				return
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				t.Errorf("restore site fixture affected %d rows: %v", n, err)
			}
		})
		auditCount := func(t *testing.T) int {
			t.Helper()
			var count int
			if err := db.QueryRowContext(ctx, "SELECT count(*) FROM blog_authorization_audits WHERE actor_principal_id=ANY($1) AND action='PUT /api/admin/settings'", pq.Array(ids)).Scan(&count); err != nil {
				t.Fatal(err)
			}
			return count
		}
		setClaims := func(subject, mode string) {
			claims = nil
			if subject == "" {
				return
			}
			acr, age := "urn:gouno:aal2", time.Duration(0)
			if mode == "aal1" {
				acr = "urn:gouno:aal1"
			}
			if mode == "stale" {
				age = 20 * time.Minute
			}
			claims = jwt.MapClaims{
				"iss": issuer, "sub": subject, "roles": []any{"admin"},
				"acr": acr, "amr": []string{"totp"}, "auth_time": time.Now().Add(-age).Unix(),
			}
		}
		type envelope struct {
			Code int                 `json:"code"`
			Message string           `json:"message"`
			Data json.RawMessage      `json:"data"`
		}
		check := func(t *testing.T, rec *httptest.ResponseRecorder, want int, message string) map[string]string {
			t.Helper()
			var response envelope
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil || rec.Code != want || response.Code != want {
				t.Fatalf("unexpected settings response status=%d code=%d want=%d err=%v", rec.Code, response.Code, want, err)
			}
			if want != http.StatusOK {
				if response.Message != message || (len(response.Data) != 0 && string(response.Data) != "null") {
					t.Fatal("settings denial envelope drift")
				}
				return nil
			}
			var settings map[string]string
			if err := json.Unmarshal(response.Data, &settings); err != nil || settings == nil {
				t.Fatalf("invalid settings data: %v", err)
			}
			return settings
		}
		decode := func(t *testing.T, state siteState) map[string]string {
			t.Helper()
			var settings map[string]string
			if err := json.Unmarshal([]byte(state.JSON), &settings); err != nil || settings == nil {
				t.Fatalf("invalid persisted settings: %v", err)
			}
			return settings
		}
		reads := []struct {
			name, subject, mode, path, message string
			want int
		}{
			{"public", "", "", "/api/site", "", 200},
			{"anonymous", "", "", "/api/admin/settings", "Blog BFF session required", 401},
			{"editor", editor, "", "/api/admin/settings", "forbidden", 403},
			{"author", author, "", "/api/admin/settings", "forbidden", 403},
			{"moderator", moderator, "", "/api/admin/settings", "forbidden", 403},
			{"roleless", roleless, "", "/api/admin/settings", "forbidden", 403},
			{"unbound", unbound, "", "/api/admin/settings", "forbidden", 403},
			{"suspended", suspended, "", "/api/admin/settings", "forbidden", 403},
			{"admin-AAL1", admin, "aal1", "/api/admin/settings", "multi-factor authentication required", 403},
			{"admin-stale", admin, "stale", "/api/admin/settings", "", 200},
			{"admin", admin, "", "/api/admin/settings", "", 200},
			{"owner", owner, "", "/api/admin/settings", "", 200},
		}
		for _, tc := range reads {
			t.Run("read-"+tc.name, func(t *testing.T) {
				setClaims(tc.subject, tc.mode)
				before, count := readState(t), auditCount(t)
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
				got := check(t, rec, tc.want, tc.message)
				validateResponse(t, http.MethodGet, strings.TrimPrefix(tc.path, "/api"), rec, "BlogSiteSettingsResponse")
				if tc.want == 200 && !reflect.DeepEqual(got, decode(t, before)) {
					t.Fatal("settings read does not match persistence")
				}
				if !reflect.DeepEqual(before, readState(t)) || auditCount(t) != count {
					t.Fatal("settings read changed business or write-audit state")
				}
			})
		}
		writes := []struct {
			name, subject, mode, message string
			actor int64
			want int
			audited bool
		}{
			{"anonymous", "", "", "Blog BFF session required", 0, 401, false},
			{"editor", editor, "", "forbidden", editorID, 403, false},
			{"author", author, "", "forbidden", authorID, 403, false},
			{"moderator", moderator, "", "forbidden", 0, 403, false},
			{"roleless", roleless, "", "forbidden", rolelessID, 403, false},
			{"unbound", unbound, "", "forbidden", 0, 403, false},
			{"suspended", suspended, "", "forbidden", suspendedID, 403, false},
			{"admin-AAL1", admin, "aal1", "multi-factor authentication required", adminID, 403, false},
			{"admin-stale", admin, "stale", "recent multi-factor authentication required", adminID, 403, false},
			{"admin-no-csrf", admin, "no-csrf", "CSRF token mismatch", adminID, 403, false},
			{"malformed", admin, "malformed", "invalid settings payload", adminID, 400, true},
			{"empty-title", admin, "empty-title", "站点标题不能为空", adminID, 400, true},
			{"invalid-rss", admin, "invalid-rss", "RSS 地址格式无效，须为站内路径或 http(s) URL", adminID, 400, true},
			{"invalid-github", admin, "invalid-github", "GitHub 地址格式无效，须为有效的 http(s) URL", adminID, 400, true},
			{"invalid-favicon", admin, "invalid-favicon", "站点图标 (Favicon) 地址格式无效", adminID, 400, true},
			{"admin-update", admin, "", "", adminID, 200, true},
			{"owner-update", owner, "", "", ownerID, 200, true},
		}
		for _, tc := range writes {
			t.Run("write-"+tc.name, func(t *testing.T) {
				setClaims(tc.subject, tc.mode)
				before, count := readState(t), auditCount(t)
				value := suffix + "-site-" + tc.name
				payload := map[string]string{"site_description": "  " + value + "  ", "router_fixture_unknown_key": value}
				switch tc.mode {
				case "empty-title":
					payload["site_title"] = "  "
				case "invalid-rss":
					payload["rss_url"] = "//example.invalid"
				case "invalid-github":
					payload["github_url"] = "/relative"
				case "invalid-favicon":
					payload["favicon_url"] = "//example.invalid"
				}
				body, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				if tc.mode == "malformed" {
					body = []byte("{")
				}
				req := httptest.NewRequest(http.MethodPut, "/api/admin/settings", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				if tc.mode != "no-csrf" {
					tokenRec := httptest.NewRecorder()
					engine.ServeHTTP(tokenRec, httptest.NewRequest(http.MethodGet, "/test/alive", nil))
					var token *http.Cookie
					for _, cookie := range tokenRec.Result().Cookies() {
						if cookie.Name == middleware.BlogCSRFCookie {
							token = cookie
							break
						}
					}
					if tokenRec.Code != http.StatusOK || token == nil || token.Value == "" {
						t.Fatal("CSRF issuance control failed")
					}
					req.AddCookie(token)
					req.Header.Set("X-CSRF-Token", token.Value)
				}
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)
				got := check(t, rec, tc.want, tc.message)
				validateResponse(t, http.MethodPut, "/admin/settings", rec, "BlogSiteSettingsResponse")
				after := readState(t)
				if tc.want != 200 {
					if !reflect.DeepEqual(before, after) {
						t.Fatal("rejected settings write changed the singleton")
					}
				} else {
					expected := decode(t, before)
					expected["site_description"] = value
					if !reflect.DeepEqual(expected, decode(t, after)) || !reflect.DeepEqual(got, expected) || after.UpdatedAt.Before(before.UpdatedAt) {
						t.Fatal("settings update did not preserve merge, trim and allowlist semantics")
					}
					// A fresh anonymous request sees the persisted public settings.
					setClaims("", "")
					public := httptest.NewRecorder()
					engine.ServeHTTP(public, httptest.NewRequest(http.MethodGet, "/api/site", nil))
					validateResponse(t, http.MethodGet, "/site", public, "BlogSiteSettingsResponse")
					if !reflect.DeepEqual(check(t, public, 200, ""), expected) {
						t.Fatal("public settings read diverged after write")
					}
				}
				wantCount := count
				if tc.audited {
					wantCount++
				}
				if auditCount(t) != wantCount {
					t.Fatal("unexpected settings write audit count")
				}
				if tc.audited {
					var actor int64
					var result, digest string
					err := db.QueryRowContext(ctx, "SELECT actor_principal_id,result,session_id FROM blog_authorization_audits WHERE actor_principal_id=ANY($1) AND action='PUT /api/admin/settings' ORDER BY id DESC LIMIT 1", pq.Array(ids)).Scan(&actor, &result, &digest)
					wantResult := "failed"
					if tc.want == 200 {
						wantResult = "success"
					}
					if err != nil || actor != tc.actor || result != wantResult || digest != fmt.Sprintf("%x", sha256.Sum256([]byte(session))) {
						t.Fatalf("settings write audit drift: %v", err)
					}
				}
			})
		}
	})

	t.Run("MembershipWrite", func(t *testing.T) {
		type memberState struct {
			Display, Status string
			Version         int64
			Roles           pq.StringArray
		}
		readMembers := func(t *testing.T) map[int64]memberState {
			t.Helper()
			out := make(map[int64]memberState)
			for _, id := range []int64{adminID, ownerID, rolelessID, suspendedID} {
				var state memberState
				err := db.QueryRowContext(ctx, `SELECT p.display_name,m.status,m.authorization_version,
					ARRAY(SELECT role FROM blog_role_bindings WHERE membership_id=m.id ORDER BY role)
					FROM blog_principals p JOIN blog_memberships m ON m.principal_id=p.id WHERE p.id=$1`, id).
					Scan(&state.Display, &state.Status, &state.Version, &state.Roles)
				if err != nil {
					t.Fatalf("read membership fixture: %v", err)
				}
				out[id] = state
			}
			return out
		}
		type auditRow struct {
			Actor, Target                      int64
			Action, Result, RequestID, Session string
		}
		readAudits := func(t *testing.T) []auditRow {
			t.Helper()
			rows, err := db.QueryContext(ctx, `SELECT actor_principal_id,COALESCE(target_principal_id,0),
				action,result,COALESCE(request_id,''),COALESCE(session_id,'')
				FROM blog_authorization_audits WHERE actor_principal_id=ANY($1) ORDER BY id`, pq.Array(ids))
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			out := make([]auditRow, 0)
			for rows.Next() {
				var row auditRow
				if err := rows.Scan(&row.Actor, &row.Target, &row.Action, &row.Result, &row.RequestID, &row.Session); err != nil {
					t.Fatal(err)
				}
				out = append(out, row)
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			return out
		}

		// The explicit cases pin middleware ordering, domain-only Owner checks,
		// transactional membership effects and the distinct post-handler audit.
		cases := []struct {
			name, subject, mode, message, business string
			actor, target                         int64
			transfer, httpAudit                   bool
			want                                  int
		}{
			{"anonymous", "", "", "Blog BFF session required", "", 0, rolelessID, false, false, 401},
			{"editor", editor, "", "forbidden", "", editorID, rolelessID, false, false, 403},
			{"roleless", roleless, "", "forbidden", "", rolelessID, rolelessID, false, false, 403},
			{"suspended", suspended, "", "forbidden", "", suspendedID, rolelessID, false, false, 403},
			{"admin-AAL1", admin, "aal1", "multi-factor authentication required", "", adminID, rolelessID, false, false, 403},
			{"admin-stale", admin, "stale", "recent multi-factor authentication required", "", adminID, rolelessID, false, false, 403},
			{"admin-no-csrf", admin, "no-csrf", "CSRF token mismatch", "", adminID, rolelessID, false, false, 403},
			{"invalid-status", admin, "invalid-status", "invalid membership request", "", adminID, rolelessID, false, true, 400},
			{"invalid-role", admin, "invalid-role", "invalid membership request", "", adminID, rolelessID, false, true, 400},
			{"admin-grant-owner", admin, "grant-owner", "owner role changes require an owner", "membership_update_denied", adminID, rolelessID, false, true, 403},
			{"admin-edit-owner", admin, "", "owner role changes require an owner", "membership_update_denied", adminID, ownerID, false, true, 403},
			{"admin-self-escalation", admin, "grant-owner", "cannot grant owner to yourself", "", adminID, adminID, false, true, 403},
			{"admin-transfer", admin, "", "owner role changes require an owner", "", adminID, rolelessID, true, true, 403},
			{"owner-transfer-inactive", owner, "", "target must be an active member", "", ownerID, suspendedID, true, true, 400},
			{"owner-transfer-stale", owner, "stale", "recent multi-factor authentication required", "", ownerID, rolelessID, true, false, 403},
			{"admin-update", admin, "", "", "membership_updated", adminID, rolelessID, false, true, 200},
			{"owner-transfer", owner, "", "", "owner_transferred", ownerID, rolelessID, true, true, 200},
			{"former-owner-transfer", owner, "", "owner role changes require an owner", "", ownerID, adminID, true, true, 403},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				before, priorAudits := readMembers(t), readAudits(t)
				claims = nil
				if tc.subject != "" {
					acr, age := "urn:gouno:aal2", time.Duration(0)
					if tc.mode == "aal1" {
						acr = "urn:gouno:aal1"
					}
					if tc.mode == "stale" {
						age = 20 * time.Minute
					}
					claims = jwt.MapClaims{
						"iss": issuer, "sub": tc.subject, "roles": []any{"admin"},
						"acr": acr, "amr": []string{"totp"}, "auth_time": time.Now().Add(-age).Unix(),
					}
				}
				display, status := suffix+"-"+tc.name, "active"
				roles := []string{access.RoleModerator}
				switch tc.mode {
				case "invalid-status":
					status = "invalid"
				case "invalid-role":
					roles = []string{"invalid"}
				case "grant-owner":
					roles = []string{access.RoleOwner}
				}
				payload := map[string]any{"display_name": display, "status": status, "roles": roles, "reason": "isolated router fixture"}
				method, path := http.MethodPut, fmt.Sprintf("/api/admin/members/%d", tc.target)
				auditAction := "PUT /api/admin/members/:principalID"
				if tc.transfer {
					method, path = http.MethodPost, path+"/transfer-owner"
					payload = map[string]any{"reason": "isolated router fixture"}
					auditAction = "POST /api/admin/members/:principalID/transfer-owner"
				}
				body, err := json.Marshal(payload)
				if err != nil {
					t.Fatal(err)
				}
				requestID := suffix + "-" + tc.name
				req := httptest.NewRequest(method, path, bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Request-ID", requestID)
				if tc.mode != "no-csrf" {
					tokenRec := httptest.NewRecorder()
					engine.ServeHTTP(tokenRec, httptest.NewRequest(http.MethodGet, "/test/alive", nil))
					var token *http.Cookie
					for _, cookie := range tokenRec.Result().Cookies() {
						if cookie.Name == middleware.BlogCSRFCookie {
							token = cookie
							break
						}
					}
					if tokenRec.Code != http.StatusOK || token == nil || token.Value == "" {
						t.Fatal("CSRF issuance control failed")
					}
					req.AddCookie(token)
					req.Header.Set("X-CSRF-Token", token.Value)
				}
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, req)
				var envelope struct {
					Code    int             `json:"code"`
					Message string          `json:"message"`
					Data    json.RawMessage `json:"data"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || rec.Code != tc.want || envelope.Code != tc.want {
					t.Fatalf("unexpected response status=%d code=%d want=%d err=%v", rec.Code, envelope.Code, tc.want, err)
				}
				if tc.want != http.StatusOK {
					if envelope.Message != tc.message || (len(envelope.Data) != 0 && string(envelope.Data) != "null") {
						t.Fatal("rejected membership response drift")
					}
				} else {
					var data map[string]bool
					key := "updated"
					if tc.transfer {
						key = "transferred"
					}
					if err := json.Unmarshal(envelope.Data, &data); err != nil || !data[key] {
						t.Fatal("missing successful membership acknowledgement")
					}
					target := before[tc.target]
					target.Version++
					if tc.transfer {
						target.Roles = pq.StringArray{access.RoleModerator, access.RoleOwner}
						actor := before[tc.actor]
						actor.Version++
						actor.Roles = pq.StringArray{access.RoleAdmin}
						before[tc.actor] = actor
					} else {
						target.Display, target.Status = display, status
						target.Roles = pq.StringArray{access.RoleModerator}
					}
					before[tc.target] = target
				}
				if !reflect.DeepEqual(before, readMembers(t)) {
					t.Fatal("membership state diverged from the admitted mutation or denial")
				}

				// Denials before sensitive-action middleware must not create its
				// audit. Domain denials can append their documented evidence only.
				afterAudits := readAudits(t)
				count := 0
				if tc.business != "" {
					count++
				}
				if tc.httpAudit {
					count++
				}
				if len(afterAudits) != len(priorAudits)+count || !reflect.DeepEqual(afterAudits[:len(priorAudits)], priorAudits) {
					t.Fatal("unexpected audit append or modification")
				}
				appended := afterAudits[len(priorAudits):]
				if tc.business != "" {
					result := "success"
					if tc.business == "membership_update_denied" {
						result = "denied"
					}
					row := appended[0]
					if row.Actor != tc.actor || row.Target != tc.target || row.Action != tc.business || row.Result != result || row.RequestID != requestID {
						t.Fatal("membership transaction audit identity or result drift")
					}
					appended = appended[1:]
				}
				if tc.httpAudit {
					result := "failed"
					if tc.want == http.StatusOK {
						result = "success"
					}
					row := appended[0]
					if row.Actor != tc.actor || row.Target != 0 || row.Action != auditAction || row.Result != result ||
						row.Session != fmt.Sprintf("%x", sha256.Sum256([]byte(session))) {
						t.Fatal("sensitive-action audit identity, session digest or result drift")
					}
				}
			})
		}
	})
}
