package session

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"openpoet/internal/database"
)

// ErrLaneUnavailable is returned when a session cannot come back to its
// workspace because the workspace went to another session.
var ErrLaneUnavailable = errors.New("the session's workspace is not available")

// ErrAgentExitUnconfirmed is the ErrAgentDidNotExit of a remote agent whose
// connection ended without its exit status. The session has ended, but its lane
// stays held (see holdLane).
var ErrAgentExitUnconfirmed = fmt.Errorf("%w: its connection closed and the exit could not be confirmed", ErrAgentDidNotExit)

// orphanedAgents counts agents of a session that were given up on but are
// known to still run in this process's care.
type orphanedAgents struct {
	alive   int
	release bool // their exit is all that keeps the lane held
}

// holdLane keeps the session's lane from being handed out while an agent that
// may still write in it is unaccounted for. The hold ends when the exit is
// confirmed later, when the same session comes back and stops what was left, or
// when a user removes the workspace.
func (m *Manager) holdLane(sessionID string) (newlyHeld bool) {
	held, err := m.db.HoldWorkspaceLease(context.Background(), sessionID)
	if err != nil {
		log.Printf("[Session] %s: hold lane of an unconfirmed exit: %v", sessionID, err)
	}
	if held {
		log.Printf("[Session] %s: the agent's exit was not confirmed, its workspace stays held", sessionID)
	}
	return held
}

// holdLaneOfLostAgent holds the lane after a connection that ended without the
// agent's exit status: nothing in this process will learn of the exit.
func (m *Manager) holdLaneOfLostAgent(sessionID string) {
	m.holdLane(sessionID)
	m.mu.Lock()
	if orphans := m.orphans[sessionID]; orphans != nil {
		orphans.release = false
	}
	m.mu.Unlock()
}

// discardRunner ends a runner that never became, or no longer is, the
// session's, because of cause. If it does not exit, the lane is held until it
// does.
func (m *Manager) discardRunner(sessionID string, runner Runner, cancel context.CancelFunc, cause error) {
	// A successful sweep may have removed the last PID record even when
	// the new launch itself failed.
	m.confirmLaneAfterStart(sessionID, runner)
	if errors.Is(cause, ErrAgentDidNotExit) {
		m.holdLaneOfLostAgent(sessionID) // it found an earlier agent it could not stop
	}
	if runner.PID() <= 0 && exitConfirmed(runner) {
		returned := stopRunnerAside(sessionID, runner) // no process: only what Start prepared
		cancel()
		waitClosed(returned, interruptStopWait)
		return
	}
	if stopWithin(sessionID, runner, cancel, interruptStopWait) {
		if !exitConfirmed(runner) {
			m.rememberLostLaunch(sessionID, runner)
			m.holdLaneOfLostAgent(sessionID)
		}
		return
	}
	newlyHeld := m.holdLane(sessionID)
	m.mu.Lock()
	if m.orphans == nil {
		m.orphans = make(map[string]*orphanedAgents)
	}
	orphans := m.orphans[sessionID]
	if orphans == nil {
		orphans = &orphanedAgents{release: newlyHeld}
		m.orphans[sessionID] = orphans
	}
	orphans.alive++
	m.mu.Unlock()
	go func() {
		<-runner.Done()
		if !exitConfirmed(runner) {
			m.rememberLostLaunch(sessionID, runner)
		}
		m.orphanExited(sessionID, exitConfirmed(runner))
	}()
}

func (m *Manager) orphanExited(sessionID string, confirmed bool) {
	lock := m.sessionLifecycleLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	m.mu.Lock()
	orphans := m.orphans[sessionID]
	if !confirmed {
		orphans.release = false
	}
	orphans.alive--
	release := orphans.alive == 0 && orphans.release
	if orphans.alive == 0 {
		delete(m.orphans, sessionID)
	}
	m.mu.Unlock()
	if !release {
		return
	}
	ctx := context.Background()
	if err := m.db.ConfirmWorkspaceLease(ctx, sessionID); err != nil {
		log.Printf("[Session] %s: end the hold on its lane: %v", sessionID, err)
		return
	}
	if err := m.releaseLaneIfEndedLocked(ctx, sessionID); err != nil {
		log.Printf("[Session] %s: release lane after the agent exited: %v", sessionID, err)
	}
}

// refuseWithOrphans keeps a second agent out while an earlier one of the same
// session is known to be running.
func (m *Manager) refuseWithOrphans(sessionID string) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.orphans[sessionID] != nil {
		return ErrAgentDidNotExit
	}
	return nil
}

// claimLaneLocked takes the lane the session comes back to. The caller holds
// the lifecycle lock, so no other reopen of the session is in between. The
// returned function gives the lane back if the agent does not come up.
func (m *Manager) claimLaneLocked(ctx context.Context, session *database.Session) (func(), error) {
	if session.WorkDir == "" || !session.WorkspaceID.Valid || strings.TrimSpace(session.WorkspaceID.String) == "" {
		return func() {}, nil
	}
	if err := m.db.LeaseWorkspaceForSession(ctx, session.WorkspaceID.String, session.ID); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLaneUnavailable, err)
	}
	return func() {
		if err := m.db.ReleaseWorkspaceLeaseBySession(context.WithoutCancel(ctx), session.ID); err != nil {
			log.Printf("[Session] %s: release lane after failed reopen: %v", session.ID, err)
		}
	}, nil
}

func (m *Manager) rememberLostLaunch(sessionID string, runner Runner) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.rememberLostLaunchLocked(sessionID, runner)
}

func (m *Manager) rememberLostLaunchLocked(sessionID string, runner Runner) {
	if exit := remoteState(runner); exit != nil {
		if m.lostLaunches == nil {
			m.lostLaunches = make(map[string]string)
		}
		m.lostLaunches[sessionID] = exit.launchID
	}
}

// prepareRestart checks both the launch seen by this manager and the lease
// that survives a server restart. A normal reopen can have no PID record.
func (m *Manager) prepareRestart(ctx context.Context, sess *database.Session, runner Runner) error {
	m.mu.RLock()
	launch, lost := m.lostLaunches[sess.ID]
	m.mu.RUnlock()
	if !lost && sess.WorkspaceID.Valid {
		ws, err := m.db.GetWorkspace(ctx, sess.WorkspaceID.String)
		if err != nil {
			return fmt.Errorf("check workspace before restart: %w", err)
		}
		lost = ws != nil && ws.LeasedBySessionID.String == database.UnconfirmedLeaseOwner(sess.ID)
	}
	exit := remoteState(runner)
	if exit == nil {
		if lost {
			return ErrAgentExitUnconfirmed
		}
		return nil
	}
	exit.stopLeftovers, exit.requireGone, exit.previousLaunch = true, lost, launch
	return nil
}

// confirmLaneAfterStart ends the hold on the lane once the runner has seen
// every earlier agent gone.
func (m *Manager) confirmLaneAfterStart(sessionID string, runner Runner) {
	if exit := remoteState(runner); exit == nil || !exit.leftoversGone.Load() {
		return
	}
	m.mu.Lock()
	delete(m.lostLaunches, sessionID)
	m.mu.Unlock()
	if err := m.db.ConfirmWorkspaceLease(context.Background(), sessionID); err != nil {
		log.Printf("[Session] %s: end the hold on its lane: %v", sessionID, err)
	}
}
