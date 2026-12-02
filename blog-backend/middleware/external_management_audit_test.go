package middleware

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/rushairer/blog-backend/internal/access"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestExternalManagementAuditFailureBoundary(t *testing.T) {
	for _, tc := range []struct {
		name        string
		method      string
		status      int
		independent bool
		fail        bool
		wantCalls   int
		wantLogs    int
	}{
		{"success after cancellation", http.MethodPost, 201, true, false, 1, 0},
		{"uncertain insert", http.MethodPost, 201, true, true, 1, 1},
		{"failed mutation", http.MethodPost, 400, true, true, 1, 1},
		{"safe read", http.MethodGet, 200, true, true, 0, 0},
		{"legacy unchanged", http.MethodPost, 201, false, true, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, observed := observer.New(zap.ErrorLevel)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			recorder := func(auditCtx context.Context, value access.SecurityAudit) error {
				calls++
				if tc.independent {
					deadline, ok := auditCtx.Deadline()
					if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 2*time.Second || auditCtx.Err() != nil {
						t.Fatal("audit must have an independent finite deadline")
					}
				} else if !errors.Is(auditCtx.Err(), context.Canceled) {
					t.Fatal("legacy audit context changed")
				}
				wantResult := "success"
				if tc.status >= 400 {
					wantResult = "failed"
				}
				if value.ActorPrincipalID != 17 || value.Action != tc.method+" /fixture/:id" || value.Result != wantResult {
					t.Fatalf("unexpected audit identity or result: %v", value.Result)
				}
				if tc.fail {
					return errors.New("private-storage-fixture")
				}
				return nil
			}
			engine := gin.New()
			engine.Use(func(c *gin.Context) {
				var snapshot access.Snapshot
				snapshot.Principal.ID = 17
				c.Set(BlogAccessContextKey, snapshot)
				c.Set("logger", zap.New(core))
				c.Set("request_id", "private-request-fixture")
				c.Next()
			})
			engine.Use(auditSensitiveChanges(recorder, tc.independent))
			engine.Handle(tc.method, "/fixture/:id", func(c *gin.Context) {
				c.String(tc.status, "original-response")
				cancel()
			})
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, "/fixture/private-path-fixture", nil).WithContext(ctx)
			engine.ServeHTTP(rec, req)
			if calls != tc.wantCalls || rec.Code != tc.status || rec.Body.String() != "original-response" {
				t.Fatal("audit changed response or dispatch count")
			}
			logs := observed.All()
			if len(logs) != tc.wantLogs {
				t.Fatalf("failure diagnostics=%d want=%d", len(logs), tc.wantLogs)
			}
			for _, entry := range logs {
				if entry.Message != "external capability management audit write failed" || len(entry.Context) != 0 {
					t.Fatal("audit failure diagnostic was not fixed and redacted")
				}
			}
		})
	}
}
