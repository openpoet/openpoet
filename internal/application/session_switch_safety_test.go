package application

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"openpoet/internal/database"
	"openpoet/internal/jsonlview"
	runtime "openpoet/internal/session"
)

var switchTestUser = ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}}

func switchCommand(id, backend string) SwitchHarnessCommand {
	models := map[string]string{"claude_code": "opus", "antigravity": "gemini-4-neon", "codex": "gpt-5.3-codex"}
	return SwitchHarnessCommand{SessionID: id, Backend: backend, Model: models[backend], Effort: "high", Authorization: switchTestUser}
}

// busySimRunner is mid-turn until stopped, and records one last transcript row
// while stopping, like an agent whose turn is interrupted.
type busySimRunner struct {
	*simApplicationRunner
	onStop func()
	idle   bool
	// stubborn makes it ignore the stop.
	stubborn atomic.Bool
}

func (r *busySimRunner) IsTurnActive() bool { return !r.idle }
func (r *busySimRunner) Stop() error {
	if r.onStop != nil {
		r.onStop()
		r.onStop = nil
	}
	if r.stubborn.Load() {
		return nil
	}
	return r.simApplicationRunner.Stop()
}

// dbTranscriptReader serves the transcript rows of a structured agent.
type dbTranscriptReader struct {
	db  *database.DB
	err error
}

func (r *dbTranscriptReader) SessionTranscript(ctx context.Context, id string) ([]*jsonlview.SessionEvent, string, error) {
	if r.err != nil {
		return nil, "", r.err
	}
	rows, err := r.db.ListCodexTranscriptEventsAfterRowID(ctx, id, 0, 100)
	if err != nil {
		return nil, "", err
	}
	var events []*jsonlview.SessionEvent
	for _, row := range rows {
		events = append(events, makeTextEvent(strings.Repeat("0", 8)+"-"+row.Text, row.Kind, "", row.Text, time.Now()))
	}
	return events, "", nil
}

func (r *dbTranscriptReader) CurrentSegmentTranscript(ctx context.Context, id string) ([]*jsonlview.SessionEvent, string, error) {
	return r.SessionTranscript(ctx, id)
}

type forcedSwitchFixture struct {
	db     *database.DB
	mgr    *runtime.Manager
	svc    *SessionService
	reader *dbTranscriptReader
	lanes  *isolateWorkspaces
	old    *busySimRunner
	sess   *database.Session
}

func newForcedSwitchFixture(t *testing.T) *forcedSwitchFixture {
	t.Helper()
	return newForcedSwitchFixtureOn(t, "antigravity", "gemini-4-neon")
}

// newForcedSwitchFixtureOn starts a busy session on the given agent.
func newForcedSwitchFixtureOn(t *testing.T, backend, model string) *forcedSwitchFixture {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "forced.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	dir := t.TempDir()
	proj := &database.Project{Name: "demo", Path: dir, Type: "local", Backend: backend, BackendConfig: `{"model":"` + model + `","reasoning_effort":"high"}`}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	sess := &database.Session{
		ID: "sess-forced", ProjectID: proj.ID, Name: "forced", Status: "running",
		Backend: backend, Harness: backend, ProviderSessionID: "agy-1",
		Model: model, RequestedModel: model, Effort: "high", WorkDir: dir, StartTime: time.Now(),
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	f := &forcedSwitchFixture{db: db, sess: sess, reader: &dbTranscriptReader{db: db}, lanes: &isolateWorkspaces{lane: &database.Workspace{ID: "ws-1"}}}
	f.row(t, 1, "user", "QUESTION")
	f.old = &busySimRunner{simApplicationRunner: newSimApplicationRunner("agy-1", false)}
	f.old.onStop = func() { f.row(t, 2, "assistant", "TAIL_OF_INTERRUPTED_TURN") }
	f.mgr = runtime.NewManager(db, nil, "127.0.0.1:0")
	f.mgr.RegisterRunningRunnerForTest(sess, f.old)
	f.svc = NewSessionService(db, f.mgr, nil, nil, nil, nil, nil, &recordingSwitchEffects{}, SessionCreationCollaborators{Workspaces: f.lanes})
	f.svc.SetHarnessSwitchSupport(f.mgr, db, f.reader)
	return f
}

func (f *forcedSwitchFixture) row(t *testing.T, id int, kind, text string) {
	t.Helper()
	if err := f.db.InsertCodexTranscriptEvent(context.Background(), &database.CodexTranscriptEvent{SessionID: f.sess.ID, EventID: id, Kind: kind, Text: text}); err != nil {
		t.Fatal(err)
	}
}

func (f *forcedSwitchFixture) next(startErr error) {
	f.mgr.SetSwitchRunnerFactory(func(_ *database.Project, _ runtime.BackendStrategy, _ map[string]string, _ func([]byte), _ []string, cfg *runtime.SessionConfig, _ func(string, string) (string, error)) (runtime.Runner, error) {
		r := newSimApplicationRunner("codex-1", cfg.Staging)
		r.startErr = startErr
		return r, nil
	}, -1)
}

func TestForcedSwitchCarriesTheInterruptedTurn(t *testing.T) {
	f := newForcedSwitchFixture(t)
	f.next(nil)
	ctx := context.Background()

	if _, err := f.svc.SwitchHarness(ctx, switchCommand(f.sess.ID, "codex")); ErrorCode(err) != "session_busy" || f.old.stopped {
		t.Fatalf("switch without force = %v, old stopped = %v", err, f.old.stopped)
	}
	command := switchCommand(f.sess.ID, "codex")
	command.Force = true
	if _, err := f.svc.SwitchHarness(ctx, command); err != nil {
		t.Fatal(err)
	}
	segs, err := f.db.ListSessionSegments(ctx, f.sess.ID)
	if err != nil || len(segs) != 2 {
		t.Fatalf("segments = %d, %v", len(segs), err)
	}
	if !strings.Contains(segs[0].TranscriptSnapshotJSON, "TAIL_OF_INTERRUPTED_TURN") {
		t.Fatalf("frozen segment lost the end of the turn: %s", segs[0].TranscriptSnapshotJSON)
	}
	if !strings.Contains(segs[1].HandoffPrompt, "TAIL_OF_INTERRUPTED_TURN") {
		t.Fatal("handoff lost the end of the turn")
	}
	if rows, _ := f.db.ListCodexTranscriptEventsAfterRowID(ctx, f.sess.ID, segs[1].CodexRowIDStart, 100); len(rows) != 0 {
		t.Fatalf("%d rows of the old agent would show up as the new one's", len(rows))
	}
}

func TestForcedSwitchThatFailsAfterTheStopEndsTheSession(t *testing.T) {
	t.Run("new agent does not start", func(t *testing.T) {
		f := newForcedSwitchFixture(t)
		f.next(errors.New("simulated boot failure"))
		f.requireStopped(t, "simulated boot failure")
	})
	t.Run("history cannot be read after the stop", func(t *testing.T) {
		f := newForcedSwitchFixture(t)
		f.next(nil)
		stop := f.old.onStop
		f.old.onStop = func() { stop(); f.reader.err = errors.New("disk I/O error") }
		f.requireStopped(t, "disk I/O error")
	})
}

func (f *forcedSwitchFixture) requireStopped(t *testing.T, cause string) {
	t.Helper()
	ctx := context.Background()
	command := switchCommand(f.sess.ID, "codex")
	command.Force = true
	_, err := f.svc.SwitchHarness(ctx, command)
	if ErrorCode(err) != "switch_stopped_session" || !strings.Contains(err.Error(), cause) {
		t.Fatalf("switch = %v", err)
	}
	if strings.Contains(err.Error(), "left intact") {
		t.Fatalf("the error claims the previous agent still runs: %v", err)
	}
	row, _ := f.db.GetSession(ctx, f.sess.ID)
	if row.Status != "stopped" || row.Backend != "antigravity" || f.mgr.IsSessionRunning(f.sess.ID) {
		t.Fatalf("row = %s/%s, running = %v", row.Status, row.Backend, f.mgr.IsSessionRunning(f.sess.ID))
	}
	if f.lanes.releasedFor != f.sess.ID {
		t.Fatal("the stopped session still holds its lane")
	}
	if segs, _ := f.db.ListSessionSegments(ctx, f.sess.ID); len(segs) != 0 {
		t.Fatalf("segments = %d", len(segs))
	}
}

// Whatever can be refused is refused while the agent still works.
func TestForcedSwitchValidatesBeforeStopping(t *testing.T) {
	f := newForcedSwitchFixture(t)
	f.next(nil)
	f.reader.err = errors.New("sftp read timeout")
	command := switchCommand(f.sess.ID, "codex")
	command.Force = true
	if _, err := f.svc.SwitchHarness(context.Background(), command); ErrorCode(err) != "transcript_read_failed" {
		t.Fatalf("switch = %v", err)
	}
	f.reader.err = nil
	command.Effort = "no-such-effort"
	if _, err := f.svc.SwitchHarness(context.Background(), command); err == nil {
		t.Fatal("unknown effort was accepted")
	}
	if f.old.stopped || !f.mgr.IsSessionRunning(f.sess.ID) || f.lanes.releasedFor != "" {
		t.Fatalf("a refused switch touched the session: stopped=%v lane=%q", f.old.stopped, f.lanes.releasedFor)
	}
}

type freshMgr struct {
	*fakeSwitchMgr
	fresh bool
}

func (m *freshMgr) SessionStartedFresh(string) bool { return m.fresh }

type fakeTurnSignals struct {
	SessionSignalPort
	activity SessionTurnActivity
}

func (s *fakeTurnSignals) SessionTurnActivity(string) SessionTurnActivity { return s.activity }
func (s *fakeTurnSignals) CloseTurnIfUnchanged(string, string, string) (SessionTurnState, SessionTurnState, error) {
	return SessionTurnState{}, SessionTurnState{}, nil
}

func TestSwitchRefusesWhenUsedConversationIsMissing(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		backend  string
		activity time.Time
		segment  *database.SessionSegment
		fresh    bool
		hooks    SessionTurnActivity
		refused  bool
	}{
		"claude, used":         {backend: "claude_code", activity: now, refused: true},
		"claude, never active": {backend: "claude_code"},
		"claude, just created and never prompted": {backend: "claude_code", activity: now, fresh: true,
			hooks: SessionTurnActivity{LastEvent: "SessionStart"}},
		"claude, created and prompted": {backend: "claude_code", activity: now, fresh: true, refused: true,
			hooks: SessionTurnActivity{LastEvent: "Stop", LastPromptAt: now}},
		"claude, resumed: hooks do not know its past": {backend: "claude_code", activity: now, refused: true,
			hooks: SessionTurnActivity{LastEvent: "SessionStart"}},
		"switched, handoff not taken yet": {backend: "claude_code", activity: now.Add(time.Hour),
			segment: &database.SessionSegment{Seq: 2, HandoffStatus: "pending", StartedAt: now}},
		"switched and prompted": {backend: "codex", refused: true,
			segment: &database.SessionSegment{Seq: 2, HandoffStatus: "delivered", StartedAt: now}},
	} {
		t.Run(name, func(t *testing.T) {
			store := newFakeSwitchStore()
			store.projects[1] = &database.Project{ID: 1, Type: "local", Path: t.TempDir(), Backend: "claude_code"}
			sess := &database.Session{ID: "s", ProjectID: 1, Backend: tc.backend, Harness: tc.backend, Status: "stopped", ProviderSessionID: "c1"}
			if tc.backend == "codex" {
				sess.Harness = "codex/app-server"
			}
			sess.LastActivityAt.Time, sess.LastActivityAt.Valid = tc.activity, !tc.activity.IsZero()
			store.sessions["s"] = sess
			if tc.segment != nil {
				store.segments["s"] = []database.SessionSegment{*tc.segment}
			}
			mgr := &freshMgr{&fakeSwitchMgr{store: store, running: map[string]bool{}}, tc.fresh}
			svc := NewSessionService(store, mgr, nil, nil, nil, nil, nil, nil, SessionCreationCollaborators{Signals: &fakeTurnSignals{activity: tc.hooks}})
			svc.SetHarnessSwitchSupport(mgr, store, &fakeSwitchTranscriptReader{})

			command := switchCommand("s", "antigravity")
			_, err := svc.SwitchHarness(context.Background(), command)
			if !tc.refused {
				if err != nil {
					t.Fatalf("switch refused: %v", err)
				}
				return
			}
			if ErrorCode(err) != "history_not_found" || mgr.calls != 0 {
				t.Fatalf("switch = %v (manager calls %d)", err, mgr.calls)
			}
			command.AllowMissingHistory = true
			res, err := svc.SwitchHarness(context.Background(), command)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(strings.Join(res.Warnings, " "), "was not found") {
				t.Fatalf("accepted loss is not reported: %q", res.Warnings)
			}
		})
	}
}

func TestSnapshotErrorsAreNotAnEmptyHistory(t *testing.T) {
	if _, err := ParseSegmentSnapshotJSON(`[{"type":"user"`); err == nil {
		t.Fatal("a damaged snapshot was read as an empty segment")
	}
	for _, empty := range []string{"", "[]"} {
		if events, err := ParseSegmentSnapshotJSON(empty); err != nil || len(events) != 0 {
			t.Fatalf("snapshot %q = %d events, %v", empty, len(events), err)
		}
	}
}

type reopenRaceManager struct {
	*phase3SessionManager
	err       error
	comesBack bool
}

func (m *reopenRaceManager) ReopenSession(context.Context, *database.Session, *database.Project, map[string]string, func(string, string) (string, error)) error {
	m.running = m.comesBack
	return m.err
}

// A reopen that loses the race to another one must not free the lane the
// winner is working in.
func TestReopenOfRunningSessionKeepsItsLane(t *testing.T) {
	for name, tc := range map[string]struct {
		err       error
		comesBack bool
		code      string
		released  bool
	}{
		"already running": {runtime.ErrSessionAlreadyRunning, false, "session_already_running", false},
		"came back":       {errors.New("boot failed"), true, "", false},
		"switched":        {runtime.ErrSessionChanged, false, "session_changed", true},
		"did not start":   {errors.New("boot failed"), false, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			_, store, lanes, effects := newIsolateFixture(t)
			store.session.Status, store.session.WorkDir = "stopped", lanes.lane.Path
			store.session.WorkspaceID.String, store.session.WorkspaceID.Valid = "ws-1", true
			mgr := &reopenRaceManager{&phase3SessionManager{}, tc.err, tc.comesBack}
			svc := NewSessionService(store, mgr, nil, nil, nil, nil, nil, effects, SessionCreationCollaborators{Workspaces: lanes})
			_, err := svc.Reopen(context.Background(), ReopenSessionCommand{SessionID: "s1", Authorization: isolateApproval()})
			if err == nil || (tc.code != "" && ErrorCode(err) != tc.code) {
				t.Fatalf("reopen = %v", err)
			}
			if (lanes.releasedFor != "") != tc.released {
				t.Fatalf("lane released = %q, want released = %v", lanes.releasedFor, tc.released)
			}
		})
	}
}

type failingSyncer struct{ err error }

func (s failingSyncer) SyncToProject(context.Context, *database.Project) error { return s.err }

func TestSwitchReportsConfigurationSyncFailure(t *testing.T) {
	store := newFakeSwitchStore()
	dir := t.TempDir()
	store.projects[1] = &database.Project{ID: 1, Type: "local", Path: dir, Backend: "claude_code"}
	store.sessions["s"] = &database.Session{ID: "s", ProjectID: 1, Backend: "claude_code", Harness: "claude_code", Status: "stopped", WorkDir: dir}
	mgr := &fakeSwitchMgr{store: store, running: map[string]bool{}}
	svc := NewSessionService(store, mgr, failingSyncer{errors.New("permission denied")}, nil, nil, nil, nil, nil)
	svc.SetHarnessSwitchSupport(mgr, store, &fakeSwitchTranscriptReader{})
	res, err := svc.SwitchHarness(context.Background(), switchCommand("s", "codex"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(res.Warnings, " "), "permission denied") {
		t.Fatalf("warnings = %q", res.Warnings)
	}
}

// A refused launch must cost nothing: with the same agent on both sides, or
// with force, the switch stops the old agent before it starts the new one, so
// the refusal has to come before the stop.
func TestLaunchPolicyRefusalLeavesTheOldAgentRunning(t *testing.T) {
	for origin, model := range map[string]string{"claude_code": "opus", "antigravity": "gemini-4-neon", "codex": "gpt-5.3-codex"} {
		t.Run(origin, func(t *testing.T) {
			f := newForcedSwitchFixtureOn(t, origin, model)
			ctx := context.Background()
			started := 0
			f.mgr.SetSwitchRunnerFactory(func(*database.Project, runtime.BackendStrategy, map[string]string, func([]byte), []string, *runtime.SessionConfig, func(string, string) (string, error)) (runtime.Runner, error) {
				started++
				return newSimApplicationRunner("new-1", true), nil
			}, -1)
			var asked []string
			f.mgr.SetLaunchPolicyCheck(func(_ context.Context, launch runtime.SwitchTargetCheck) error {
				if launch.Project.Path != f.sess.WorkDir || launch.EnvVars == nil {
					t.Errorf("policy asked about path %q, env %v", launch.Project.Path, launch.EnvVars)
				}
				asked = append(asked, launch.Project.Backend)
				return errors.New("protected credentials")
			})
			before, err := f.db.GetSession(ctx, f.sess.ID)
			if err != nil {
				t.Fatal(err)
			}
			unchanged := func(step string) {
				t.Helper()
				after, err := f.db.GetSession(ctx, f.sess.ID)
				if err != nil || !reflect.DeepEqual(before, after) {
					t.Fatalf("%s: session row changed (%v):\nbefore %+v\nafter  %+v", step, err, before, after)
				}
				segs, err := f.db.ListSessionSegments(ctx, f.sess.ID)
				if err != nil || len(segs) != 0 {
					t.Fatalf("%s: segments = %d, %v", step, len(segs), err)
				}
				if f.old.stopped || started != 0 || !f.mgr.IsSessionRunning(f.sess.ID) || f.lanes.releasedFor != "" {
					t.Fatalf("%s: old stopped=%v, new started=%d, running=%v, lane released for %q",
						step, f.old.stopped, started, f.mgr.IsSessionRunning(f.sess.ID), f.lanes.releasedFor)
				}
				if err := f.mgr.WriteToSession(f.sess.ID, []byte("still here")); err != nil {
					t.Fatalf("%s: the old agent takes no input: %v", step, err)
				}
			}
			for _, target := range []string{"claude_code", "antigravity", "codex"} {
				// Forced, in the middle of a turn, through the service.
				command := switchCommand(f.sess.ID, target)
				command.Force = true
				_, err := f.svc.SwitchHarness(ctx, command)
				if ErrorCode(err) != "launch_refused" || !strings.Contains(err.Error(), "protected credentials") {
					t.Fatalf("forced switch to %s = %v", target, err)
				}
				unchanged("forced " + target)

				// Idle, straight at the manager: it must hold the rule by itself.
				f.old.idle = true
				row, _ := f.db.GetSession(ctx, f.sess.ID)
				project, _ := f.db.GetProject(ctx, f.sess.ProjectID)
				_, err = f.mgr.SwitchSessionHarness(ctx, runtime.SwitchHarnessManagerRequest{
					Session: row, Project: project, TargetBackend: target,
					TargetModel: command.Model, TargetEffort: command.Effort, EnvVars: map[string]string{},
				})
				f.old.idle = false
				if !errors.Is(err, runtime.ErrLaunchRefused) || errors.Is(err, runtime.ErrSwitchStoppedPrevious) {
					t.Fatalf("idle switch to %s = %v", target, err)
				}
				unchanged("idle " + target)
			}
			if want := "claude_code claude_code antigravity antigravity codex codex"; strings.Join(asked, " ") != want {
				t.Fatalf("policy asked for %q, want %q", strings.Join(asked, " "), want)
			}

			// Once the policy allows it, the same switch goes through.
			f.mgr.SetLaunchPolicyCheck(func(context.Context, runtime.SwitchTargetCheck) error { return nil })
			command := switchCommand(f.sess.ID, origin)
			command.Force = true
			if _, err := f.svc.SwitchHarness(ctx, command); err != nil || !f.old.stopped || started != 1 {
				t.Fatalf("allowed switch = %v, old stopped=%v, new started=%d", err, f.old.stopped, started)
			}
		})
	}
}

// An agent that ignores the stop still writes in its worktree: the switch is
// refused and nothing of the session is let go, forced or not.
func TestSwitchRefusesToLeaveAnAgentThatDoesNotExit(t *testing.T) {
	for _, c := range []struct {
		name, target string
		idle         bool
	}{
		{"forced, another harness", "codex", false},
		{"forced, same harness", "antigravity", false},
		{"idle, same harness", "antigravity", true},
		{"idle, another harness", "codex", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			defer runtime.SetSwitchStopWaitForTest(50 * time.Millisecond)()
			f := newForcedSwitchFixture(t)
			f.old.idle = c.idle
			f.old.stubborn.Store(true)
			started := 0
			var next *simApplicationRunner
			f.mgr.SetSwitchRunnerFactory(func(*database.Project, runtime.BackendStrategy, map[string]string, func([]byte), []string, *runtime.SessionConfig, func(string, string) (string, error)) (runtime.Runner, error) {
				started++
				next = newSimApplicationRunner("new-1", true)
				return next, nil
			}, -1)
			command := switchCommand(f.sess.ID, c.target)
			command.Force = !c.idle
			_, err := f.svc.SwitchHarness(context.Background(), command)
			if ErrorCode(err) != "agent_did_not_exit" {
				t.Fatalf("switch = %v (code %q)", err, ErrorCode(err))
			}
			if next != nil && next.stopped {
				started-- // prepared next to the old agent, and discarded
			}
			row, _ := f.db.GetSession(context.Background(), f.sess.ID)
			if started != 0 || f.lanes.releasedFor != "" || !f.mgr.IsSessionRunning(f.sess.ID) || row.Status != "running" || row.Backend != "antigravity" {
				t.Fatalf("new agents = %d, lane released for %q, running = %v, row %s/%s",
					started, f.lanes.releasedFor, f.mgr.IsSessionRunning(f.sess.ID), row.Backend, row.Status)
			}
			// When it can be stopped after all, the same request goes through.
			f.old.stubborn.Store(false)
			if _, err := f.svc.SwitchHarness(context.Background(), command); err != nil || started != 1 {
				t.Fatalf("second try = %v, new agents = %d", err, started)
			}
		})
	}
}
