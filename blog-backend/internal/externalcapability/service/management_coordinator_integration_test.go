package service

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/rushairer/blog-backend/internal/access"
	"github.com/rushairer/blog-backend/internal/dbtx"
	"github.com/rushairer/blog-backend/internal/externalcapability/repository"
	"github.com/rushairer/blog-backend/internal/testsupport"
)

// Test the actual service coordinator with the migrated database, not HTTP
// authorization or response delivery. Force an audit FK violation after SQL.
func TestExternalManagementCoordinatorIntegration(t *testing.T) {
	db := testsupport.OpenTestDB(t)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	actor := testsupport.Principal(t, db)
	const missingActor int64 = 9223372036854775807
	var exists bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM blog_principals WHERE id=$1)", missingActor).Scan(&exists); err != nil || exists {
		t.Fatal("missing actor fixture is not absent")
	}
	repo := repository.New(db)
	svc := New(repo, externalRegistry(), fixedLimiter{allowed: true}, nil)
	accessSvc := access.NewService(db, access.Bootstrap{})
	m := NewManagementTransactions(svc, repo, dbtx.NewTransactor(db, nil), accessSvc)
	audit := access.SecurityAudit{ActorPrincipalID: actor}
	var attempted int
	m.audit = func(ctx context.Context, tx *sql.Tx, a access.SecurityAudit) error {
		attempted++
		a.ActorPrincipalID = missingActor
		return accessSvc.RecordSecurityAuditTx(ctx, tx, a)
	}
	count := func(query string, want int, args ...any) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, query, args...).Scan(&got); err != nil || got != want {
			t.Fatalf("fixture count=%d want=%d err=%v", got, want, err)
		}
	}
	var initialCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM external_api_clients WHERE created_by_principal_id=$1", actor).Scan(&initialCount); err != nil {
		t.Fatal(err)
	}
	if created, err := m.CreateClient(ctx, audit, "rollback create", nil, true, 60, nil); created != nil || !errors.Is(err, ErrAuditUnavailable) {
		t.Fatal("failed create disclosed a result or lost audit failure")
	}
	count("SELECT COUNT(*) FROM external_api_clients WHERE created_by_principal_id=$1", initialCount, actor)
	m.audit = accessSvc.RecordSecurityAuditTx
	initial, err := m.CreateClient(ctx, audit, "initial", []string{"content.safe_read"}, true, 60, nil)
	if err != nil || initial == nil || initial.APIKey == "" {
		t.Fatal("acknowledged create failed")
	}
	id := initial.Client.ID
	m.audit = func(ctx context.Context, tx *sql.Tx, a access.SecurityAudit) error {
		attempted++
		a.ActorPrincipalID = missingActor
		return accessSvc.RecordSecurityAuditTx(ctx, tx, a)
	}
	if item, err := m.UpdateClient(ctx, audit, id, "changed", nil, false, 120, nil); item != nil || !errors.Is(err, ErrAuditUnavailable) {
		t.Fatal("failed update disclosed a result or lost audit failure")
	}
	if rotated, err := m.RotateClientKey(ctx, audit, id); rotated != nil || !errors.Is(err, ErrAuditUnavailable) {
		t.Fatal("failed rotation disclosed a key or lost audit failure")
	}
	if err := m.RevokeClient(ctx, audit, id); !errors.Is(err, ErrAuditUnavailable) {
		t.Fatal("failed revoke lost audit failure")
	}
	if attempted != 4 {
		t.Fatalf("unexpected audit attempts: %d", attempted)
	}
	stored, err := repo.FindByID(ctx, id)
	if err != nil || stored.Name != "initial" || !stored.Enabled || stored.RevokedAt != nil ||
		stored.RateLimitPerMinute != 60 || len(stored.Capabilities) != 1 || stored.Capabilities[0] != "content.safe_read" {
		t.Fatal("failed audit left business changes")
	}
	if client, err := svc.Authenticate(ctx, initial.APIKey); err != nil || client.ID != id {
		t.Fatal("failed rotation or revoke invalidated the original key")
	}
	count("SELECT COUNT(*) FROM blog_authorization_audits WHERE actor_principal_id=$1 AND action=$2", 1, actor, managementCreateAction)
	for _, action := range []string{managementUpdateAction, managementRotateAction, managementRevokeAction} {
		count("SELECT COUNT(*) FROM blog_authorization_audits WHERE actor_principal_id=$1 AND action=$2", 0, actor, action)
	}

	// These are new explicit fixture operations after proven rollback, not
	// automatic retries of an uncertain transaction.
	m.audit = accessSvc.RecordSecurityAuditTx
	updated, err := m.UpdateClient(ctx, audit, id, "changed", nil, true, 120, nil)
	if err != nil || updated == nil || updated.Name != "changed" || updated.RateLimitPerMinute != 120 {
		t.Fatal("acknowledged update failed")
	}
	rotated, err := m.RotateClientKey(ctx, audit, id)
	if err != nil || rotated == nil || rotated.APIKey == "" || rotated.APIKey == initial.APIKey {
		t.Fatal("acknowledged rotation failed")
	}
	if _, err := svc.Authenticate(ctx, initial.APIKey); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("old key survived acknowledged rotation")
	}
	if client, err := svc.Authenticate(ctx, rotated.APIKey); err != nil || client.ID != id {
		t.Fatal("new key was not committed")
	}
	if err := m.RevokeClient(ctx, audit, id); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Authenticate(ctx, rotated.APIKey); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("key survived acknowledged revoke")
	}
	for _, action := range []string{managementCreateAction, managementUpdateAction, managementRotateAction, managementRevokeAction} {
		count("SELECT COUNT(*) FROM blog_authorization_audits WHERE actor_principal_id=$1 AND action=$2 AND result='success'", 1, actor, action)
	}
}
