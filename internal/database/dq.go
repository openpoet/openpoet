package database

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// dq/1 source storage: devices paired with the DeciQueue app, single-use
// pairing codes and the op_id ledger. Credentials and codes are stored as
// SHA-256 hex digests only.

// DQDevice is a device paired with the DeciQueue app.
type DQDevice struct {
	ID             string       `db:"id"`
	Name           string       `db:"name"`
	Platform       string       `db:"platform"`
	CredentialHash string       `db:"credential_hash"`
	Scopes         string       `db:"scopes"`
	CreatedAt      time.Time    `db:"created_at"`
	LastSeenAt     sql.NullTime `db:"last_seen_at"`
	RevokedAt      sql.NullTime `db:"revoked_at"`
}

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

// ErrDQCodeInvalid is returned for an unknown, used or expired pairing code.
var ErrDQCodeInvalid = errors.New("pairing code is unknown, used or expired")

// CreateDQPairCode stores a pairing code digest valid until expiresAt.
func (db *DB) CreateDQPairCode(ctx context.Context, codeHash string, expiresAt time.Time) error {
	_, err := db.ExecContext(ctx, `INSERT INTO dq_pair_codes (code_hash, expires_at) VALUES (?, ?)`, codeHash, expiresAt.UTC())
	return err
}

// RedeemDQPairCode consumes a pairing code and creates the device in one
// transaction, so a code pairs exactly one device.
func (db *DB) RedeemDQPairCode(ctx context.Context, codeHash string, now time.Time, device DQDevice) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE dq_pair_codes SET used_at = ?, device_id = ?
		WHERE code_hash = ? AND used_at IS NULL AND expires_at > ?`, now.UTC(), device.ID, codeHash, now.UTC())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return ErrDQCodeInvalid
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO dq_devices (id, name, platform, credential_hash, scopes, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, device.ID, device.Name, device.Platform, device.CredentialHash, device.Scopes, now.UTC()); err != nil {
		return err
	}
	return tx.Commit()
}

// GetDQDeviceByCredential returns the active device holding a credential
// digest, or sql.ErrNoRows.
func (db *DB) GetDQDeviceByCredential(ctx context.Context, credentialHash string) (*DQDevice, error) {
	var device DQDevice
	err := db.GetContext(ctx, &device, `SELECT id, name, platform, credential_hash, scopes, created_at, last_seen_at, revoked_at
		FROM dq_devices WHERE credential_hash = ? AND revoked_at IS NULL`, credentialHash)
	if err != nil {
		return nil, err
	}
	return &device, nil
}

// ListDQDevices returns every paired device, newest first.
func (db *DB) ListDQDevices(ctx context.Context) ([]DQDevice, error) {
	var devices []DQDevice
	err := db.SelectContext(ctx, &devices, `SELECT id, name, platform, credential_hash, scopes, created_at, last_seen_at, revoked_at
		FROM dq_devices ORDER BY created_at DESC`)
	return devices, err
}

// TouchDQDevice records that a device was seen.
func (db *DB) TouchDQDevice(ctx context.Context, id string, now time.Time) error {
	_, err := db.ExecContext(ctx, `UPDATE dq_devices SET last_seen_at = ? WHERE id = ?`, now.UTC(), id)
	return err
}

// RevokeDQDevice ends a device's credential. Revoking twice is harmless.
func (db *DB) RevokeDQDevice(ctx context.Context, id string, now time.Time) error {
	_, err := db.ExecContext(ctx, `UPDATE dq_devices SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?`, now.UTC(), id)
	return err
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

// PruneDQ removes expired pairing codes and op_id entries older than keep.
func (db *DB) PruneDQ(ctx context.Context, now time.Time, keep time.Duration) error {
	if _, err := db.ExecContext(ctx, `DELETE FROM dq_pair_codes WHERE expires_at < ?`, now.Add(-24*time.Hour).UTC()); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `DELETE FROM dq_ops WHERE created_at < ?`, now.Add(-keep).UTC())
	return err
}

// DQCardStamp is a decision card id and the time it last changed.
type DQCardStamp struct {
	ID        string    `db:"id"`
	UpdatedAt time.Time `db:"updated_at"`
}

// ListDQCardStamps returns the id and last change of every decision card.
// The dq/1 change cursor compares the times in Go: the column keeps whatever
// zone the writer used, so a text comparison in SQL would not be reliable.
func (db *DB) ListDQCardStamps(ctx context.Context) ([]DQCardStamp, error) {
	var stamps []DQCardStamp
	err := db.SelectContext(ctx, &stamps, `SELECT id, updated_at FROM decision_cards`)
	return stamps, err
}
