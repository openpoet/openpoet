package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"openpoet/internal/database"
)

const (
	testHistoryMark = "HISTORY_FROM_PREVIOUS_HARNESS"
	testTaskText    = `This is an AUTO-RESTORED OpenPoet session for task #7 titled "demo".`
)

var switchTargetModels = map[string]string{
	"claude_code": "opus", "antigravity": "gemini-4-neon", "codex": "gpt-5.3-codex",
}

func switchRequest(sess *database.Session, proj *database.Project, backend string) SwitchHarnessManagerRequest {
	handoff := "# OpenPoet Harness Handoff Context\n" + testHistoryMark
	return SwitchHarnessManagerRequest{
		Session: sess, Project: proj, TargetBackend: backend,
		TargetModel: switchTargetModels[backend], TargetEffort: "high",
		HandoffPrompt: handoff, HandoffChars: len(handoff),
	}
}

func stageRunner(mgr *Manager, r *fakeSwitchRunner) {
	mgr.switchRunnerFactory = func(*database.Project, BackendStrategy, map[string]string, func([]byte), []string, *SessionConfig, func(string, string) (string, error)) (Runner, error) {
		return r, nil
	}
}

// captureReopen records the configuration every reopen starts its agent with.
func captureReopen(mgr *Manager) *[]SessionConfig {
	var configs []SessionConfig
	mgr.reopenRunnerFactory = func(_ *database.Project, _ BackendStrategy, _ map[string]string, _ func([]byte), _ []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
		configs = append(configs, *cfg)
		return newFakeSwitchRunner("native", false), nil
	}
	return &configs
}

func registerLive(mgr *Manager, sess *database.Session, r Runner) *runningSession {
	_, cancel := context.WithCancel(context.Background())
	rs := &runningSession{
		session: sess, runner: r, cancel: cancel,
		outputBuffer: NewOutputBuffer(4096), monitoredDone: make(chan struct{}),
	}
	mgr.mu.Lock()
	mgr.sessions[sess.ID] = rs
	mgr.mu.Unlock()
	return rs
}

func insertRow(t *testing.T, db *database.DB, sessionID string, id int, text string) {
	t.Helper()
	if err := db.InsertCodexTranscriptEvent(context.Background(), &database.CodexTranscriptEvent{
		SessionID: sessionID, EventID: id, Kind: "assistant", Text: text,
	}); err != nil {
		t.Fatalf("InsertCodexTranscriptEvent: %v", err)
	}
}

// The text about the linked task complements the history of the previous
// harness; it used to replace it, for every agent.
func TestReopenWithLinkedTaskKeepsHandoff(t *testing.T) {
	for backend := range switchTargetModels {
		for _, delivered := range []bool{false, true} {
			name := backend + "/pending"
			if delivered {
				name = backend + "/delivered"
			}
			t.Run(name, func(t *testing.T) {
				mgr, db, proj, sess := openSwitchTestManager(t)
				ctx := context.Background()
				stageRunner(mgr, newFakeSwitchRunner("native", true))
				if _, err := mgr.SwitchSessionHarness(ctx, switchRequest(sess, proj, backend)); err != nil {
					t.Fatalf("switch: %v", err)
				}
				if delivered {
					if err := db.MarkActiveSegmentHandoffDelivered(ctx, sess.ID); err != nil {
						t.Fatal(err)
					}
				}
				configs := captureReopen(mgr)
				for i := 0; i < 2; i++ { // a second restart must carry it as well
					if err := mgr.StopSession(ctx, sess.ID); err != nil {
						t.Fatalf("stop: %v", err)
					}
					row, err := db.GetSession(ctx, sess.ID)
					if err != nil {
						t.Fatal(err)
					}
					if err := mgr.ReopenSession(ctx, row, proj, map[string]string{"OPENPOET_APPEND_SYSTEM_PROMPT": testTaskText}, nil); err != nil {
						t.Fatalf("reopen: %v", err)
					}
				}
				if len(*configs) != 2 {
					t.Fatalf("reopened %d times", len(*configs))
				}
				for i, cfg := range *configs {
					history, task := strings.Index(cfg.AppendSystemPrompt, testHistoryMark), strings.Index(cfg.AppendSystemPrompt, testTaskText)
					if history < 0 || task < history {
						t.Fatalf("reopen %d: want the history and then the task, got %q", i+1, cfg.AppendSystemPrompt)
					}
					if cfg.HandoffPending == delivered {
						t.Fatalf("reopen %d: HandoffPending = %v with delivered = %v", i+1, cfg.HandoffPending, delivered)
					}
					if strings.Contains(cfg.AppendSystemPrompt, deliveredHandoffNote) != delivered {
						t.Fatalf("reopen %d: repeated-handoff note wrong for delivered = %v", i+1, delivered)
					}
				}
			})
		}
	}
}

func TestReopenRefusedWhenSegmentCannotBeRead(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	if err := db.EndSession(ctx, sess.ID, "stopped"); err != nil {
		t.Fatal(err)
	}
	row, _ := db.GetSession(ctx, sess.ID)
	configs := captureReopen(mgr)
	if _, err := db.ExecContext(ctx, `ALTER TABLE session_segments RENAME TO session_segments_gone`); err != nil {
		t.Fatal(err)
	}
	if err := mgr.ReopenSession(ctx, row, proj, map[string]string{}, nil); err == nil || !strings.Contains(err.Error(), "read session segment") {
		t.Fatalf("reopen must fail when the segment cannot be read, got %v", err)
	}
	if len(*configs) != 0 {
		t.Fatal("an agent was started without its history")
	}
	if after, _ := db.GetSession(ctx, sess.ID); after.Status != "stopped" {
		t.Fatalf("status = %q", after.Status)
	}
}

func TestReopenLeavesRunningSessionAlone(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	live := newFakeSwitchRunner("claude-orig-uuid", false)
	registerLive(mgr, sess, live)
	row, _ := db.GetSession(ctx, sess.ID)

	if err := mgr.ReopenSession(ctx, row, proj, map[string]string{}, nil); !errors.Is(err, ErrSessionAlreadyRunning) {
		t.Fatalf("ReopenSession = %v", err)
	}
	if err := mgr.RestoreSession(ctx, row, proj, map[string]string{}, nil); !errors.Is(err, ErrSessionAlreadyRunning) {
		t.Fatalf("RestoreSession = %v", err)
	}
	if ended, err := mgr.EndSessionIfNotRunning(ctx, sess.ID, "error"); ended || err != nil {
		t.Fatalf("EndSessionIfNotRunning = %v, %v", ended, err)
	}
	if after, _ := db.GetSession(ctx, sess.ID); after.Status != "running" || live.stopped {
		t.Fatalf("live session was touched: status=%q stopped=%v", after.Status, live.stopped)
	}
}

// A restore that read the row before a switch must not bring the old agent
// back afterwards.
func TestReopenWithStaleRowIsRefused(t *testing.T) {
	for name, reopen := range map[string]func(*Manager, context.Context, *database.Session, *database.Project) error{
		"reopen": func(m *Manager, ctx context.Context, s *database.Session, p *database.Project) error {
			return m.ReopenSession(ctx, s, p, map[string]string{}, nil)
		},
		"restore": func(m *Manager, ctx context.Context, s *database.Session, p *database.Project) error {
			return m.RestoreSession(ctx, s, p, map[string]string{}, nil)
		},
	} {
		for _, target := range []string{"antigravity", "claude_code"} { // other harness; same harness, other conversation
			t.Run(name+"/"+target, func(t *testing.T) {
				mgr, db, proj, sess := openSwitchTestManager(t)
				ctx := context.Background()
				stale, _ := db.GetSession(ctx, sess.ID)
				stageRunner(mgr, newFakeSwitchRunner("new-conversation", true))
				if _, err := mgr.SwitchSessionHarness(ctx, switchRequest(sess, proj, target)); err != nil {
					t.Fatal(err)
				}
				if err := mgr.StopSession(ctx, sess.ID); err != nil {
					t.Fatal(err)
				}
				configs := captureReopen(mgr)
				if err := reopen(mgr, ctx, stale, proj); !errors.Is(err, ErrSessionChanged) {
					t.Fatalf("stale reopen = %v", err)
				}
				if len(*configs) != 0 {
					t.Fatal("the replaced agent was started again")
				}
				if after, _ := db.GetSession(ctx, sess.ID); after.Backend != target || after.Status != "stopped" {
					t.Fatalf("row changed: %s %s", after.Backend, after.Status)
				}
			})
		}
	}
}

func TestRestoreSessionReopensStaleRunningRow(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	configs := captureReopen(mgr)
	row, _ := db.GetSession(ctx, sess.ID)
	if err := mgr.RestoreSession(ctx, row, proj, map[string]string{}, nil); err != nil {
		t.Fatal(err)
	}
	if len(*configs) != 1 || !mgr.IsSessionRunning(sess.ID) {
		t.Fatal("session was not restored")
	}
	if ended, err := mgr.EndSessionIfNotRunning(ctx, "sess-without-runner", "error"); !ended || err != nil {
		t.Fatalf("EndSessionIfNotRunning without a runner = %v, %v", ended, err)
	}
}

// A turn may start during target validation. The check at the start of the
// switch cannot see it, so check again before stopping the current agent.
func TestSwitchRefusedWhenTurnStartsDuringValidation(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	old := newFakeSwitchRunner("claude-orig-uuid", false)
	registerLive(mgr, sess, old)
	next := newFakeSwitchRunner("agy", true)
	mgr.SetLaunchPolicyCheck(func(context.Context, SwitchTargetCheck) error {
		old.mu.Lock()
		old.busy = true
		old.mu.Unlock()
		return nil
	})
	stageRunner(mgr, next)
	if _, err := mgr.SwitchSessionHarness(ctx, switchRequest(sess, proj, "antigravity")); !errors.Is(err, ErrSessionBusy) {
		t.Fatalf("switch = %v, want ErrSessionBusy", err)
	}
	if old.stopped || next.stopped || next.committed {
		t.Fatalf("old.stopped=%v next.stopped=%v next.committed=%v", old.stopped, next.stopped, next.committed)
	}
	if segs, _ := db.ListSessionSegments(ctx, sess.ID); len(segs) != 0 {
		t.Fatalf("segments written: %d", len(segs))
	}
	if err := mgr.WriteToSession(sess.ID, []byte("x")); err != nil {
		t.Fatalf("the refused switch left the session blocked: %v", err)
	}
}

func TestSwitchRefusedWhenSegmentChanged(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	stageRunner(mgr, newFakeSwitchRunner("agy", true))
	res, err := mgr.SwitchSessionHarness(ctx, switchRequest(sess, proj, "antigravity"))
	if err != nil {
		t.Fatal(err)
	}
	live := mgr.sessions[sess.ID].runner.(*fakeSwitchRunner)

	seen := 0 // what a caller read before the switch above
	req := switchRequest(res.Session, proj, "codex")
	req.ExpectedSegmentSeq = &seen
	stageRunner(mgr, newFakeSwitchRunner("codex", true))
	if _, err := mgr.SwitchSessionHarness(ctx, req); !errors.Is(err, database.ErrSegmentChanged) {
		t.Fatalf("switch = %v, want ErrSegmentChanged", err)
	}
	if live.stopped {
		t.Fatal("the current agent was stopped by a refused switch")
	}
	segs, _ := db.ListSessionSegments(ctx, sess.ID)
	if len(segs) != 2 {
		t.Fatalf("segments = %d", len(segs))
	}
	seen = segs[1].Seq
	stageRunner(mgr, newFakeSwitchRunner("codex", true)) // the first one was discarded
	if _, err := mgr.SwitchSessionHarness(ctx, req); err != nil {
		t.Fatalf("switch with the current segment: %v", err)
	}
}

func TestSwitchSkipPermissionsFollowsProject(t *testing.T) {
	yes, no := true, false
	for name, tc := range map[string]struct {
		asked            *bool
		project          bool
		session, running bool
		want             bool
	}{
		"asked, project allows":              {&yes, true, false, true, true},
		"asked, project forbids":             {&yes, false, true, true, false},
		"refused, session had it":            {&no, true, true, true, false},
		"inherited from the running session": {nil, true, true, true, true},
		"not inherited, project forbids":     {nil, false, true, true, false},
		"not inherited, session ended":       {nil, true, true, false, false},
		"not inherited, session without it":  {nil, true, false, true, false},
	} {
		t.Run(name, func(t *testing.T) {
			mgr, db, proj, sess := openSwitchTestManager(t)
			proj.DangerouslySkipPermissions = tc.project
			sess.SkipPermissions = tc.session
			if tc.running {
				registerLive(mgr, sess, newFakeSwitchRunner("claude-orig-uuid", false))
			}
			var got *bool
			mgr.switchRunnerFactory = func(_ *database.Project, _ BackendStrategy, _ map[string]string, _ func([]byte), _ []string, cfg *SessionConfig, _ func(string, string) (string, error)) (Runner, error) {
				v := cfg.DangerouslySkipPermissions
				got = &v
				return newFakeSwitchRunner("agy", true), nil
			}
			req := switchRequest(sess, proj, "antigravity")
			req.SkipPermissions = tc.asked
			if _, err := mgr.SwitchSessionHarness(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if got == nil || *got != tc.want {
				t.Fatalf("agent started with skip permissions = %v, want %v", got, tc.want)
			}
			if row, _ := db.GetSession(context.Background(), sess.ID); row.SkipPermissions != tc.want {
				t.Fatalf("row skip_permissions = %v, want %v", row.SkipPermissions, tc.want)
			}
		})
	}
}

// What the outgoing agent records after the history was read is in neither the
// handoff nor the frozen segment, so the switch must not commit.
func TestSwitchRefusedWhenOldAgentKeepsWriting(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	sess.Backend, sess.Harness = "antigravity", "antigravity"
	old := newFakeSwitchRunner("agy", false)
	rs := registerLive(mgr, sess, old)
	go mgr.monitorSession(sess.ID, rs)
	insertRow(t, db, sess.ID, 1, "read")
	watermark, err := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	next := newFakeSwitchRunner("codex", true)
	mgr.SetLaunchPolicyCheck(func(context.Context, SwitchTargetCheck) error {
		insertRow(t, db, sess.ID, 2, "written during the switch")
		return nil
	})
	stageRunner(mgr, next)
	req := switchRequest(sess, proj, "codex")
	req.CodexRowIDWatermark, req.FenceCodexRows = watermark, true
	if _, err := mgr.SwitchSessionHarness(ctx, req); !errors.Is(err, database.ErrTranscriptAdvanced) {
		t.Fatalf("switch = %v, want ErrTranscriptAdvanced", err)
	}
	if old.stopped || next.stopped || !mgr.IsSessionRunning(sess.ID) {
		t.Fatalf("old.stopped=%v next.stopped=%v running=%v", old.stopped, next.stopped, mgr.IsSessionRunning(sess.ID))
	}
	if segs, _ := db.ListSessionSegments(ctx, sess.ID); len(segs) != 0 {
		t.Fatalf("segments = %d", len(segs))
	}
}

type retirableRunner struct {
	*fakeSwitchRunner
	retired bool
}

func (r *retirableRunner) RetireTranscript() { r.retired = true }
func (r *retirableRunner) ResumeTranscript() { r.retired = false }

func TestSwitchRetiresOutgoingTranscript(t *testing.T) {
	mgr, _, proj, sess := openSwitchTestManager(t)
	old := &retirableRunner{fakeSwitchRunner: newFakeSwitchRunner("old", false)}
	registerLive(mgr, sess, old)
	stageRunner(mgr, newFakeSwitchRunner("codex", true))
	if _, err := mgr.SwitchSessionHarness(context.Background(), switchRequest(sess, proj, "codex")); err != nil {
		t.Fatal(err)
	}
	if !old.retired {
		t.Fatal("the outgoing agent can still write rows into the new segment")
	}
}

func TestRetiredRunnersStopRecordingTranscript(t *testing.T) {
	_, db, _, sess := openSwitchTestManager(t)
	cfg := &SessionConfig{SessionID: sess.ID}
	codex := &CodexRunner{cfg: cfg, db: db}
	agy := &AntigravityACPRunner{cfg: cfg, db: db}
	for _, r := range []struct {
		name    string
		persist func(int)
		retire  func()
	}{
		{"codex", func(id int) {
			codex.persistCodexTranscriptEvent(codexTranscriptEvent{ID: id, Kind: "assistant", Text: "x"})
		}, codex.RetireTranscript},
		{"antigravity", func(id int) {
			agy.persistTranscriptEvent(codexTranscriptEvent{ID: id, Kind: "assistant", Text: "x"})
		}, agy.RetireTranscript},
	} {
		ctx := context.Background()
		before, _ := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)
		r.persist(1)
		live, _ := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)
		r.retire()
		r.persist(2)
		after, _ := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)
		if live <= before || after != live {
			t.Fatalf("%s: rows before=%d live=%d after retiring=%d", r.name, before, live, after)
		}
	}
}

// The outgoing agent has exited by the time of the commit: if the commit
// fails, the session is left without one and ends.
func TestFailedCommitWithDeadOutgoingRunnerEndsSession(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	old := newFakeSwitchRunner("claude-orig-uuid", false)
	rs := registerLive(mgr, sess, old)
	go mgr.monitorSession(sess.ID, rs)
	next := &exitOldOnProviderID{fakeSwitchRunner: newFakeSwitchRunner("agy", true), hook: func() {
		<-rs.monitoredDone
		cancel() // makes the commit fail
	}}
	mgr.switchRunnerFactory = func(*database.Project, BackendStrategy, map[string]string, func([]byte), []string, *SessionConfig, func(string, string) (string, error)) (Runner, error) {
		return next, nil
	}
	_, err := mgr.SwitchSessionHarness(ctx, switchRequest(sess, proj, "antigravity"))
	if !errors.Is(err, ErrSwitchStoppedPrevious) || !errors.Is(err, context.Canceled) || !next.stopped {
		t.Fatalf("switch = %v, new agent stopped = %v", err, next.stopped)
	}
	if row, _ := db.GetSession(context.Background(), sess.ID); row.Status != "stopped" || mgr.IsSessionRunning(sess.ID) {
		t.Fatalf("status = %q, running = %v", row.Status, mgr.IsSessionRunning(sess.ID))
	}
}

// The outgoing agent may also exit by itself while the switch makes its last
// checks: its monitor leaves the end of the session to the switch, even to one
// that is then refused.
func TestRefusedSwitchEndsASessionWhoseAgentJustExited(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	old := &busyWhenAsked{fakeSwitchRunner: newFakeSwitchRunner("claude-orig-uuid", false)}
	rs := registerLive(mgr, sess, old)
	asked := 0
	old.ask = func() bool {
		if asked++; asked == 1 {
			return false
		}
		_ = old.Stop()
		<-rs.monitoredDone
		return true
	}
	go mgr.monitorSession(sess.ID, rs)
	stageRunner(mgr, newFakeSwitchRunner("agy", true))
	_, err := mgr.SwitchSessionHarness(context.Background(), switchRequest(sess, proj, "antigravity"))
	if !errors.Is(err, ErrSessionBusy) || !errors.Is(err, ErrSwitchStoppedPrevious) {
		t.Fatalf("switch = %v", err)
	}
	if row, _ := db.GetSession(context.Background(), sess.ID); row.Status != "stopped" {
		t.Fatalf("status = %q without an agent", row.Status)
	}
}

type busyWhenAsked struct {
	*fakeSwitchRunner
	ask func() bool
}

func (r *busyWhenAsked) IsTurnActive() bool { return r.ask() }

// exitOldOnProviderID runs hook when the switch asks for the native ID, which
// happens after the outgoing agent exited and before the commit.
type exitOldOnProviderID struct {
	*fakeSwitchRunner
	hook func()
	ran  bool
}

func (r *exitOldOnProviderID) ProviderSessionID() string {
	if !r.ran {
		r.ran = true
		r.hook()
	}
	return r.fakeSwitchRunner.ProviderSessionID()
}

// neverExits is an agent that ignores both the polite stop and the kill. It
// records what was asked of it, in order.
type neverExits struct {
	*fakeSwitchRunner
	calls chan string
}

func newNeverExits(providerID string) *neverExits {
	return &neverExits{newFakeSwitchRunner(providerID, false), make(chan string, 8)}
}

func (r *neverExits) Stop() error { r.calls <- "stop"; return nil }

// registerStubborn registers an agent that does not exit, watched as in
// production, on a session that owns a temporary directory.
func registerStubborn(t *testing.T, mgr *Manager, sess *database.Session, backend string) (*neverExits, *runningSession, string) {
	t.Helper()
	r := newNeverExits(sess.ProviderSessionID)
	return registerStubbornRunner(t, mgr, sess, backend, r, r)
}

func registerStubbornRunner(t *testing.T, mgr *Manager, sess *database.Session, backend string, r *neverExits, runner Runner) (*neverExits, *runningSession, string) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	sess.Backend = backend
	rs := registerLive(mgr, sess, runner)
	rs.cancel = func() { r.calls <- "cancel" }
	dir := antigravityTempDir(sess.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	go mgr.monitorSession(sess.ID, rs)
	return r, rs, dir
}

func assertStillOwned(t *testing.T, mgr *Manager, db *database.DB, rs *runningSession, r *neverExits, dir string, flushed *[]string) {
	t.Helper()
	id := rs.session.ID
	mgr.mu.RLock()
	current := mgr.sessions[id]
	mgr.mu.RUnlock()
	if current != rs {
		t.Fatal("the session lost its agent while that agent still runs")
	}
	if row, _ := db.GetSession(context.Background(), id); row.Status != "running" {
		t.Fatalf("status = %q with the agent alive", row.Status)
	}
	if len(*flushed) != 0 {
		t.Fatal("the lane was released with the agent alive")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("temporary directory of a live agent: %v", err)
	}
	if first := <-r.calls; first != "stop" {
		t.Fatalf("first request to the agent = %q, want the polite stop", first)
	}
	// Once it does exit, the session ends as usual, lane and files included.
	r.fakeSwitchRunner.Stop()
	<-rs.monitoredDone
	if row, _ := db.GetSession(context.Background(), id); row.Status != "stopped" || len(*flushed) != 1 || mgr.IsSessionRunning(id) {
		t.Fatalf("after the exit: status %q, lane released %d times", row.Status, len(*flushed))
	}
	// Only Antigravity's directory is the session's to delete.
	if _, err := os.Stat(dir); rs.session.Backend == "antigravity" && !os.IsNotExist(err) {
		t.Fatalf("temporary directory left behind: %v", err)
	}
}

func TestInterruptForSwitchKeepsAnAgentThatDoesNotExit(t *testing.T) {
	defer SetSwitchStopWaitForTest(50 * time.Millisecond)()
	mgr, db, _, sess := openSwitchTestManager(t)
	flushed := []string{}
	mgr.OnSessionFlush = func(id string) { flushed = append(flushed, id) }
	r, rs, dir := registerStubborn(t, mgr, sess, "antigravity")
	if err := mgr.InterruptForSwitch(context.Background(), sess.ID); !errors.Is(err, ErrAgentDidNotExit) {
		t.Fatalf("InterruptForSwitch = %v", err)
	}
	assertStillOwned(t, mgr, db, rs, r, dir, &flushed)
}

func TestSameBackendSwitchKeepsAnAgentThatDoesNotExit(t *testing.T) {
	for _, backend := range []string{"claude_code", "codex", "antigravity"} {
		t.Run(backend, func(t *testing.T) {
			defer SetSwitchStopWaitForTest(50 * time.Millisecond)()
			mgr, db, proj, sess := openSwitchTestManager(t)
			flushed := []string{}
			mgr.OnSessionFlush = func(id string) { flushed = append(flushed, id) }
			r, rs, dir := registerStubborn(t, mgr, sess, backend)
			started := 0
			mgr.switchRunnerFactory = func(*database.Project, BackendStrategy, map[string]string, func([]byte), []string, *SessionConfig, func(string, string) (string, error)) (Runner, error) {
				started++
				return newFakeSwitchRunner("new", true), nil
			}
			_, err := mgr.SwitchSessionHarness(context.Background(), switchRequest(sess, proj, backend))
			if !errors.Is(err, ErrAgentDidNotExit) || errors.Is(err, ErrSwitchStoppedPrevious) || started != 0 {
				t.Fatalf("switch = %v, new agents started = %d", err, started)
			}
			assertStillOwned(t, mgr, db, rs, r, dir, &flushed)
		})
	}
}

// Every stop made for a switch asks before it kills.
func TestSwitchAsksTheOldAgentToStopBeforeKillingIt(t *testing.T) {
	for _, target := range []string{"claude_code", "codex"} {
		t.Run(target, func(t *testing.T) {
			defer SetSwitchStopWaitForTest(50 * time.Millisecond)()
			mgr, _, proj, sess := openSwitchTestManager(t)
			r := &exitsWhenAsked{newNeverExits("claude-orig-uuid")}
			rs := registerLive(mgr, sess, r)
			rs.cancel = func() { r.calls <- "cancel" }
			stageRunner(mgr, newFakeSwitchRunner("new", true))
			if _, err := mgr.SwitchSessionHarness(context.Background(), switchRequest(sess, proj, target)); err != nil {
				t.Fatal(err)
			}
			if first, second := <-r.calls, <-r.calls; first != "stop" || second != "cancel" {
				t.Fatalf("the old agent got %q, then %q", first, second)
			}
		})
	}
}

type exitsWhenAsked struct{ *neverExits }

func (r *exitsWhenAsked) Stop() error { r.calls <- "stop"; r.fakeSwitchRunner.Stop(); return nil }

func TestAbandonSwitchSurvivesCancelledRequest(t *testing.T) {
	mgr, db, _, sess := openSwitchTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cause := errors.New("boot failed")
	if err := mgr.AbandonSwitch(ctx, sess.ID, cause); !errors.Is(err, ErrSwitchStoppedPrevious) || !errors.Is(err, cause) {
		t.Fatalf("AbandonSwitch = %v", err)
	}
	if row, _ := db.GetSession(context.Background(), sess.ID); row.Status != "stopped" {
		t.Fatalf("status = %q without a runner", row.Status)
	}
}

// A switch that starts between the text and its Enter replaces the agent that
// got the text: reporting it as delivered would lose the message.
func TestSubmitLineNoticesSwitchBeforeEnter(t *testing.T) {
	mgr, _, _, sess := openSwitchTestManager(t)
	old := newFakeSwitchRunner("claude-orig-uuid", false)
	registerLive(mgr, sess, old)
	result := make(chan error, 1)
	go func() { result <- mgr.SubmitLineToSession(sess.ID, "do not lose me", 400*time.Millisecond) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		old.mu.Lock()
		typed := len(old.written) > 0
		old.mu.Unlock()
		if typed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("text was never typed")
		}
		time.Sleep(time.Millisecond)
	}
	release := mgr.BeginSessionSwitch(sess.ID)
	defer release()
	if err := <-result; !errors.Is(err, ErrSessionSwitching) {
		t.Fatalf("SubmitLineToSession = %v, want ErrSessionSwitching", err)
	}
	old.mu.Lock()
	defer old.mu.Unlock()
	if strings.Contains(strings.Join(old.written, ""), "\r") {
		t.Fatalf("Enter was sent: %q", old.written)
	}
}

func TestCodexCommandsDuringSwitch(t *testing.T) {
	mgr, _, _, sess := openSwitchTestManager(t)
	registerLive(mgr, sess, newFakeSwitchRunner("codex", false))
	release := mgr.BeginSessionSwitch(sess.ID)
	defer release()
	for action, blocked := range map[string]bool{
		"input/send": true, "turn/interrupt": true, "thread/fork": true,
		"model/list": false, "config/read": false,
	} {
		raw, _ := json.Marshal(map[string]string{"action": action})
		_, err := mgr.HandleCodexCommand(context.Background(), sess.ID, raw)
		if errors.Is(err, ErrSessionSwitching) != blocked {
			t.Errorf("%s during a switch: err = %v, blocked want %v", action, err, blocked)
		}
	}
}

// Inline, the handed-over history would show up in the process listing.
func TestLocalStartFailsWhenHandoffFileCannotBeWritten(t *testing.T) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("TMPDIR", filepath.Join(bin, "missing"))
	r, err := NewLocalRunner(bin, map[string]string{}, nil,
		[]string{"--append-system-prompt", "# OpenPoet Harness Handoff Context\n" + testHistoryMark}, GetBackend("claude_code"))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "system prompt file") {
		_ = r.Stop()
		t.Fatalf("Start = %v", err)
	}
}

func TestAgyACPNewConversationAfterFailedResumeGetsHandoff(t *testing.T) {
	h := newAgyHarness(t, nil, func(cfg *SessionConfig, env map[string]string) {
		cfg.IsReopen = true
		cfg.ProviderSessionID = "conv-gone"
		cfg.AppendSystemPrompt = testHistoryMark
		env["AGY_FAKE_NO_CONVERSATION"] = "1"
	})
	h.start()
	created := h.sent("session/new")
	if len(created) != 1 {
		t.Fatalf("session/new sent %d times", len(created))
	}
	if raw, _ := json.Marshal(created[0]); !strings.Contains(string(raw), testHistoryMark) {
		t.Fatalf("the new conversation starts without the history: %s", raw)
	}
}

// A stale row can predate both native IDs. Only the backend distinguishes it
// from the session that has since switched and stopped.
func TestReopenRefusesPreviousBackendWithBothConversationIDsEmpty(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	if err := db.UpdateSessionProviderSessionID(ctx, sess.ID, ""); err != nil {
		t.Fatal(err)
	}
	stale, err := db.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	stageRunner(mgr, newFakeSwitchRunner("", true))
	if _, err := mgr.SwitchSessionHarness(ctx, switchRequest(stale, proj, "codex")); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StopSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	current, err := db.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stale.Backend == current.Backend || stale.ProviderSessionID != "" || current.ProviderSessionID != "" {
		t.Fatal("expected different backends with no conversation IDs")
	}
	configs := captureReopen(mgr)
	if err := mgr.ReopenSession(ctx, stale, proj, map[string]string{}, nil); !errors.Is(err, ErrSessionChanged) || len(*configs) != 0 {
		t.Fatalf("stale reopen = %v, agents started = %d", err, len(*configs))
	}
}

// The new agent may not have reported its conversation yet. A row read before
// the switch still names the old one, on another harness or on the same.
func TestReopenWithStaleRowIsRefusedBeforeTheNewConversationIsKnown(t *testing.T) {
	for _, c := range []struct{ from, to string }{
		{"claude_code", "codex"}, {"codex", "codex"}, {"antigravity", "antigravity"},
	} {
		t.Run(c.from+" to "+c.to, func(t *testing.T) {
			mgr, db, proj, _ := openSwitchTestManager(t)
			ctx := context.Background()
			sess := &database.Session{
				ID: "sess-stale", ProjectID: proj.ID, Name: "stale", Status: "running", Backend: c.from, Harness: c.from,
				ProviderSessionID: "old-conversation", Model: switchTargetModels[c.from], RequestedModel: switchTargetModels[c.from],
				Effort: "high", WorkDir: proj.Path, StartTime: time.Now(),
			}
			if err := db.CreateSession(ctx, sess); err != nil {
				t.Fatal(err)
			}
			if err := db.UpdateSessionProviderSessionID(ctx, sess.ID, "old-conversation"); err != nil {
				t.Fatal(err)
			}
			stale, _ := db.GetSession(ctx, sess.ID)
			if stale.ProviderSessionID != "old-conversation" {
				t.Fatalf("setup: the stale row names %q", stale.ProviderSessionID)
			}
			registerLive(mgr, sess, newFakeSwitchRunner("old-conversation", false))
			stageRunner(mgr, newFakeSwitchRunner("", true))
			if _, err := mgr.SwitchSessionHarness(ctx, switchRequest(sess, proj, c.to)); err != nil {
				t.Fatal(err)
			}
			if err := mgr.StopSession(ctx, sess.ID); err != nil {
				t.Fatal(err)
			}
			if row, _ := db.GetSession(ctx, sess.ID); row.Backend != c.to || row.ProviderSessionID != "" {
				t.Fatalf("setup: backend %q, conversation %q", row.Backend, row.ProviderSessionID)
			}
			configs := captureReopen(mgr)
			if err := mgr.ReopenSession(ctx, stale, proj, map[string]string{}, nil); !errors.Is(err, ErrSessionChanged) || len(*configs) != 0 {
				t.Fatalf("stale reopen = %v, agents started = %d", err, len(*configs))
			}
			// The row as it is now reopens, as a new conversation.
			fresh, _ := db.GetSession(ctx, sess.ID)
			if err := mgr.ReopenSession(ctx, fresh, proj, map[string]string{}, nil); err != nil || len(*configs) != 1 || (*configs)[0].ProviderSessionID == "old-conversation" {
				t.Fatalf("current reopen = %v, agents = %+v", err, *configs)
			}
		})
	}
}

// Ending a row without a runner frees its lane in the same step: freed later,
// the lane could already belong to an agent that came up in between.
func TestEndingASessionWithoutARunnerFreesItsLane(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	ws := &database.Workspace{ProjectID: proj.ID, Kind: "worktree", Name: "lane", Path: t.TempDir(), Status: "ready"}
	if err := db.CreateWorkspace(ctx, ws, "test"); err != nil {
		t.Fatal(err)
	}
	leased := func() bool {
		got, err := db.GetWorkspace(ctx, ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.LeasedBySessionID.String == sess.ID
	}
	if err := db.LeaseWorkspaceForSession(ctx, ws.ID, sess.ID); err != nil {
		t.Fatal(err)
	}
	r := newFakeSwitchRunner("claude-orig-uuid", false)
	registerLive(mgr, sess, r)
	if ended, err := mgr.EndSessionIfNotRunning(ctx, sess.ID, "stopped"); ended || err != nil || !leased() {
		t.Fatalf("with an agent: ended %v, %v, leased %v", ended, err, leased())
	}
	mgr.mu.Lock()
	delete(mgr.sessions, sess.ID)
	mgr.mu.Unlock()
	if ended, err := mgr.EndSessionIfNotRunning(ctx, sess.ID, "stopped"); !ended || err != nil || leased() {
		t.Fatalf("without an agent: ended %v, %v, leased %v", ended, err, leased())
	}
}

// A project with protected sources only launches runners that can keep them
// private. A switch must learn that before it stops the current agent.
func TestSwitchRefusedByProtectedSourcesKeepsTheAgent(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	old := newFakeSwitchRunner("claude-orig-uuid", false)
	registerLive(mgr, sess, old)
	t.Setenv("HOME", t.TempDir())
	if _, err := db.Exec("INSERT INTO access_managed_sources VALUES(?,'mcp','sample')", proj.ID); err != nil {
		t.Fatal(err)
	}
	next := newFakeSwitchRunner("next", true)
	stageRunner(mgr, next)
	refused := func(target string) {
		t.Helper()
		req := switchRequest(sess, proj, target)
		req.DecryptFunc = fakeDecrypt
		_, err := mgr.SwitchSessionHarness(ctx, req)
		if !errors.Is(err, ErrLaunchRefused) || errors.Is(err, ErrSwitchStoppedPrevious) {
			t.Fatalf("switch to %s = %v, want ErrLaunchRefused with the agent kept", target, err)
		}
		if old.stopped || next.committed {
			t.Fatalf("%s: old.stopped=%v next.committed=%v", target, old.stopped, next.committed)
		}
	}
	refused("antigravity")
	refused("codex")
	// Claude Code is supported, but not while the source is still in the
	// project's own configuration.
	proj.Path = t.TempDir()
	if err := os.WriteFile(filepath.Join(proj.Path, ".mcp.json"), []byte(`{"mcpServers":{"sample":{"command":"tool"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("claude_code")
	// The configuration of a remote project is only known by asking its host,
	// here one without SFTP.
	host := startShellSSHHost(t)
	id := proj.ID
	proj = host.project(t, "claude_code")
	proj.ID, proj.Type = id, "remote"
	refused("claude_code")
	if err := mgr.WriteToSession(sess.ID, []byte("x")); err != nil {
		t.Fatalf("a refused switch left the session blocked: %v", err)
	}
}
