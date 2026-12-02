package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/rushairer/blog-backend/internal/access"
	"github.com/rushairer/blog-backend/internal/dbtx"
	externaldomain "github.com/rushairer/blog-backend/internal/externalcapability/domain"
	"github.com/rushairer/blog-backend/internal/externalcapability/repository"
	"github.com/rushairer/blog-backend/internal/testsupport"
)

// This tests the transaction-scoped persistence ports, not production HTTP wiring.
// Both capabilities keep ownership of their SQL; a real FK violation must undo
// each client mutation before any HTTP coordinator is allowed to use these ports.
func TestExternalManagementTransactionPersistence(t *testing.T) {
	db := testsupport.OpenTestDB(t)
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	actor := testsupport.Principal(t, db)
	accessSvc := access.NewService(db, access.Bootstrap{})
	repo := repository.New(db)
	transactor := dbtx.NewTransactor(db, nil)
	const missingActor int64 = 9223372036854775807
	var exists bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM blog_principals WHERE id=$1)", missingActor).Scan(&exists); err != nil || exists {
		t.Fatal("missing actor fixture is not absent")
	}
	if err := accessSvc.RecordSecurityAuditTx(ctx, nil, access.SecurityAudit{ActorPrincipalID: actor, Action: "fixture", Result: "success"}); err == nil {
		t.Fatal("nil transaction accepted")
	}
	for _, operation := range []string{"create", "update", "rotate", "revoke"} {
		t.Run(operation, func(t *testing.T) {
			initialHash := sha256.Sum256([]byte(fmt.Sprintf("initial-%d-%s", actor, operation)))
			newHash := sha256.Sum256([]byte(fmt.Sprintf("replacement-%d-%s", actor, operation)))
			initialPrefix := fmt.Sprintf("fixture-%d-%s-i", actor, operation)
			newPrefix := fmt.Sprintf("fixture-%d-%s-r", actor, operation)
			item := &externaldomain.Client{
				Name: "initial", KeyPrefix: initialPrefix,
				Capabilities: []string{"content.safe_read"}, Enabled: true,
				RateLimitPerMinute: 60, CreatedByPrincipalID: &actor,
			}
			if operation != "create" {
				if err := repo.Create(ctx, item, initialHash[:]); err != nil {
					t.Fatal(err)
				}
			}
			mutate := func(tx *sql.Tx) error {
				m := repo.MutationsTx(tx)
				switch operation {
				case "create":
					return m.Create(ctx, item, initialHash[:])
				case "update":
					_, err := m.UpdatePolicy(ctx, item.ID, "changed", []string{}, false, 120, nil)
					return err
				case "rotate":
					_, err := m.RotateKey(ctx, item.ID, newPrefix, newHash[:])
					return err
				default:
					return m.Revoke(ctx, item.ID)
				}
			}
			action := "fixture external transaction " + operation + fmt.Sprint(actor)
			run := func(auditActor int64) error {
				return transactor.Run(ctx, func(tx *sql.Tx) error {
					if err := mutate(tx); err != nil {
						return err
					}
					return accessSvc.RecordSecurityAuditTx(ctx, tx, access.SecurityAudit{
						ActorPrincipalID: auditActor, Action: action, Result: "success",
					})
				})
			}
			var fk *pq.Error
			if err := run(missingActor); !errors.As(err, &fk) || fk.Code != "23503" {
				t.Fatal("expected a real audit foreign-key failure")
			}
			countAudit := func(want int) {
				t.Helper()
				var total, matching int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(*) FILTER (
					WHERE actor_principal_id=$2 AND result='success')
					FROM blog_authorization_audits WHERE action=$1`, action, actor).Scan(&total, &matching); err != nil {
					t.Fatal(err)
				}
				if total != want || matching != want {
					t.Fatalf("audit counts total=%d matching=%d want=%d", total, matching, want)
				}
			}
			countAudit(0)
			if operation == "create" {
				if item.ID <= 0 {
					t.Fatal("create did not reach SQL before audit fault")
				}
				if _, err := repo.FindByID(ctx, item.ID); !errors.Is(err, sql.ErrNoRows) {
					t.Fatal("failed audit left a created client")
				}
			} else {
				stored, err := repo.FindByID(ctx, item.ID)
				if err != nil {
					t.Fatal(err)
				}
				if stored.Name != "initial" || !stored.Enabled || stored.RevokedAt != nil ||
					stored.KeyPrefix != initialPrefix || stored.RateLimitPerMinute != 60 ||
					!slices.Equal(stored.Capabilities, []string{"content.safe_read"}) {
					t.Fatal("failed audit left a business mutation")
				}
				var hash []byte
				if err := db.QueryRowContext(ctx, "SELECT key_hash FROM external_api_clients WHERE id=$1", item.ID).Scan(&hash); err != nil || !slices.Equal(hash, initialHash[:]) {
					t.Fatal("failed audit changed credential hash")
				}
			}

			// A new, explicit fixture transaction is not an automatic retry of a
			// production request. The prior FK violation proves rollback here.
			if err := run(actor); err != nil {
				t.Fatal(err)
			}
			countAudit(1)
			stored, err := repo.FindByID(ctx, item.ID)
			if err != nil {
				t.Fatal(err)
			}
			switch operation {
			case "create":
				if stored.CreatedByPrincipalID == nil || *stored.CreatedByPrincipalID != actor {
					t.Fatal("committed client missing creator")
				}
			case "update":
				if stored.Name != "changed" || stored.Enabled || stored.RateLimitPerMinute != 120 || len(stored.Capabilities) != 0 {
					t.Fatal("committed policy missing")
				}
			case "rotate":
				var hash []byte
				if err := db.QueryRowContext(ctx, "SELECT key_hash FROM external_api_clients WHERE id=$1", item.ID).Scan(&hash); err != nil || !slices.Equal(hash, newHash[:]) || stored.KeyPrefix != newPrefix {
					t.Fatal("committed rotation missing")
				}
			case "revoke":
				if stored.Enabled || stored.RevokedAt == nil {
					t.Fatal("committed revocation missing")
				}
			}
		})
	}
}
