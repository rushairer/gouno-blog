package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rushairer/blog-backend/internal/access"
	"github.com/rushairer/blog-backend/middleware"
	externaldomain "github.com/rushairer/blog-backend/internal/externalcapability/domain"
	externalservice "github.com/rushairer/blog-backend/internal/externalcapability/service"
	"github.com/rushairer/blog-backend/internal/tool"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"go.yaml.in/yaml/v3"
)

type adminResponseContractService struct {
	*fakeCapabilityService
	empty bool
	err   error
}

func (s adminResponseContractService) ExternalCatalog() []tool.CatalogItem {
	return (responseContractCatalog{fakeCapabilityService: s.fakeCapabilityService, empty: s.empty}).CatalogForClient(nil)
}

func (s adminResponseContractService) ListClients(ctx context.Context) ([]externaldomain.Client, error) {
	if s.empty {
		return []externaldomain.Client{}, nil
	}
	return s.fakeCapabilityService.ListClients(ctx)
}

func (s adminResponseContractService) ListAudits(context.Context, int64, int) ([]externaldomain.InvocationAudit, error) {
	if s.empty {
		return []externaldomain.InvocationAudit{}, nil
	}
	return []externaldomain.InvocationAudit{{
		ID: 9007199254740993, ClientID: s.client.ID, Capability: "content.list_published_posts",
		Result: "success", StatusCode: 200, SourceIP: "192.0.2.1",
		CreatedAt: s.client.CreatedAt,
	}}, nil
}

func (s adminResponseContractService) CreateClient(context.Context, access.SecurityAudit, string, []string, bool, int, *time.Time) (*externaldomain.CreatedClient, error) {
	return s.created, s.err
}

func (s adminResponseContractService) RotateClientKey(context.Context, access.SecurityAudit, int64) (*externaldomain.CreatedClient, error) {
	return s.created, s.err
}

func (s adminResponseContractService) UpdateClient(context.Context, access.SecurityAudit, int64, string, []string, bool, int, *time.Time) (*externaldomain.Client, error) {
	return s.client, s.err
}

func (s adminResponseContractService) RevokeClient(context.Context, access.SecurityAudit, int64) error {
	return s.err
}

// Exercise the actual management handlers, not the BFF authorization chain.
// The synthetic credential never leaves the test fixture.
func TestExternalAdminSuccessResponseOpenAPIContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	raw, err := os.ReadFile("../../../config/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	type response struct {
		Headers map[string]struct {
			Schema struct{ Example any }
		}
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
	const (
		root = "/admin/external-api"
		prefix = "#/components/schemas/"
		secret = "gouno_live_fixture-secret-once"
		exactID = "9007199254740993"
	)
	createdSchema, ok := spec.Components.Schemas["ExternalAPICreatedClient"].(map[string]any)
	if !ok {
		t.Fatal("missing created client schema")
	}
	properties, ok := createdSchema["properties"].(map[string]any)
	if !ok {
		t.Fatal("missing created client properties")
	}
	keySchema, ok := properties["api_key"].(map[string]any)
	if !ok || keySchema["readOnly"] != true || keySchema["writeOnly"] == true {
		t.Fatal("one-time key must be documented as response-only")
	}

	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	creator := int64(9007199254740993)
	client := &externaldomain.Client{
		ID: 9007199254740993, Name: "fixture", KeyPrefix: "gouno_live_fixture",
		Capabilities: []string{}, Enabled: true, RateLimitPerMinute: 60,
		CreatedByPrincipalID: &creator, CreatedAt: now, UpdatedAt: now,
	}
	fake := &fakeCapabilityService{
		client: client,
		created: &externaldomain.CreatedClient{Client: *client, APIKey: secret},
	}
	cases := []struct {
		name, method, path, body, schema string
		status int
		noStore, hasSecret, empty, hasID bool
		failure error
	}{
		{name: "catalog", method: "GET", path: root+"/capabilities", schema: "ExternalCapabilityCatalogResponse", status: 200, noStore: true},
		{name: "empty catalog", method: "GET", path: root+"/capabilities", schema: "ExternalCapabilityCatalogResponse", status: 200, noStore: true, empty: true},
		{name: "list", method: "GET", path: root+"/clients", schema: "ExternalAPIClientListResponse", status: 200, noStore: true, hasID: true},
		{name: "empty list", method: "GET", path: root+"/clients", schema: "ExternalAPIClientListResponse", status: 200, noStore: true, empty: true},
		{name: "create", method: "POST", path: root+"/clients", body: "{\"name\":\"fixture\"}", schema: "ExternalAPICreatedClientResponse", status: 201, noStore: true, hasSecret: true, hasID: true},
		{name: "update", method: "PUT", path: root+"/clients/{id}", body: "{\"name\":\"fixture\",\"enabled\":true}", schema: "ExternalAPIClientResponse", status: 200, hasID: true},
		{name: "rotate", method: "POST", path: root+"/clients/{id}/rotate", schema: "ExternalAPICreatedClientResponse", status: 200, noStore: true, hasSecret: true, hasID: true},
		{name: "revoke", method: "DELETE", path: root+"/clients/{id}", schema: "ExternalAPIClientRevokedResponse", status: 200},
		{name: "audits", method: "GET", path: root+"/audits", schema: "ExternalInvocationAuditListResponse", status: 200, noStore: true, hasID: true},
		{name: "empty audits", method: "GET", path: root+"/audits", schema: "ExternalInvocationAuditListResponse", status: 200, noStore: true, empty: true},
		{name: "create partial failure", method: "POST", path: root+"/clients", body: "{\"name\":\"fixture\"}", schema: "ExternalManagementFailureResponse", status: 500, failure: errors.New("private-storage-fixture")},
		{name: "create uncertain commit", method: "POST", path: root+"/clients", body: "{\"name\":\"fixture\"}", schema: "ExternalManagementFailureResponse", status: 500, noStore: true, failure: errors.Join(externalservice.ErrManagementCommitUncertain, externalservice.ErrInvalid, errors.New("private-storage-fixture"))},
		{name: "update partial failure", method: "PUT", path: root+"/clients/{id}", body: "{\"name\":\"fixture\",\"enabled\":true}", schema: "ExternalManagementFailureResponse", status: 500, failure: errors.New("private-storage-fixture")},
		{name: "update uncertain commit", method: "PUT", path: root+"/clients/{id}", body: "{\"name\":\"fixture\",\"enabled\":true}", schema: "ExternalManagementFailureResponse", status: 500, noStore: true, failure: errors.Join(externalservice.ErrManagementCommitUncertain, externalservice.ErrInvalid, errors.New("private-storage-fixture"))},
		{name: "rotate partial failure", method: "POST", path: root+"/clients/{id}/rotate", schema: "ExternalManagementFailureResponse", status: 500, failure: errors.New("private-storage-fixture")},
		{name: "rotate uncertain commit", method: "POST", path: root+"/clients/{id}/rotate", schema: "ExternalManagementFailureResponse", status: 500, noStore: true, failure: errors.Join(externalservice.ErrManagementCommitUncertain, externalservice.ErrInvalid, errors.New("private-storage-fixture"))},
		{name: "revoke partial failure", method: "DELETE", path: root+"/clients/{id}", schema: "ExternalManagementFailureResponse", status: 500, failure: errors.New("private-storage-fixture")},
		{name: "revoke uncertain commit", method: "DELETE", path: root+"/clients/{id}", schema: "ExternalManagementFailureResponse", status: 500, noStore: true, failure: errors.Join(externalservice.ErrManagementCommitUncertain, externalservice.ErrInvalid, errors.New("private-storage-fixture"))},
		{name: "rotate not found", method: "POST", path: root+"/clients/{id}/rotate", schema: "ExternalCapabilityErrorResponse", status: 404, failure: errors.Join(externalservice.ErrNotFound, errors.New("private-storage-fixture"))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := adminResponseContractService{fakeCapabilityService: fake, empty: tc.empty, err: tc.failure}
			ctrl := New(service, service)
			router := gin.New()
			group := router.Group("/api"+root)
			group.Use(func(c *gin.Context) {
				c.Set(middleware.BlogAccessContextKey, access.Snapshot{Principal: access.Principal{ID: creator}})
				c.Next()
			})
			group.GET("/capabilities", ctrl.ListExternalCapabilities)
			group.GET("/clients", ctrl.ListClients)
			group.POST("/clients", ctrl.CreateClient)
			group.PUT("/clients/:id", ctrl.UpdateClient)
			group.POST("/clients/:id/rotate", ctrl.RotateClientKey)
			group.DELETE("/clients/:id", ctrl.RevokeClient)
			group.GET("/audits", ctrl.ListAudits)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, "/api"+strings.ReplaceAll(tc.path, "{id}", exactID), strings.NewReader(tc.body))
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d want=%d", rec.Code, tc.status)
			}
			var envelope map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
				t.Fatal(err)
			}
			wire := rec.Body.String()
			if strings.Contains(wire, "\"key_hash\"") || strings.Contains(wire, "private-storage-fixture") ||
				strings.Contains(wire, secret) != tc.hasSecret ||
				strings.Contains(wire, "\"api_key\"") != tc.hasSecret {
				t.Fatal("unexpected credential or diagnostic projection")
			}
			if tc.failure != nil {
				wantMessage := "\"external capability operation failed\""
				if errors.Is(tc.failure, externalservice.ErrManagementCommitUncertain) {
					wantMessage = "\"external capability operation outcome unconfirmed; verify state before retrying\""
					if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Retry-After") != "" {
						t.Fatal("uncertain outcome must not be cached or invite automatic retry")
					}
				}
				if tc.status == http.StatusNotFound {
					wantMessage = "\"external API client not found\""
				}
				if len(envelope["data"]) != 0 || string(envelope["code"]) != strconv.Itoa(tc.status) ||
					string(envelope["message"]) != wantMessage {
					t.Fatal("failure response exposed data or changed its fixed diagnostic")
				}
			}
			doc := spec.Paths[tc.path][strings.ToLower(tc.method)].Responses[strconv.Itoa(tc.status)]
			ref := doc.Content["application/json"].Schema.Ref
			if ref != prefix+tc.schema || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("unexpected response schema %q", ref)
			}
			if tc.noStore {
				if doc.Headers["Cache-Control"].Schema.Example != "no-store" || rec.Header().Get("Cache-Control") != "no-store" {
					t.Fatal("missing no-store contract")
				}
			}
			schemas := map[string]any{}
			for _, name := range []string{
				tc.schema, "ExternalAPIClient", "ExternalAPICreatedClient",
				"ExternalInvocationAudit", "ExternalCapability",
			} {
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
			const url = "https://example.invalid/external-admin-response.json"
			if err := compiler.AddResource(url, bytes.NewReader(resource)); err != nil {
				t.Fatal(err)
			}
			compiled, err := compiler.Compile(url)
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
			if tc.failure != nil {
				return
			}
			if string(envelope["code"]) != "200" || string(envelope["message"]) != "\"success\"" {
				t.Fatal("existing success envelope changed")
			}
			if tc.hasID && !strings.Contains(wire, "\"id\":"+exactID) {
				t.Fatal("exact wire identity lost")
			}
			if tc.empty && string(envelope["data"]) != "[]" {
				t.Fatal("empty list is not an array")
			}
		})
	}
}
