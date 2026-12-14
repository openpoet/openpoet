package database

import (
	"testing"
	"time"
)

// TestMigrateV103CancelsOpenCardsOfOperatorPrompts checks that the cards made
// from a session prompt that is not the person's decision (a tool or command
// permission, a terminal dialog) are closed, while AskUserQuestion and plan
// approval cards, closed cards and cards from other sources are kept as they
// were.
func TestMigrateV103CancelsOpenCardsOfOperatorPrompts(t *testing.T) {
	db := setupTestDB(t)
	now := time.Date(2026, 12, 14, 18, 0, 0, 0, time.UTC)
	insert := func(id string, number int, status, source, dedupe, authorizes string) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO decision_cards (id, number, owner_type, owner_id, question, context, kind, urgency, effort,
			authorizes, dedupe_key, source, status, queued_at, created_at, updated_at)
			VALUES (?, ?, 'session', 'sess-1', 'q', 'c', 'choice', 'today', 'quick', ?, ?, ?, ?, ?, ?, ?)`,
			id, number, authorizes, dedupe, source, status, now, now, now)
		if err != nil {
			t.Fatal(err)
		}
	}
	// A codex Bash approval.
	insert("bash", 1, "on_desk", "session_prompt", "prompt:h_aaa", "only this call of Bash")
	insert("write", 2, "queued", "session_prompt", "prompt:h_bbb", "only this call of Write")
	insert("mcp", 3, "snoozed", "session_prompt", "prompt:h_ccc", "only this call of mcp__openpoet__openpoet_list_artifacts")
	insert("trust", 4, "queued", "session_prompt", "prompt:t_ddd", "only this answer to the session's question")
	insert("notool", 5, "queued", "session_prompt", "prompt:h_eee", "only this answer to the session's question")
	insert("ask", 6, "queued", "session_prompt", "prompt:h_fff", "only this call of AskUserQuestion")
	insert("plan", 7, "queued", "session_prompt", "prompt:h_ggg", "only this call of ExitPlanMode")
	insert("closed", 8, "answered", "session_prompt", "prompt:h_hhh", "only this call of Bash")
	insert("agent", 9, "queued", "", "", "deploy")
	insert("artifact", 10, "queued", "artifact", "artifact:x", "only this call of Bash")

	tx, err := db.Beginx()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateV103(tx); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	want := map[string]string{
		"bash": "cancelled", "write": "cancelled", "mcp": "cancelled", "trust": "cancelled", "notool": "cancelled",
		"ask": "queued", "plan": "queued", "closed": "answered", "agent": "queued", "artifact": "queued",
	}
	for id, status := range want {
		var row struct {
			Status   string `db:"status"`
			Version  int    `db:"version"`
			Reason   string `db:"cancel_reason"`
			HasClose bool   `db:"has_close"`
		}
		if err := db.Get(&row, `SELECT status, version, cancel_reason, closed_at IS NOT NULL AS has_close FROM decision_cards WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
		if row.Status != status {
			t.Errorf("%s: status %q, want %q", id, row.Status, status)
		}
		cancelled := status == "cancelled"
		if cancelled != (row.Version == 2) || cancelled != row.HasClose || cancelled != (row.Reason != "") {
			t.Errorf("%s: version %d, closed %v, reason %q", id, row.Version, row.HasClose, row.Reason)
		}
	}
	// The closed_at written by the migration reads back as a time.
	var card DecisionCard
	if err := db.Get(&card, `SELECT * FROM decision_cards WHERE id = 'bash'`); err != nil {
		t.Fatalf("reading a cancelled card back: %v", err)
	}
	if !card.ClosedAt.Valid || card.ClosedAt.Time.IsZero() {
		t.Fatalf("closed_at = %+v", card.ClosedAt)
	}
}
