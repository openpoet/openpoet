package session

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"openpoet/internal/acp"
	"openpoet/internal/database"
	"openpoet/internal/websocket"
)

type fakeSwitchRunner struct {
	mu           sync.Mutex
	startErr     error
	exitEarly    bool
	exitEarlyErr error
	busy         bool
	providerID   string
	staging      bool
	committed    bool
	stopped      bool
	written      []string
	done         chan struct{}
	closedOnce   sync.Once
}

func newFakeSwitchRunner(providerID string, staging bool) *fakeSwitchRunner {
	return &fakeSwitchRunner{
		providerID: providerID,
		staging:    staging,
		done:       make(chan struct{}),
	}
}

func (f *fakeSwitchRunner) Start(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.startErr != nil {
		return f.startErr
	}
	if f.exitEarly {
		f.closedOnce.Do(func() { close(f.done) })
	}
	return nil
}

func (f *fakeSwitchRunner) Stop() error {
	f.mu.Lock()
	f.stopped = true
	f.mu.Unlock()
	f.closedOnce.Do(func() { close(f.done) })
	return nil
}

func (f *fakeSwitchRunner) Write(data []byte) (int, error) {
	f.mu.Lock()
	f.written = append(f.written, string(data))
	f.mu.Unlock()
	return len(data), nil
}

func (f *fakeSwitchRunner) Resize(rows, cols uint16) error { return nil }
func (f *fakeSwitchRunner) Wait() error {
	<-f.done
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exitEarlyErr
}
func (f *fakeSwitchRunner) PID() int              { return 4242 }
func (f *fakeSwitchRunner) Done() <-chan struct{} { return f.done }
func (f *fakeSwitchRunner) IsTurnActive() bool    { f.mu.Lock(); defer f.mu.Unlock(); return f.busy }
func (f *fakeSwitchRunner) ProviderSessionID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.providerID
}
func (f *fakeSwitchRunner) CommitStaging() {
	f.mu.Lock()
	f.staging = false
	f.committed = true
	f.mu.Unlock()
}

func openSwitchTestManager(t *testing.T) (*Manager, *database.DB, *database.Project, *database.Session) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "switch.db")
	db, err := database.New(dbPath)
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	hub := websocket.NewHub()
	mgr := NewManager(db, hub, "127.0.0.1:0")
	mgr.switchEarlyHealthWait = -1 // deterministic in fake-runner tests

	ctx := context.Background()
	workDir := t.TempDir()
	proj := &database.Project{
		Name:          "demo",
		Path:          workDir,
		Type:          "local",
		Backend:       "claude_code",
		BackendConfig: `{"model":"opus","reasoning_effort":"high"}`,
	}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	origStart := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	sess := &database.Session{
		ID:                "sess-switch-test-1",
		ProjectID:         proj.ID,
		Name:              "Main feature session",
		Status:            "running",
		Backend:           "claude_code",
		Harness:           "claude_code",
		ProviderSessionID: "claude-orig-uuid",
		Model:             "claude-opus-4-6",
		RequestedModel:    "opus",
		Effort:            "high",
		EffectiveEffort:   "high",
		ModelSource:       "request",
		EffortSource:      "request",
		WorkDir:           workDir,
		StartTime:         origStart,
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := db.UpdateSessionProviderSessionID(ctx, sess.ID, sess.ProviderSessionID); err != nil {
		t.Fatalf("UpdateSessionProviderSessionID: %v", err)
	}
	if err := db.UpdateSessionPlan(ctx, sess.ID, "# Plan\nKeep identity"); err != nil {
		t.Fatalf("UpdateSessionPlan: %v", err)
	}
	if err := db.UpdateSessionTokenHashes(ctx, sess.ID, "orig-mcp-hash", "orig-hook-hash"); err != nil {
		t.Fatalf("UpdateSessionTokenHashes: %v", err)
	}
	return mgr, db, proj, sess
}

func TestProjectForReopenSanitizesForeignBackendConfig(t *testing.T) {
	agyProj := &database.Project{
		Backend:       "antigravity",
		BackendConfig: `{"runtime":"acp","model":"gemini-4-neon"}`,
	}
	codexSess := &database.Session{
		Backend: "codex",
		Harness: "codex/app-server",
	}
	got := ProjectForReopen(agyProj, codexSess)
	if got.Backend != "codex" {
		t.Fatalf("expected backend codex, got %q", got.Backend)
	}
	if !useCodexAppServer(got.Backend, got.BackendConfig) {
		t.Fatalf("expected codex app-server runtime without leaked acp config, got %q", got.BackendConfig)
	}

	claudeSess := &database.Session{Backend: "claude_code", Harness: "claude_code"}
	gotClaude := ProjectForReopen(agyProj, claudeSess)
	if gotClaude.BackendConfig != "" {
		t.Fatalf("expected cleared foreign BackendConfig for claude_code, got %q", gotClaude.BackendConfig)
	}
}

func TestClaudeBuildCLIArgsFreshProviderIDAndPromptFile(t *testing.T) {
	b := &ClaudeCodeBackend{}
	args := b.BuildCLIArgs(&SessionConfig{
		SessionID:          "sess-1",
		ProviderSessionID:  "claude-seg-4-uuid",
		IsReopen:           false,
		AppendSystemPrompt: "# OpenPoet Harness Handoff Context\nhello",
	})
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--session-id claude-seg-4-uuid") {
		t.Fatalf("expected fresh --session-id to use ProviderSessionID, got %v", args)
	}
	rewritten, spPath, err := writeLocalAppendSystemPromptFile(args)
	if err != nil {
		t.Fatalf("writeLocalAppendSystemPromptFile: %v", err)
	}
	defer os.Remove(spPath)
	if spPath == "" {
		t.Fatalf("expected handoff prompt to be moved to 0600 file")
	}
	if !strings.Contains(strings.Join(rewritten, " "), "--append-system-prompt-file "+spPath) {
		t.Fatalf("expected rewritten --append-system-prompt-file, got %v", rewritten)
	}
	info, err := os.Stat(spPath)
	if err != nil {
		t.Fatalf("stat prompt file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 mode, got %o", info.Mode().Perm())
	}
}

func TestSwitchSessionHarnessBidirectionalRoundTripClaudeAgyCodexClaude(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()

	// Seed live Claude runner.
	claudeRunner1 := newFakeSwitchRunner("claude-orig-uuid", false)
	_, cancel1 := context.WithCancel(context.Background())
	mgr.mu.Lock()
	mgr.sessions[sess.ID] = &runningSession{
		session:      sess,
		runner:       claudeRunner1,
		cancel:       cancel1,
		outputBuffer: NewOutputBuffer(4096),
	}
	mgr.mu.Unlock()

	var capturedConfigs []*SessionConfig
	var spawned []*fakeSwitchRunner
	mgr.switchRunnerFactory = func(p *database.Project, b BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		cp := *cfg
		capturedConfigs = append(capturedConfigs, &cp)
		nativeID := cfg.ProviderSessionID
		if nativeID == "" {
			nativeID = string(b.Type()) + "-native-" + strings.TrimPrefix(p.Backend, "")
		}
		r := newFakeSwitchRunner(nativeID, cfg.Staging)
		spawned = append(spawned, r)
		return r, nil
	}

	// 1. Claude -> Antigravity
	res1, err := mgr.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
		Session:              sess,
		Project:              proj,
		TargetBackend:        "antigravity",
		TargetModel:          "gemini-4-neon",
		TargetEffort:         "high",
		HandoffPrompt:        "# OpenPoet Harness Handoff Context\nfrom claude",
		HandoffChars:         45,
		HandoffMessages:      2,
		Reason:               "claude quota exhausted",
		SwitchedBy:           "user",
		OutgoingSnapshotJSON: `[{"type":"user"}]`,
	})
	if err != nil {
		t.Fatalf("Claude -> Antigravity failed: %v", err)
	}
	if res1.OpenedSegment.Seq != 2 || res1.Session.Backend != "antigravity" || !spawned[0].committed {
		t.Fatalf("unexpected switch 1 result: seg=%+v sess=%+v committed=%v", res1.OpenedSegment, res1.Session, spawned[0].committed)
	}

	// Wait briefly for async stop of outgoing runner.
	select {
	case <-claudeRunner1.Done():
	case <-time.After(2 * time.Second):
		t.Fatalf("expected outgoing Claude runner to be stopped after switch")
	}

	// Simulate Antigravity persisting transcript rows, then record watermark before switching to Codex.
	_ = db.InsertCodexTranscriptEvent(ctx, &database.CodexTranscriptEvent{SessionID: sess.ID, EventID: 1, Kind: "assistant", Text: "agy seg2"})
	wm2, _ := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)

	// 2. Antigravity -> Codex
	res2, err := mgr.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
		Session:              res1.Session,
		Project:              proj,
		TargetBackend:        "codex",
		TargetModel:          "gpt-5.3-codex",
		TargetEffort:         "medium",
		HandoffPrompt:        "# OpenPoet Harness Handoff Context\nfrom agy",
		HandoffChars:         42,
		HandoffMessages:      4,
		Reason:               "switch to codex",
		SwitchedBy:           "automation",
		OutgoingSnapshotJSON: `[{"type":"assistant"}]`,
		CodexRowIDWatermark:  wm2,
	})
	if err != nil {
		t.Fatalf("Antigravity -> Codex failed: %v", err)
	}
	if res2.OpenedSegment.Seq != 3 || res2.Session.Harness != "codex/app-server" || capturedConfigs[1].TranscriptAfterRowID != wm2 {
		t.Fatalf("unexpected switch 2 result: seg=%+v harness=%q wm=%d", res2.OpenedSegment, res2.Session.Harness, capturedConfigs[1].TranscriptAfterRowID)
	}

	// 3. Codex -> Claude (round-trip back to Claude with brand-new UUID)
	_ = db.InsertCodexTranscriptEvent(ctx, &database.CodexTranscriptEvent{SessionID: sess.ID, EventID: 1, Kind: "assistant", Text: "codex seg3"})
	wm3, _ := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)

	res3, err := mgr.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
		Session:              res2.Session,
		Project:              proj,
		TargetBackend:        "claude_code",
		TargetModel:          "opus",
		TargetEffort:         "high",
		HandoffPrompt:        "# OpenPoet Harness Handoff Context\nfrom codex",
		HandoffChars:         44,
		HandoffMessages:      6,
		Reason:               "return to claude",
		SwitchedBy:           "user",
		OutgoingSnapshotJSON: `[{"type":"assistant"}]`,
		CodexRowIDWatermark:  wm3,
	})
	if err != nil {
		t.Fatalf("Codex -> Claude failed: %v", err)
	}
	if res3.OpenedSegment.Seq != 4 || res3.Session.Backend != "claude_code" {
		t.Fatalf("unexpected switch 3 result: seg=%+v sess=%+v", res3.OpenedSegment, res3.Session)
	}
	if res3.Session.ProviderSessionID == "" || res3.Session.ProviderSessionID == "claude-orig-uuid" {
		t.Fatalf("round-trip to Claude must use a fresh UUID, got %q", res3.Session.ProviderSessionID)
	}

	// Verify session identity preserved in DB.
	persisted, err := db.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}
	if !persisted.StartTime.UTC().Equal(sess.StartTime.UTC()) || persisted.PlanContent != "# Plan\nKeep identity" {
		t.Fatalf("session identity mutated: start=%v plan=%q", persisted.StartTime, persisted.PlanContent)
	}
	segs, _ := db.ListSessionSegments(ctx, sess.ID)
	if len(segs) != 4 {
		t.Fatalf("expected 4 segments after A->B->C->A, got %d", len(segs))
	}
}

func TestSwitchSessionHarnessBusyGuardAndForceOverride(t *testing.T) {
	mgr, _, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()

	busyRunner := newFakeSwitchRunner("claude-orig-uuid", false)
	busyRunner.busy = true
	_, cancel := context.WithCancel(context.Background())
	mgr.mu.Lock()
	mgr.sessions[sess.ID] = &runningSession{
		session:      sess,
		runner:       busyRunner,
		cancel:       cancel,
		outputBuffer: NewOutputBuffer(4096),
	}
	mgr.mu.Unlock()

	mgr.switchRunnerFactory = func(p *database.Project, b BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		return newFakeSwitchRunner("agy-new", cfg.Staging), nil
	}

	// Without Force -> ErrSessionBusy and old runner remains untouched.
	_, err := mgr.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
		Session:       sess,
		Project:       proj,
		TargetBackend: "antigravity",
		TargetModel:   "gemini-4-neon",
		TargetEffort:  "high",
	})
	if !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("expected ErrSessionBusy, got %v", err)
	}
	if busyRunner.stopped {
		t.Fatalf("busy runner must not be stopped when switch is rejected")
	}

	// With Force -> succeeds.
	res, err := mgr.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
		Session:       sess,
		Project:       proj,
		TargetBackend: "antigravity",
		TargetModel:   "gemini-4-neon",
		TargetEffort:  "high",
		Force:         true,
	})
	if err != nil {
		t.Fatalf("forced switch failed: %v", err)
	}
	if res.Session.Backend != "antigravity" {
		t.Fatalf("expected antigravity after forced switch, got %q", res.Session.Backend)
	}
}

func TestSwitchSessionHarnessStartFailureLeavesOriginalSessionIntact(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()

	liveRunner := newFakeSwitchRunner("claude-orig-uuid", false)
	_, cancel := context.WithCancel(context.Background())
	mgr.mu.Lock()
	mgr.sessions[sess.ID] = &runningSession{
		session:      sess,
		runner:       liveRunner,
		cancel:       cancel,
		outputBuffer: NewOutputBuffer(4096),
	}
	mgr.mu.Unlock()

	mgr.switchRunnerFactory = func(p *database.Project, b BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		r := newFakeSwitchRunner("", cfg.Staging)
		r.startErr = errors.New("auth required: target harness not logged in")
		return r, nil
	}

	_, err := mgr.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
		Session:       sess,
		Project:       proj,
		TargetBackend: "antigravity",
		TargetModel:   "gemini-4-neon",
		TargetEffort:  "high",
	})
	if err == nil {
		t.Fatalf("expected switch to fail when target runner Start fails")
	}

	// Original runner must still be running and registered in Manager.
	if liveRunner.stopped {
		t.Fatalf("original runner was stopped despite staging failure")
	}
	if cur, ok := mgr.GetSession(sess.ID); !ok || cur.Backend != "claude_code" {
		t.Fatalf("expected original claude_code session still active in manager, got %+v ok=%v", cur, ok)
	}
	// DB row, token hashes, and segments must be completely untouched.
	dbSess, _ := db.GetSession(ctx, sess.ID)
	if dbSess.Backend != "claude_code" || dbSess.ProviderSessionID != "claude-orig-uuid" || dbSess.Status != "running" {
		t.Fatalf("DB session was mutated on failed switch: %+v", dbSess)
	}
	mcpHash, hookHash, _ := db.GetSessionTokenHashes(ctx, sess.ID)
	if mcpHash != "orig-mcp-hash" || hookHash != "orig-hook-hash" {
		t.Fatalf("session credentials were mutated on failed switch: mcp=%q hook=%q", mcpHash, hookHash)
	}
	segs, _ := db.ListSessionSegments(ctx, sess.ID)
	if len(segs) != 0 {
		t.Fatalf("no segments should be created on failed switch, got %d", len(segs))
	}
}

func TestAntigravityDurablePreambleAndSlashCommandHandling(t *testing.T) {
	if !isBareAgySlashCommand("/status") || !isBareAgySlashCommand("/compact") {
		t.Fatalf("expected /status and /compact to be detected as bare slash commands")
	}
	if isBareAgySlashCommand("/plan fix login") || isBareAgySlashCommand("please run /status") {
		t.Fatalf("non-bare input must not be classified as bare slash command")
	}
	neutral := neutralizeAgySlashCommands("History mentioned /plan and /logout on /home/dev/app.go")
	if !strings.Contains(neutral, "/\u2060plan") || !strings.Contains(neutral, "/\u2060logout") {
		t.Fatalf("expected slash commands neutralized, got %q", neutral)
	}
	if !strings.Contains(neutral, "/home/dev/app.go") {
		t.Fatalf("file path should remain untouched: %q", neutral)
	}

	// Verify finishPrompt restores pendingPreamble when a turn fails before any output.
	r := newAntigravityACPRunner(t.TempDir(), nil, nil, nil, &SessionConfig{SessionID: "s-agy"}, nil, nil)
	r.activeTurnID = "agy-turn-1"
	r.turnDone = make(chan struct{})
	r.inflight = 1
	r.inflightPreamble = "HANDOFF_BLOCK"
	r.inflightPreambleTurnID = "agy-turn-1"
	r.finishPrompt("agy-turn-1", acp.PromptResult{}, errors.New("429 rate limited"))
	if r.pendingPreamble != "HANDOFF_BLOCK" {
		t.Fatalf("expected pendingPreamble restored after pre-output error, got %q", r.pendingPreamble)
	}

	// Verify finishPrompt clears preamble once output was produced.
	r.activeTurnID = "agy-turn-2"
	r.turnDone = make(chan struct{})
	r.inflight = 1
	r.agentTail = "Started answering"
	r.inflightPreamble = "HANDOFF_BLOCK"
	r.inflightPreambleTurnID = "agy-turn-2"
	r.pendingPreamble = ""
	r.finishPrompt("agy-turn-2", acp.PromptResult{StopReason: "end_turn"}, nil)
	if r.pendingPreamble != "" {
		t.Fatalf("expected pendingPreamble consumed after successful turn, got %q", r.pendingPreamble)
	}
}

func TestTranscriptWatermarkPreventsCrossSegmentLeakageOnReopen(t *testing.T) {
	_, db, _, sess := openSwitchTestManager(t)
	ctx := context.Background()

	// Segment 1 rows (old)
	_ = db.InsertCodexTranscriptEvent(ctx, &database.CodexTranscriptEvent{SessionID: sess.ID, EventID: 1, Kind: "assistant", Text: "old seg1"})
	_ = db.InsertCodexTranscriptEvent(ctx, &database.CodexTranscriptEvent{SessionID: sess.ID, EventID: 2, Kind: "assistant", Text: "old seg1 b"})
	watermark, err := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)
	if err != nil || watermark <= 0 {
		t.Fatalf("GetMaxCodexTranscriptRowID: %d err=%v", watermark, err)
	}
	// Segment 3 rows (new, after switching away and back)
	_ = db.InsertCodexTranscriptEvent(ctx, &database.CodexTranscriptEvent{SessionID: sess.ID, EventID: 1, Kind: "assistant", Text: "fresh seg3"})

	codexRunner, err := newCodexRunner(t.TempDir(), nil, nil, &SessionConfig{
		SessionID:            sess.ID,
		TranscriptAfterRowID: watermark,
	}, db, nil, false)
	if err != nil {
		t.Fatalf("newCodexRunner: %v", err)
	}
	codexRunner.loadPersistedCodexTranscript(ctx)
	if len(codexRunner.transcript) != 1 || codexRunner.transcript[0].Text != "fresh seg3" {
		t.Fatalf("CodexRunner loaded stale rows across watermark: %+v", codexRunner.transcript)
	}

	agyRunner := newAntigravityACPRunner(t.TempDir(), nil, nil, nil, &SessionConfig{
		SessionID:            sess.ID,
		TranscriptAfterRowID: watermark,
	}, db, nil)
	agyRunner.loadPersistedTranscript(ctx)
	if len(agyRunner.transcript) != 1 || agyRunner.transcript[0].Text != "fresh seg3" {
		t.Fatalf("AntigravityACPRunner loaded stale rows across watermark: %+v", agyRunner.transcript)
	}
}
