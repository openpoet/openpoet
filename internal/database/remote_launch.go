package database

import (
	"context"
	"database/sql"
	"errors"

	"github.com/jmoiron/sqlx"
)

// A separate table keeps SELECT * FROM sessions compatible with older builds.
func migrateV138(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS session_remote_launches (
		session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
		launch_id TEXT NOT NULL,
		confirmed INTEGER NOT NULL DEFAULT 0
	)`)
	return err
}

// RemoteLaunch returns the last SSH launch, including sessions without a
// workspace. No record is distinct from a launch known to have exited.
func (d *DB) RemoteLaunch(ctx context.Context, id string) (string, bool, error) {
	var launch string
	var confirmed bool
	err := d.QueryRowContext(ctx, "SELECT launch_id, confirmed FROM session_remote_launches WHERE session_id=?", id).Scan(&launch, &confirmed)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return launch, confirmed, err
}

// RecordRemoteLaunch never overwrites a launch whose exit is still unknown.
func (d *DB) RecordRemoteLaunch(ctx context.Context, id, launch string) error {
	res, err := d.ExecContext(ctx, `INSERT INTO session_remote_launches(session_id,launch_id) VALUES (?,?)
	ON CONFLICT(session_id) DO UPDATE SET launch_id=excluded.launch_id, confirmed=0
	WHERE session_remote_launches.confirmed=1`, id, launch)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return errors.New("previous SSH launch has no confirmed exit")
	}
	return err
}

func (d *DB) ConfirmRemoteExit(ctx context.Context, id, launch string) error {
	_, err := d.ExecContext(ctx, `UPDATE session_remote_launches SET confirmed=1 WHERE session_id=? AND launch_id=?`, id, launch)
	return err
}
