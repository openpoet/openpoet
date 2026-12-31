package session

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"openpoet/internal/database"
)

// within fails the test when f takes longer than the operation is allowed to.
func within(t *testing.T, limit time.Duration, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("%s did not return in %s", what, limit)
	}
}

func assertLifecycleFree(t *testing.T, mgr *Manager, sessionID string) {
	t.Helper()
	within(t, 2*time.Second, "taking the lifecycle lock", func() { mgr.BeginSessionSwitch(sessionID)() })
}

func leaseLane(t *testing.T, db *database.DB, sess *database.Session) (lane string, owner func() string) {
	t.Helper()
	ctx := context.Background()
	ws := &database.Workspace{ProjectID: sess.ProjectID, Kind: "worktree", Name: "lane", Path: t.TempDir(), Status: "ready"}
	if err := db.CreateWorkspace(ctx, ws, "test"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateSessionWorkspace(ctx, sess.ID, ws.ID, sess.WorkDir); err != nil {
		t.Fatal(err)
	}
	row, err := db.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	sess.WorkspaceID, sess.WorkDir = row.WorkspaceID, row.WorkDir
	if err := db.LeaseWorkspaceForSession(ctx, ws.ID, sess.ID); err != nil {
		t.Fatal(err)
	}
	return ws.ID, func() string {
		got, err := db.GetWorkspace(ctx, ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.LeasedBySessionID.String
	}
}

type stubbornRetirable struct {
	*neverExits
	retired bool
}

func (r *stubbornRetirable) RetireTranscript() { r.retired = true }
func (r *stubbornRetirable) ResumeTranscript() { r.retired = false }

// Between different agents too, the worktree only changes hands after the old
// agent is seen to have exited.
func TestCrossHarnessSwitchKeepsAnAgentThatDoesNotExit(t *testing.T) {
	defer SetSwitchStopWaitForTest(50 * time.Millisecond)()
	mgr, db, proj, sess := openSwitchTestManager(t)
	flushed := []string{}
	_, owner := leaseLane(t, db, sess)
	mgr.OnSessionFlush = func(id string) {
		flushed = append(flushed, id)
		if err := db.ReleaseWorkspaceLeaseBySession(context.Background(), id); err != nil {
			t.Error(err)
		}
	}
	old := &stubbornRetirable{neverExits: newNeverExits(sess.ProviderSessionID)}
	r, rs, dir := registerStubbornRunner(t, mgr, sess, "claude_code", old.neverExits, old)
	next := newFakeSwitchRunner("codex", true)
	marker := filepath.Join(proj.Path, "replacement")
	next.startHook = func(context.Context) error {
		return os.WriteFile(marker, []byte("started"), 0600)
	}
	stageRunner(mgr, next)
	_, err := mgr.SwitchSessionHarness(context.Background(), switchRequest(sess, proj, "codex"))
	if !errors.Is(err, ErrAgentDidNotExit) || errors.Is(err, ErrSwitchStoppedPrevious) {
		t.Fatalf("switch = %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("replacement wrote into the live worktree: %v", err)
	}
	if next.committed || old.retired {
		t.Fatalf("new agent committed=%v stopped=%v, old transcript retired=%v", next.committed, next.stopped, old.retired)
	}
	if segs, _ := db.ListSessionSegments(context.Background(), sess.ID); len(segs) != 0 {
		t.Fatalf("segments = %d", len(segs))
	}
	assertLifecycleFree(t, mgr, sess.ID)
	if got := owner(); got != sess.ID {
		t.Errorf("monitored owner = %q", got)
	}
	assertStillOwned(t, mgr, db, rs, r, dir, &flushed)
	if got := owner(); got != "" {
		t.Errorf("lease after monitored exit = %q", got)
	}
}

// deafAgent reads nothing any more: every write to it, and the Stop that
// needs one, blocks until its process dies. Only Kill reaches it.
type deafAgent struct {
	*fakeSwitchRunner
	immortal bool
}

func (r *deafAgent) Write([]byte) (int, error) { <-r.done; return 0, errors.New("gone") }
func (r *deafAgent) Stop() error               { <-r.done; return nil }
func (r *deafAgent) Kill() {
	if !r.immortal {
		_ = r.fakeSwitchRunner.Stop()
	}
}

func TestADeafAgentIsKilledWithinTheDeadline(t *testing.T) {
	stops := map[string]func(*Manager, *database.Project, *database.Session) error{
		"stop": func(m *Manager, _ *database.Project, s *database.Session) error {
			return m.StopSession(context.Background(), s.ID)
		},
		"interrupt": func(m *Manager, _ *database.Project, s *database.Session) error {
			return m.InterruptForSwitch(context.Background(), s.ID)
		},
		"same harness": func(m *Manager, p *database.Project, s *database.Session) error {
			_, err := m.SwitchSessionHarness(context.Background(), switchRequest(s, p, "claude_code"))
			return err
		},
		"another harness": func(m *Manager, p *database.Project, s *database.Session) error {
			_, err := m.SwitchSessionHarness(context.Background(), switchRequest(s, p, "codex"))
			return err
		},
	}
	for name, stop := range stops {
		for _, immortal := range []bool{false, true} {
			t.Run(name+map[bool]string{false: ", dies when killed", true: ", survives"}[immortal], func(t *testing.T) {
				defer SetSwitchStopWaitForTest(50 * time.Millisecond)()
				mgr, _, proj, sess := openSwitchTestManager(t)
				old := &deafAgent{newFakeSwitchRunner("claude-orig-uuid", false), immortal}
				t.Cleanup(func() { _ = old.fakeSwitchRunner.Stop() })
				rs := registerLive(mgr, sess, old)
				go mgr.monitorSession(sess.ID, rs)
				stageRunner(mgr, newFakeSwitchRunner("new", true))
				within(t, 8*time.Second, name, func() {
					err := stop(mgr, proj, sess)
					if immortal != errors.Is(err, ErrAgentDidNotExit) || (!immortal && err != nil) {
						t.Errorf("%s = %v", name, err)
					}
				})
				assertLifecycleFree(t, mgr, sess.ID)
				if immortal && !mgr.IsSessionRunning(sess.ID) {
					t.Fatal("the session lost an agent that still runs")
				}
			})
		}
	}
}

// Going down must not wait for an agent that ignores it.
func TestStopAllDoesNotWaitForADeafAgent(t *testing.T) {
	defer SetSwitchStopWaitForTest(50 * time.Millisecond)()
	mgr, _, _, sess := openSwitchTestManager(t)
	old := &deafAgent{newFakeSwitchRunner("x", false), true}
	t.Cleanup(func() { _ = old.fakeSwitchRunner.Stop() })
	registerLive(mgr, sess, old)
	within(t, 5*time.Second, "StopAll", mgr.StopAll)
	within(t, 5*time.Second, "StopAllForRestart", mgr.StopAllForRestart)
}

// A replacement that fails to come up and does not exit either is in the same
// worktree: the lane waits for its exit.
func TestDiscardedAgentThatDoesNotExitHoldsTheLane(t *testing.T) {
	defer SetSwitchStopWaitForTest(50 * time.Millisecond)()
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	mgr.OnSessionFlush = func(id string) { _ = db.ReleaseWorkspaceLeaseBySession(ctx, id) }
	lane, owner := leaseLane(t, db, sess)
	old := newFakeSwitchRunner("claude-orig-uuid", false)
	rs := registerLive(mgr, sess, old)
	go mgr.monitorSession(sess.ID, rs)
	next := &deafAgent{newFakeSwitchRunner("new", true), true}
	next.startErr = errors.New("never became ready")
	mgr.switchRunnerFactory = func(*database.Project, BackendStrategy, map[string]string, func([]byte), []string, *SessionConfig, func(string, string) (string, error)) (Runner, error) {
		return next, nil
	}
	within(t, 8*time.Second, "switch", func() {
		if _, err := mgr.SwitchSessionHarness(ctx, switchRequest(sess, proj, "codex")); err == nil {
			t.Error("the switch went through")
		}
	})
	if err := mgr.StopSession(ctx, sess.ID); !errors.Is(err, ErrSessionNotRunning) {
		t.Fatal(err)
	}
	if err := db.LeaseWorkspaceForSession(ctx, lane, "another-session"); err == nil {
		t.Fatalf("the lane went to another session with an agent alive in it (owner %q)", owner())
	}
	row, _ := db.GetSession(ctx, sess.ID)
	configs := captureReopen(mgr)
	if err := mgr.ReopenSession(ctx, row, proj, nil, nil); !errors.Is(err, ErrAgentDidNotExit) || len(*configs) != 0 {
		t.Fatalf("reopen next to a live agent = %v", err)
	}
	_ = next.fakeSwitchRunner.Stop() // it exits at last
	deadline := time.Now().Add(5 * time.Second)
	for owner() != "" {
		if time.Now().After(deadline) {
			t.Fatalf("the lane is still held by %q after the exit", owner())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Only the commit of a switch gives the session the new agent's conversation:
// a switch that fails after the new thread started leaves the old one.
func TestStagedOrReplacedAgentDoesNotRecordItsConversation(t *testing.T) {
	_, db, _, sess := openSwitchTestManager(t)
	stored := func() string {
		row, _ := db.GetSession(context.Background(), sess.ID)
		return row.ProviderSessionID
	}
	started := func(id string) json.RawMessage {
		return json.RawMessage(`{"thread":{"id":"` + id + `"}}`)
	}
	r := &CodexRunner{cfg: &SessionConfig{SessionID: sess.ID}, db: db, staging: true}
	r.handleNotification("thread/started", started("staged"))
	if got := stored(); got != "claude-orig-uuid" {
		t.Fatalf("a staged agent recorded %q", got)
	}
	r.switchCodexThread("staged-2")
	if got := stored(); got != "claude-orig-uuid" {
		t.Fatalf("a staged agent recorded %q", got)
	}
	r.CommitStaging()
	r.handleNotification("thread/started", started("live"))
	if got := stored(); got != "live" {
		t.Fatalf("the session's agent recorded %q", got)
	}
	r.RetireTranscript()
	r.handleNotification("thread/started", started("late"))
	if got := stored(); got != "live" {
		t.Fatalf("a replaced agent recorded %q", got)
	}
}

func TestLateProviderSessionReportIsIgnored(t *testing.T) {
	mgr, db, _, sess := openSwitchTestManager(t)
	ctx := context.Background()
	stored := func() string {
		row, _ := db.GetSession(ctx, sess.ID)
		return row.ProviderSessionID
	}
	release := mgr.BeginSessionSwitch(sess.ID)
	mgr.PersistProviderSessionID(ctx, sess.ID, "during", "Claude")
	release()
	mgr.PersistProviderSessionID(ctx, sess.ID, "other-agent", "OpenCode")
	if got := stored(); got != "claude-orig-uuid" {
		t.Fatalf("recorded %q", got)
	}
	mgr.PersistProviderSessionID(ctx, sess.ID, "resumed", "Claude")
	if got := stored(); got != "resumed" {
		t.Fatalf("the session's own report was lost: %q", got)
	}
}

// Of two reopens, the first may fail and free the lane both took before the
// lock. The one that starts an agent has to hold the lane by then.
func TestReopenTakesItsLaneUnderTheLock(t *testing.T) {
	for _, restore := range []bool{false, true} {
		for _, scene := range []string{"freed", "taken", "start fails"} {
			t.Run(map[bool]string{false: "reopen, ", true: "restore, "}[restore]+scene, func(t *testing.T) {
				mgr, db, proj, sess := openSwitchTestManager(t)
				ctx := context.Background()
				lane, owner := leaseLane(t, db, sess)
				if err := db.ReleaseWorkspaceLeaseBySession(ctx, sess.ID); err != nil {
					t.Fatal(err)
				}
				want := sess.ID
				if scene == "taken" {
					want = "another-session"
					if err := db.LeaseWorkspaceForSession(ctx, lane, want); err != nil {
						t.Fatal(err)
					}
				}
				ownerAtStart, started := "", 0
				mgr.reopenRunnerFactory = func(*database.Project, BackendStrategy, map[string]string, func([]byte), []string, *SessionConfig, func(string, string) (string, error)) (Runner, error) {
					r := newFakeSwitchRunner("native", false)
					r.startHook = func(context.Context) error { started++; ownerAtStart = owner(); return nil }
					if scene == "start fails" {
						r.startErr = errors.New("no")
					}
					return r, nil
				}
				if !restore {
					if err := db.EndSession(ctx, sess.ID, "stopped"); err != nil {
						t.Fatal(err)
					}
				}
				reopen := mgr.ReopenSession
				if restore {
					reopen = mgr.RestoreSession
				}
				err := reopen(ctx, sess, proj, map[string]string{}, nil)
				switch scene {
				case "freed":
					if err != nil || ownerAtStart != sess.ID || owner() != sess.ID {
						t.Fatalf("reopen = %v, lane at start %q, now %q", err, ownerAtStart, owner())
					}
				case "taken":
					if err == nil || started != 0 || owner() != want {
						t.Fatalf("reopen = %v, agents = %d, lane %q", err, started, owner())
					}
				default:
					if err == nil || owner() != "" {
						t.Fatalf("reopen = %v, lane left to %q", err, owner())
					}
				}
			})
		}
	}
}
