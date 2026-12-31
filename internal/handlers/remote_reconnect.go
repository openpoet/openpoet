package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"openpoet/internal/database"
	"openpoet/internal/session"
)

// restoreReopenError marks an AutoRestoreSession failure that came from
// starting the runner (SSH dial, remote command, agent resume), as opposed to
// a precondition that will not change by waiting (project deleted, backend
// without resume, lane gone).
type restoreReopenError struct {
	sessionID string
	err       error
}

func (e *restoreReopenError) Error() string {
	return fmt.Sprintf("failed to restore session %s: %v", e.sessionID, e.err)
}

func (e *restoreReopenError) Unwrap() error { return e.err }

// IsRestoreReopenError reports whether err is a runner start failure, the
// kind a later attempt can clear (the host or the network comes back, the
// previous remote agent exits and frees its lock).
func IsRestoreReopenError(err error) bool {
	var reopen *restoreReopenError
	return errors.As(err, &reopen)
}

// remoteReconnectDelays is the wait before each reconnect attempt. The
// cumulative ~24 minutes covers a TCP connection the remote sshd only drops
// after its retransmission timeout (~15 min with tcp_retries2=15 and no
// ClientAliveInterval): until then the old remote agent keeps running and,
// for Codex, keeps the thread's writer lock.
var remoteReconnectDelays = []time.Duration{
	5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute,
	2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 8 * time.Minute,
}

const (
	// A session that drops this many times inside the window is flapping:
	// it is ended instead of being reconnected again.
	remoteReconnectMaxDrops   = 6
	remoteReconnectDropWindow = 30 * time.Minute
)

// RemoteReconnector brings remote sessions back after their SSH transport
// dropped, or after their restore at boot failed, retrying with backoff
// instead of giving up after one attempt.
type RemoteReconnector struct {
	restore    func(ctx context.Context, sess *database.Session) error
	getSession func(ctx context.Context, sessionID string) (*database.Session, error)
	endSession func(ctx context.Context, sessionID, status string) error
	isRunning  func(sessionID string) bool
	sleep      func(time.Duration)
	now        func() time.Time

	delays    []time.Duration
	maxDrops  int
	dropSpan  time.Duration
	mu        sync.Mutex
	inFlight  map[string]bool
	redropped map[string]bool // dropped again while its loop was finishing
	drops     map[string][]time.Time
	wg        sync.WaitGroup // tests wait for the loops
	logPrefix string
}

// NewRemoteReconnector wires the reconnector to the API's restore path.
func NewRemoteReconnector(api *API, db *database.DB, isRunning func(string) bool) *RemoteReconnector {
	return &RemoteReconnector{
		restore:    api.AutoRestoreSession,
		getSession: db.GetSession,
		endSession: func(ctx context.Context, sessionID, status string) error {
			// Never end a session that came back by another path.
			_, err := api.sessionMgr.EndSessionIfNotRunning(ctx, sessionID, status)
			return err
		},
		isRunning: isRunning,
		sleep:     time.Sleep,
		now:       time.Now,
		delays:    remoteReconnectDelays,
		maxDrops:  remoteReconnectMaxDrops,
		dropSpan:  remoteReconnectDropWindow,
		inFlight:  map[string]bool{},
		redropped: map[string]bool{},
		drops:     map[string][]time.Time{},
		logPrefix: "[RemoteReconnect]",
	}
}

// Dropped is the session manager's OnRemoteSessionDropped hook: it reports
// whether the reconnector takes the session over (the row then stays
// "running" while it reconnects).
func (r *RemoteReconnector) Dropped(sessionID string) bool {
	r.mu.Lock()
	if r.inFlight[sessionID] {
		// The runner this loop just restored died before the loop ended:
		// the loop sees the flag and keeps going.
		r.redropped[sessionID] = true
		r.mu.Unlock()
		return true
	}
	now := r.now()
	recent := r.drops[sessionID][:0]
	for _, at := range r.drops[sessionID] {
		if now.Sub(at) < r.dropSpan {
			recent = append(recent, at)
		}
	}
	if len(recent) >= r.maxDrops {
		r.drops[sessionID] = recent
		r.mu.Unlock()
		log.Printf("%s session %s dropped %d times in %s — not reconnecting again", r.logPrefix, sessionID, len(recent), r.dropSpan)
		return false
	}
	r.drops[sessionID] = append(recent, now)
	r.inFlight[sessionID] = true
	r.mu.Unlock()
	r.start(sessionID, 0)
	return true
}

// RetryFailedRestore keeps trying a session whose restore at boot failed
// with a runner error (the network or the remote host was not ready yet).
// It reports whether a retry loop now owns the session.
func (r *RemoteReconnector) RetryFailedRestore(sessionID string) bool {
	r.mu.Lock()
	if r.inFlight[sessionID] {
		r.mu.Unlock()
		return true
	}
	r.inFlight[sessionID] = true
	r.mu.Unlock()
	// The failed restore left the row "stopped"; "error" is the state the
	// loop resumes from, and "stopped" stays reserved for the user's stop.
	_ = r.endSession(context.Background(), sessionID, "error")
	r.start(sessionID, 1)
	return true
}

func (r *RemoteReconnector) start(sessionID string, firstAttempt int) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		for r.run(sessionID, firstAttempt) {
			firstAttempt = 0
		}
	}()
}

// run makes the attempts; it reports true when the session dropped again
// right after a successful attempt and must be reconnected once more.
func (r *RemoteReconnector) run(sessionID string, firstAttempt int) (again bool) {
	finish := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.redropped[sessionID] {
			delete(r.redropped, sessionID)
			return true
		}
		delete(r.inFlight, sessionID)
		return false
	}
	defer func() { again = finish() }()
	total := len(r.delays)
	for attempt := firstAttempt; attempt < total; attempt++ {
		r.sleep(r.delays[attempt])
		ctx := context.Background()
		if r.isRunning != nil && r.isRunning(sessionID) {
			log.Printf("%s session %s is running again — stopping the retries", r.logPrefix, sessionID)
			return
		}
		sess, err := r.getSession(ctx, sessionID)
		if err != nil || sess == nil {
			return
		}
		// The first attempt after a drop finds the row still "running"; a
		// later one finds the "error" this loop left. Anything else (the
		// user stopped it, it completed) must never be resurrected.
		expected := sess.Status == "error"
		if attempt == 0 {
			expected = sess.Status == "running" || sess.Status == "starting"
		}
		if !expected {
			log.Printf("%s session %s is %s — not reconnecting", r.logPrefix, sessionID, sess.Status)
			return
		}
		err = r.restore(ctx, sess)
		if err == nil {
			log.Printf("%s session %s reconnected (attempt %d/%d)", r.logPrefix, sessionID, attempt+1, total)
			return
		}
		if errors.Is(err, session.ErrSessionChanged) {
			log.Printf("%s session %s changed while reconnecting — leaving it as it is: %v", r.logPrefix, sessionID, err)
			return
		}
		_ = r.endSession(ctx, sessionID, "error")
		if !IsRestoreReopenError(err) {
			log.Printf("%s session %s reconnect failed for good: %v", r.logPrefix, sessionID, err)
			return
		}
		if attempt+1 < total {
			log.Printf("%s session %s reconnect attempt %d/%d failed, retrying in %s: %v", r.logPrefix, sessionID, attempt+1, total, r.delays[attempt+1], err)
		} else {
			log.Printf("%s session %s reconnect failed after %d attempts: %v", r.logPrefix, sessionID, total, err)
		}
	}
	return
}

// EnableRemoteReconnect builds the reconnector and lets the boot restore hand
// it the remote sessions whose runner failed to start. Call it after
// ConfigurePlatformServices and before RestoreSessionsAfterRestart.
func (a *API) EnableRemoteReconnect() *RemoteReconnector {
	reconnector := NewRemoteReconnector(a, a.db, a.sessionMgr.IsSessionRunning)
	if recovery := a.recovery(); recovery != nil {
		recovery.retryLater = func(sess *database.Session, err error) bool {
			return retryableBootRestore(a.db, sess, err) && reconnector.RetryFailedRestore(sess.ID)
		}
	}
	return reconnector
}

// retryableBootRestore reports whether a boot restore failure is worth
// retrying: a runner start failure of a session on a remote (SSH) project.
// A local runner that fails to start does not get better by waiting.
func retryableBootRestore(db *database.DB, sess *database.Session, err error) bool {
	if !IsRestoreReopenError(err) {
		return false
	}
	project, perr := db.GetProject(context.Background(), sess.ProjectID)
	return perr == nil && project != nil && project.Type == "remote"
}
