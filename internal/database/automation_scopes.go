package database

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ErrAutomationClientScopesChanged means the scopes of the client are no
// longer the ones the change was made from.
var ErrAutomationClientScopesChanged = errors.New("the scopes of the automation client changed in the meantime")

// AutomationClientScopeChange records one change to the scopes of a client.
// ScopesBefore and ScopesAfter are JSON arrays, as stored in the client.
type AutomationClientScopeChange struct {
	ID           int64     `db:"id"`
	ClientID     string    `db:"client_id"`
	ClientName   string    `db:"client_name"`
	ActorType    string    `db:"actor_type"`
	ActorID      string    `db:"actor_id"`
	ActorName    string    `db:"actor_name"`
	ScopesBefore string    `db:"scopes_before"`
	ScopesAfter  string    `db:"scopes_after"`
	CreatedAt    time.Time `db:"created_at"`
}

// ListAutomationClients returns every client, by name.
func (d *DB) ListAutomationClients(ctx context.Context) ([]AutomationClient, error) {
	clients := []AutomationClient{}
	err := d.Reader().SelectContext(ctx, &clients, "SELECT * FROM automation_clients ORDER BY name COLLATE NOCASE, id")
	return clients, err
}

// GetAutomationClient returns the client, or (nil, nil) if there is none.
func (d *DB) GetAutomationClient(ctx context.Context, id string) (*AutomationClient, error) {
	var client AutomationClient
	err := d.GetContext(ctx, &client, "SELECT * FROM automation_clients WHERE id = ?", id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &client, nil
}

// ChangeAutomationClientScopes replaces the scopes of a client and records the
// change, in one transaction. It returns ErrAutomationClientScopesChanged, and
// writes nothing, unless the stored scopes are still change.ScopesBefore.
func (d *DB) ChangeAutomationClientScopes(ctx context.Context, change AutomationClientScopeChange) error {
	tx, err := d.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, "UPDATE automation_clients SET scopes = ? WHERE id = ? AND scopes = ?",
		change.ScopesAfter, change.ClientID, change.ScopesBefore)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrAutomationClientScopesChanged
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO automation_client_scope_changes
			(client_id, client_name, actor_type, actor_id, actor_name, scopes_before, scopes_after)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		change.ClientID, change.ClientName, change.ActorType, change.ActorID, change.ActorName,
		change.ScopesBefore, change.ScopesAfter); err != nil {
		return err
	}
	return tx.Commit()
}

// ListAutomationClientScopeChanges returns the latest changes to the scopes of
// a client, newest first.
func (d *DB) ListAutomationClientScopeChanges(ctx context.Context, clientID string, limit int) ([]AutomationClientScopeChange, error) {
	changes := []AutomationClientScopeChange{}
	err := d.Reader().SelectContext(ctx, &changes, `
		SELECT id, client_id, client_name, actor_type, actor_id, actor_name, scopes_before, scopes_after, created_at
		FROM automation_client_scope_changes WHERE client_id = ? ORDER BY id DESC LIMIT ?`, clientID, limit)
	return changes, err
}

// ReopenRefusedAutomationCommand puts a command that failed with exactly this
// response back to processing, so a retry of it can run. It reports false when
// the command is no longer in that state: another retry took it.
func (d *DB) ReopenRefusedAutomationCommand(ctx context.Context, id string, responseStatus int, responseBody []byte) (bool, error) {
	result, err := d.ExecContext(ctx, `
		UPDATE automation_commands
		SET status = 'processing', updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND status = 'failed' AND response_status = ? AND response_body = ?`,
		id, responseStatus, responseBody)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}
