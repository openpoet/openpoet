package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"openpoet/internal/database"
)

// survivor is an agent that outlives its connection and ignores the polite
// signals. The deadline only keeps a failed test from leaving it behind.
const survivor = `trap '' HUP INT TERM PIPE
echo $$ > "$HOME/agent-pid"
i=0; while [ $i -lt 300 ]; do sleep 0.2; i=$((i+1)); done
`

func (h *shellSSHHost) agentAlive(t *testing.T) (alive func() bool) {
	t.Helper()
	pid := 0
	for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the agent never started")
		}
		raw, _ := os.ReadFile(filepath.Join(h.home, "agent-pid"))
		pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	return func() bool {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		return err == nil && !strings.Contains(string(stat), ") Z ")
	}
}

func skipWithoutProc(t *testing.T) {
	if _, err := os.Stat("/proc/self/stat"); err != nil {
		t.Skip("needs /proc")
	}
}

func startSurvivor(t *testing.T, host *shellSSHHost, sessionID string) *RemoteRunner {
	t.Helper()
	r, err := NewRemoteRunner(host.project(t, "claude_code"), map[string]string{"OPENPOET_SESSION_ID": sessionID}, func([]byte) {}, fakeDecrypt, nil)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// A remote agent that ignores Ctrl+C is stopped through a second channel, and
// only that makes its exit confirmed.
func TestRemoteStopConfirmsTheExit(t *testing.T) {
	skipWithoutProc(t)
	host := startShellSSHHost(t)
	host.installAgent(t, "claude", survivor)
	r := startSurvivor(t, host, "session-1")
	if err := r.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	alive := host.agentAlive(t)
	if r.ExitConfirmed() {
		t.Fatal("exit confirmed with the agent running")
	}
	if !stopWithin("session-1", r, func() {}, 10*time.Second) || !r.ExitConfirmed() || alive() {
		t.Fatalf("confirmed=%v alive=%v", r.ExitConfirmed(), alive())
	}
}

// The connection drops and the agent goes on. The lane stays held, against the
// ordinary release and the sweep at start, until the session comes back: that
// stops what was left, and the lane is an ordinary lease again.
func TestLostRemoteAgentHoldsTheLaneUntilItIsGone(t *testing.T) {
	skipWithoutProc(t)
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `UPDATE projects SET type = 'remote' WHERE id = ?`, proj.ID); err != nil {
		t.Fatal(err)
	}
	mgr.OnSessionFlush = func(id string) { _ = db.ReleaseWorkspaceLeaseBySession(ctx, id) }
	lane, owner := leaseLane(t, db, sess)
	host := startShellSSHHost(t)
	host.installAgent(t, "claude", survivor)
	first := startSurvivor(t, host, sess.ID)
	if err := mgr.startRunner(ctx, sess, first, false); err != nil {
		t.Fatal(err)
	}
	rs := registerLive(mgr, sess, first)
	rs.remote = true
	go mgr.monitorSession(sess.ID, rs)
	alive := host.agentAlive(t)

	first.Kill() // the connection goes away under it
	<-rs.monitoredDone
	if !alive() {
		t.Fatal("setup: the agent did not outlive its connection")
	}
	// The same after a crash of the service, which leaves an ordinary lease.
	if err := db.ConfirmWorkspaceLease(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	if held, err := db.HoldRemoteLeasesAfterRestart(ctx); held != 1 || err != nil {
		t.Fatalf("held at start = %d, %v", held, err)
	}
	if _, err := db.ReleaseOrphanWorkspaceLeases(ctx); err != nil {
		t.Fatal(err)
	}
	if owner() != database.UnconfirmedLeaseOwner(sess.ID) || db.LeaseWorkspaceForSession(ctx, lane, "another-session") == nil {
		t.Fatalf("lane owner = %q with the agent alive", owner())
	}

	second := startSurvivor(t, host, sess.ID)
	mgr.reopenRunnerFactory = func(*database.Project, BackendStrategy, map[string]string, func([]byte), []string, *SessionConfig, func(string, string) (string, error)) (Runner, error) {
		return second, nil
	}
	row, _ := db.GetSession(ctx, sess.ID)
	if err := mgr.ReopenSession(ctx, row, proj, map[string]string{}, nil); err != nil {
		t.Fatal(err)
	}
	if alive() || owner() != sess.ID {
		t.Fatalf("after reopening: old agent alive=%v, lane owner %q", alive(), owner())
	}
	if err := db.ConfirmRemoteExit(ctx, sess.ID, first.launchID); err != nil {
		t.Fatal(err)
	}
	if launch, confirmed, err := db.RemoteLaunch(ctx, sess.ID); err != nil || launch != second.launchID || confirmed {
		t.Fatalf("stale confirmation changed live launch %q: confirmed=%v err=%v", launch, confirmed, err)
	}
	if err := mgr.StopSession(ctx, sess.ID); err != nil || owner() != "" {
		t.Fatalf("stop = %v, lane owner %q", err, owner())
	}
	if launch, confirmed, err := db.RemoteLaunch(ctx, sess.ID); err != nil || launch != second.launchID || !confirmed {
		t.Fatalf("stopped launch %q: confirmed=%v err=%v", launch, confirmed, err)
	}
}

// A session started by a build that kept no launch record comes back with its
// lane on the first start of this one, and is held like any other from then on.
func TestSessionWithoutLaunchRecordIsRestoredWithItsLane(t *testing.T) {
	skipWithoutProc(t)
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `UPDATE projects SET type = 'remote' WHERE id = ?`, proj.ID); err != nil {
		t.Fatal(err)
	}
	lane, owner := leaseLane(t, db, sess)
	// What a stop of the whole service leaves: the row live, its lane leased.
	if held, err := db.HoldRemoteLeasesAfterRestart(ctx); held != 0 || err != nil {
		t.Fatalf("held at start = %d, %v", held, err)
	}
	if _, err := db.ReleaseOrphanWorkspaceLeases(ctx); err != nil {
		t.Fatal(err)
	}
	if owner() != sess.ID || db.LeaseWorkspaceForSession(ctx, lane, "another-session") == nil {
		t.Fatalf("lane owner = %q", owner())
	}
	host := startShellSSHHost(t)
	host.installAgent(t, "claude", survivor)
	runner := startSurvivor(t, host, sess.ID)
	mgr.reopenRunnerFactory = func(*database.Project, BackendStrategy, map[string]string, func([]byte), []string, *SessionConfig, func(string, string) (string, error)) (Runner, error) {
		return runner, nil
	}
	// The restore marks the row stopped before reopening it.
	if err := db.EndSession(ctx, sess.ID, "stopped"); err != nil {
		t.Fatal(err)
	}
	row, _ := db.GetSession(ctx, sess.ID)
	if err := mgr.ReopenSession(ctx, row, proj, map[string]string{}, nil); err != nil {
		t.Fatal(err)
	}
	if owner() != sess.ID {
		t.Fatalf("lane owner after restoring = %q", owner())
	}
	if held, err := db.HoldRemoteLeasesAfterRestart(ctx); held != 1 || err != nil {
		t.Fatalf("held at the next start = %d, %v", held, err)
	}
	// An agent seen to exit has nothing left to hold the lane for.
	if err := db.ConfirmWorkspaceLease(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.ConfirmRemoteExit(ctx, sess.ID, runner.launchID); err != nil {
		t.Fatal(err)
	}
	if held, err := db.HoldRemoteLeasesAfterRestart(ctx); held != 0 || err != nil {
		t.Fatalf("held after a confirmed exit = %d, %v", held, err)
	}
	if err := mgr.StopSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
}

// The host answers that an earlier agent could not be stopped: the new one does
// not start, and the lane is not let go with the failed reopen.
func TestReopenNextToAnUnstoppableAgentHoldsTheLane(t *testing.T) {
	mgr, db, proj, sess := openSwitchTestManager(t)
	ctx := context.Background()
	_, owner := leaseLane(t, db, sess)
	if err := db.EndSession(ctx, sess.ID, "stopped"); err != nil {
		t.Fatal(err)
	}
	mgr.reopenRunnerFactory = func(*database.Project, BackendStrategy, map[string]string, func([]byte), []string, *SessionConfig, func(string, string) (string, error)) (Runner, error) {
		r := newFakeSwitchRunner("native", false)
		r.startErr = fmt.Errorf("%w: earlier agent", ErrAgentDidNotExit)
		return r, nil
	}
	if err := mgr.ReopenSession(ctx, sess, proj, map[string]string{}, nil); !errors.Is(err, ErrAgentDidNotExit) {
		t.Fatalf("reopen = %v", err)
	}
	if owner() != database.UnconfirmedLeaseOwner(sess.ID) {
		t.Fatalf("lane owner = %q", owner())
	}
}

// lostAgent ends like a dropped connection: Done, but nothing known of it.
type lostAgent struct{ *fakeSwitchRunner }

func (lostAgent) ExitConfirmed() bool { return false }

func TestSwitchDoesNotHandOverTheLaneOfALostAgent(t *testing.T) {
	for _, target := range []string{"claude_code", "codex"} {
		t.Run(target, func(t *testing.T) {
			mgr, db, proj, sess := openSwitchTestManager(t)
			ctx := context.Background()
			mgr.OnSessionFlush = func(id string) { _ = db.ReleaseWorkspaceLeaseBySession(ctx, id) }
			_, owner := leaseLane(t, db, sess)
			rs := registerLive(mgr, sess, lostAgent{newFakeSwitchRunner("claude-orig-uuid", false)})
			go mgr.monitorSession(sess.ID, rs)
			next := newFakeSwitchRunner("new", true)
			stageRunner(mgr, next)
			_, err := mgr.SwitchSessionHarness(ctx, switchRequest(sess, proj, target))
			row, _ := db.GetSession(ctx, sess.ID)
			if !errors.Is(err, ErrAgentExitUnconfirmed) || next.committed || row.Status != "stopped" || row.Backend != "claude_code" {
				t.Fatalf("switch = %v, committed=%v, row %s/%s", err, next.committed, row.Backend, row.Status)
			}
			if owner() != database.UnconfirmedLeaseOwner(sess.ID) {
				t.Fatalf("lane owner = %q", owner())
			}
		})
	}
}

// While a session is being created its lane still carries the reservation.
func TestHoldCoversTheReservationOfACreation(t *testing.T) {
	_, db, _, sess := openSwitchTestManager(t)
	ctx := context.Background()
	lane, owner := leaseLane(t, db, sess)
	_ = db.ReleaseWorkspaceLeaseBySession(ctx, sess.ID)
	if err := db.ReserveWorkspace(ctx, lane, "tok"); err != nil {
		t.Fatal(err)
	}
	if held, err := db.HoldWorkspaceLease(ctx, sess.ID); !held || err != nil {
		t.Fatalf("held = %v, %v", held, err)
	}
	if err := db.ReleaseWorkspaceReservation(ctx, lane, "tok"); err != nil || owner() != database.UnconfirmedLeaseOwner(sess.ID) {
		t.Fatalf("release = %v, owner %q", err, owner())
	}
	// A local agent does not outlive the service: the sweep at start frees it.
	if err := db.EndSession(ctx, sess.ID, "error"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ReleaseOrphanWorkspaceLeases(ctx); err != nil || owner() != "" {
		t.Fatalf("sweep = %v, owner %q", err, owner())
	}
}

// The search for the conversation of a terminal agent goes on for seconds; once
// that agent is gone it must not name the conversation of the next one.
func TestConversationSearchEndsWithItsAgent(t *testing.T) {
	mgr, _, _, sess := openSwitchTestManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	within(t, time.Second, "the search", func() {
		mgr.captureCodexProviderSessionID(ctx, sess.ID, t.TempDir(), map[string]string{"CODEX_HOME": t.TempDir()}, time.Now())
	})
}

// The structured runner over SSH: closing its input is the polite stop, and an
// app-server that ignores it is stopped and confirmed the same way.
func TestRemoteCodexStopConfirmsTheExit(t *testing.T) {
	skipWithoutProc(t)
	host := startShellSSHHost(t)
	host.installAgent(t, "codex", "trap '' HUP INT TERM PIPE\necho $$ > \"$HOME/agent-pid\"\n"+exposureAppServer+"i=0; while [ $i -lt 300 ]; do sleep 0.2; i=$((i+1)); done\n")
	r, err := NewRemoteCodexRunner(host.project(t, "codex"), map[string]string{"OPENPOET_SESSION_ID": "session-1"}, func([]byte) {}, &SessionConfig{SessionID: "session-1"}, nil, nil, fakeDecrypt)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	alive := host.agentAlive(t)
	if !stopWithin("session-1", r, func() {}, 10*time.Second) || !r.ExitConfirmed() || alive() {
		t.Fatalf("confirmed=%v alive=%v", r.ExitConfirmed(), alive())
	}
}

func TestReopenRefusesLostSSHAgentWithoutPID(t *testing.T) {
	for _, lane := range []bool{true, false} {
		t.Run(fmt.Sprintf("lane=%v", lane), func(t *testing.T) { checkLostSSHAgentWithoutPID(t, lane) })
	}
}

func checkLostSSHAgentWithoutPID(t *testing.T, lane bool) {
	skipWithoutProc(t)
	ctx := context.Background()
	mgr, db, _, sess := openSwitchTestManager(t)
	owner := func() string { return "" }
	want := ""
	if lane {
		_, owner = leaseLane(t, db, sess)
		want = database.UnconfirmedLeaseOwner(sess.ID)
	}
	mgr.OnSessionFlush = func(id string) { _ = db.ReleaseWorkspaceLeaseBySession(ctx, id) }
	host := startShellSSHHost(t)
	host.installAgent(t, "claude", survivor)
	first := startSurvivor(t, host, sess.ID)
	if err := mgr.startRunner(ctx, sess, first, false); err != nil {
		t.Fatal(err)
	}
	rs := registerLive(mgr, sess, first)
	rs.remote = true
	go mgr.monitorSession(sess.ID, rs)
	alive := host.agentAlive(t)
	first.Kill()
	<-rs.monitoredDone
	if !alive() || owner() != want {
		t.Fatal("expected a surviving agent with its lane held")
	}
	record := filepath.Join(host.home, remoteLaunchDir, "agent-"+sess.ID+"-"+first.launchID)
	if err := os.Remove(record); err != nil {
		t.Fatal(err)
	}
	// An unrelated dead launch must never count as proof about the survivor.
	if err := os.WriteFile(filepath.Join(host.home, remoteLaunchDir, "agent-"+sess.ID+"-older"), []byte("99999999 1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mgr = NewManager(db, mgr.hub, "127.0.0.1:0")
	proj := host.project(t, "claude_code")
	proj.Type = "remote"
	mgr.reopenRunnerFactory = func(*database.Project, BackendStrategy, map[string]string, func([]byte), []string, *SessionConfig, func(string, string) (string, error)) (Runner, error) {
		return startSurvivor(t, host, sess.ID), nil
	}
	row, err := db.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	err = mgr.ReopenSession(ctx, row, proj, map[string]string{}, fakeDecrypt)
	if err == nil {
		defer mgr.StopSession(ctx, sess.ID)
	}
	if !errors.Is(err, ErrAgentDidNotExit) || !alive() || mgr.IsSessionRunning(sess.ID) || owner() != want {
		t.Fatalf("reopen = %v, first alive=%v, replacement registered=%v, owner=%q", err, alive(), mgr.IsSessionRunning(sess.ID), owner())
	}
}

// After a server restart the manager has only the persisted lease.
func TestSwitchWithHeldLaneRequiresRemoteProof(t *testing.T) {
	ctx := context.Background()
	mgr, db, _, sess := openSwitchTestManager(t)
	_, owner := leaseLane(t, db, sess)
	if err := db.EndSession(ctx, sess.ID, "stopped"); err != nil {
		t.Fatal(err)
	}
	if held, err := db.HoldWorkspaceLease(ctx, sess.ID); !held || err != nil {
		t.Fatalf("hold = %v, %v", held, err)
	}
	host := startShellSSHHost(t)
	host.installAgent(t, "codex", exposureAppServer)
	proj := host.project(t, "claude_code")
	proj.Type = "remote"
	req := switchRequest(sess, proj, "codex")
	req.DecryptFunc = fakeDecrypt
	req.EnvVars = map[string]string{"OPENPOET_SESSION_ID": sess.ID}
	if _, err := mgr.SwitchSessionHarness(ctx, req); !errors.Is(err, ErrAgentExitUnconfirmed) {
		if err == nil {
			_ = mgr.StopSession(ctx, sess.ID)
		}
		t.Fatalf("switch without proof = %v", err)
	}
	if got := owner(); got != database.UnconfirmedLeaseOwner(sess.ID) {
		t.Fatalf("owner = %q", got)
	}
}

func TestSwitchToRemoteCodexCommitsTranscriptAndGuardsTurn(t *testing.T) {
	ctx := context.Background()
	mgr, db, _, sess := openSwitchTestManager(t)
	host := startShellSSHHost(t)
	host.installAgent(t, "codex", exposureAppServer)
	proj := host.project(t, "claude_code")
	proj.Type = "remote"
	req := switchRequest(sess, proj, "codex")
	req.DecryptFunc = fakeDecrypt
	req.EnvVars = map[string]string{"OPENPOET_SESSION_ID": sess.ID}
	res, err := mgr.SwitchSessionHarness(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.StopSession(ctx, sess.ID)
	mgr.mu.RLock()
	r := mgr.sessions[sess.ID].runner.(*RemoteCodexRunner)
	mgr.mu.RUnlock()
	row, err := db.GetSession(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.ProviderSessionID != "thread-1" || res.OpenedSegment.ProviderSessionID != "thread-1" {
		t.Errorf("session=%q segment=%q inner=%q", row.ProviderSessionID, res.OpenedSegment.ProviderSessionID, r.inner.ProviderSessionID())
	}
	write := func(text string) int64 {
		r.inner.addCodexTranscriptBlock("assistant", text, "", "", "")
		n, err := db.GetMaxCodexTranscriptRowID(ctx, sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	n := write("first reply")
	if n == 0 {
		t.Error("no transcript after commit")
	}
	if tr, ok := any(r).(TranscriptRetirer); ok {
		tr.RetireTranscript()
		if write("late reply") != n {
			t.Error("retired transcript changed")
		}
		tr.ResumeTranscript()
		if write("resumed reply") <= n {
			t.Error("transcript did not resume")
		}
	} else {
		t.Error("missing transcript controls")
	}
	r.inner.handleNotification("turn/started", []byte(`{"turn":{"id":"busy"}}`))
	if !mgr.IsSessionBusy(sess.ID) {
		t.Error("active remote turn not visible to switch")
	}
}
