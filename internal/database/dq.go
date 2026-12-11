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

// DQPairRequest is a pairing request started by the app and waiting for the
// owner to type its user code (spec §3.1).
type DQPairRequest struct {
	ID             string         `db:"id"`
	DeviceCodeHash string         `db:"device_code_hash"`
	UserCode       string         `db:"user_code"`
	DeviceName     string         `db:"device_name"`
	Platform       string         `db:"platform"`
	CreatedAt      time.Time      `db:"created_at"`
	ExpiresAt      time.Time      `db:"expires_at"`
	ApprovedAt     sql.NullTime   `db:"approved_at"`
	DeliveredAt    sql.NullTime   `db:"delivered_at"`
	DeviceID       sql.NullString `db:"device_id"`
}

// ErrDQPairPending is returned while the owner has not approved a request.
var ErrDQPairPending = errors.New("pairing request is waiting for the owner")

// CountWaitingDQPairRequests counts live requests nobody approved yet.
func (db *DB) CountWaitingDQPairRequests(ctx context.Context, now time.Time) (int, error) {
	var n int
	err := db.GetContext(ctx, &n, `SELECT COUNT(*) FROM dq_pair_requests WHERE approved_at IS NULL AND expires_at > ?`, now.UTC())
	return n, err
}

// CreateDQPairRequest stores a new pairing request.
func (db *DB) CreateDQPairRequest(ctx context.Context, req DQPairRequest) error {
	_, err := db.ExecContext(ctx, `INSERT INTO dq_pair_requests (id, device_code_hash, user_code, device_name, platform, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, req.ID, req.DeviceCodeHash, req.UserCode, req.DeviceName, req.Platform, req.CreatedAt.UTC(), req.ExpiresAt.UTC())
	return err
}

// ApproveDQPairRequest marks the live, undelivered request with userCode as
// approved and returns it. ErrDQCodeInvalid when there is none.
func (db *DB) ApproveDQPairRequest(ctx context.Context, userCode string, now time.Time) (*DQPairRequest, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var req DQPairRequest
	err = tx.GetContext(ctx, &req, `SELECT id, device_code_hash, user_code, device_name, platform, created_at, expires_at, approved_at, delivered_at, device_id
		FROM dq_pair_requests WHERE user_code = ? AND delivered_at IS NULL AND expires_at > ?
		ORDER BY created_at DESC LIMIT 1`, userCode, now.UTC())
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDQCodeInvalid
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE dq_pair_requests SET approved_at = COALESCE(approved_at, ?) WHERE id = ?`, now.UTC(), req.ID); err != nil {
		return nil, err
	}
	return &req, tx.Commit()
}

// DeliverDQPairRequest hands an approved request its device: it creates the
// device and marks the request delivered in one transaction, so a request
// yields one credential. It returns sql.ErrNoRows for an unknown device code,
// ErrDQCodeInvalid when expired or already delivered, ErrDQPairPending while
// waiting. device.Name and Platform are taken from the request.
func (db *DB) DeliverDQPairRequest(ctx context.Context, deviceCodeHash string, now time.Time, device DQDevice) (*DQDevice, error) {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var req DQPairRequest
	if err := tx.GetContext(ctx, &req, `SELECT id, device_code_hash, user_code, device_name, platform, created_at, expires_at, approved_at, delivered_at, device_id
		FROM dq_pair_requests WHERE device_code_hash = ?`, deviceCodeHash); err != nil {
		return nil, err
	}
	if req.DeliveredAt.Valid || !req.ExpiresAt.After(now) {
		return nil, ErrDQCodeInvalid
	}
	if !req.ApprovedAt.Valid {
		return nil, ErrDQPairPending
	}
	res, err := tx.ExecContext(ctx, `UPDATE dq_pair_requests SET delivered_at = ?, device_id = ? WHERE id = ? AND delivered_at IS NULL`, now.UTC(), device.ID, req.ID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, ErrDQCodeInvalid
	}
	device.Name, device.Platform = req.DeviceName, req.Platform
	if _, err := tx.ExecContext(ctx, `INSERT INTO dq_devices (id, name, platform, credential_hash, scopes, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, device.ID, device.Name, device.Platform, device.CredentialHash, device.Scopes, now.UTC()); err != nil {
		return nil, err
	}
	return &device, tx.Commit()
}

// PruneDQ removes expired pairing codes and requests and op_id entries older than keep.
func (db *DB) PruneDQ(ctx context.Context, now time.Time, keep time.Duration) error {
	if _, err := db.ExecContext(ctx, `DELETE FROM dq_pair_codes WHERE expires_at < ?`, now.Add(-24*time.Hour).UTC()); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM dq_pair_requests WHERE expires_at < ?`, now.Add(-24*time.Hour).UTC()); err != nil {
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
