package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/go-chi/chi/v5"

	"openpoet/internal/application"
	"openpoet/internal/automation"
	"openpoet/internal/database"
	"openpoet/internal/jsonlview"
	"openpoet/internal/mcp"
	"openpoet/internal/session"
	"openpoet/internal/websocket"
)

func TestStitchedMultiSegmentTimelineAcrossClaudeAgyCodexClaude(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "stitched.db")
	db, err := database.New(dbPath)
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	workDir := t.TempDir()
	proj := &database.Project{Name: "demo", Path: workDir, Type: "local", Backend: "claude_code"}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	t0 := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	sess := &database.Session{
		ID: "sess-stitched-1", ProjectID: proj.ID, Status: "running",
		Backend: "claude_code", Harness: "claude_code",
		Model: "claude-opus-4-6", RequestedModel: "opus", Effort: "high",
		WorkDir: workDir, StartTime: t0,
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := db.UpdateSessionProviderSessionID(ctx, sess.ID, "claude-seg-1"); err != nil {
		t.Fatalf("UpdateSessionProviderSessionID: %v", err)
	}

	// Segment 1 (Claude) snapshot frozen on switch to Antigravity
	seg1Events := []*jsonlview.SessionEvent{
		{
			Type: "user", UUID: "11111111-0000-0000-0000-000000000001", Timestamp: t0.Add(time.Minute), SessionID: sess.ID,
			Message: &jsonlview.EventMessage{Role: "user", ContentBlocks: []jsonlview.ContentBlock{{Type: "text", Text: "SEG1_CLAUDE_USER"}}},
		},
		{
			Type: "assistant", UUID: "11111111-0000-0000-0000-000000000002", Timestamp: t0.Add(2 * time.Minute), SessionID: sess.ID,
			Message: &jsonlview.EventMessage{Role: "assistant", Model: "claude-opus-4-6", ContentBlocks: []jsonlview.ContentBlock{{Type: "text", Text: "SEG1_CLAUDE_REPLY"}}},
		},
	}
	_, _, err = db.CommitHarnessSwitch(ctx, database.HarnessSwitchCommitParams{
		SessionID:  sess.ID,
		SwitchedAt: t0.Add(3 * time.Minute),
		ClosingSegment: database.SessionSegment{
			Backend: "claude_code", Harness: "claude_code", ProviderSessionID: "claude-seg-1",
			Model: "claude-opus-4-6", StartedAt: t0,
			TranscriptSnapshotJSON: mustSnapshot(t, seg1Events),
		},
		OpeningSegment: database.SessionSegment{
			Backend: "antigravity", Harness: "antigravity", ProviderSessionID: "agy-seg-2",
			Model: "gemini-4-neon", Effort: "high", SwitchReason: "quota exhausted", SwitchedBy: "user",
			HandoffChars: 512, HandoffMessages: 2,
		},
		SessionUpdate: database.SessionHarnessSwitchUpdate{
			Backend: "antigravity", Harness: "antigravity", ProviderSessionID: "agy-seg-2",
			Model: "gemini-4-neon", RequestedModel: "gemini-4-neon", Effort: "high", Status: "running",
		},
	})
	if err != nil {
		t.Fatalf("CommitHarnessSwitch 1: %v", err)
	}

	// Segment 2 (Antigravity) writes codex_transcript_events rows
	_ = db.InsertCodexTranscriptEvent(ctx, &database.CodexTranscriptEvent{SessionID: sess.ID, EventID: 1, Kind: "user", Text: "SEG2_AGY_USER", CreatedAt: t0.Add(4 * time.Minute)})
	_ = db.InsertCodexTranscriptEvent(ctx, &database.CodexTranscriptEvent{SessionID: sess.ID, EventID: 2, Kind: "assistant", Text: "SEG2_AGY_REPLY", CreatedAt: t0.Add(5 * time.Minute)})
	wm2, _ := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)

	sv := NewStructuredViewHandler(db, websocket.NewHub(), nil)
	seg2Raw, _, err := sv.ReadCurrentSegmentEvents(ctx, sess.ID)
	if err != nil || len(seg2Raw) != 2 {
		t.Fatalf("ReadCurrentSegmentEvents seg2 = %d err=%v", len(seg2Raw), err)
	}

	// Switch 2: Antigravity -> Codex (app-server)
	_, _, err = db.CommitHarnessSwitch(ctx, database.HarnessSwitchCommitParams{
		SessionID:  sess.ID,
		SwitchedAt: t0.Add(6 * time.Minute),
		ClosingSegment: database.SessionSegment{
			Backend: "antigravity", Harness: "antigravity", ProviderSessionID: "agy-seg-2",
			Model: "gemini-4-neon", CodexRowIDEnd: wm2,
			TranscriptSnapshotJSON: mustSnapshot(t, seg2Raw),
		},
		OpeningSegment: database.SessionSegment{
			Backend: "codex", Harness: "codex/app-server", ProviderSessionID: "codex-seg-3",
			Model: "gpt-5.3-codex", Effort: "medium", SwitchReason: "codex review", SwitchedBy: "automation",
			HandoffChars: 900, HandoffMessages: 4, CodexRowIDStart: wm2,
		},
		SessionUpdate: database.SessionHarnessSwitchUpdate{
			Backend: "codex", Harness: "codex/app-server", ProviderSessionID: "codex-seg-3",
			Model: "gpt-5.3-codex", RequestedModel: "gpt-5.3-codex", Effort: "medium", Status: "running",
		},
	})
	if err != nil {
		t.Fatalf("CommitHarnessSwitch 2: %v", err)
	}

	// Segment 3 (Codex) writes rows strictly after wm2
	_ = db.InsertCodexTranscriptEvent(ctx, &database.CodexTranscriptEvent{SessionID: sess.ID, EventID: 1, Kind: "user", Text: "SEG3_CODEX_USER", CreatedAt: t0.Add(7 * time.Minute)})
	_ = db.InsertCodexTranscriptEvent(ctx, &database.CodexTranscriptEvent{SessionID: sess.ID, EventID: 2, Kind: "assistant", Text: "SEG3_CODEX_REPLY", CreatedAt: t0.Add(8 * time.Minute)})

	// ReadCurrentSegmentEvents must return ONLY seg 3's 2 rows (no seg 2 duplication!)
	seg3Raw, _, err := sv.ReadCurrentSegmentEvents(ctx, sess.ID)
	if err != nil || len(seg3Raw) != 2 {
		t.Fatalf("expected 2 events strictly in seg3, got %d err=%v", len(seg3Raw), err)
	}

	// GET /api/sessions/{id}/events must return S1 + switch(2) + S2 + switch(3) + S3 (8 events total, zero duplicates!)
	router := chi.NewRouter()
	router.Get("/api/sessions/{id}/events", sv.GetSessionEvents)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sessions/"+sess.ID+"/events", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /events status=%d body=%s", rec.Code, rec.Body.String())
	}
	var events []*jsonlview.SessionEvent
	if err := json.Unmarshal(rec.Body.Bytes(), &events); err != nil {
		t.Fatalf("unmarshal /events: %v", err)
	}
	if len(events) != 8 {
		t.Fatalf("expected 8 stitched events (2+1+2+1+2), got %d", len(events))
	}
	if events[2].Type != "harness_switch" || events[2].HarnessSwitch == nil || events[2].HarnessSwitch.ToBackend != "antigravity" {
		t.Fatalf("expected switch divider at index 2, got %+v", events[2])
	}
	if events[5].Type != "harness_switch" || events[5].HarnessSwitch == nil || events[5].HarnessSwitch.ToBackend != "codex" {
		t.Fatalf("expected switch divider at index 5, got %+v", events[5])
	}

	// Verify SessionMessageService (sessions.messages) sees all 6 messages across all 3 segments.
	msgSvc := application.NewSessionMessageService(db, platformSessionEventReader{handler: sv})
	msgRes, err := msgSvc.Read(ctx, application.SessionMessagesQuery{SessionID: sess.ID, LastN: 10})
	if err != nil {
		t.Fatalf("SessionMessageService.Read: %v", err)
	}
	if msgRes.Total != 6 {
		t.Fatalf("expected 6 messages across stitched segments, got %d", msgRes.Total)
	}

	// Switch 3 back to Claude Code (segment 4) with a real local JSONL file on disk.
	wm3, _ := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)
	_, _, err = db.CommitHarnessSwitch(ctx, database.HarnessSwitchCommitParams{
		SessionID:  sess.ID,
		SwitchedAt: t0.Add(9 * time.Minute),
		ClosingSegment: database.SessionSegment{
			Backend: "codex", Harness: "codex/app-server", ProviderSessionID: "codex-seg-3",
			Model: "gpt-5.3-codex", CodexRowIDEnd: wm3,
			TranscriptSnapshotJSON: mustSnapshot(t, seg3Raw),
		},
		OpeningSegment: database.SessionSegment{
			Backend: "claude_code", Harness: "claude_code", ProviderSessionID: "claude-seg-4",
			Model: "claude-opus-4-6", Effort: "high", SwitchReason: "back to claude", SwitchedBy: "user",
			HandoffChars: 1200, HandoffMessages: 6, CodexRowIDStart: wm3,
		},
		SessionUpdate: database.SessionHarnessSwitchUpdate{
			Backend: "claude_code", Harness: "claude_code", ProviderSessionID: "claude-seg-4",
			Model: "claude-opus-4-6", RequestedModel: "opus", Effort: "high", Status: "running",
		},
	})
	if err != nil {
		t.Fatalf("CommitHarnessSwitch 3: %v", err)
	}
	// Write Claude JSONL for segment 4 under $HOME/.claude/projects/... (redirect HOME to temp dir).
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	jsonlPath := jsonlview.ResolveJSONLPath(workDir, "claude-seg-4")
	if err := os.MkdirAll(filepath.Dir(jsonlPath), 0o755); err != nil {
		t.Fatalf("mkdir jsonl dir: %v", err)
	}
	line := `{"type":"assistant","uuid":"44444444-0000-0000-0000-000000000001","timestamp":"2026-12-30T10:10:00Z","message":{"role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"SEG4_CLAUDE_BACK"}]}}` + "\n"
	if err := os.WriteFile(jsonlPath, []byte(line), 0o600); err != nil {
		t.Fatalf("write jsonl: %v", err)
	}

	full4, reason4, err := sv.ReadSessionTranscript(ctx, sess.ID)
	if err != nil || reason4 != "" {
		t.Fatalf("ReadSessionTranscript seg4: reason=%q err=%v", reason4, err)
	}
	if len(full4) != 10 {
		t.Fatalf("expected 10 stitched events across 4 segments (2+1+2+1+2+1+1), got %d", len(full4))
	}
	if full4[9].Message == nil || full4[9].Message.ContentBlocks[0].Text != "SEG4_CLAUDE_BACK" {
		t.Fatalf("expected seg4 Claude message last, got %+v", full4[9])
	}
}

func TestGetActiveSessionDetailsIsolatesCodexRuntimeFromAntigravityProject(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "active.db")
	db, err := database.New(dbPath)
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	proj := &database.Project{
		Name: "agy-proj", Path: t.TempDir(), Type: "local",
		Backend: "antigravity", BackendConfig: `{"runtime":"acp","model":"gemini-4-neon"}`,
	}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess := &database.Session{
		ID: "sess-codex-on-agy", ProjectID: proj.ID, Status: "running",
		Backend: "codex", Harness: "codex/app-server", Model: "gpt-5.3-codex",
		StartTime: time.Now(),
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	api := &API{db: db}
	rec := httptest.NewRecorder()
	api.GetActiveSessionDetails(rec, httptest.NewRequest(http.MethodGet, "/api/sessions/active-details", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var details []ActiveSessionDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &details); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(details) != 1 {
		t.Fatalf("expected 1 active session, got %d", len(details))
	}
	if details[0].CodexRuntime != "app-server" {
		t.Fatalf("expected codex_runtime app-server (not leaked acp), got %q", details[0].CodexRuntime)
	}
}

func TestRecordSessionHarnessSwitchWritesOutboxAndTaskHistory(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "effects.db")
	db, err := database.New(dbPath)
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	proj := &database.Project{Name: "demo", Path: t.TempDir(), Type: "local", Backend: "claude_code"}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	task := &database.ProjectTask{ProjectID: proj.ID, Title: "Switch harness", Status: "in_progress", Priority: "high"}
	if err := db.CreateTask(ctx, task); err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	effects := &platformEffects{db: db}
	effects.RecordSessionHarnessSwitch(ctx, application.SessionHarnessSwitchRecord{
		SessionID:       "sess-fx-1",
		ProjectID:       proj.ID,
		TaskID:          task.ID,
		FromSeq:         1,
		FromBackend:     "claude_code",
		FromModel:       "opus",
		ToSeq:           2,
		ToBackend:       "antigravity",
		ToModel:         "gemini-4-neon",
		Reason:          "quota exhausted",
		HandoffChars:    1024,
		HandoffMessages: 5,
		Actor:           application.Actor{Type: "user", ID: "dev"},
	})

	var payload string
	if err := db.GetContext(ctx, &payload,
		`SELECT payload_json FROM event_outbox WHERE event_type = 'platform.session.harness_switched' AND aggregate_id = 'sess-fx-1'`); err != nil {
		t.Fatalf("missing platform.session.harness_switched outbox row: %v", err)
	}
	if !strings.Contains(payload, `"to_backend":"antigravity"`) {
		t.Fatalf("unexpected outbox payload: %s", payload)
	}

	hist, err := db.ListTaskHistory(ctx, task.ID, 10)
	if err != nil || len(hist) != 1 || hist[0].EventType != "session_harness_switched" {
		t.Fatalf("expected session_harness_switched task history, got %+v err=%v", hist, err)
	}
}

func TestMCPSwitchSessionHarnessToolCallsSwitchEndpoint(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"session":{"id":"sess-mcp-1","backend":"antigravity"}}`))
	}))
	defer srv.Close()

	client := mcp.NewAPIClient(srv.URL)
	out, err := mcp.ExecuteTool(client, "openpoet_switch_session_harness",
		json.RawMessage(`{"backend":"antigravity","model":"gemini-4-neon","reason":"quota"}`),
		"sess-mcp-1", "")
	if err != nil {
		t.Fatalf("ExecuteTool: %v", err)
	}
	if gotPath != "/api/sessions/sess-mcp-1/switch-harness" {
		t.Fatalf("unexpected path: %q", gotPath)
	}
	if gotBody["backend"] != "antigravity" || gotBody["model"] != "gemini-4-neon" {
		t.Fatalf("unexpected request body: %+v", gotBody)
	}
	if !strings.Contains(out, `"antigravity"`) {
		t.Fatalf("unexpected tool output: %s", out)
	}

	// Item 14: MCP must refuse opencode, copilot, and acp with a clear reason without hitting the endpoint.
	for _, disabled := range []string{"opencode", "copilot", "acp"} {
		gotPath = ""
		_, err := mcp.ExecuteTool(client, "openpoet_switch_session_harness",
			json.RawMessage(`{"backend":"`+disabled+`"}`),
			"sess-mcp-1", "")
		if err == nil || !strings.Contains(err.Error(), "disabled in this version") {
			t.Fatalf("expected disabled error for MCP target %q, got %v", disabled, err)
		}
		if gotPath != "" {
			t.Fatalf("disabled MCP target %q should fail before calling server", disabled)
		}
	}
}

type httpBusySwitchMgr struct {
	busy bool
}

func (m *httpBusySwitchMgr) StartSession(_ context.Context, _ *database.Project, _ map[string]string) (*database.Session, error) {
	return nil, nil
}
func (m *httpBusySwitchMgr) StartRemoteSession(_ context.Context, _ *database.Project, _ map[string]string, _ func(string, string) (string, error)) (*database.Session, error) {
	return nil, nil
}
func (m *httpBusySwitchMgr) ReopenSession(_ context.Context, _ *database.Session, _ *database.Project, _ map[string]string, _ func(string, string) (string, error)) error {
	return nil
}
func (m *httpBusySwitchMgr) StopSession(_ context.Context, _ string) error { return nil }
func (m *httpBusySwitchMgr) IsSessionRunning(_ string) bool                { return true }
func (m *httpBusySwitchMgr) WriteToSession(_ string, _ []byte) error       { return nil }
func (m *httpBusySwitchMgr) GetSessionOutput(_ string) ([]byte, error)     { return nil, nil }
func (m *httpBusySwitchMgr) IsSessionBusy(_ string) bool                   { return m.busy }
func (m *httpBusySwitchMgr) CheckSwitchTarget(_ context.Context, _ *database.Project, _, _ string) (session.SwitchTargetSettings, error) {
	return session.SwitchTargetSettings{}, nil
}
func (m *httpBusySwitchMgr) InterruptForSwitch(_ context.Context, _ string) error {
	m.busy = false
	return nil
}
func (m *httpBusySwitchMgr) AbandonSwitch(_ context.Context, _ string, cause error) error {
	return fmt.Errorf("%w: %w", session.ErrSwitchStoppedPrevious, cause)
}
func (m *httpBusySwitchMgr) SwitchSessionHarness(_ context.Context, req session.SwitchHarnessManagerRequest) (*session.SwitchHarnessManagerResult, error) {
	if m.busy {
		return nil, session.ErrSessionBusy
	}
	return nil, context.DeadlineExceeded
}

func TestSwitchSessionHarnessHTTPEndpointBusy409AndSegmentsList(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "http.db")
	db, err := database.New(dbPath)
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	proj := &database.Project{Name: "demo", Path: t.TempDir(), Type: "local", Backend: "claude_code"}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess := &database.Session{
		ID: "sess-http-1", ProjectID: proj.ID, Status: "running",
		Backend: "claude_code", Harness: "claude_code", Model: "opus", StartTime: time.Now(),
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	busyMgr := &httpBusySwitchMgr{busy: true}
	sessSvc := application.NewSessionService(db, busyMgr, nil, nil, nil, nil, nil, nil)
	sessSvc.SetHarnessSwitchSupport(busyMgr, db, nil)
	api := &API{
		db:                   db,
		platformCapabilities: &automation.PlatformCapabilityRegistry{},
		platformServices: &PlatformApplicationServices{
			Execution: automation.ExecutionPlatformServices{
				Sessions: sessSvc,
			},
		},
	}
	router := chi.NewRouter()
	router.Get("/api/sessions/{id}/segments", api.ListSessionSegments)
	router.Post("/api/sessions/{id}/switch-harness", api.SwitchSessionHarness)

	// 1. GET /segments
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sessions/sess-http-1/segments", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /segments status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		SessionID    string `json:"session_id"`
		SegmentCount int    `json:"segment_count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal /segments: %v", err)
	}
	if resp.SessionID != "sess-http-1" || resp.SegmentCount != 1 {
		t.Fatalf("unexpected /segments response: %+v", resp)
	}

	// 2. POST /switch-harness while busy -> HTTP 409 Conflict
	busyRec := httptest.NewRecorder()
	body := bytes.NewBufferString(`{"backend":"antigravity","model":"gemini-4-neon","effort":"high"}`)
	router.ServeHTTP(busyRec, httptest.NewRequest(http.MethodPost, "/api/sessions/sess-http-1/switch-harness", body))
	if busyRec.Code != http.StatusConflict {
		t.Fatalf("expected HTTP 409 Conflict when busy, got %d body=%s", busyRec.Code, busyRec.Body.String())
	}
	if !strings.Contains(busyRec.Body.String(), "session_busy") {
		t.Fatalf("expected session_busy code in 409 response, got %s", busyRec.Body.String())
	}
}

func TestGetSessionEventsDoesNotOverwriteNewSegmentModelFromFrozenSegment(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "model-leak.db"))
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	proj := &database.Project{Name: "demo", Path: t.TempDir(), Type: "local", Backend: "claude_code"}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess := &database.Session{
		ID: "sess-model-1", ProjectID: proj.ID, Status: "running",
		Backend: "claude_code", Harness: "claude_code", Model: "claude-opus-4-6",
		StartTime: time.Now(),
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Segment 1 (Claude opus) frozen with an assistant event carrying model "claude-opus-4-6".
	oldSnap := mustSnapshot(t, []*jsonlview.SessionEvent{
		{
			Type:      "assistant",
			UUID:      "old-a1",
			Timestamp: time.Now().Add(-time.Minute),
			SessionID: sess.ID,
			Message: &jsonlview.EventMessage{
				Role:          "assistant",
				Model:         "claude-opus-4-6",
				ContentBlocks: []jsonlview.ContentBlock{{Type: "text", Text: "Old Claude answer"}},
			},
		},
	})
	if _, _, err := db.CommitHarnessSwitch(ctx, database.HarnessSwitchCommitParams{
		SessionID: sess.ID,
		ClosingSegment: database.SessionSegment{
			Backend: "claude_code", Harness: "claude_code", Model: "claude-opus-4-6",
			TranscriptSnapshotJSON: oldSnap,
		},
		OpeningSegment: database.SessionSegment{
			Backend: "antigravity", Harness: "antigravity", Model: "gemini-4-neon",
			ProviderSessionID: "agy-new-1",
		},
		SessionUpdate: database.SessionHarnessSwitchUpdate{
			Backend: "antigravity", Harness: "antigravity", Model: "gemini-4-neon",
			RequestedModel: "gemini-4-neon", ProviderSessionID: "agy-new-1", Status: "running",
		},
	}); err != nil {
		t.Fatalf("CommitHarnessSwitch: %v", err)
	}

	var recordedModels []string
	sv := NewStructuredViewHandler(db, nil, nil)
	sv.SetEffectiveModelRecorder(func(_ context.Context, _ string, model string) error {
		recordedModels = append(recordedModels, model)
		return nil
	})

	router := chi.NewRouter()
	router.Get("/api/sessions/{id}/events", sv.GetSessionEvents)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sessions/sess-model-1/events", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /events status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(recordedModels) != 0 {
		t.Fatalf("opening timeline on switched session overwrote new model with old segment model: %v", recordedModels)
	}
}

func TestCodexTranscriptUniqueUUIDsAcrossSegmentsAndPreservesCommandsReasoningErrors(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "codex-rich.db"))
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	proj := &database.Project{Name: "demo", Path: t.TempDir(), Type: "local", Backend: "antigravity"}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess := &database.Session{
		ID: "sess-agy-roundtrip", ProjectID: proj.ID, Status: "running",
		Backend: "antigravity", Harness: "antigravity", Model: "gemini-4-neon",
		StartTime: time.Now(),
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	now := time.Now().Add(-5 * time.Minute)
	// Segment 1 (Antigravity): user, reasoning, command with output, error, assistant — EventID 1..5
	seg1Rows := []database.CodexTranscriptEvent{
		{SessionID: sess.ID, EventID: 1, Kind: "user", Text: "Run unit tests", CreatedAt: now},
		{SessionID: sess.ID, EventID: 2, Kind: "reasoning", Text: "Inspecting test failures first", CreatedAt: now.Add(time.Second)},
		{SessionID: sess.ID, EventID: 3, Kind: "command", Command: "go test ./...", Text: "FAIL TestFoo\nEXACT_CMD_TAIL_MARKER\n", Status: "failed", CreatedAt: now.Add(2 * time.Second)},
		{SessionID: sess.ID, EventID: 4, Kind: "error", Title: "Antigravity error", Text: "Transient network hiccup", Status: "failed", CreatedAt: now.Add(3 * time.Second)},
		{SessionID: sess.ID, EventID: 5, Kind: "assistant", Text: "Found failing TestFoo.", CreatedAt: now.Add(4 * time.Second)},
	}
	for i := range seg1Rows {
		if err := db.InsertCodexTranscriptEvent(ctx, &seg1Rows[i]); err != nil {
			t.Fatalf("insert seg1 row %d: %v", i, err)
		}
	}
	wm1, _ := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)

	sv := NewStructuredViewHandler(db, nil, nil)
	seg1Events, _, err := sv.ReadCurrentSegmentEvents(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ReadCurrentSegmentEvents seg1: %v", err)
	}
	// Verify command, reasoning, and error are preserved in segment 1 events.
	var hasThinking, hasCommandTool, hasCommandOutput, hasErrorNotice bool
	for _, ev := range seg1Events {
		if ev.Type == "notice" && ev.Level == "error" && strings.Contains(ev.Text, "Transient network hiccup") {
			hasErrorNotice = true
		}
		if ev.Message != nil {
			for _, blk := range ev.Message.ContentBlocks {
				if blk.Type == "thinking" && strings.Contains(blk.Text, "Inspecting test failures") {
					hasThinking = true
				}
				if blk.Type == "tool_use" && blk.ToolName == "Bash" {
					hasCommandTool = true
				}
				if blk.Type == "tool_result" && strings.Contains(blk.Content, "EXACT_CMD_TAIL_MARKER") && blk.IsError {
					hasCommandOutput = true
				}
			}
		}
	}
	if !hasThinking || !hasCommandTool || !hasCommandOutput || !hasErrorNotice {
		t.Fatalf("missing rich Antigravity events in snapshot: thinking=%v cmdTool=%v cmdOut=%v errNotice=%v",
			hasThinking, hasCommandTool, hasCommandOutput, hasErrorNotice)
	}

	// Verify command tail enters the handoff prompt built from Antigravity events.
	handoff := application.BuildSessionHandoff(application.HandoffBuildInput{
		Session:       sess,
		Events:        seg1Events,
		FromBackend:   "antigravity",
		TargetBackend: "claude_code",
	})
	if !strings.Contains(handoff.Prompt, "EXACT_CMD_TAIL_MARKER") {
		t.Fatalf("expected Antigravity command tail in handoff prompt:\n%s", handoff.Prompt)
	}

	// Switch Antigravity (seg 1) -> Claude (seg 2) -> Antigravity (seg 3).
	snap1 := mustSnapshot(t, seg1Events)
	if _, _, err := db.CommitHarnessSwitch(ctx, database.HarnessSwitchCommitParams{
		SessionID: sess.ID,
		ClosingSegment: database.SessionSegment{
			Backend: "antigravity", Harness: "antigravity", CodexRowIDEnd: wm1, TranscriptSnapshotJSON: snap1,
		},
		OpeningSegment: database.SessionSegment{
			Backend: "claude_code", Harness: "claude_code", ProviderSessionID: "claude-mid", CodexRowIDStart: wm1,
		},
		SessionUpdate: database.SessionHarnessSwitchUpdate{
			Backend: "claude_code", Harness: "claude_code", ProviderSessionID: "claude-mid", Status: "running",
		},
	}); err != nil {
		t.Fatalf("commit seg1->seg2: %v", err)
	}
	if _, _, err := db.CommitHarnessSwitch(ctx, database.HarnessSwitchCommitParams{
		SessionID: sess.ID,
		ClosingSegment: database.SessionSegment{
			Backend: "claude_code", Harness: "claude_code", CodexRowIDEnd: wm1, TranscriptSnapshotJSON: "[]",
		},
		OpeningSegment: database.SessionSegment{
			Backend: "antigravity", Harness: "antigravity", ProviderSessionID: "agy-seg3", CodexRowIDStart: wm1,
		},
		SessionUpdate: database.SessionHarnessSwitchUpdate{
			Backend: "antigravity", Harness: "antigravity", ProviderSessionID: "agy-seg3", Status: "running",
		},
	}); err != nil {
		t.Fatalf("commit seg2->seg3: %v", err)
	}

	// Segment 3 (Antigravity) restarts EventID numbering at 1!
	seg3Rows := []database.CodexTranscriptEvent{
		{SessionID: sess.ID, EventID: 1, Kind: "user", Text: "Verify after Claude fix", CreatedAt: now.Add(5 * time.Minute)},
		{SessionID: sess.ID, EventID: 2, Kind: "assistant", Text: "All tests pass now.", CreatedAt: now.Add(6 * time.Minute)},
	}
	for i := range seg3Rows {
		if err := db.InsertCodexTranscriptEvent(ctx, &seg3Rows[i]); err != nil {
			t.Fatalf("insert seg3 row %d: %v", i, err)
		}
	}

	stitched, _, err := sv.ReadSessionTranscript(ctx, sess.ID)
	if err != nil {
		t.Fatalf("ReadSessionTranscript: %v", err)
	}
	seenUUIDs := make(map[string]bool)
	for _, ev := range stitched {
		if ev.UUID == "" {
			continue
		}
		if seenUUIDs[ev.UUID] {
			t.Fatalf("duplicate UUID %q found across Antigravity->Claude->Antigravity segments!", ev.UUID)
		}
		seenUUIDs[ev.UUID] = true
	}
}

func TestUserPromptSubmitHookMarksSegmentHandoffDelivered(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "hook-handoff.db"))
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	proj := &database.Project{Name: "demo", Path: t.TempDir(), Type: "local", Backend: "claude_code"}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess := &database.Session{
		ID: "sess-hook-deliver", ProjectID: proj.ID, Status: "running",
		Backend: "antigravity", Harness: "antigravity", StartTime: time.Now(),
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, _, err := db.CommitHarnessSwitch(ctx, database.HarnessSwitchCommitParams{
		SessionID:      sess.ID,
		ClosingSegment: database.SessionSegment{Backend: "antigravity", Harness: "antigravity", TranscriptSnapshotJSON: "[]"},
		OpeningSegment: database.SessionSegment{
			Backend:       "claude_code",
			Harness:       "claude_code",
			HandoffPrompt: "# OpenPoet Harness Handoff Context\nPENDING_UNTIL_HOOK",
			HandoffStatus: "pending",
		},
		SessionUpdate: database.SessionHarnessSwitchUpdate{
			Backend: "claude_code", Harness: "claude_code", Status: "running",
		},
	}); err != nil {
		t.Fatalf("CommitHarnessSwitch: %v", err)
	}

	hub := websocket.NewHub()
	go hub.Run()
	hh := NewHookHandler(hub, nil, nil)
	hh.OnHandoffDelivered = func(sessionID string) {
		_ = db.MarkActiveSegmentHandoffDelivered(context.Background(), sessionID)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/hooks/event", strings.NewReader(
		`{"hook_event_name":"UserPromptSubmit","prompt":"Continue work"}`))
	req.Header.Set("X-Session-ID", sess.ID)
	rr := httptest.NewRecorder()
	hh.HandleEvent(rr, req)
	if rr.Code != http.StatusOK && rr.Code != http.StatusNoContent {
		t.Fatalf("HandleEvent status=%d body=%s", rr.Code, rr.Body.String())
	}

	seg, err := db.GetActiveSessionSegment(ctx, sess.ID)
	if err != nil || seg == nil || seg.HandoffStatus != "delivered" {
		t.Fatalf("expected UserPromptSubmit hook to mark handoff_status=delivered, got %+v err=%v", seg, err)
	}
}

func TestHandleSessionSourceChangeMultiSegmentUsesStitchedReload(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "source-change.db"))
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	workDir := t.TempDir()
	proj := &database.Project{Name: "demo", Path: workDir, Type: "local", Backend: "claude_code"}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess := &database.Session{
		ID: "sess-claude-src", ProjectID: proj.ID, Status: "running",
		Backend: "claude_code", Harness: "claude_code", ProviderSessionID: "claude-seg-1",
		WorkDir: workDir, StartTime: time.Now(),
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, _, err := db.CommitHarnessSwitch(ctx, database.HarnessSwitchCommitParams{
		SessionID: sess.ID,
		ClosingSegment: database.SessionSegment{
			Backend: "claude_code", Harness: "claude_code", ProviderSessionID: "claude-seg-1",
			TranscriptSnapshotJSON: `[{"type":"user","uuid":"u1","message":{"role":"user","content_blocks":[{"type":"text","text":"prior turn"}]}}]`,
		},
		OpeningSegment: database.SessionSegment{
			Backend: "claude_code", Harness: "claude_code", ProviderSessionID: "claude-seg-2",
		},
		SessionUpdate: database.SessionHarnessSwitchUpdate{
			Backend: "claude_code", Harness: "claude_code", ProviderSessionID: "claude-seg-2", Status: "running",
		},
	}); err != nil {
		t.Fatalf("CommitHarnessSwitch: %v", err)
	}

	hub := websocket.NewHub()
	go hub.Run()
	defer hub.Stop()

	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, aerr := coderws.Accept(w, r, nil)
		if aerr != nil {
			return
		}
		client := websocket.NewClient(hub, conn)
		hub.Register(client)
		client.Subscribe("session:" + sess.ID)
		client.WritePump(r.Context())
	}))
	defer wsSrv.Close()

	dialCtx, cancelDial := context.WithTimeout(ctx, 2*time.Second)
	defer cancelDial()
	wsConn, _, err := coderws.Dial(dialCtx, "ws"+strings.TrimPrefix(wsSrv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("coderws.Dial: %v", err)
	}
	defer wsConn.CloseNow()
	time.Sleep(30 * time.Millisecond)

	sv := NewStructuredViewHandler(db, hub, nil)
	// Pretend a file watcher was already active on segment 1.
	watcherStopped := false
	sv.registerWatcher(sess.ID, &watcherEntry{stopFunc: func() { watcherStopped = true }})

	sv.HandleSessionSourceChange(sess.ID, "claude-seg-2")
	if !watcherStopped {
		t.Fatalf("expected existing watcher stopped on source change")
	}

	readCtx, cancelRead := context.WithTimeout(ctx, 2*time.Second)
	defer cancelRead()
	_, raw, err := wsConn.Read(readCtx)
	if err != nil {
		t.Fatalf("wsConn.Read: %v", err)
	}
	var msg struct {
		Type string         `json:"type"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		t.Fatalf("unmarshal ws msg: %v", err)
	}
	if msg.Type != string(websocket.MsgTypeStructuredViewSourceChanged) {
		t.Fatalf("unexpected ws msg type: %q", msg.Type)
	}
	if replaying, _ := msg.Data["replaying"].(bool); replaying {
		t.Fatalf("multi-segment source change must send replaying=false so frontend reloads stitched /events (got %+v)", msg.Data)
	}
}

func mustSnapshot(t *testing.T, events []*jsonlview.SessionEvent) string {
	t.Helper()
	raw, err := application.BuildSegmentSnapshotJSON(events)
	if err != nil {
		t.Fatalf("BuildSegmentSnapshotJSON: %v", err)
	}
	return raw
}
