package controller_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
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
	pagedomain "github.com/rushairer/blog-backend/internal/page/domain"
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
// real token verification or session-store lookup is performed by the read matrix.
// The PostScope and PageScope subtests mutate only their disposable fixtures.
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
	editor, editorID := seed(access.RoleEditor, "active")
	author, authorID := seed(access.RoleAuthor, "active")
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
}
