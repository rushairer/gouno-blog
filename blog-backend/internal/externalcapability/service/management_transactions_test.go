package service

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/rushairer/blog-backend/internal/access"
	externaldomain "github.com/rushairer/blog-backend/internal/externalcapability/domain"
)

func TestManagementTransactionsWithholdResultsUntilCommit(t *testing.T) {
	for _, operation := range []string{"create", "update", "rotate", "revoke"} {
		for _, fault := range []string{"none", "audit", "commit", "begin", "invalid_actor", "invalid_input"} {
			t.Run(operation+"/"+fault, func(t *testing.T) {
				ctx := context.Background()
				repo := &fakeRepository{}
				svc := New(repo, externalRegistry(), fixedLimiter{allowed: true}, nil)
				actor := testPrincipalID
				if operation != "create" {
					if _, err := svc.CreateClient(ctx, "initial", nil, true, 60, nil, &actor); err != nil {
						t.Fatal(err)
					}
				}
				audit := access.SecurityAudit{ActorPrincipalID: actor, Action: "untrusted", Result: "failed"}
				if fault == "invalid_actor" {
					audit.ActorPrincipalID = 0
				}
				failure := errors.New("fixture failure")
				var runs, writers, audits int
				var gotAudit access.SecurityAudit
				m := &ManagementTransactions{
					service: svc,
					run: func(_ context.Context, fn func(*sql.Tx) error) error {
						runs++
						if fault == "begin" {
							return failure
						}
						if err := fn(nil); err != nil {
							return err
						}
						if fault == "commit" {
							return failure
						}
						return nil
					},
					mutations: func(*sql.Tx) clientMutationWriter {
						writers++
						return repo
					},
					audit: func(_ context.Context, _ *sql.Tx, a access.SecurityAudit) error {
						audits++
						gotAudit = a
						if fault == "audit" {
							return failure
						}
						return nil
					},
				}
				name, id := "changed", int64(1)
				if fault == "invalid_input" {
					name, id = "", 0
				}
				var created *externaldomain.CreatedClient
				var updated *externaldomain.Client
				var err error
				var action string
				switch operation {
				case "create":
					action = managementCreateAction
					created, err = m.CreateClient(ctx, audit, name, nil, true, 60, nil)
				case "update":
					action = managementUpdateAction
					updated, err = m.UpdateClient(ctx, audit, id, name, nil, true, 60, nil)
				case "rotate":
					action = managementRotateAction
					created, err = m.RotateClientKey(ctx, audit, id)
				case "revoke":
					action = managementRevokeAction
					err = m.RevokeClient(ctx, audit, id)
				}
				if fault == "none" {
					if err != nil || runs != 1 || writers != 1 || audits != 1 {
						t.Fatal("successful mutation did not complete exactly once")
					}
					if operation == "create" || operation == "rotate" {
						if created == nil || created.APIKey == "" {
							t.Fatal("acknowledged key result missing")
						}
					}
					if operation == "update" && updated == nil {
						t.Fatal("acknowledged update missing")
					}
				} else {
					if err == nil || created != nil || updated != nil {
						t.Fatal("unacknowledged transaction exposed a result")
					}
					if fault == "commit" && !errors.Is(err, ErrManagementCommitUncertain) {
						t.Fatal("commit uncertainty not classified")
					}
					if fault == "audit" && !errors.Is(err, ErrAuditUnavailable) {
						t.Fatal("audit failure not classified")
					}
					if (fault == "invalid_actor" || fault == "invalid_input") && !errors.Is(err, ErrInvalid) {
						t.Fatal("validation contract changed")
					}
					wantRuns, wantWriters, wantAudits := 1, 1, 1
					switch fault {
					case "invalid_actor":
						wantRuns, wantWriters, wantAudits = 0, 0, 0
					case "begin":
						wantWriters, wantAudits = 0, 0
					case "invalid_input":
						wantAudits = 0
					}
					if runs != wantRuns || writers != wantWriters || audits != wantAudits {
						t.Fatalf("unexpected attempts: transaction=%d writer=%d audit=%d", runs, writers, audits)
					}
				}
				if audits > 0 && (gotAudit.ActorPrincipalID != actor || gotAudit.Action != action || gotAudit.Result != "success") {
					t.Fatal("audit did not bind trusted actor and canonical operation")
				}
			})
		}
	}
}
