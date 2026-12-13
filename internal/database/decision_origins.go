package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// DecisionAgentName is the name shown for one agent of an automation client
// on its decision cards ("joao" → "João"). Edited marks a name set by a person,
// which a name the client announces never replaces.
type DecisionAgentName struct {
	OwnerID     string    `db:"owner_id" json:"owner_id"`
	Slug        string    `db:"slug" json:"slug"`
	DisplayName string    `db:"display_name" json:"display_name"`
	Edited      bool      `db:"edited" json:"edited"`
	UpdatedAt   time.Time `db:"updated_at" json:"updated_at"`
}

// DecisionAgentDisplayName returns the stored name of an agent ("" when none).
func (d *DB) DecisionAgentDisplayName(ctx context.Context, ownerID, slug string) (string, error) {
	var name string
	err := d.GetContext(ctx, &name, `SELECT display_name FROM decision_agent_names WHERE owner_id = ? AND slug = ?`, ownerID, slug)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// SeedDecisionAgentName stores a name for an agent seen for the first time,
// or replaces one nobody edited when the client announces a name (announced).
// A name a person edited is kept.
func (d *DB) SeedDecisionAgentName(ctx context.Context, ownerID, slug, name string, announced bool) error {
	name = strings.TrimSpace(name)
	if ownerID == "" || slug == "" || name == "" {
		return nil
	}
	if !announced {
		_, err := d.ExecContext(ctx, `INSERT OR IGNORE INTO decision_agent_names (owner_id, slug, display_name, updated_at) VALUES (?, ?, ?, ?)`,
			ownerID, slug, name, time.Now().UTC())
		return err
	}
	_, err := d.ExecContext(ctx, `INSERT INTO decision_agent_names (owner_id, slug, display_name, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(owner_id, slug) DO UPDATE SET display_name = excluded.display_name, updated_at = excluded.updated_at
		WHERE decision_agent_names.edited = 0`, ownerID, slug, name, time.Now().UTC())
	return err
}

// SetDecisionAgentName is a person naming an agent: the name stays until a
// person changes it again.
func (d *DB) SetDecisionAgentName(ctx context.Context, ownerID, slug, name string) error {
	_, err := d.ExecContext(ctx, `INSERT INTO decision_agent_names (owner_id, slug, display_name, edited, updated_at) VALUES (?, ?, ?, 1, ?)
		ON CONFLICT(owner_id, slug) DO UPDATE SET display_name = excluded.display_name, edited = 1, updated_at = excluded.updated_at`,
		ownerID, slug, strings.TrimSpace(name), time.Now().UTC())
	return err
}

// ListDecisionAgentNames returns every stored agent name.
func (d *DB) ListDecisionAgentNames(ctx context.Context) ([]DecisionAgentName, error) {
	out := []DecisionAgentName{}
	err := d.SelectContext(ctx, &out, `SELECT owner_id, slug, display_name, edited, updated_at FROM decision_agent_names ORDER BY owner_id, slug`)
	return out, err
}

// DecisionCardOrigin is the copy of where a card comes from: the origin line
// its client sent (Label) and the project, session, task and artifact last
// derived from OpenPoet's own records.
type DecisionCardOrigin struct {
	CardID    string `db:"card_id"`
	Label     string `db:"label"`
	Project   string `db:"project"`
	Session   string `db:"session"`
	Task      string `db:"task"`
	Artifact  string `db:"artifact"`
	SessionID string `db:"session_id"`
}

// GetDecisionCardOrigin returns the stored origin of a card (zero when none).
func (d *DB) GetDecisionCardOrigin(ctx context.Context, cardID string) (DecisionCardOrigin, error) {
	var out DecisionCardOrigin
	err := d.GetContext(ctx, &out, `SELECT card_id, label, project, session, task, artifact, session_id FROM decision_card_origins WHERE card_id = ?`, cardID)
	if errors.Is(err, sql.ErrNoRows) {
		return DecisionCardOrigin{CardID: cardID}, nil
	}
	return out, err
}

// SetDecisionCardOriginLabel stores the origin line a client sent with a card.
func (d *DB) SetDecisionCardOriginLabel(ctx context.Context, cardID, label string) error {
	_, err := d.ExecContext(ctx, `INSERT INTO decision_card_origins (card_id, label, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(card_id) DO UPDATE SET label = excluded.label, updated_at = excluded.updated_at`, cardID, strings.TrimSpace(label), time.Now().UTC())
	return err
}

// SaveDecisionCardOrigin keeps the derived part of a card's origin, leaving
// the client's label as it is.
func (d *DB) SaveDecisionCardOrigin(ctx context.Context, o DecisionCardOrigin) error {
	_, err := d.ExecContext(ctx, `INSERT INTO decision_card_origins (card_id, project, session, task, artifact, session_id, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(card_id) DO UPDATE SET project = excluded.project, session = excluded.session, task = excluded.task,
			artifact = excluded.artifact, session_id = excluded.session_id, updated_at = excluded.updated_at`,
		o.CardID, o.Project, o.Session, o.Task, o.Artifact, o.SessionID, time.Now().UTC())
	return err
}
