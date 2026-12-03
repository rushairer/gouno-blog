package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/rushairer/blog-backend/internal/access"
	"github.com/rushairer/blog-backend/internal/dbtx"
	externaldomain "github.com/rushairer/blog-backend/internal/externalcapability/domain"
	"github.com/rushairer/blog-backend/internal/externalcapability/repository"
)

// ErrManagementCommitUncertain means that business and audit writes completed
// inside a transaction but its commit was not acknowledged. Never auto-replay.
var ErrManagementCommitUncertain = errors.New("external management commit unconfirmed")

const (
	managementCreateAction = "POST /api/admin/external-api/clients"
	managementUpdateAction = "PUT /api/admin/external-api/clients/:id"
	managementRotateAction = "POST /api/admin/external-api/clients/:id/rotate"
	managementRevokeAction = "DELETE /api/admin/external-api/clients/:id"
)

// ManagementTransactions coordinates only the four management writes. The
// caller must supply authorization evidence from the trusted BFF/Access chain;
// this type is not an authorization middleware or a replacement for it.
type ManagementTransactions struct {
	service   *Service
	run       func(context.Context, func(*sql.Tx) error) error
	mutations func(*sql.Tx) clientMutationWriter
	audit     func(context.Context, *sql.Tx, access.SecurityAudit) error
}

func NewManagementTransactions(s *Service, repo *repository.Repository, tx *dbtx.Transactor, audits *access.Service) *ManagementTransactions {
	if s == nil || repo == nil || tx == nil || audits == nil {
		panic("external management transactions require all dependencies")
	}
	return &ManagementTransactions{
		service: s,
		run: tx.Run,
		mutations: func(transaction *sql.Tx) clientMutationWriter {
			return repo.MutationsTx(transaction)
		},
		audit: audits.RecordSecurityAuditTx,
	}
}

// Do not expose a partial result (particularly a raw key) from the callback.
// There is exactly one transaction attempt and one success audit attempt.
func runManagementMutation[T any](ctx context.Context, m *ManagementTransactions, audit access.SecurityAudit, action string, mutate func(clientMutationWriter) (T, error)) (T, error) {
	var zero, pending T
	if audit.ActorPrincipalID <= 0 {
		return zero, ErrInvalid
	}
	audit.Action = action
	audit.Result = "success"
	prepared := false
	err := m.run(ctx, func(tx *sql.Tx) error {
		value, err := mutate(m.mutations(tx))
		if err != nil {
			return err
		}
		if err := m.audit(ctx, tx, audit); err != nil {
			m.service.logger.Error("external management transaction audit failed")
			return fmt.Errorf("%w: %w", ErrAuditUnavailable, err)
		}
		pending = value
		prepared = true
		return nil
	})
	if err != nil {
		if prepared {
			m.service.logger.Error("external management transaction commit unconfirmed")
			return zero, fmt.Errorf("%w: %w", ErrManagementCommitUncertain, err)
		}
		return zero, err
	}
	if !prepared {
		return zero, ErrManagementCommitUncertain
	}
	return pending, nil
}

func (m *ManagementTransactions) CreateClient(ctx context.Context, audit access.SecurityAudit, name string, capabilities []string, enabled bool, rateLimit int, expiresAt *time.Time) (*externaldomain.CreatedClient, error) {
	return runManagementMutation(ctx, m, audit, managementCreateAction, func(writer clientMutationWriter) (*externaldomain.CreatedClient, error) {
		return m.service.createClient(ctx, writer, name, capabilities, enabled, rateLimit, expiresAt, &audit.ActorPrincipalID)
	})
}

func (m *ManagementTransactions) UpdateClient(ctx context.Context, audit access.SecurityAudit, id int64, name string, capabilities []string, enabled bool, rateLimit int, expiresAt *time.Time) (*externaldomain.Client, error) {
	return runManagementMutation(ctx, m, audit, managementUpdateAction, func(writer clientMutationWriter) (*externaldomain.Client, error) {
		return m.service.updateClient(ctx, writer, id, name, capabilities, enabled, rateLimit, expiresAt)
	})
}

func (m *ManagementTransactions) RotateClientKey(ctx context.Context, audit access.SecurityAudit, id int64) (*externaldomain.CreatedClient, error) {
	return runManagementMutation(ctx, m, audit, managementRotateAction, func(writer clientMutationWriter) (*externaldomain.CreatedClient, error) {
		return m.service.rotateClientKey(ctx, writer, id)
	})
}

func (m *ManagementTransactions) RevokeClient(ctx context.Context, audit access.SecurityAudit, id int64) error {
	_, err := runManagementMutation(ctx, m, audit, managementRevokeAction, func(writer clientMutationWriter) (struct{}, error) {
		return struct{}{}, m.service.revokeClient(ctx, writer, id)
	})
	return err
}
