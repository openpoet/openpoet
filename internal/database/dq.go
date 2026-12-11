package database

import (
	"context"
	"time"
)

// The op_id ledger of the DeciQueue client (handlers/deciqueue_client.go):
// an action the app sends twice is applied once, and the retry gets the
// first result. The table (dq_ops, migration V94) predates contract v1; its
// device_id column holds the DeciQueue connection id. The other dq/1 tables
// (dq_devices, dq_pair_codes, dq_pair_requests) stay in the schema, unused:
// migrations only add.

// DQOp is one entry of the op_id ledger. Status 0 means the action is still
// running; otherwise it is the HTTP status of the stored response.
type DQOp struct {
	OpID     string `db:"op_id"`
	DeviceID string `db:"device_id"`
	CardID   string `db:"card_id"`
	Action   string `db:"action"`
	Status   int    `db:"status"`
	Response string `db:"response"`
}

// ClaimDQOp records a new op_id as running. When the op_id exists it returns
// the stored entry and claimed=false.
func (db *DB) ClaimDQOp(ctx context.Context, op DQOp) (stored *DQOp, claimed bool, err error) {
	res, err := db.ExecContext(ctx, `INSERT INTO dq_ops (op_id, device_id, card_id, action) VALUES (?, ?, ?, ?)
		ON CONFLICT(op_id) DO NOTHING`, op.OpID, op.DeviceID, op.CardID, op.Action)
	if err != nil {
		return nil, false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil, true, nil
	}
	var existing DQOp
	if err := db.GetContext(ctx, &existing, `SELECT op_id, device_id, card_id, action, status, response FROM dq_ops WHERE op_id = ?`, op.OpID); err != nil {
		return nil, false, err
	}
	return &existing, false, nil
}

// FinishDQOp stores the response of a claimed op_id.
func (db *DB) FinishDQOp(ctx context.Context, opID string, status int, response string) error {
	_, err := db.ExecContext(ctx, `UPDATE dq_ops SET status = ?, response = ? WHERE op_id = ?`, status, response, opID)
	return err
}

// ReleaseDQOp forgets a claimed op_id whose action failed for a reason that
// is not the client's (a server error), so a retry runs it again.
func (db *DB) ReleaseDQOp(ctx context.Context, opID string) error {
	_, err := db.ExecContext(ctx, `DELETE FROM dq_ops WHERE op_id = ? AND status = 0`, opID)
	return err
}

// PruneDQOps removes op_id entries older than keep.
func (db *DB) PruneDQOps(ctx context.Context, now time.Time, keep time.Duration) error {
	_, err := db.ExecContext(ctx, `DELETE FROM dq_ops WHERE created_at < ?`, now.Add(-keep).UTC())
	return err
}
