package service

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/rushairer/blog-backend/internal/externalcapability/repository"
	"github.com/rushairer/blog-backend/internal/ratelimit"
	"github.com/rushairer/blog-backend/internal/testsupport"
)

func TestPersistedExternalClientLifecycle(t *testing.T) {
	db := testsupport.OpenTestDB(t)
	defer db.Close()
	principalID := testsupport.Principal(t, db)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	repo := repository.New(db)
	limiter := ratelimit.NewMemoryLimiter()
	admin := New(repo, externalRegistry(), limiter, nil)
	reader := New(repository.New(db), externalRegistry(), limiter, nil)
	grant := []string{"content.safe_read"}
	created, err := admin.CreateClient(ctx, "Lifecycle fixture", grant, true, 1, nil, &principalID)
	if err != nil {
		t.Fatal(err)
	}
	id := created.Client.ID
	if id <= 0 {
		t.Fatal("missing persisted client identity")
	}
	var hash []byte
	if err := db.QueryRowContext(ctx, "SELECT key_hash FROM external_api_clients WHERE id=$1", id).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(created.APIKey))
	if !slices.Equal(hash, sum[:]) {
		t.Fatal("stored credential hash mismatch")
	}
	client, err := reader.Authenticate(ctx, created.APIKey)
	if err != nil || client == nil || client.ID != id || client.CreatedByPrincipalID == nil || *client.CreatedByPrincipalID != principalID {
		t.Fatal("persisted client authentication or actor mismatch")
	}
	if err := reader.Allow(ctx, client); err != nil {
		t.Fatal(err)
	}
	rotated, err := admin.RotateClientKey(ctx, id)
	if err != nil || rotated == nil || rotated.Client.ID != id || rotated.APIKey == created.APIKey {
		t.Fatal("rotation did not preserve client identity")
	}
	if _, err := reader.Authenticate(ctx, created.APIKey); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("old credential remains authorized")
	}
	client, err = reader.Authenticate(ctx, rotated.APIKey)
	if err != nil || client == nil || client.ID != id {
		t.Fatal("rotated credential not authorized")
	}
	if err := reader.Allow(ctx, client); !errors.Is(err, ErrRateLimited) {
		t.Fatal("rotation reset the shared client quota")
	}

	// Exercise the real service and SQL policy update, not a mutated fake row.
	if _, err := admin.UpdateClient(ctx, id, "Lifecycle fixture", []string{}, true, 1, nil); err != nil {
		t.Fatal(err)
	}
	client, err = reader.Authenticate(ctx, rotated.APIKey)
	if err != nil || client == nil || len(reader.CatalogForClient(client)) != 0 {
		t.Fatal("fresh authentication did not observe removed grant")
	}
	if _, err := reader.Invoke(ctx, client, "content.safe_read", json.RawMessage(`{}`), "fixture-denied", "192.0.2.1"); !errors.Is(err, ErrForbidden) {
		t.Fatal("removed grant still allows dispatch")
	}
	audits, err := admin.ListAudits(ctx, id, 10)
	if err != nil || len(audits) != 1 || audits[0].ClientID != id || audits[0].Result != "denied" || audits[0].StatusCode != 403 {
		t.Fatal("missing persisted denial audit")
	}
	if _, err := admin.UpdateClient(ctx, id, "Lifecycle fixture", grant, false, 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Authenticate(ctx, rotated.APIKey); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("disabled client still authenticates")
	}
	if _, err := admin.UpdateClient(ctx, id, "Lifecycle fixture", grant, true, 1, nil); err != nil {
		t.Fatal(err)
	}
	// Simulate an expired fixture without sleeping or changing the service clock.
	if _, err := db.ExecContext(ctx, "UPDATE external_api_clients SET expires_at=NOW()-INTERVAL '1 minute' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Authenticate(ctx, rotated.APIKey); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("expired client still authenticates")
	}
	if _, err := admin.UpdateClient(ctx, id, "Lifecycle fixture", grant, true, 1, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Authenticate(ctx, rotated.APIKey); err != nil {
		t.Fatal("non-revoked policy restoration failed")
	}
	if err := admin.RevokeClient(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Authenticate(ctx, rotated.APIKey); !errors.Is(err, ErrUnauthorized) {
		t.Fatal("revoked client still authenticates")
	}
	if _, err := admin.UpdateClient(ctx, id, "Reactivated", grant, true, 1, nil); !errors.Is(err, ErrNotFound) {
		t.Fatal("policy update reactivated revoked identity")
	}
	if _, err := admin.RotateClientKey(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatal("rotation reactivated revoked identity")
	}
	if err := admin.RevokeClient(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatal("duplicate revocation changed terminal state")
	}
	stored, err := repo.FindByID(ctx, id)
	if err != nil || stored == nil || stored.Enabled || stored.RevokedAt == nil || stored.Name != "Lifecycle fixture" || stored.KeyPrefix != rotated.Client.KeyPrefix {
		t.Fatal("revoked row changed after rejected mutations")
	}
	var oldHash []byte
	if err := db.QueryRowContext(ctx, "SELECT key_hash FROM external_api_clients WHERE id=$1", id).Scan(&oldHash); err != nil {
		t.Fatal(err)
	}
	rotatedHash := sha256.Sum256([]byte(rotated.APIKey))
	if !slices.Equal(oldHash, rotatedHash[:]) {
		t.Fatal("rejected rotation changed stored hash")
	}
	if _, err := repo.FindByKeyHash(ctx, sum[:]); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("old credential hash still resolves")
	}
}
