package session

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// runnerKiller ends a runner's process or transport without going through
// Stop, which may be stuck writing to an agent that no longer reads.
type runnerKiller interface{ Kill() }

// exitConfirmer is implemented by runners whose Done may close without the
// agent having exited: over SSH a lost connection closes it too.
type exitConfirmer interface{ ExitConfirmed() bool }

// leftoverStopper is implemented by remote runners that can end, before they
// start, what an earlier launch of the session left on the host.
type leftoverStopper interface {
	// StopLeftoversOnStart asks for it; call it before Start.
	StopLeftoversOnStart()
	// LeftoversGone reports whether every earlier agent is known to be gone.
	LeftoversGone() bool
}

func exitConfirmed(r Runner) bool {
	confirmer, ok := r.(exitConfirmer)
	return !ok || confirmer.ExitConfirmed()
}

// stopWithin asks a runner to stop and, after wait, cancels and kills it, then
// waits once more. Every step runs aside, so none of them can hold the caller
// past the deadline. It reports whether Done closed.
func stopWithin(sessionID string, r Runner, cancel func(), wait time.Duration) bool {
	stopRunnerAside(sessionID, r)
	exited := waitRunnerDone(r, wait)
	cancel()
	if exited {
		return true
	}
	killRunner(r)
	return waitRunnerDone(r, wait)
}

// stopRunnerAside calls Stop without waiting for it; the returned channel
// closes when it returns.
func stopRunnerAside(sessionID string, r Runner) <-chan struct{} {
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		if err := r.Stop(); err != nil {
			log.Printf("[Session] %s: stop agent: %v", sessionID, err)
		}
	}()
	return returned
}

func killRunner(r Runner) {
	if killer, ok := r.(runnerKiller); ok {
		go killer.Kill()
	}
}

func waitRunnerDone(runner Runner, wait time.Duration) bool {
	return waitClosed(runner.Done(), wait)
}

func waitClosed(done <-chan struct{}, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// remoteLaunchIDEnv names the launch in the remote agent's environment. The
// launcher records the agent's pid under it (remoteAgentRecord), which is how
// that agent, and no other, is found again from another SSH channel.
const remoteLaunchIDEnv = "OPENPOET_LAUNCH_ID"

// remoteExit is what a remote runner knows about its agent's end.
type remoteExit struct {
	launchID      string
	started       atomic.Bool
	confirmed     atomic.Bool
	stopLeftovers atomic.Bool
	leftoversGone atomic.Bool
}

// ExitConfirmed reports whether the agent is known to have exited (or never
// started). The exit status comes from the agent itself: the launchers exec it.
func (e *remoteExit) ExitConfirmed() bool   { return !e.started.Load() || e.confirmed.Load() }
func (e *remoteExit) StopLeftoversOnStart() { e.stopLeftovers.Store(true) }
func (e *remoteExit) LeftoversGone() bool   { return e.leftoversGone.Load() }

// observe reads the result of ssh.Session.Wait: only an exit status or signal
// comes from the agent; any other error is the channel closing without one, and
// then the host is asked, if the connection still serves for that.
func (e *remoteExit) observe(waitErr error, client *ssh.Client, windows bool, sessionID string) error {
	var status *ssh.ExitError
	if waitErr == nil || errors.As(waitErr, &status) {
		e.confirmed.Store(true)
	} else {
		e.stopAgent(client, windows, sessionID)
	}
	return waitErr
}

// prepare gives the launch an id and ends the agents of earlier launches when
// that was asked for. It fails only when one of them is known to survive.
func (e *remoteExit) prepare(client *ssh.Client, windows bool, envVars map[string]string) error {
	id, err := randomHex(8)
	if err != nil {
		return err
	}
	e.launchID = id
	if envVars != nil {
		envVars[remoteLaunchIDEnv] = id
	}
	if !e.stopLeftovers.Load() || windows {
		return nil
	}
	switch stopRemoteAgents(client, envVars["OPENPOET_SESSION_ID"], "") {
	case remoteAgentsGone:
		e.leftoversGone.Store(true)
	case remoteAgentsAlive:
		return fmt.Errorf("%w: an earlier agent of this session is still running on the remote host and could not be stopped", ErrAgentDidNotExit)
	}
	return nil
}

// stopAgent ends this launch's agent through a second channel, for an agent
// that did not exit when asked. The caller closes the connection only after.
func (e *remoteExit) stopAgent(client *ssh.Client, windows bool, sessionID string) {
	if client == nil || windows || !e.started.Load() || e.confirmed.Load() || e.launchID == "" {
		return
	}
	if stopRemoteAgents(client, sessionID, e.launchID) == remoteAgentsGone {
		e.confirmed.Store(true)
	}
}

type remoteAgentState int

const (
	remoteAgentsUnknown remoteAgentState = iota
	remoteAgentsGone
	remoteAgentsAlive
)

// remoteAgentStart prints when a process started, "" when it is gone (a zombie
// counts as gone), so that a reused pid is not taken for the agent.
const remoteAgentStart = `op_start() {
  if [ -d /proc/self ]; then
    op_s=$(sed 's/.*) //' "/proc/$1/stat" 2>/dev/null)
    case "$op_s" in Z*|"") ;; *) echo "$op_s" | cut -d' ' -f20 ;; esac
  else
    op_s=$(LC_ALL=C ps -o stat= -p "$1" 2>/dev/null)
    case "$op_s" in Z*|"") ;; *) LC_ALL=C ps -o lstart= -p "$1" 2>/dev/null | tr -s ' ' '_' ;; esac
  fi
}
`

// remoteAgentRecord goes in a launcher right before it execs the agent, which
// keeps the pid and the start time.
const remoteAgentRecord = remoteAgentStart + `if [ -n "$` + remoteLaunchIDEnv + `" ] && [ -n "$OPENPOET_SESSION_ID" ]; then
  (umask 077; mkdir -p "$HOME/` + remoteLaunchDir + `" && echo "$$ $(op_start $$)" > "$HOME/` + remoteLaunchDir + `/agent-$OPENPOET_SESSION_ID-$` + remoteLaunchIDEnv + `") 2>/dev/null
  find "$HOME/` + remoteLaunchDir + `" -name 'agent-*' -mtime +30 -exec rm -f {} + 2>/dev/null
fi
`

// remoteAgentSweep stops the recorded agents of a session (all its launches,
// or one) and prints "gone", "alive", or "none" when there is no usable record.
func remoteAgentSweep(sessionID, launchID string) string {
	pattern := `"$HOME/` + remoteLaunchDir + `"/agent-` + shellQuote(sessionID) + `-`
	if launchID == "" {
		pattern += "*"
	} else {
		pattern += shellQuote(launchID)
	}
	return "sh -c " + shellQuote(remoteAgentStart+`op_alive() {
  for op_f in `+pattern+`; do
    [ -f "$op_f" ] || continue
    read -r op_pid op_was < "$op_f"
    if [ -z "$op_pid" ] || [ -z "$op_was" ]; then echo "$op_f ?"; continue; fi
    [ "$(op_start "$op_pid")" = "$op_was" ] && echo "$op_f $op_pid"
  done
}
set -- `+pattern+`
[ -f "$1" ] || { echo none; exit 0; }
op_wait() {
  op_i=0
  while [ $op_i -lt "$1" ]; do
    op_left=$(op_alive)
    [ -z "$op_left" ] && { rm -f -- `+pattern+`; echo gone; exit 0; }
    case "$op_left" in *" ?"*) echo none; exit 0 ;; esac
    sleep 0.2
    op_i=$((op_i+1))
  done
}
op_wait 1
op_alive | while read -r op_f op_pid; do kill -TERM "$op_pid"; done 2>/dev/null
op_wait 12
op_alive | while read -r op_f op_pid; do kill -KILL "$op_pid"; done 2>/dev/null
op_wait 5
echo alive
`)
}

// remoteSweepTimeout bounds the whole check, a connection that no longer
// answers included.
var remoteSweepTimeout = 6 * time.Second

func stopRemoteAgents(client *ssh.Client, sessionID, launchID string) remoteAgentState {
	if client == nil || strings.TrimSpace(sessionID) == "" {
		return remoteAgentsUnknown
	}
	answer := make(chan string, 1)
	go func() {
		out, err := runRemoteShell(client, remoteAgentSweep(sessionID, launchID), nil)
		if err != nil {
			log.Printf("[remote] session %s: check that the agent exited: %v", sessionID, err)
		}
		answer <- strings.TrimSpace(out)
	}()
	select {
	case out := <-answer:
		switch {
		case strings.HasSuffix(out, "gone"):
			return remoteAgentsGone
		case strings.HasSuffix(out, "alive"):
			return remoteAgentsAlive
		}
	case <-time.After(remoteSweepTimeout):
	}
	return remoteAgentsUnknown
}
