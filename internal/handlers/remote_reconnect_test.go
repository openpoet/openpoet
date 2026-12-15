package handlers

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"openpoet/internal/database"
)

// reconnectHarness drives a RemoteReconnector with a fake clock: sleep
// advances it, restore answers from a script.
type reconnectHarness struct {
	mu       sync.Mutex
	now      time.Time
	status   map[string]string
	running  map[string]bool
	attempts []time.Duration // clock offset of each restore
	ends     []string
	restore  func(at time.Duration, sess *database.Session) error
	start    time.Time
	r        *RemoteReconnector
}

func newReconnectHarness() *reconnectHarness {
	h := &reconnectHarness{
		now:     time.Date(2026, 12, 15, 4, 21, 10, 0, time.UTC),
		status:  map[string]string{},
		running: map[string]bool{},
	}
	h.start = h.now
	h.r = &RemoteReconnector{
		restore: func(_ context.Context, sess *database.Session) error {
			h.mu.Lock()
			at := h.now.Sub(h.start)
			h.attempts = append(h.attempts, at)
			restore := h.restore
			h.mu.Unlock()
			err := restore(at, sess)
			h.mu.Lock()
			if err == nil {
				h.status[sess.ID] = "running"
				h.running[sess.ID] = true
			} else {
				h.status[sess.ID] = "stopped" // AutoRestoreSession ends the row first
			}
			h.mu.Unlock()
			return err
		},
		getSession: func(_ context.Context, id string) (*database.Session, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			status, ok := h.status[id]
			if !ok {
				return nil, errors.New("not found")
			}
			return &database.Session{ID: id, Status: status}, nil
		},
		endSession: func(_ context.Context, id, status string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.status[id] = status
			h.ends = append(h.ends, status)
			return nil
		},
		isRunning: func(id string) bool { h.mu.Lock(); defer h.mu.Unlock(); return h.running[id] },
		sleep:     func(d time.Duration) { h.mu.Lock(); h.now = h.now.Add(d); h.mu.Unlock() },
		now:       func() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.now },
		delays:    remoteReconnectDelays,
		maxDrops:  remoteReconnectMaxDrops,
		dropSpan:  remoteReconnectDropWindow,
		inFlight:  map[string]bool{},
		redropped: map[string]bool{},
		drops:     map[string][]time.Time{},
		logPrefix: "[test]",
	}
	return h
}

func reopenErr(id, msg string) error {
	return &restoreReopenError{sessionID: id, err: errors.New(msg)}
}

// A Codex resume after a stalled drop: the old remote app-server keeps the
// thread's writer lock until the remote sshd drops its TCP connection
// (~16 min after the drop). The old handler tried once at +5s and ended the
// session; the retries now outlast the lock.
func TestRemoteReconnectOutlastsStaleCodexWriter(t *testing.T) {
	h := newReconnectHarness()
	const id = "codex-session"
	h.status[id] = "running"
	h.restore = func(at time.Duration, _ *database.Session) error {
		if at < 16*time.Minute+28*time.Second {
			return reopenErr(id, "failed to start runner: resume codex thread thread-1: thread thread-1 already has an active writer")
		}
		return nil
	}
	if !h.r.Dropped(id) {
		t.Fatal("drop not taken over")
	}
	h.r.wg.Wait()
	if !h.running[id] || h.status[id] != "running" {
		t.Fatalf("session not reconnected: status=%s attempts=%v", h.status[id], h.attempts)
	}
	if got := len(h.attempts); got != 8 || h.attempts[0] != 5*time.Second {
		t.Fatalf("attempts at %v", h.attempts)
	}
}

// One SSH failure (dial i/o timeout, "failed to
// start command: EOF") no longer ends the session.
func TestRemoteReconnectRetriesTransientSSHFailures(t *testing.T) {
	h := newReconnectHarness()
	const id = "claude-session"
	h.status[id] = "running"
	failures := 2
	h.restore = func(time.Duration, *database.Session) error {
		if failures > 0 {
			failures--
			return reopenErr(id, "failed to start runner: failed to connect to SSH server: dial tcp 192.0.2.7:2222: i/o timeout")
		}
		return nil
	}
	h.r.Dropped(id)
	h.r.wg.Wait()
	if len(h.attempts) != 3 || h.status[id] != "running" {
		t.Fatalf("attempts=%v status=%s", h.attempts, h.status[id])
	}
	if want := []time.Duration{5 * time.Second, 20 * time.Second, 50 * time.Second}; fmt.Sprint(h.attempts) != fmt.Sprint(want) {
		t.Fatalf("attempts at %v, want %v", h.attempts, want)
	}
	// Between attempts the row says "error", not "stopped" (the user's stop).
	if fmt.Sprint(h.ends) != "[error error]" {
		t.Fatalf("ends = %v", h.ends)
	}
}

// A second drop minutes after a reconnect used to be
// refused (one attempt per 10 minutes) and the session ended at once.
func TestRemoteReconnectTakesRepeatedDropsUntilFlapping(t *testing.T) {
	h := newReconnectHarness()
	const id = "flapping-session"
	h.restore = func(time.Duration, *database.Session) error { return nil }
	for drop := 1; drop <= remoteReconnectMaxDrops; drop++ {
		h.mu.Lock()
		h.status[id] = "running"
		h.running[id] = false
		h.now = h.now.Add(2 * time.Minute)
		h.mu.Unlock()
		if !h.r.Dropped(id) {
			t.Fatalf("drop %d refused", drop)
		}
		h.r.wg.Wait()
	}
	h.mu.Lock()
	h.running[id] = false
	h.mu.Unlock()
	if h.r.Dropped(id) {
		t.Fatalf("drop %d inside %s should end the session", remoteReconnectMaxDrops+1, remoteReconnectDropWindow)
	}
	// Once the window has passed the session is eligible again.
	h.mu.Lock()
	h.now = h.now.Add(remoteReconnectDropWindow)
	h.mu.Unlock()
	if !h.r.Dropped(id) {
		t.Fatal("drop after the window refused")
	}
	h.r.wg.Wait()
}

func TestRemoteReconnectStopsOnPermanentErrorOrUserStop(t *testing.T) {
	t.Run("permanent error", func(t *testing.T) {
		h := newReconnectHarness()
		h.status["s"] = "running"
		h.restore = func(time.Duration, *database.Session) error {
			return errors.New("project not found (may have been deleted)")
		}
		h.r.Dropped("s")
		h.r.wg.Wait()
		if len(h.attempts) != 1 || h.status["s"] != "error" {
			t.Fatalf("attempts=%v status=%s", h.attempts, h.status["s"])
		}
	})
	t.Run("user stopped during backoff", func(t *testing.T) {
		h := newReconnectHarness()
		h.status["s"] = "running"
		h.restore = func(time.Duration, *database.Session) error { return reopenErr("s", "EOF") }
		h.r.sleep = func(d time.Duration) {
			h.mu.Lock()
			if len(h.attempts) == 1 {
				h.status["s"] = "stopped"
			}
			h.mu.Unlock()
		}
		h.r.Dropped("s")
		h.r.wg.Wait()
		if len(h.attempts) != 1 || h.status["s"] != "stopped" {
			t.Fatalf("attempts=%v status=%s", h.attempts, h.status["s"])
		}
	})
	t.Run("reopened by hand during backoff", func(t *testing.T) {
		h := newReconnectHarness()
		h.status["s"] = "running"
		h.restore = func(time.Duration, *database.Session) error { return reopenErr("s", "EOF") }
		h.r.sleep = func(d time.Duration) {
			h.mu.Lock()
			if len(h.attempts) == 1 {
				h.status["s"], h.running["s"] = "running", true
			}
			h.mu.Unlock()
		}
		h.r.Dropped("s")
		h.r.wg.Wait()
		if len(h.attempts) != 1 {
			t.Fatalf("attempts=%v", h.attempts)
		}
	})
}

// A runner that dies right after the loop restored it is reconnected again
// by the same loop instead of being left "running" with no runner.
func TestRemoteReconnectHandlesDropWhileFinishing(t *testing.T) {
	h := newReconnectHarness()
	h.status["s"] = "running"
	restores := 0
	h.restore = func(time.Duration, *database.Session) error {
		restores++
		if restores == 1 {
			// The restored runner dies at once: the manager preserves the row
			// and calls the hook while the loop is still in flight.
			if !h.r.Dropped("s") {
				t.Error("re-drop refused")
			}
		}
		return nil
	}
	sleep := h.r.sleep
	h.r.sleep = func(d time.Duration) {
		if restores == 1 { // the manager already forgot the dead runner
			h.mu.Lock()
			h.running["s"] = false
			h.mu.Unlock()
		}
		sleep(d)
	}
	h.r.Dropped("s")
	h.r.wg.Wait()
	if restores != 2 {
		t.Fatalf("restores = %d, want 2", restores)
	}
}

func TestRetryFailedRestoreStartsFromErrorState(t *testing.T) {
	h := newReconnectHarness()
	h.status["s"] = "stopped" // what a failed AutoRestoreSession leaves
	h.restore = func(time.Duration, *database.Session) error { return nil }
	if !h.r.RetryFailedRestore("s") {
		t.Fatal("not taken")
	}
	h.r.wg.Wait()
	if len(h.attempts) != 1 || h.attempts[0] != 15*time.Second || h.status["s"] != "running" {
		t.Fatalf("attempts=%v status=%s", h.attempts, h.status["s"])
	}
}

// Boot restore: a remote session whose runner failed to start is handed to
// the reconnector; a local one, or a precondition failure, is not.
func TestBootRestoreHandsRemoteRunnerFailuresToRetry(t *testing.T) {
	h := newRecoveryHarness(t)
	ctx := context.Background()
	remote := &database.Project{Name: "remote", Path: "/home/dev/app", Type: "remote"}
	local := &database.Project{Name: "local", Path: t.TempDir(), Type: "local"}
	for _, p := range []*database.Project{remote, local} {
		if err := h.db.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	r := h.process()
	r.restore = func(_ context.Context, sess *database.Session) error {
		if sess.ID == "precondition" {
			return errors.New("backend \"x\" does not support resume")
		}
		return reopenErr(sess.ID, "failed to connect to SSH server: dial tcp 192.0.2.7:2222: i/o timeout")
	}
	var handed []string
	r.retryLater = func(sess *database.Session, err error) bool {
		if retryableBootRestore(h.db, sess, err) {
			handed = append(handed, sess.ID)
			return true
		}
		return false
	}
	r.RunBoot(ctx, []database.Session{
		{ID: "remote-ssh", ProjectID: remote.ID, Status: "running"},
		{ID: "local-start", ProjectID: local.ID, Status: "running"},
		{ID: "precondition", ProjectID: remote.ID, Status: "running"},
	})
	if fmt.Sprint(handed) != "[remote-ssh]" {
		t.Fatalf("handed to retry = %v", handed)
	}
}
