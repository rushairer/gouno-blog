package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/rushairer/blog-backend/internal/agent/domain"
)

const approvalColumns = `ap.id, ap.run_id, ap.tool_call_id, ap.action_type, ap.target_type,
	ap.target_id, ap.proposed_payload, ap.before_snapshot, ap.status, ap.reviewed_by_principal_id,
	ap.review_note, ap.reviewed_at, ap.expires_at, ap.created_at`

type ApprovalRepository struct {
	db *sql.DB
}

func NewApprovalRepository(db *sql.DB) *ApprovalRepository {
	return &ApprovalRepository{db: db}
}

func scanApproval(scanner interface{ Scan(...any) error }) (*domain.AgentApproval, error) {
	var approval domain.AgentApproval
	var before []byte
	err := scanner.Scan(
		&approval.ID, &approval.RunID, &approval.ToolCallID, &approval.ActionType,
		&approval.TargetType, &approval.TargetID, &approval.ProposedPayload, &before,
		&approval.Status, &approval.ReviewedByPrincipalID, &approval.ReviewNote, &approval.ReviewedAt,
		&approval.ExpiresAt, &approval.CreatedAt,
	)
	approval.BeforeSnapshot = before
	return &approval, err
}

func nullableJSON(value json.RawMessage) any {
	if len(value) == 0 {
		return nil
	}
	return value
}

func (r *ApprovalRepository) CreateApproval(ctx context.Context, approval *domain.AgentApproval) error {
	return r.db.QueryRowContext(ctx, `INSERT INTO ai_approvals
		(run_id, tool_call_id, action_type, target_type, target_id, proposed_payload, before_snapshot)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		RETURNING id, status, expires_at, created_at`,
		approval.RunID, approval.ToolCallID, approval.ActionType, approval.TargetType,
		approval.TargetID, approval.ProposedPayload, nullableJSON(approval.BeforeSnapshot),
	).Scan(&approval.ID, &approval.Status, &approval.ExpiresAt, &approval.CreatedAt)
}

func (r *ApprovalRepository) CreateApprovalTx(ctx context.Context, tx *sql.Tx, approval *domain.AgentApproval) error {
	return tx.QueryRowContext(ctx, `INSERT INTO ai_approvals
		(run_id,tool_call_id,action_type,target_type,target_id,proposed_payload,before_snapshot)
		VALUES($1,$2,$3,$4,$5,$6,$7) RETURNING id,status,expires_at,created_at`,
		approval.RunID, approval.ToolCallID, approval.ActionType, approval.TargetType, approval.TargetID,
		approval.ProposedPayload, nullableJSON(approval.BeforeSnapshot)).
		Scan(&approval.ID, &approval.Status, &approval.ExpiresAt, &approval.CreatedAt)
}

func (r *ApprovalRepository) GetApproval(ctx context.Context, id int64) (*domain.AgentApproval, error) {
	return scanApproval(r.db.QueryRowContext(ctx, `SELECT `+approvalColumns+`
		FROM ai_approvals ap WHERE ap.id=$1`, id))
}

func (r *ApprovalRepository) ListApprovals(ctx context.Context, status string, limit, offset int) ([]*domain.AgentApproval, int, error) {
	where := ""
	args := []any{limit, offset}
	countQuery := `SELECT COUNT(*) FROM ai_approvals ap`
	countArgs := []any{}
	if status != "" && status != "all" {
		if status == string(domain.ApprovalPending) {
			where = " WHERE ap.status='pending'"
			countQuery += " WHERE ap.status='pending'"
		} else {
			where = " WHERE ap.status=$3"
			args = append(args, status)
			countQuery += " WHERE ap.status=$1"
			countArgs = append(countArgs, status)
		}
	}
	var total int
	if err := r.db.QueryRowContext(ctx, countQuery, countArgs...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := r.db.QueryContext(ctx, `SELECT `+approvalColumns+`
		FROM ai_approvals ap`+where+` ORDER BY ap.created_at DESC LIMIT $1 OFFSET $2`, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	result := make([]*domain.AgentApproval, 0)
	for rows.Next() {
		approval, err := scanApproval(rows)
		if err != nil {
			return nil, 0, err
		}
		result = append(result, approval)
	}
	return result, total, rows.Err()
}

func (r *ApprovalRepository) ClaimApproval(ctx context.Context, id int64, reviewerPrincipalID int64, note string) error {
	result, err := r.db.ExecContext(ctx, `UPDATE ai_approvals SET
		status='approved', reviewed_by_principal_id=$2, review_note=$3, reviewed_at=NOW()
		WHERE id=$1 AND status='pending' AND expires_at > NOW()`, id, reviewerPrincipalID, note)
	if err != nil {
		return err
	}
	return requireApprovalTransition(result)
}

// requireApprovalTransition requires positive acknowledgement of exactly one
// approval row. Unknown acknowledgements must never authorize execution.
func requireApprovalTransition(result sql.Result) error {
	affected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return sql.ErrNoRows
	}
	if affected != 1 {
		return fmt.Errorf("unexpected approval transition row count: %d", affected)
	}
	return nil
}

// approvalStatusWriter is implemented by both *sql.DB and *sql.Tx.
// Keeping completion SQL in one helper prevents the atomic and legacy paths
// from drifting apart in their compare-and-swap state conditions.
type approvalStatusWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func completeApprovalOn(ctx context.Context, writer approvalStatusWriter, id int64, status domain.ApprovalStatus, note string) error {
	// Only a pending proposal may expire; only a claimed approval may be
	// executed. In-doubt executions must never become retryable failures.
	var expected domain.ApprovalStatus
	switch status {
	case domain.ApprovalExpired:
		expected = domain.ApprovalPending
	case domain.ApprovalExecuted:
		expected = domain.ApprovalApproved
	default:
		return fmt.Errorf("unsupported approval completion status %q", status)
	}
	result, err := writer.ExecContext(ctx, `UPDATE ai_approvals SET status=$2,
		review_note=CASE WHEN $3='' THEN review_note ELSE $3 END
		WHERE id=$1 AND status=$4`, id, status, note, expected)
	if err != nil {
		return err
	}
	return requireApprovalTransition(result)
}

func (r *ApprovalRepository) CompleteApproval(ctx context.Context, id int64, status domain.ApprovalStatus, note string) error {
	return completeApprovalOn(ctx, r.db, id, status, note)
}

// CompleteApprovalTx must share the business effect's database transaction.
// A rollback then removes both the side effect and the executed status.
func (r *ApprovalRepository) CompleteApprovalTx(ctx context.Context, tx *sql.Tx, id int64, status domain.ApprovalStatus, note string) error {
	if tx == nil {
		return fmt.Errorf("approval completion transaction is required")
	}
	return completeApprovalOn(ctx, tx, id, status, note)
}

func setApprovalTargetOn(ctx context.Context, writer approvalStatusWriter, id, targetID int64) error {
	if targetID <= 0 {
		return fmt.Errorf("approval target ID must be positive")
	}
	result, err := writer.ExecContext(ctx, `UPDATE ai_approvals SET target_id=$2 WHERE id=$1 AND status='approved' AND target_id IS NULL`, id, targetID)
	if err != nil {
		return err
	}
	return requireApprovalTransition(result)
}

func (r *ApprovalRepository) SetApprovalTarget(ctx context.Context, id, targetID int64) error {
	return setApprovalTargetOn(ctx, r.db, id, targetID)
}

// SetApprovalTargetTx records a newly created post's ID in the same commit as
// Post persistence and the approval's approved -> executed CAS. Rollback removes
// the post, its trigger-owned rows and this newly assigned approval target.
func (r *ApprovalRepository) SetApprovalTargetTx(ctx context.Context, tx *sql.Tx, id, targetID int64) error {
	if tx == nil {
		return fmt.Errorf("approval target transaction is required")
	}
	return setApprovalTargetOn(ctx, tx, id, targetID)
}

func (r *ApprovalRepository) RejectApproval(ctx context.Context, id int64, reviewerPrincipalID int64, note string) error {
	result, err := r.db.ExecContext(ctx, `UPDATE ai_approvals SET
		status='rejected', reviewed_by_principal_id=$2, review_note=$3, reviewed_at=NOW()
		WHERE id=$1 AND status='pending'`, id, reviewerPrincipalID, note)
	if err != nil {
		return err
	}
	return requireApprovalTransition(result)
}

func (r *ApprovalRepository) ListExecutedTargets(ctx context.Context, runID int64) ([]*domain.AgentApproval, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+approvalColumns+`
        FROM ai_approvals ap WHERE ap.run_id=$1 AND ap.status='executed' AND ap.target_id IS NOT NULL ORDER BY ap.id`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]*domain.AgentApproval, 0)
	for rows.Next() {
		item, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}
