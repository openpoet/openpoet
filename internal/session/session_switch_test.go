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
	startHook    func(context.Context) error
	startErr     error
	exitEarly    bool
	exitEarlyErr error
	busy         bool
	providerID   string
	staging      bool
	committed    bool
	stopped      bool
	written      []string
	resizes      []TermSize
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
	hook := f.startHook
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return err
		}
	}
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

func (f *fakeSwitchRunner) Resize(rows, cols uint16) error {
	f.mu.Lock()
	f.resizes = append(f.resizes, TermSize{Rows: rows, Cols: cols})
	f.mu.Unlock()
	return nil
}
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

	// Forced: the busy agent is stopped first, then the switch goes through.
	if err := mgr.InterruptForSwitch(ctx, sess.ID); err != nil {
		t.Fatalf("InterruptForSwitch: %v", err)
	}
	if !busyRunner.stopped {
		t.Fatalf("forced switch must stop the busy runner before anything else")
	}
	res, err := mgr.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
		Session:       sess,
		Project:       proj,
		TargetBackend: "antigravity",
		TargetModel:   "gemini-4-neon",
		TargetEffort:  "high",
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

func TestSwitchSessionHarnessBlocksInputAndPreservesTerminalSize(t *testing.T) {
	mgr, _, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()

	origRunner := newFakeSwitchRunner("claude-orig-uuid", false)
	_, origCancel := context.WithCancel(context.Background())
	mgr.mu.Lock()
	mgr.sessions[sess.ID] = &runningSession{
		session:       sess,
		runner:        origRunner,
		cancel:        origCancel,
		outputBuffer:  NewOutputBuffer(4096),
		monitoredDone: make(chan struct{}),
	}
	mgr.mu.Unlock()
	go mgr.monitorSession(sess.ID, mgr.sessions[sess.ID])

	// Item 11: Client reports a 42x140 terminal before switching.
	if err := mgr.RegisterClientSize(sess.ID, "client-wide-1", 42, 140); err != nil {
		t.Fatalf("RegisterClientSize: %v", err)
	}

	enteredStart := make(chan struct{})
	releaseStart := make(chan struct{})
	var createdRunner *fakeSwitchRunner
	mgr.switchRunnerFactory = func(p *database.Project, b BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		r := newFakeSwitchRunner("agy-new-1", cfg.Staging)
		r.startHook = func(context.Context) error {
			close(enteredStart)
			<-releaseStart
			return nil
		}
		createdRunner = r
		return r, nil
	}

	doneCh := make(chan error, 1)
	go func() {
		_, err := mgr.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
			Session:       sess,
			Project:       proj,
			TargetBackend: "antigravity",
			TargetModel:   "gemini-4-neon",
			TargetEffort:  "high",
		})
		doneCh <- err
	}()

	<-enteredStart
	// Item 3: Input arriving while switch is in flight MUST be rejected with ErrSessionSwitching.
	if err := mgr.WriteToSession(sess.ID, []byte("lost message\r")); !errors.Is(err, ErrSessionSwitching) {
		t.Fatalf("expected ErrSessionSwitching from WriteToSession during switch, got %v", err)
	}
	if err := mgr.SubmitLineToSession(sess.ID, "lost prompt", 0); !errors.Is(err, ErrSessionSwitching) {
		t.Fatalf("expected ErrSessionSwitching from SubmitLineToSession during switch, got %v", err)
	}
	close(releaseStart)

	if err := <-doneCh; err != nil {
		t.Fatalf("SwitchSessionHarness failed: %v", err)
	}
	// Item 11: Replacement runner must receive the active 42x140 terminal size instead of 80x24.
	createdRunner.mu.Lock()
	resizes := append([]TermSize(nil), createdRunner.resizes...)
	createdRunner.mu.Unlock()
	if len(resizes) == 0 || resizes[len(resizes)-1] != (TermSize{Rows: 42, Cols: 140}) {
		t.Fatalf("expected replacement runner resized to 42x140, got %+v", resizes)
	}
	// Once switch completes, writes are accepted again on the replacement runner.
	if err := mgr.WriteToSession(sess.ID, []byte("after switch\r")); err != nil {
		t.Fatalf("expected WriteToSession to succeed after switch, got %v", err)
	}
}

func TestSwitchSessionHarnessCoordinatesStopReopenAndOutgoingExit(t *testing.T) {
	// Case A: StopSession concurrent with SwitchSessionHarness waits on the same
	// lifecycle lock so the stopped session never reverts back to "running".
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()

	origRunner := newFakeSwitchRunner("claude-orig-uuid", false)
	_, origCancel := context.WithCancel(context.Background())
	rs := &runningSession{
		session:       sess,
		runner:        origRunner,
		cancel:        origCancel,
		outputBuffer:  NewOutputBuffer(4096),
		monitoredDone: make(chan struct{}),
	}
	mgr.mu.Lock()
	mgr.sessions[sess.ID] = rs
	mgr.mu.Unlock()
	go mgr.monitorSession(sess.ID, rs)

	enteredStart := make(chan struct{})
	releaseStart := make(chan struct{})
	mgr.switchRunnerFactory = func(p *database.Project, b BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		r := newFakeSwitchRunner("agy-new-1", cfg.Staging)
		r.startHook = func(context.Context) error {
			close(enteredStart)
			<-releaseStart
			return nil
		}
		return r, nil
	}

	switchDone := make(chan error, 1)
	go func() {
		_, err := mgr.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
			Session:       sess,
			Project:       proj,
			TargetBackend: "antigravity",
			TargetModel:   "gemini-4-neon",
			TargetEffort:  "high",
		})
		switchDone <- err
	}()
	<-enteredStart

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- mgr.StopSession(ctx, sess.ID)
	}()

	// StopSession must still be blocked on the lifecycle lock while switch is staging.
	select {
	case err := <-stopDone:
		t.Fatalf("StopSession returned before switch lock was released: %v", err)
	case <-time.After(60 * time.Millisecond):
	}

	close(releaseStart)
	if err := <-switchDone; err != nil {
		t.Fatalf("SwitchSessionHarness failed: %v", err)
	}
	if err := <-stopDone; err != nil {
		t.Fatalf("StopSession after switch failed: %v", err)
	}
	dbSess, _ := db.GetSession(ctx, sess.ID)
	if dbSess.Status != "stopped" {
		t.Fatalf("expected final DB status stopped after coordinated stop, got %q", dbSess.Status)
	}
	if mgr.IsSessionRunning(sess.ID) {
		t.Fatalf("expected no running session after coordinated stop")
	}

	// Case B: If the captured runner dies on its own during cross-backend staging,
	// SwitchSessionHarness refuses to swap and does not resurrect it to running.
	mgr2, db2, proj2, sess2 := openSwitchTestManager(t)
	orig2 := newFakeSwitchRunner("claude-orig-2", false)
	_, origCancel2 := context.WithCancel(context.Background())
	rs2 := &runningSession{
		session:       sess2,
		runner:        orig2,
		cancel:        origCancel2,
		outputBuffer:  NewOutputBuffer(4096),
		monitoredDone: make(chan struct{}),
	}
	mgr2.mu.Lock()
	mgr2.sessions[sess2.ID] = rs2
	mgr2.mu.Unlock()
	go mgr2.monitorSession(sess2.ID, rs2)

	var staged2 *fakeSwitchRunner
	mgr2.switchRunnerFactory = func(p *database.Project, b BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		r := newFakeSwitchRunner("agy-new-2", cfg.Staging)
		r.startHook = func(context.Context) error {
			// Simulate the outgoing runner dying before commit.
			_ = orig2.Stop()
			<-rs2.monitoredDone
			return nil
		}
		staged2 = r
		return r, nil
	}
	_, err := mgr2.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
		Session:       sess2,
		Project:       proj2,
		TargetBackend: "antigravity",
		TargetModel:   "gemini-4-neon",
		TargetEffort:  "high",
	})
	if !errors.Is(err, ErrSessionChanged) {
		t.Fatalf("expected ErrSessionChanged when captured runner exited mid-staging, got %v", err)
	}
	if staged2 == nil || !staged2.stopped {
		t.Fatalf("expected staged runner to be stopped on ErrSessionChanged")
	}
	dbSess2, _ := db2.GetSession(ctx, sess2.ID)
	if dbSess2.Status == "running" {
		t.Fatalf("stopped/exited session must not be resurrected to running, got %q", dbSess2.Status)
	}

	// Case C: ReopenSession concurrent with SwitchSessionHarness serializes on the
	// same lifecycle lock and fails cleanly instead of leaving an orphan runner.
	mgr3, _, proj3, sess3 := openSwitchTestManager(t)
	sess3.Status = "stopped"
	entered3 := make(chan struct{})
	release3 := make(chan struct{})
	mgr3.switchRunnerFactory = func(p *database.Project, b BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		r := newFakeSwitchRunner("agy-new-3", cfg.Staging)
		r.startHook = func(context.Context) error {
			close(entered3)
			<-release3
			return nil
		}
		return r, nil
	}
	sw3 := make(chan error, 1)
	go func() {
		_, err := mgr3.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
			Session:       sess3,
			Project:       proj3,
			TargetBackend: "antigravity",
			TargetModel:   "gemini-4-neon",
			TargetEffort:  "high",
		})
		sw3 <- err
	}()
	<-entered3
	reopen3 := make(chan error, 1)
	go func() {
		reopen3 <- mgr3.ReopenSession(ctx, sess3, proj3, map[string]string{}, nil)
	}()
	select {
	case err := <-reopen3:
		t.Fatalf("ReopenSession returned before switch finished: %v", err)
	case <-time.After(60 * time.Millisecond):
	}
	close(release3)
	if err := <-sw3; err != nil {
		t.Fatalf("switch3 failed: %v", err)
	}
	if err := <-reopen3; err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("expected ReopenSession after switch to fail with already running, got %v", err)
	}
}

func TestSwitchSessionHarnessDedicatedCleanupAndSameBackendFailure(t *testing.T) {
	// Part 1: Antigravity -> Claude runs OnSessionHarnessSwitchCleanup (not full
	// OnSessionFlush so workspace lease stays held) and removes Antigravity TMPDIR.
	mgr, _, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	sess.Backend = "antigravity"
	sess.Harness = "antigravity"
	proj.Backend = "antigravity"

	agyEnv := map[string]string{}
	prepareAntigravityTempDir(&AntigravityBackend{}, sess.ID, agyEnv)
	agyDir := agyEnv["TMPDIR"]
	if _, err := os.Stat(agyDir); err != nil {
		t.Fatalf("expected antigravity temp dir created: %v", err)
	}

	agyRunner := newFakeSwitchRunner("agy-orig-1", false)
	_, agyCancel := context.WithCancel(context.Background())
	rs := &runningSession{
		session:       sess,
		runner:        agyRunner,
		cancel:        agyCancel,
		outputBuffer:  NewOutputBuffer(4096),
		monitoredDone: make(chan struct{}),
	}
	mgr.mu.Lock()
	mgr.sessions[sess.ID] = rs
	mgr.mu.Unlock()
	go mgr.monitorSession(sess.ID, rs)

	var switchCleaned, fullFlushed int
	mgr.OnSessionHarnessSwitchCleanup = func(id string) {
		if id == sess.ID {
			switchCleaned++
		}
	}
	mgr.OnSessionFlush = func(id string) {
		if id == sess.ID {
			fullFlushed++
		}
	}
	mgr.switchRunnerFactory = func(p *database.Project, b BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		return newFakeSwitchRunner("claude-new-1", cfg.Staging), nil
	}

	if _, err := mgr.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
		Session:       sess,
		Project:       proj,
		TargetBackend: "claude_code",
		TargetModel:   "opus",
		TargetEffort:  "high",
	}); err != nil {
		t.Fatalf("Antigravity -> Claude switch failed: %v", err)
	}
	if switchCleaned != 1 {
		t.Fatalf("expected OnSessionHarnessSwitchCleanup called once, got %d", switchCleaned)
	}
	if fullFlushed != 0 {
		t.Fatalf("expected OnSessionFlush NOT called on successful switch, got %d", fullFlushed)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(agyDir); os.IsNotExist(err) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(agyDir); !os.IsNotExist(err) {
		t.Fatalf("outgoing Antigravity temp dir %s leaked after switch to Claude", agyDir)
	}

	// Part 2: Same-backend live switch (claude -> claude) where replacement fails Start
	// runs full OnSessionFlush (releasing lease), marks session stopped, and returns
	// ErrSwitchStoppedPrevious so callers do not claim the old runner stayed live.
	mgr2, db2, proj2, sess2 := openSwitchTestManager(t)
	origClaude := newFakeSwitchRunner("claude-orig-2", false)
	_, c2 := context.WithCancel(context.Background())
	rs2 := &runningSession{
		session:       sess2,
		runner:        origClaude,
		cancel:        c2,
		outputBuffer:  NewOutputBuffer(4096),
		monitoredDone: make(chan struct{}),
	}
	mgr2.mu.Lock()
	mgr2.sessions[sess2.ID] = rs2
	mgr2.mu.Unlock()
	go mgr2.monitorSession(sess2.ID, rs2)

	flushed2 := 0
	mgr2.OnSessionFlush = func(id string) {
		if id == sess2.ID {
			flushed2++
		}
	}
	mgr2.switchRunnerFactory = func(p *database.Project, b BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		r := newFakeSwitchRunner("", cfg.Staging)
		r.startErr = errors.New("replacement claude failed to start")
		return r, nil
	}

	_, err := mgr2.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
		Session:       sess2,
		Project:       proj2,
		TargetBackend: "claude_code",
		TargetModel:   "sonnet",
		TargetEffort:  "high",
	})
	if !errors.Is(err, ErrSwitchStoppedPrevious) {
		t.Fatalf("expected ErrSwitchStoppedPrevious on failed same-backend live switch, got %v", err)
	}
	if flushed2 != 1 {
		t.Fatalf("expected OnSessionFlush called on failed same-backend switch so worktree lease is released, got %d", flushed2)
	}
	dbSess2, _ := db2.GetSession(ctx, sess2.ID)
	if dbSess2.Status != "stopped" {
		t.Fatalf("expected DB status stopped after failed same-backend switch, got %q", dbSess2.Status)
	}
}

func TestPendingHandoffSurvivesRestartBeforeFirstMessageAndClearsAfterTurn(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()

	// Start on Antigravity and switch to Claude Code with a handoff prompt.
	sess.Backend = "antigravity"
	sess.Harness = "antigravity"
	proj.Backend = "antigravity"
	const handoffText = "# OpenPoet Harness Handoff Context\nRESTART_SURVIVAL_FACT_909"

	origRunner := newFakeSwitchRunner("agy-orig", false)
	_, c0 := context.WithCancel(context.Background())
	mgr.mu.Lock()
	mgr.sessions[sess.ID] = &runningSession{
		session: sess, runner: origRunner, cancel: c0, outputBuffer: NewOutputBuffer(4096),
	}
	mgr.mu.Unlock()

	mgr.switchRunnerFactory = func(p *database.Project, b BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		return newFakeSwitchRunner(cfg.ProviderSessionID, cfg.Staging), nil
	}

	res, err := mgr.SwitchSessionHarness(ctx, SwitchHarnessManagerRequest{
		Session:       sess,
		Project:       proj,
		TargetBackend: "claude_code",
		TargetModel:   "opus",
		TargetEffort:  "high",
		HandoffPrompt: handoffText,
		HandoffChars:  len(handoffText),
	})
	if err != nil {
		t.Fatalf("SwitchSessionHarness -> claude_code: %v", err)
	}
	if res.OpenedSegment.HandoffStatus != "pending" {
		t.Fatalf("expected new segment handoff_status=pending, got %q", res.OpenedSegment.HandoffStatus)
	}

	// Simulate OpenPoet restart BEFORE the first message was sent to Claude:
	// tear down in-memory runner and reopen the session via Manager.ReopenSession.
	if err := mgr.StopSession(ctx, sess.ID); err != nil {
		t.Fatalf("StopSession simulating restart: %v", err)
	}
	reloadedSess, err := db.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("GetSession: %v", err)
	}

	var capturedCfg *SessionConfig
	var capturedArgs []string
	mgr.reopenRunnerFactory = func(p *database.Project, b BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		cp := *cfg
		capturedCfg = &cp
		capturedArgs = append([]string(nil), args...)
		return newFakeSwitchRunner(cfg.ProviderSessionID, false), nil
	}

	if err := mgr.ReopenSession(ctx, reloadedSess, proj, map[string]string{}, nil); err != nil {
		t.Fatalf("ReopenSession before first message failed: %v", err)
	}
	if capturedCfg == nil || !capturedCfg.HandoffPending || capturedCfg.AppendSystemPrompt != handoffText {
		t.Fatalf("ReopenSession before first message dropped pending handoff: cfg=%+v", capturedCfg)
	}
	if !strings.Contains(strings.Join(capturedArgs, " "), "RESTART_SURVIVAL_FACT_909") {
		t.Fatalf("Claude reopen CLI args missing pending handoff prompt: %v", capturedArgs)
	}

	// Once the first turn is accepted, MarkActiveSegmentHandoffDelivered flips
	// status to delivered. Claude Code takes the appended system prompt from each
	// launch, so later restarts repeat the handoff as background, not as pending.
	if err := db.MarkActiveSegmentHandoffDelivered(ctx, sess.ID); err != nil {
		t.Fatalf("MarkActiveSegmentHandoffDelivered: %v", err)
	}
	if err := mgr.StopSession(ctx, sess.ID); err != nil {
		t.Fatalf("StopSession after first turn: %v", err)
	}
	capturedCfg = nil
	reloadedSess2, _ := db.GetSession(ctx, sess.ID)
	if err := mgr.ReopenSession(ctx, reloadedSess2, proj, map[string]string{}, nil); err != nil {
		t.Fatalf("ReopenSession after delivery failed: %v", err)
	}
	if capturedCfg == nil || capturedCfg.HandoffPending ||
		!strings.HasPrefix(capturedCfg.AppendSystemPrompt, deliveredHandoffNote) || !strings.Contains(capturedCfg.AppendSystemPrompt, handoffText) {
		t.Fatalf("delivered handoff must be repeated as background on later restarts: cfg=%+v", capturedCfg)
	}

	// Also verify AntigravityACPRunner re-attaches pendingPreamble when reopened
	// before the first turn, keeps it pending on pre-output error, and marks DB
	// delivered once a real turn succeeds.
	_, _, err = db.CommitHarnessSwitch(ctx, database.HarnessSwitchCommitParams{
		SessionID:      sess.ID,
		ClosingSegment: database.SessionSegment{Backend: "claude_code", Harness: "claude_code", TranscriptSnapshotJSON: "[]"},
		OpeningSegment: database.SessionSegment{
			Backend:           "antigravity",
			Harness:           "antigravity",
			ProviderSessionID: "agy-reopen-1",
			HandoffPrompt:     handoffText,
			HandoffStatus:     "pending",
		},
		SessionUpdate: database.SessionHarnessSwitchUpdate{
			Backend: "antigravity", Harness: "antigravity", ProviderSessionID: "agy-reopen-1", Status: "running",
		},
	})
	if err != nil {
		t.Fatalf("CommitHarnessSwitch -> agy: %v", err)
	}

	agyReopen := newAntigravityACPRunner(t.TempDir(), nil, nil, nil, &SessionConfig{
		SessionID:          sess.ID,
		ProviderSessionID:  "agy-reopen-1",
		IsReopen:           true,
		HandoffPending:     true,
		AppendSystemPrompt: handoffText,
	}, db, nil)
	// Simulate pre-output 429 failure: handoff must stay pending in RAM & DB.
	agyReopen.activeTurnID = "t1"
	agyReopen.turnDone = make(chan struct{})
	agyReopen.inflight = 1
	agyReopen.inflightPreamble = handoffText
	agyReopen.inflightPreambleTurnID = "t1"
	agyReopen.finishPrompt("t1", acp.PromptResult{}, errors.New("429 quota"))
	if agyReopen.pendingPreamble != handoffText {
		t.Fatalf("expected pendingPreamble restored after pre-output failure")
	}
	segAfterErr, _ := db.GetActiveSessionSegment(ctx, sess.ID)
	if segAfterErr.HandoffStatus != "pending" {
		t.Fatalf("DB handoff_status must remain pending after pre-output failure, got %q", segAfterErr.HandoffStatus)
	}

	// Simulate accepted turn producing output: DB handoff_status flips to delivered.
	agyReopen.activeTurnID = "t2"
	agyReopen.turnDone = make(chan struct{})
	agyReopen.inflight = 1
	agyReopen.agentTail = "Handled with prior context."
	agyReopen.inflightPreamble = handoffText
	agyReopen.inflightPreambleTurnID = "t2"
	agyReopen.pendingPreamble = ""
	agyReopen.finishPrompt("t2", acp.PromptResult{StopReason: "end_turn"}, nil)
	segAfterOK, _ := db.GetActiveSessionSegment(ctx, sess.ID)
	if segAfterOK.HandoffStatus != "delivered" {
		t.Fatalf("DB handoff_status must flip to delivered after accepted turn, got %q", segAfterOK.HandoffStatus)
	}
}
