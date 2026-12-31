package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// SessionSegment records one harness incarnation of a multi-segment session.
// Sessions that have never switched harnesses hold zero rows; on the first
// switch the outgoing segment is retroactively recorded as seq=1 with its
// frozen transcript snapshot, and the incoming harness becomes seq=2.
type SessionSegment struct {
	ID                     int64        `db:"id" json:"id"`
	SessionID              string       `db:"session_id" json:"session_id"`
	Seq                    int          `db:"seq" json:"seq"`
	Backend                string       `db:"backend" json:"backend"`
	Harness                string       `db:"harness" json:"harness"`
	ProviderSessionID      string       `db:"provider_session_id" json:"provider_session_id,omitempty"`
	Model                  string       `db:"model" json:"model,omitempty"`
	RequestedModel         string       `db:"requested_model" json:"requested_model,omitempty"`
	Effort                 string       `db:"effort" json:"effort,omitempty"`
	EffectiveEffort        string       `db:"effective_effort" json:"effective_effort,omitempty"`
	StartedAt              time.Time    `db:"started_at" json:"started_at"`
	EndedAt                sql.NullTime `db:"ended_at" json:"ended_at,omitempty"`
	SwitchReason           string       `db:"switch_reason" json:"switch_reason,omitempty"`
	SwitchedBy             string       `db:"switched_by" json:"switched_by,omitempty"`
	HandoffChars           int          `db:"handoff_chars" json:"handoff_chars"`
	HandoffMessages        int          `db:"handoff_messages" json:"handoff_messages"`
	HandoffTruncated       bool         `db:"handoff_truncated" json:"handoff_truncated"`
	HandoffPrompt          string       `db:"handoff_prompt" json:"-"`
	HandoffStatus          string       `db:"handoff_status" json:"handoff_status,omitempty"` // "", "pending", "delivered"
	CodexRowIDStart        int64        `db:"codex_row_id_start" json:"codex_row_id_start"`
	CodexRowIDEnd          int64        `db:"codex_row_id_end" json:"codex_row_id_end"`
	TranscriptSnapshotJSON string       `db:"transcript_snapshot_json" json:"-"`
}

// SessionHarnessSwitchUpdate carries the columns updated on sessions when a
// harness switch commits. StartTime, ProjectID, TaskID, WorkDir, WorkspaceID,
// PlanContent, ParentSessionID and SpawnedBy are intentionally preserved.
type SessionHarnessSwitchUpdate struct {
	Backend           string
	Harness           string
	ProviderSessionID string
	Model             string
	RequestedModel    string
	Effort            string
	EffectiveEffort   string
	ModelSource       string
	EffortSource      string
	SkipPermissions   bool
	Status            string
	PID               sql.NullInt64
	McpTokenHash      string
	HookTokenHash     string
}

// ErrSegmentChanged is returned by CommitHarnessSwitch when another transition
// modified the session's active segment between preflight and commit.
var ErrSegmentChanged = errors.New("session active segment changed during harness switch")

// ErrTranscriptAdvanced is returned by CommitHarnessSwitch when the outgoing
// agent recorded more of the conversation after its history was read.
var ErrTranscriptAdvanced = errors.New("the conversation advanced during harness switch")

// HarnessSwitchCommitParams describes an atomic harness switch commit.
type HarnessSwitchCommitParams struct {
	SessionID          string
	ExpectedSegmentSeq *int // when non-nil, commit verifies latest segment seq matches (0 = no segments yet)
	// ExpectedCodexRowID, when non-nil, is the last codex_transcript_events row
	// the frozen snapshot covers; the commit fails if there is a newer one.
	ExpectedCodexRowID *int64
	ClosingSegment     SessionSegment
	OpeningSegment     SessionSegment
	SessionUpdate      SessionHarnessSwitchUpdate
	SwitchedAt         time.Time
}

// migrateV137 creates the session_segments table for multi-harness session
// continuity. Idempotent so re-running migrations preserves existing segments.
func migrateV137(tx *sqlx.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS session_segments (
		id                       INTEGER PRIMARY KEY AUTOINCREMENT,
		session_id               TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		seq                      INTEGER NOT NULL,
		backend                  TEXT NOT NULL,
		harness                  TEXT NOT NULL DEFAULT '',
		provider_session_id      TEXT NOT NULL DEFAULT '',
		model                    TEXT NOT NULL DEFAULT '',
		requested_model          TEXT NOT NULL DEFAULT '',
		effort                   TEXT NOT NULL DEFAULT '',
		effective_effort         TEXT NOT NULL DEFAULT '',
		started_at               TIMESTAMP NOT NULL,
		ended_at                 TIMESTAMP,
		switch_reason            TEXT NOT NULL DEFAULT '',
		switched_by              TEXT NOT NULL DEFAULT '',
		handoff_chars            INTEGER NOT NULL DEFAULT 0,
		handoff_messages         INTEGER NOT NULL DEFAULT 0,
		handoff_truncated        BOOLEAN NOT NULL DEFAULT 0,
		handoff_prompt           TEXT NOT NULL DEFAULT '',
		handoff_status           TEXT NOT NULL DEFAULT '',
		codex_row_id_start       INTEGER NOT NULL DEFAULT 0,
		codex_row_id_end         INTEGER NOT NULL DEFAULT 0,
		transcript_snapshot_json TEXT NOT NULL DEFAULT '',
		UNIQUE(session_id, seq)
	)`); err != nil {
		return fmt.Errorf("migrateV137 create session_segments failed: %w", err)
	}
	// Ensure handoff_prompt/handoff_status exist on dev databases created
	// before these columns were added to V137.
	var colNames []string
	if err := tx.Select(&colNames, `SELECT name FROM pragma_table_info('session_segments')`); err != nil {
		return fmt.Errorf("migrateV137 inspect session_segments columns failed: %w", err)
	}
	hasCol := map[string]bool{}
	for _, name := range colNames {
		hasCol[name] = true
	}
	if !hasCol["handoff_prompt"] {
		if _, err := tx.Exec(`ALTER TABLE session_segments ADD COLUMN handoff_prompt TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migrateV137 add handoff_prompt failed: %w", err)
		}
	}
	if !hasCol["handoff_status"] {
		if _, err := tx.Exec(`ALTER TABLE session_segments ADD COLUMN handoff_status TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("migrateV137 add handoff_status failed: %w", err)
		}
	}
	if _, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_session_segments_session_seq
		ON session_segments(session_id, seq)`); err != nil {
		return fmt.Errorf("migrateV137 create index failed: %w", err)
	}
	return nil
}

// CheckHarnessSwitchFence reports whether CommitHarnessSwitch would refuse the
// switch because the session moved on, so that a caller about to stop the
// outgoing agent learns it first.
func (d *DB) CheckHarnessSwitchFence(ctx context.Context, sessionID string, expectedSeq *int, expectedRowID *int64) error {
	return checkHarnessSwitchFence(ctx, d, sessionID, expectedSeq, expectedRowID)
}

func checkHarnessSwitchFence(ctx context.Context, q interface {
	GetContext(ctx context.Context, dest interface{}, query string, args ...interface{}) error
}, sessionID string, expectedSeq *int, expectedRowID *int64) error {
	if expectedSeq != nil {
		var seq int
		if err := q.GetContext(ctx, &seq,
			`SELECT COALESCE(MAX(seq), 0) FROM session_segments WHERE session_id = ?`, sessionID); err != nil {
			return fmt.Errorf("lookup latest session segment: %w", err)
		}
		if seq != *expectedSeq {
			return fmt.Errorf("%w: expected seq %d, found %d", ErrSegmentChanged, *expectedSeq, seq)
		}
	}
	if expectedRowID != nil {
		var lastRowID int64
		if err := q.GetContext(ctx, &lastRowID,
			`SELECT COALESCE(MAX(id), 0) FROM codex_transcript_events WHERE session_id = ?`, sessionID); err != nil {
			return fmt.Errorf("read last transcript row: %w", err)
		}
		if lastRowID > *expectedRowID {
			return ErrTranscriptAdvanced
		}
	}
	return nil
}

// CommitHarnessSwitch atomically closes the outgoing segment (inserting seq=1
// retroactively on a session's first switch), inserts the new active segment,
// and updates the sessions row without changing sessions.start_time.
func (d *DB) CommitHarnessSwitch(ctx context.Context, p HarnessSwitchCommitParams) (*SessionSegment, *SessionSegment, error) {
	if strings.TrimSpace(p.SessionID) == "" {
		return nil, nil, errors.New("session_id is required")
	}
	now := p.SwitchedAt
	if now.IsZero() {
		now = time.Now()
	}

	tx, err := d.BeginTxx(ctx, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()

	var current SessionSegment
	hasExisting := true
	err = tx.GetContext(ctx, &current,
		`SELECT * FROM session_segments WHERE session_id = ? ORDER BY seq DESC LIMIT 1`,
		p.SessionID)
	if errors.Is(err, sql.ErrNoRows) {
		hasExisting = false
	} else if err != nil {
		return nil, nil, fmt.Errorf("lookup latest session segment: %w", err)
	}

	if err := checkHarnessSwitchFence(ctx, tx, p.SessionID, p.ExpectedSegmentSeq, p.ExpectedCodexRowID); err != nil {
		return nil, nil, err
	}

	closedSeg := p.ClosingSegment
	closedSeg.SessionID = p.SessionID
	if !closedSeg.EndedAt.Valid {
		closedSeg.EndedAt = sql.NullTime{Time: now, Valid: true}
	}

	if !hasExisting {
		closedSeg.Seq = 1
		if closedSeg.StartedAt.IsZero() {
			var sessStart time.Time
			if err := tx.GetContext(ctx, &sessStart, `SELECT start_time FROM sessions WHERE id = ?`, p.SessionID); err == nil && !sessStart.IsZero() {
				closedSeg.StartedAt = sessStart
			} else {
				closedSeg.StartedAt = now
			}
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO session_segments (
				session_id, seq, backend, harness, provider_session_id,
				model, requested_model, effort, effective_effort,
				started_at, ended_at, switch_reason, switched_by,
				handoff_chars, handoff_messages, handoff_truncated,
				handoff_prompt, handoff_status,
				codex_row_id_start, codex_row_id_end, transcript_snapshot_json
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			closedSeg.SessionID, closedSeg.Seq, closedSeg.Backend, closedSeg.Harness, closedSeg.ProviderSessionID,
			closedSeg.Model, closedSeg.RequestedModel, closedSeg.Effort, closedSeg.EffectiveEffort,
			closedSeg.StartedAt, closedSeg.EndedAt, closedSeg.SwitchReason, closedSeg.SwitchedBy,
			closedSeg.HandoffChars, closedSeg.HandoffMessages, closedSeg.HandoffTruncated,
			closedSeg.HandoffPrompt, closedSeg.HandoffStatus,
			closedSeg.CodexRowIDStart, closedSeg.CodexRowIDEnd, closedSeg.TranscriptSnapshotJSON,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("insert initial closed segment: %w", err)
		}
		closedSeg.ID, _ = res.LastInsertId()
	} else {
		closedSeg.ID = current.ID
		closedSeg.Seq = current.Seq
		closedSeg.StartedAt = current.StartedAt
		closedSeg.SwitchReason = current.SwitchReason
		closedSeg.SwitchedBy = current.SwitchedBy
		closedSeg.HandoffChars = current.HandoffChars
		closedSeg.HandoffMessages = current.HandoffMessages
		closedSeg.HandoffTruncated = current.HandoffTruncated
		closedSeg.CodexRowIDStart = current.CodexRowIDStart
		if closedSeg.ProviderSessionID == "" {
			closedSeg.ProviderSessionID = current.ProviderSessionID
		}
		if closedSeg.Model == "" {
			closedSeg.Model = current.Model
		}
		if closedSeg.RequestedModel == "" {
			closedSeg.RequestedModel = current.RequestedModel
		}
		if closedSeg.Effort == "" {
			closedSeg.Effort = current.Effort
		}
		if closedSeg.EffectiveEffort == "" {
			closedSeg.EffectiveEffort = current.EffectiveEffort
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE session_segments SET
				provider_session_id = ?,
				model = ?,
				requested_model = ?,
				effort = ?,
				effective_effort = ?,
				ended_at = ?,
				handoff_status = CASE WHEN handoff_status = 'pending' THEN 'delivered' ELSE handoff_status END,
				codex_row_id_end = ?,
				transcript_snapshot_json = ?
			WHERE id = ?`,
			closedSeg.ProviderSessionID,
			closedSeg.Model,
			closedSeg.RequestedModel,
			closedSeg.Effort,
			closedSeg.EffectiveEffort,
			closedSeg.EndedAt,
			closedSeg.CodexRowIDEnd,
			closedSeg.TranscriptSnapshotJSON,
			closedSeg.ID,
		); err != nil {
			return nil, nil, fmt.Errorf("close active session segment: %w", err)
		}
	}

	openSeg := p.OpeningSegment
	openSeg.SessionID = p.SessionID
	openSeg.Seq = closedSeg.Seq + 1
	if openSeg.StartedAt.IsZero() {
		openSeg.StartedAt = now
	}
	openSeg.EndedAt = sql.NullTime{}
	if openSeg.HandoffStatus == "" && strings.TrimSpace(openSeg.HandoffPrompt) != "" {
		openSeg.HandoffStatus = "pending"
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO session_segments (
			session_id, seq, backend, harness, provider_session_id,
			model, requested_model, effort, effective_effort,
			started_at, ended_at, switch_reason, switched_by,
			handoff_chars, handoff_messages, handoff_truncated,
			handoff_prompt, handoff_status,
			codex_row_id_start, codex_row_id_end, transcript_snapshot_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, '')`,
		openSeg.SessionID, openSeg.Seq, openSeg.Backend, openSeg.Harness, openSeg.ProviderSessionID,
		openSeg.Model, openSeg.RequestedModel, openSeg.Effort, openSeg.EffectiveEffort,
		openSeg.StartedAt, openSeg.SwitchReason, openSeg.SwitchedBy,
		openSeg.HandoffChars, openSeg.HandoffMessages, openSeg.HandoffTruncated,
		openSeg.HandoffPrompt, openSeg.HandoffStatus,
		openSeg.CodexRowIDStart, openSeg.CodexRowIDEnd,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("insert opening session segment: %w", err)
	}
	openSeg.ID, _ = res.LastInsertId()

	u := p.SessionUpdate
	status := u.Status
	if status == "" {
		status = "running"
	}
	updRes, err := tx.ExecContext(ctx, `
		UPDATE sessions SET
			backend = ?,
			harness = ?,
			provider_session_id = ?,
			model = ?,
			requested_model = ?,
			effort = ?,
			effective_effort = ?,
			model_source = ?,
			effort_source = ?,
			skip_permissions = ?,
			status = ?,
			end_time = NULL,
			pid = ?,
			error_reason = '',
			last_output = '',
			mcp_token_hash = NULLIF(?, ''),
			hook_token_hash = NULLIF(?, ''),
			last_activity_at = ?
		WHERE id = ?`,
		u.Backend,
		u.Harness,
		u.ProviderSessionID,
		u.Model,
		u.RequestedModel,
		u.Effort,
		u.EffectiveEffort,
		u.ModelSource,
		u.EffortSource,
		u.SkipPermissions,
		status,
		u.PID,
		u.McpTokenHash,
		u.HookTokenHash,
		now,
		p.SessionID,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("update session for harness switch: %w", err)
	}
	if rows, err := updRes.RowsAffected(); err == nil && rows == 0 {
		return nil, nil, sql.ErrNoRows
	}

	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	return &closedSeg, &openSeg, nil
}

// ListSessionSegments returns all segments for a session ordered oldest to newest.
func (d *DB) ListSessionSegments(ctx context.Context, sessionID string) ([]SessionSegment, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	var segments []SessionSegment
	err := d.SelectContext(ctx, &segments,
		`SELECT * FROM session_segments WHERE session_id = ? ORDER BY seq ASC`,
		sessionID)
	return segments, err
}

// GetActiveSessionSegment returns the latest segment for a session, or nil if
// the session has never switched harnesses.
func (d *DB) GetActiveSessionSegment(ctx context.Context, sessionID string) (*SessionSegment, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	var seg SessionSegment
	err := d.GetContext(ctx, &seg,
		`SELECT * FROM session_segments WHERE session_id = ? ORDER BY seq DESC LIMIT 1`,
		sessionID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &seg, nil
}

// CountSessionSegments returns how many segment rows exist for a session (0 if
// the session has never switched harnesses).
func (d *DB) CountSessionSegments(ctx context.Context, sessionID string) (int, error) {
	if strings.TrimSpace(sessionID) == "" {
		return 0, nil
	}
	var count int
	err := d.readGet(ctx, &count, `SELECT COUNT(*) FROM session_segments WHERE session_id = ?`, sessionID)
	return count, err
}

// CountSessionSegmentsByIDs returns segment row counts keyed by session_id for
// a batch of sessions (sessions with 0 rows are omitted from the map).
func (d *DB) CountSessionSegmentsByIDs(ctx context.Context, sessionIDs []string) (map[string]int, error) {
	out := make(map[string]int)
	if len(sessionIDs) == 0 {
		return out, nil
	}
	query, args, err := sqlx.In(
		`SELECT session_id, COUNT(*) AS cnt FROM session_segments WHERE session_id IN (?) GROUP BY session_id`,
		sessionIDs,
	)
	if err != nil {
		return nil, err
	}
	query = d.Rebind(query)
	var rows []struct {
		SessionID string `db:"session_id"`
		Count     int    `db:"cnt"`
	}
	if err := d.readSelect(ctx, &rows, query, args...); err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.SessionID] = r.Count
	}
	return out, nil
}

// UpdateActiveSessionSegmentProviderID keeps the latest segment's
// provider_session_id aligned when a runner reports its native ID after start.
func (d *DB) UpdateActiveSessionSegmentProviderID(ctx context.Context, sessionID, providerSessionID string) error {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(providerSessionID) == "" {
		return nil
	}
	_, err := d.ExecContext(ctx, `
		UPDATE session_segments
		SET provider_session_id = ?
		WHERE id = (SELECT id FROM session_segments WHERE session_id = ? ORDER BY seq DESC LIMIT 1)`,
		providerSessionID, sessionID)
	return err
}

// MarkActiveSegmentHandoffDelivered marks the latest segment's persisted
// handoff prompt as delivered once the first turn on the new harness is
// accepted, so subsequent restarts do not re-inject it.
func (d *DB) MarkActiveSegmentHandoffDelivered(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	_, err := d.ExecContext(ctx, `
		UPDATE session_segments
		SET handoff_status = 'delivered'
		WHERE id = (SELECT id FROM session_segments WHERE session_id = ? ORDER BY seq DESC LIMIT 1)
		  AND handoff_status = 'pending'`,
		sessionID)
	return err
}

// GetMaxCodexTranscriptRowID returns the highest codex_transcript_events.id
// currently stored for sessionID (0 when none exist).
func (d *DB) GetMaxCodexTranscriptRowID(ctx context.Context, sessionID string) (int64, error) {
	if strings.TrimSpace(sessionID) == "" {
		return 0, nil
	}
	var maxID int64
	err := d.GetContext(ctx, &maxID,
		`SELECT COALESCE(MAX(id), 0) FROM codex_transcript_events WHERE session_id = ?`,
		sessionID)
	return maxID, err
}

// ListCodexTranscriptEventsAfterRowID returns codex_transcript_events rows for
// sessionID strictly newer than afterRowID, preserving chronological order.
func (d *DB) ListCodexTranscriptEventsAfterRowID(ctx context.Context, sessionID string, afterRowID int64, limit int) ([]CodexTranscriptEvent, error) {
	if afterRowID <= 0 {
		return d.ListCodexTranscriptEvents(ctx, sessionID, limit)
	}
	if limit <= 0 {
		limit = 4000
	}
	var events []CodexTranscriptEvent
	err := d.SelectContext(ctx, &events, `
		SELECT * FROM (
			SELECT * FROM codex_transcript_events
			WHERE session_id = ? AND id > ?
			ORDER BY id DESC
			LIMIT ?
		) ORDER BY id ASC`, sessionID, afterRowID, limit)
	return events, err
}

// ListCodexTranscriptEventsInRange returns codex_transcript_events rows for
// sessionID in (afterRowID, upToRowID], used when snapshotting a segment.
func (d *DB) ListCodexTranscriptEventsInRange(ctx context.Context, sessionID string, afterRowID, upToRowID int64, limit int) ([]CodexTranscriptEvent, error) {
	if limit <= 0 {
		limit = DefaultCodexTranscriptMaxEvents
	}
	if upToRowID <= 0 {
		return d.ListCodexTranscriptEventsAfterRowID(ctx, sessionID, afterRowID, limit)
	}
	var events []CodexTranscriptEvent
	err := d.SelectContext(ctx, &events, `
		SELECT * FROM (
			SELECT * FROM codex_transcript_events
			WHERE session_id = ? AND id > ? AND id <= ?
			ORDER BY id DESC
			LIMIT ?
		) ORDER BY id ASC`, sessionID, afterRowID, upToRowID, limit)
	return events, err
}
