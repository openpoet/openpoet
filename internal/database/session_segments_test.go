package database

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestDBForSegments(t *testing.T) *DB {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "segments.db")
	db, err := New(dbPath)
	if err != nil {
		t.Fatalf("New db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func seedProjectAndSession(t *testing.T, db *DB, sessID string, start time.Time) (*Project, *Session) {
	t.Helper()
	ctx := context.Background()
	proj := &Project{
		Name:    "demo-project",
		Path:    "/home/dev/demo-project",
		Type:    "local",
		Backend: "claude_code",
	}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess := &Session{
		ID:                sessID,
		ProjectID:         proj.ID,
		Status:            "running",
		Backend:           "claude_code",
		Harness:           "claude_code",
		ProviderSessionID: "claude-uuid-1",
		Model:             "claude-opus-4-6",
		RequestedModel:    "opus",
		Effort:            "high",
		EffectiveEffort:   "high",
		ModelSource:       "request",
		EffortSource:      "request",
		WorkDir:           "/home/dev/demo-project/.worktrees/lane-1",
		PlanContent:       "# Active Plan\n1. Step one",
		StartTime:         start,
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := db.UpdateSessionPlan(ctx, sess.ID, sess.PlanContent); err != nil {
		t.Fatalf("UpdateSessionPlan: %v", err)
	}
	return proj, sess
}

func TestSessionSegmentsMigrationIdempotent(t *testing.T) {
	db := openTestDBForSegments(t)
	var ver int
	if err := db.Get(&ver, `SELECT version FROM schema_version LIMIT 1`); err != nil {
		t.Fatalf("read schema_version: %v", err)
	}
	latest := 0
	for _, migration := range migrations {
		latest = max(latest, migration.Version)
	}
	if ver != latest {
		t.Fatalf("expected schema_version %d, got %d", latest, ver)
	}
	// Reset schema_version below 137 and re-run migrations: table & data must survive.
	_, sess := seedProjectAndSession(t, db, "sess-idem", time.Now().Add(-time.Hour).UTC().Truncate(time.Second))
	ctx := context.Background()
	_, _, err := db.CommitHarnessSwitch(ctx, HarnessSwitchCommitParams{
		SessionID: sess.ID,
		ClosingSegment: SessionSegment{
			Backend:                "claude_code",
			Harness:                "claude_code",
			ProviderSessionID:      "claude-uuid-1",
			TranscriptSnapshotJSON: `[{"type":"user"}]`,
		},
		OpeningSegment: SessionSegment{
			Backend:           "antigravity",
			Harness:           "antigravity",
			ProviderSessionID: "agy-conv-2",
			HandoffChars:      1200,
			HandoffMessages:   4,
		},
		SessionUpdate: SessionHarnessSwitchUpdate{
			Backend:           "antigravity",
			Harness:           "antigravity",
			ProviderSessionID: "agy-conv-2",
			Model:             "gemini-4-neon",
			RequestedModel:    "gemini-4-neon",
			Status:            "running",
		},
	})
	if err != nil {
		t.Fatalf("CommitHarnessSwitch: %v", err)
	}

	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE version >= 137; UPDATE schema_version SET version = (SELECT MAX(version) FROM schema_migrations)`); err != nil {
		t.Fatalf("reset migration 137 state: %v", err)
	}
	if err := RunMigrations(db.DB); err != nil {
		t.Fatalf("re-run migrations: %v", err)
	}
	if err := db.Get(&ver, `SELECT version FROM schema_version LIMIT 1`); err != nil {
		t.Fatalf("read schema_version after re-run: %v", err)
	}
	if ver != latest {
		t.Fatalf("expected schema_version %d after re-run, got %d", latest, ver)
	}
	var ledgerCount int
	if err := db.Get(&ledgerCount, `SELECT COUNT(*) FROM schema_migrations WHERE version = 137`); err != nil {
		t.Fatalf("read schema_migrations after re-run: %v", err)
	}
	if ledgerCount != 1 {
		t.Fatalf("expected version 137 in schema_migrations after re-run, got %d", ledgerCount)
	}
	segs, err := db.ListSessionSegments(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListSessionSegments: %v", err)
	}
	if len(segs) != 2 {
		t.Fatalf("expected 2 segments after idempotent re-migration, got %d", len(segs))
	}
}

func TestCommitHarnessSwitchMultiSegmentRoundTripAndIdentityPreserved(t *testing.T) {
	db := openTestDBForSegments(t)
	ctx := context.Background()
	origStart := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	_, sess := seedProjectAndSession(t, db, "sess-roundtrip", origStart)

	// Unswitched session has 0 segment rows.
	if n, err := db.CountSessionSegments(ctx, sess.ID); err != nil || n != 0 {
		t.Fatalf("expected 0 segments before switch, got %d err=%v", n, err)
	}
	if active, err := db.GetActiveSessionSegment(ctx, sess.ID); err != nil || active != nil {
		t.Fatalf("expected nil active segment before switch, got %+v err=%v", active, err)
	}

	// Switch 1: Claude -> Antigravity
	t1 := origStart.Add(10 * time.Minute)
	closed1, open2, err := db.CommitHarnessSwitch(ctx, HarnessSwitchCommitParams{
		SessionID:  sess.ID,
		SwitchedAt: t1,
		ClosingSegment: SessionSegment{
			Backend:                "claude_code",
			Harness:                "claude_code",
			ProviderSessionID:      "claude-uuid-1",
			Model:                  "claude-opus-4-6",
			RequestedModel:         "opus",
			Effort:                 "high",
			EffectiveEffort:        "high",
			StartedAt:              origStart,
			TranscriptSnapshotJSON: `[{"type":"user","content":"turn 1"}]`,
		},
		OpeningSegment: SessionSegment{
			Backend:           "antigravity",
			Harness:           "antigravity",
			ProviderSessionID: "agy-conv-2",
			Model:             "gemini-4-neon",
			RequestedModel:    "gemini-4-neon",
			Effort:            "high",
			SwitchReason:      "claude quota reached",
			SwitchedBy:        "user",
			HandoffChars:      2048,
			HandoffMessages:   6,
			HandoffTruncated:  false,
			CodexRowIDStart:   0,
		},
		SessionUpdate: SessionHarnessSwitchUpdate{
			Backend:           "antigravity",
			Harness:           "antigravity",
			ProviderSessionID: "agy-conv-2",
			Model:             "gemini-4-neon",
			RequestedModel:    "gemini-4-neon",
			Effort:            "high",
			ModelSource:       "request",
			EffortSource:      "request",
			Status:            "running",
			McpTokenHash:      "hash-mcp-2",
			HookTokenHash:     "hash-hook-2",
		},
	})
	if err != nil {
		t.Fatalf("switch 1 failed: %v", err)
	}
	if closed1.Seq != 1 || open2.Seq != 2 {
		t.Fatalf("expected seq 1 -> 2, got %d -> %d", closed1.Seq, open2.Seq)
	}

	// Simulate Antigravity writing codex_transcript_events rows for segment 2.
	for i := 1; i <= 3; i++ {
		if err := db.InsertCodexTranscriptEvent(ctx, &CodexTranscriptEvent{
			SessionID: sess.ID,
			EventID:   i,
			Kind:      "assistant",
			Text:      "agy msg",
		}); err != nil {
			t.Fatalf("InsertCodexTranscriptEvent seg2: %v", err)
		}
	}
	maxAfterSeg2, err := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)
	if err != nil || maxAfterSeg2 <= 0 {
		t.Fatalf("GetMaxCodexTranscriptRowID seg2: %d err=%v", maxAfterSeg2, err)
	}

	// Switch 2: Antigravity -> Codex (app-server)
	t2 := t1.Add(15 * time.Minute)
	closed2, open3, err := db.CommitHarnessSwitch(ctx, HarnessSwitchCommitParams{
		SessionID:  sess.ID,
		SwitchedAt: t2,
		ClosingSegment: SessionSegment{
			Backend:                "antigravity",
			Harness:                "antigravity",
			ProviderSessionID:      "agy-conv-2",
			Model:                  "gemini-4-neon",
			CodexRowIDEnd:          maxAfterSeg2,
			TranscriptSnapshotJSON: `[{"type":"assistant","content":"agy msg"}]`,
		},
		OpeningSegment: SessionSegment{
			Backend:           "codex",
			Harness:           "codex/app-server",
			ProviderSessionID: "codex-thr-3",
			Model:             "gpt-5.3-codex",
			RequestedModel:    "gpt-5.3-codex",
			SwitchReason:      "review with codex",
			SwitchedBy:        "automation",
			HandoffChars:      4096,
			HandoffMessages:   12,
			HandoffTruncated:  true,
			CodexRowIDStart:   maxAfterSeg2,
		},
		SessionUpdate: SessionHarnessSwitchUpdate{
			Backend:           "codex",
			Harness:           "codex/app-server",
			ProviderSessionID: "codex-thr-3",
			Model:             "gpt-5.3-codex",
			RequestedModel:    "gpt-5.3-codex",
			Status:            "running",
			McpTokenHash:      "hash-mcp-3",
			HookTokenHash:     "hash-hook-3",
		},
	})
	if err != nil {
		t.Fatalf("switch 2 failed: %v", err)
	}
	if closed2.Seq != 2 || open3.Seq != 3 {
		t.Fatalf("expected seq 2 -> 3, got %d -> %d", closed2.Seq, open3.Seq)
	}
	if closed2.CodexRowIDEnd != maxAfterSeg2 || open3.CodexRowIDStart != maxAfterSeg2 {
		t.Fatalf("unexpected watermarks: closedEnd=%d openStart=%d", closed2.CodexRowIDEnd, open3.CodexRowIDStart)
	}

	// Simulate Codex writing rows for segment 3 and verify watermark filtering prevents seg 2 leakage.
	for i := 1; i <= 2; i++ {
		if err := db.InsertCodexTranscriptEvent(ctx, &CodexTranscriptEvent{
			SessionID: sess.ID,
			EventID:   i,
			Kind:      "assistant",
			Text:      "codex msg",
		}); err != nil {
			t.Fatalf("InsertCodexTranscriptEvent seg3: %v", err)
		}
	}
	seg3Rows, err := db.ListCodexTranscriptEventsAfterRowID(ctx, sess.ID, open3.CodexRowIDStart, 100)
	if err != nil {
		t.Fatalf("ListCodexTranscriptEventsAfterRowID: %v", err)
	}
	if len(seg3Rows) != 2 {
		t.Fatalf("expected 2 rows strictly after seg2 watermark, got %d", len(seg3Rows))
	}
	for _, r := range seg3Rows {
		if r.Text != "codex msg" {
			t.Fatalf("watermark leaked old segment row: %+v", r)
		}
	}

	// Switch 3: Codex -> Claude Code (A -> B -> C -> A round-trip)
	maxAfterSeg3, _ := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)
	t3 := t2.Add(20 * time.Minute)
	_, open4, err := db.CommitHarnessSwitch(ctx, HarnessSwitchCommitParams{
		SessionID:  sess.ID,
		SwitchedAt: t3,
		ClosingSegment: SessionSegment{
			Backend:                "codex",
			Harness:                "codex/app-server",
			ProviderSessionID:      "codex-thr-3",
			CodexRowIDEnd:          maxAfterSeg3,
			TranscriptSnapshotJSON: `[{"type":"assistant","content":"codex msg"}]`,
		},
		OpeningSegment: SessionSegment{
			Backend:           "claude_code",
			Harness:           "claude_code",
			ProviderSessionID: "claude-uuid-4",
			Model:             "claude-opus-4-6",
			RequestedModel:    "opus",
			SwitchReason:      "back to claude",
			SwitchedBy:        "user",
			HandoffChars:      6144,
			HandoffMessages:   18,
			CodexRowIDStart:   maxAfterSeg3,
		},
		SessionUpdate: SessionHarnessSwitchUpdate{
			Backend:           "claude_code",
			Harness:           "claude_code",
			ProviderSessionID: "claude-uuid-4",
			Model:             "claude-opus-4-6",
			RequestedModel:    "opus",
			Effort:            "high",
			ModelSource:       "request",
			EffortSource:      "request",
			Status:            "running",
			McpTokenHash:      "hash-mcp-4",
			HookTokenHash:     "hash-hook-4",
		},
	})
	if err != nil {
		t.Fatalf("switch 3 failed: %v", err)
	}
	if open4.Seq != 4 {
		t.Fatalf("expected seq 4, got %d", open4.Seq)
	}

	// Verify session identity fields remained completely intact.
	updated, err := db.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if updated.ID != sess.ID {
		t.Fatalf("session id changed")
	}
	if !updated.StartTime.UTC().Equal(origStart) {
		t.Fatalf("start_time was mutated: got %v want %v", updated.StartTime.UTC(), origStart)
	}
	if updated.WorkDir != sess.WorkDir {
		t.Fatalf("work_dir was mutated: got %q want %q", updated.WorkDir, sess.WorkDir)
	}
	if updated.PlanContent != sess.PlanContent {
		t.Fatalf("plan_content was mutated: got %q want %q", updated.PlanContent, sess.PlanContent)
	}
	if updated.Backend != "claude_code" || updated.ProviderSessionID != "claude-uuid-4" {
		t.Fatalf("unexpected active backend/provider id: %s / %s", updated.Backend, updated.ProviderSessionID)
	}

	segs, err := db.ListSessionSegments(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ListSessionSegments: %v", err)
	}
	if len(segs) != 4 {
		t.Fatalf("expected 4 segments, got %d", len(segs))
	}
	for i := 0; i < 3; i++ {
		if !segs[i].EndedAt.Valid || segs[i].TranscriptSnapshotJSON == "" {
			t.Fatalf("segment %d should be closed with snapshot: %+v", segs[i].Seq, segs[i])
		}
	}
	if segs[3].EndedAt.Valid {
		t.Fatalf("active segment 4 should have nil ended_at")
	}

	counts, err := db.CountSessionSegmentsByIDs(ctx, []string{sess.ID, "missing-id"})
	if err != nil {
		t.Fatalf("CountSessionSegmentsByIDs: %v", err)
	}
	if counts[sess.ID] != 4 || counts["missing-id"] != 0 {
		t.Fatalf("unexpected counts map: %+v", counts)
	}

	// Verify UpdateActiveSessionSegmentProviderID updates only latest segment.
	if err := db.UpdateActiveSessionSegmentProviderID(ctx, sess.ID, "claude-uuid-4-observed"); err != nil {
		t.Fatalf("UpdateActiveSessionSegmentProviderID: %v", err)
	}
	active, err := db.GetActiveSessionSegment(ctx, sess.ID)
	if err != nil || active == nil || active.ProviderSessionID != "claude-uuid-4-observed" {
		t.Fatalf("expected updated active provider id, got %+v err=%v", active, err)
	}
}

func TestSessionSegmentHandoffPendingDeliveredLifecycle(t *testing.T) {
	db := openTestDBForSegments(t)
	ctx := context.Background()

	proj := &Project{Name: "demo", Path: "/home/dev/demo", Type: "local", Backend: "claude_code"}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess := &Session{
		ID: "sess-handoff-state", ProjectID: proj.ID, Status: "running",
		Backend: "claude_code", Harness: "claude_code", StartTime: time.Now(),
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	_, opened, err := db.CommitHarnessSwitch(ctx, HarnessSwitchCommitParams{
		SessionID:      sess.ID,
		ClosingSegment: SessionSegment{Backend: "claude_code", Harness: "claude_code", TranscriptSnapshotJSON: "[]"},
		OpeningSegment: SessionSegment{
			Backend:       "antigravity",
			Harness:       "antigravity",
			HandoffPrompt: "# OpenPoet Harness Handoff Context\nCARRY_THIS_OVER_RESTART",
			HandoffChars:  58,
		},
		SessionUpdate: SessionHarnessSwitchUpdate{
			Backend: "antigravity", Harness: "antigravity", Status: "running",
		},
	})
	if err != nil {
		t.Fatalf("CommitHarnessSwitch: %v", err)
	}
	if opened.HandoffStatus != "pending" || !strings.Contains(opened.HandoffPrompt, "CARRY_THIS_OVER_RESTART") {
		t.Fatalf("expected pending handoff persisted on opened segment, got status=%q prompt=%q", opened.HandoffStatus, opened.HandoffPrompt)
	}

	active, err := db.GetActiveSessionSegment(ctx, sess.ID)
	if err != nil || active == nil || active.HandoffStatus != "pending" || !strings.Contains(active.HandoffPrompt, "CARRY_THIS_OVER_RESTART") {
		t.Fatalf("GetActiveSessionSegment did not return persisted pending handoff: %+v err=%v", active, err)
	}

	if err := db.MarkActiveSegmentHandoffDelivered(ctx, sess.ID); err != nil {
		t.Fatalf("MarkActiveSegmentHandoffDelivered: %v", err)
	}
	active, _ = db.GetActiveSessionSegment(ctx, sess.ID)
	if active.HandoffStatus != "delivered" {
		t.Fatalf("expected handoff_status=delivered, got %q", active.HandoffStatus)
	}
}
