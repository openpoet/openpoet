package database

import (
	"context"
	"fmt"

	"github.com/jmoiron/sqlx"

	"openpoet/internal/sessionname"
)

// Session names have one writer: every change goes through
// updateSessionName, which applies the precedence of package sessionname
// and refuses a blank name. sessions.name is the name in use; where it came
// from and the automatic name behind it are in session_view_state, a table of
// its own so that the previous version of the server still runs on this
// database.

type sessionNameRow struct {
	Name       string `db:"name"`
	NameSource string `db:"name_source"`
	AutoName   string `db:"auto_name"`
	AutoSource string `db:"auto_source"`
}

func loadSessionName(ctx context.Context, q sqlx.QueryerContext, sessionID string) (sessionname.State, error) {
	var row sessionNameRow
	if err := sqlx.GetContext(ctx, q, &row, `
		SELECT s.name, COALESCE(v.name_source, '') AS name_source,
			COALESCE(v.auto_name, '') AS auto_name, COALESCE(v.auto_source, '') AS auto_source
		FROM sessions s LEFT JOIN session_view_state v ON v.session_id = s.id
		WHERE s.id = ?`, sessionID); err != nil {
		return sessionname.State{}, err
	}
	state := sessionname.State{
		Shown:     sessionname.Name{Text: row.Name, Source: sessionname.Source(row.NameSource)},
		Automatic: sessionname.Name{Text: row.AutoName, Source: sessionname.Source(row.AutoSource)},
	}
	// No record of the name, or one that a server without these rules has
	// since replaced: it is a name OpenPoet gave earlier.
	if row.NameSource == "" || (state.Shown.Source.Automatic() && row.Name != row.AutoName) {
		state.Shown.Source = sessionname.SourceEarlier
		state.Automatic = state.Shown
	}
	return state, nil
}

func saveSessionName(ctx context.Context, q sqlx.ExecerContext, sessionID string, state sessionname.State) error {
	if state.Shown.Text == "" {
		return sessionname.ErrEmpty
	}
	if _, err := q.ExecContext(ctx, `UPDATE sessions SET name = ? WHERE id = ? AND name <> ?`,
		state.Shown.Text, sessionID, state.Shown.Text); err != nil {
		return err
	}
	_, err := q.ExecContext(ctx, `
		INSERT INTO session_view_state (session_id, name_source, auto_name, auto_source, updated_at)
		VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(session_id) DO UPDATE SET name_source = excluded.name_source,
			auto_name = excluded.auto_name, auto_source = excluded.auto_source, updated_at = excluded.updated_at`,
		sessionID, string(state.Shown.Source), state.Automatic.Text, string(state.Automatic.Source))
	return err
}

func updateSessionName(ctx context.Context, q sqlx.ExtContext, sessionID string, change func(sessionname.State) (sessionname.State, error)) (after sessionname.State, renamed bool, err error) {
	before, err := loadSessionName(ctx, q, sessionID)
	if err != nil {
		return before, false, err
	}
	after, err = change(before)
	if err != nil {
		return before, false, err
	}
	if after == before {
		return after, false, nil
	}
	if err := saveSessionName(ctx, q, sessionID, after); err != nil {
		return before, false, err
	}
	return after, after.Shown.Text != before.Shown.Text, nil
}

// SetSessionNameTx proposes a name for a session inside a transaction and
// returns the name in use afterwards. An automatic name that loses to the one
// in use leaves it as it is.
func SetSessionNameTx(ctx context.Context, tx *sqlx.Tx, sessionID string, name sessionname.Name) (sessionname.State, bool, error) {
	return updateSessionName(ctx, tx, sessionID, func(state sessionname.State) (sessionname.State, error) {
		return state.Apply(name)
	})
}

func (d *DB) inSessionNameTx(ctx context.Context, run func(*sqlx.Tx) (sessionname.State, bool, error)) (sessionname.State, bool, error) {
	tx, err := d.BeginTxx(ctx, nil)
	if err != nil {
		return sessionname.State{}, false, err
	}
	defer tx.Rollback()
	state, renamed, err := run(tx)
	if err != nil {
		return state, false, err
	}
	return state, renamed, tx.Commit()
}

// SetSessionName is SetSessionNameTx in a transaction of its own.
func (d *DB) SetSessionName(ctx context.Context, sessionID string, name sessionname.Name) (sessionname.State, bool, error) {
	return d.inSessionNameTx(ctx, func(tx *sqlx.Tx) (sessionname.State, bool, error) {
		return SetSessionNameTx(ctx, tx, sessionID, name)
	})
}

// ReleaseSessionName returns a session to its automatic name.
func (d *DB) ReleaseSessionName(ctx context.Context, sessionID string) (sessionname.State, bool, error) {
	return d.inSessionNameTx(ctx, func(tx *sqlx.Tx) (sessionname.State, bool, error) {
		return updateSessionName(ctx, tx, sessionID, func(state sessionname.State) (sessionname.State, error) {
			return state.Release(), nil
		})
	})
}

// GetSessionName returns the name of a session and where it came from.
func (d *DB) GetSessionName(ctx context.Context, sessionID string) (sessionname.State, error) {
	return loadSessionName(ctx, d, sessionID)
}

// CreateNamedSession writes a new session together with its name, so that a
// session that never manages to start has one too. Without a name the
// database's own fallback fills it in (see migrateV136).
func (d *DB) CreateNamedSession(ctx context.Context, s *Session, name sessionname.State) error {
	if name.Shown.Text == "" {
		return d.CreateSession(ctx, s)
	}
	tx, err := d.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	s.Name = name.Shown.Text
	if err := insertSession(ctx, tx, s); err != nil {
		return err
	}
	if err := saveSessionName(ctx, tx, s.ID, name); err != nil {
		return err
	}
	return tx.Commit()
}

// unnamedSessionSQL is the name of a session row somebody wrote without one,
// in the terms of the table alias given: the same names sessionname.First
// makes for a session that starts without a request. start_time is text in
// Go's own layout, which strftime does not read, hence the substr.
func unnamedSessionSQL(row string) string {
	project := `COALESCE(NULLIF(TRIM((SELECT p.name FROM projects p WHERE p.id = ` + row + `.project_id)), ''), 'Sessão')`
	at := `COALESCE(` + row + `.start_time, CURRENT_TIMESTAMP)`
	return `CASE WHEN COALESCE(` + row + `.backend, '') IN ('', 'claude_code')
		THEN ` + project + ` || ' · ' || substr(` + at + `, 9, 2) || '/' || substr(` + at + `, 6, 2) || ' ' || substr(` + at + `, 12, 5)
		ELSE ` + project + ` || ' (' || substr(` + at + `, 12, 8) || ')' END`
}

// migrateV136 records where each session's name came from, names the sessions
// that have none and keeps it that way: a trigger fills in a blank name
// instead of refusing it, so that an earlier version of the server still
// works on this database. (135 belongs to a change of the tool policies that
// is being built in parallel.)
func migrateV136(tx *sqlx.Tx) error {
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS session_view_state (
			session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
			name_source TEXT NOT NULL DEFAULT '',
			auto_name TEXT NOT NULL DEFAULT '',
			auto_source TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`UPDATE sessions SET name = ` + unnamedSessionSQL("sessions") + ` WHERE TRIM(COALESCE(name, '')) = ''`,
		`DROP TRIGGER IF EXISTS sessions_name_on_insert`,
		`CREATE TRIGGER sessions_name_on_insert AFTER INSERT ON sessions WHEN TRIM(COALESCE(NEW.name, '')) = ''
		BEGIN UPDATE sessions SET name = ` + unnamedSessionSQL("NEW") + ` WHERE id = NEW.id; END`,
		`DROP TRIGGER IF EXISTS sessions_name_on_update`,
		`CREATE TRIGGER sessions_name_on_update AFTER UPDATE OF name ON sessions WHEN TRIM(COALESCE(NEW.name, '')) = ''
		BEGIN UPDATE sessions SET name = CASE WHEN TRIM(COALESCE(OLD.name, '')) <> '' THEN OLD.name
			ELSE ` + unnamedSessionSQL("NEW") + ` END WHERE id = NEW.id; END`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrateV136 failed: %w", err)
		}
	}
	return nil
}
