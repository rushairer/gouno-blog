package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	externaldomain "github.com/rushairer/blog-backend/internal/externalcapability/domain"
	externalservice "github.com/rushairer/blog-backend/internal/externalcapability/service"
	"github.com/rushairer/blog-backend/internal/tool"
	"github.com/rushairer/blog-backend/middleware"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"go.yaml.in/yaml/v3"
)

type responseContractCatalog struct {
	*fakeCapabilityService
	empty bool
}

func (s responseContractCatalog) CatalogForClient(*externaldomain.Client) []tool.CatalogItem {
	if s.empty {
		return []tool.CatalogItem{}
	}
	return []tool.CatalogItem{{
		Name: "content.list_published_posts", Description: "Published posts",
		Parameters: json.RawMessage("{\"type\":\"object\"}"),
		Surfaces: []string{"external"}, Risk: "read",
	}}
}

// Validate the actual transport envelope against the repository's parsed
// response schemas. This does not validate individual Tool output schemas,
// production proxy behavior, or management/BFF middleware.
func TestExternalMachineResponseOpenAPIContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	raw, err := os.ReadFile("../../../config/openapi.yaml")
	if err != nil {
		// The controller package is under internal/externalcapability/controller.
		t.Fatal(err)
	}
	type header struct {
		Schema struct {
			Example any
		}
	}
	type response struct {
		Headers map[string]header
		Content map[string]struct {
			Schema struct {
				Ref string `yaml:"$ref"`
			}
		}
	}
	var spec struct {
		Paths map[string]map[string]struct {
			Responses map[string]response
		}
		Components struct {
			Schemas map[string]any
		}
	}
	if err := yaml.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	const catalogPath = "/external/v1/capabilities"
	const invokePath = "/external/v1/capabilities/{name}/invoke"
	const prefix = "#/components/schemas/"
	type scenario struct {
		name, method, path, body, bearer, origin string
		admissionErr, failureErr, invokeErr error
		empty, globalLimit bool
		status int
		message string
	}
	cases := []scenario{
		{name: "catalog", method: "GET", path: catalogPath, bearer: "gouno_live_valid", status: 200, message: "success"},
		{name: "empty catalog", method: "GET", path: catalogPath, bearer: "gouno_live_valid", empty: true, status: 200, message: "success"},
		{name: "catalog unauthorized", method: "GET", path: catalogPath, status: 401, message: "invalid external API key"},
		{name: "catalog origin", method: "GET", path: catalogPath, origin: "https://example.com", status: 403, message: "external API is server-to-server only"},
		{name: "catalog rate", method: "GET", path: catalogPath, bearer: "gouno_live_valid", admissionErr: externalservice.ErrRateLimited, status: 429, message: "external capability rate limit exceeded"},
		{name: "catalog outage", method: "GET", path: catalogPath, bearer: "gouno_live_valid", admissionErr: errors.New("private-fixture"), status: 500, message: "external capability operation failed"},
		{name: "invoke", method: "POST", path: invokePath, bearer: "gouno_live_valid", body: "{}", status: 200, message: "success"},
		{name: "invoke bad JSON", method: "POST", path: invokePath, bearer: "gouno_live_valid", body: "null", status: 400, message: "invalid external capability request"},
		{name: "invoke unauthorized", method: "POST", path: invokePath, body: "{}", status: 401, message: "invalid external API key"},
		{name: "invoke origin", method: "POST", path: invokePath, origin: "https://example.com", body: "{}", status: 403, message: "external API is server-to-server only"},
		{name: "invoke denied", method: "POST", path: invokePath, bearer: "gouno_live_valid", body: "{}", invokeErr: externalservice.ErrForbidden, status: 403, message: "external capability is not authorized"},
		{name: "invoke rate", method: "POST", path: invokePath, bearer: "gouno_live_invalid", body: "{}", failureErr: externalservice.ErrRateLimited, status: 429, message: "external capability rate limit exceeded"},
		{name: "invoke body limit", method: "POST", path: invokePath, bearer: "gouno_live_valid", body: "{}"+strings.Repeat(" ", middleware.MaxAPIJSONBody), globalLimit: true, status: 413, message: "request body is too large"},
		{name: "invoke isolated body limit", method: "POST", path: invokePath, bearer: "gouno_live_valid", body: "{}"+strings.Repeat(" ", middleware.MaxAPIJSONBody), status: 413, message: "external capability JSON request exceeds 2 MiB"},
		{name: "invoke audit failure", method: "POST", path: invokePath, bearer: "gouno_live_valid", body: "{}", invokeErr: errors.Join(externalservice.ErrAuditUnavailable, errors.New("private-fixture")), status: 500, message: "external capability operation failed"},
	}
	covered := make(map[string]map[string]bool)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeCapabilityService{
				client: &externaldomain.Client{ID: 1, Enabled: true, RateLimitPerMinute: 60},
				authAttemptErr: tc.admissionErr, authFailureErr: tc.failureErr, invokeErr: tc.invokeErr,
			}
			ctrl := New(responseContractCatalog{fakeCapabilityService: fake, empty: tc.empty})
			router := gin.New()
			if tc.globalLimit {
				router.Use(middleware.RequestBodyLimitMiddleware())
			}
			group := router.Group("/api/external/v1")
			group.Use(ctrl.RejectBrowserOrigin(), ctrl.Authenticate(), ctrl.RateLimit())
			group.GET("/capabilities", ctrl.Catalog)
			group.POST("/capabilities/:name/invoke", ctrl.Invoke)
			path := "/api" + strings.ReplaceAll(tc.path, "{name}", "content.list_published_posts")
			req := httptest.NewRequest(tc.method, path, strings.NewReader(tc.body))
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", rec.Code, tc.status, rec.Body.String())
			}
			code := strconv.Itoa(rec.Code)
			op := spec.Paths[tc.path][strings.ToLower(tc.method)]
			doc, ok := op.Responses[code]
			if !ok {
				t.Fatalf("undocumented status %s", code)
			}
			ref := doc.Content["application/json"].Schema.Ref
			wantRef := prefix + "ExternalCapabilityErrorResponse"
			if tc.status == http.StatusOK {
				if tc.path == catalogPath {
					wantRef = prefix + "ExternalCapabilityCatalogResponse"
				} else {
					wantRef = prefix + "ExternalCapabilityInvokeResponse"
				}
			}
			if ref != wantRef || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("response schema=%q content type=%q", ref, rec.Header().Get("Content-Type"))
			}

			// Only the four scoped schemas participate. Resolve local references
			// and disable every external resource loader.
			schemas := map[string]any{}
			for _, name := range []string{"ExternalCapabilityCatalogResponse", "ExternalCapabilityInvokeResponse", "ExternalCapabilityErrorResponse", "ExternalCapability"} {
				if spec.Components.Schemas[name] == nil {
					t.Fatalf("missing schema %s", name)
				}
				schemas[name] = spec.Components.Schemas[name]
			}
			resource, err := json.Marshal(map[string]any{
				"$ref": ref, "components": map[string]any{"schemas": schemas},
			})
			if err != nil {
				t.Fatal(err)
			}
			compiler := jsonschema.NewCompiler()
			compiler.Draft = jsonschema.Draft2020
			compiler.LoadURL = func(string) (io.ReadCloser, error) {
				return nil, errors.New("external schema loading disabled")
			}
			const schemaURL = "https://example.invalid/external-response.json"
			if err := compiler.AddResource(schemaURL, bytes.NewReader(resource)); err != nil {
				t.Fatal(err)
			}
			compiled, err := compiler.Compile(schemaURL)
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if err := compiled.Validate(body); err != nil {
				t.Fatal(err)
			}
			if body["code"] != float64(tc.status) || body["message"] != tc.message {
				t.Fatalf("envelope differs: %s", rec.Body.String())
			}
			if tc.status != http.StatusOK {
				if _, exists := body["data"]; exists || strings.Contains(rec.Body.String(), "private-fixture") || strings.Contains(rec.Body.String(), "gouno_live_") {
					t.Fatalf("unexpected error result or diagnostic: %s", rec.Body.String())
				}
			}
			wantHeaders := map[string]string{}
			switch tc.status {
			case 200:
				wantHeaders["Cache-Control"] = "no-store"
			case 401:
				wantHeaders["WWW-Authenticate"] = "Bearer"
			case 429:
				wantHeaders["Retry-After"] = "60"
			}
			for key, want := range wantHeaders {
				h, ok := doc.Headers[key]
				if !ok || rec.Header().Get(key) != want {
					t.Fatalf("missing or mismatched documented header %s", key)
				}
				example, err := json.Marshal(h.Schema.Example)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Trim(string(example), "\"") != want {
					t.Fatalf("header example mismatch %s: %s", key, example)
				}
			}
			if covered[tc.path] == nil {
				covered[tc.path] = map[string]bool{}
			}
			covered[tc.path][code] = true
		})
	}
	for _, path := range []string{catalogPath, invokePath} {
		method := "get"
		if path == invokePath {
			method = "post"
		}
		for status := range spec.Paths[path][method].Responses {
			if !covered[path][status] {
				t.Errorf("documented response has no exercised case: %s %s", path, status)
			}
		}
	}
}
