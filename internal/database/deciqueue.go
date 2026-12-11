package database

import (
	"context"
	"database/sql"
	"time"
)

// DeciQueueConnection is one connection to the DeciQueue app (contract v1):
// a mailbox on the app's relay. Secret holds the message key and the relay
// token in a secretvalue envelope.
type DeciQueueConnection struct {
	ID            string       `db:"id"`
	Relay         string       `db:"relay"`
	Mailbox       string       `db:"mailbox"`
	Secret        string       `db:"secret"`
	Status        string       `db:"status"`
	LastSeq       int64        `db:"last_seq"`
	QueueDigest   string       `db:"queue_digest"`
	LastError     string       `db:"last_error"`
	LastContactAt sql.NullTime `db:"last_contact_at"`
	CreatedAt     time.Time    `db:"created_at"`
	EndedAt       sql.NullTime `db:"ended_at"`
}

const deciqueueConnectionColumns = `id, relay, mailbox, secret, status, last_seq, queue_digest, last_error, last_contact_at, created_at, ended_at`

// CreateDeciQueueConnection stores a new active connection.
func (db *DB) CreateDeciQueueConnection(ctx context.Context, c DeciQueueConnection) error {
	_, err := db.ExecContext(ctx, `INSERT INTO deciqueue_connections (id, relay, mailbox, secret, status, created_at)
		VALUES (?, ?, ?, ?, 'active', ?)`, c.ID, c.Relay, c.Mailbox, c.Secret, c.CreatedAt.UTC())
	return err
}

// ListDeciQueueConnections returns every connection, newest first.
func (db *DB) ListDeciQueueConnections(ctx context.Context) ([]DeciQueueConnection, error) {
	var out []DeciQueueConnection
	err := db.SelectContext(ctx, &out, `SELECT `+deciqueueConnectionColumns+` FROM deciqueue_connections ORDER BY created_at DESC`)
	return out, err
}

// GetDeciQueueConnection returns one connection or sql.ErrNoRows.
func (db *DB) GetDeciQueueConnection(ctx context.Context, id string) (*DeciQueueConnection, error) {
	var c DeciQueueConnection
	if err := db.GetContext(ctx, &c, `SELECT `+deciqueueConnectionColumns+` FROM deciqueue_connections WHERE id = ?`, id); err != nil {
		return nil, err
	}
	return &c, nil
}

// SaveDeciQueueProgress records the last message read and when the relay last answered.
func (db *DB) SaveDeciQueueProgress(ctx context.Context, id string, lastSeq int64, lastError string, contact time.Time) error {
	_, err := db.ExecContext(ctx, `UPDATE deciqueue_connections SET last_seq = MAX(last_seq, ?), last_error = ?,
		last_contact_at = COALESCE(?, last_contact_at) WHERE id = ?`, lastSeq, lastError, nullTime(contact), id)
	return err
}

// SaveDeciQueueQueueDigest records the digest of the last queue message sent.
func (db *DB) SaveDeciQueueQueueDigest(ctx context.Context, id, digest string) error {
	_, err := db.ExecContext(ctx, `UPDATE deciqueue_connections SET queue_digest = ? WHERE id = ?`, digest, id)
	return err
}

// EndDeciQueueConnection marks a connection over (disconnected here, or the
// app deleted the mailbox).
func (db *DB) EndDeciQueueConnection(ctx context.Context, id, reason string, now time.Time) error {
	_, err := db.ExecContext(ctx, `UPDATE deciqueue_connections SET status = 'ended', last_error = ?, ended_at = COALESCE(ended_at, ?)
		WHERE id = ?`, reason, now.UTC(), id)
	return err
}

// DeciQueueSent is the version of a card last sent to a connection.
type DeciQueueSent struct {
	CardID  string `db:"card_id"`
	Version int64  `db:"version"`
	Gone    bool   `db:"gone"`
}

// ListDeciQueueSent returns what was sent to a connection.
func (db *DB) ListDeciQueueSent(ctx context.Context, connectionID string) ([]DeciQueueSent, error) {
	var out []DeciQueueSent
	err := db.SelectContext(ctx, &out, `SELECT card_id, version, gone FROM deciqueue_sent WHERE connection_id = ?`, connectionID)
	return out, err
}

// MarkDeciQueueSent records that a card version (or its removal) reached the relay.
func (db *DB) MarkDeciQueueSent(ctx context.Context, connectionID, cardID string, version int64, gone bool) error {
	_, err := db.ExecContext(ctx, `INSERT INTO deciqueue_sent (connection_id, card_id, version, gone) VALUES (?, ?, ?, ?)
		ON CONFLICT(connection_id, card_id) DO UPDATE SET version = excluded.version, gone = excluded.gone`,
		connectionID, cardID, version, gone)
	return err
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}
