package session

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// If the agent stays after a switch that cut an operation, what was already
// typed must not become the start of the next message.
func TestNextWriteClearsWhatACutOperationLeft(t *testing.T) {
	mgr, _, _, sess := openSwitchTestManager(t)
	r := newFakeSwitchRunner("x", false)
	registerLive(mgr, sess, r)
	pinned := mgr.PinInput(sess.ID)
	result := make(chan error, 1)
	go func() { result <- mgr.SubmitLineToSession(sess.ID, "half", 300*time.Millisecond) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		r.mu.Lock()
		typed := len(r.written) > 0
		r.mu.Unlock()
		if typed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never typed")
		}
	}
	release := mgr.BeginSessionSwitch(sess.ID)
	if err := <-result; !errors.Is(err, ErrSessionSwitching) {
		t.Fatal(err)
	}
	release()
	if err := pinned([]byte("next")); err != nil {
		t.Fatal(err)
	}
	if err := pinned([]byte("!")); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(r.written, "|"); got != "half|\x15|next|!" {
		t.Fatalf("written = %q", got)
	}
	// The pinned writer never reaches the agent that comes next.
	other := newFakeSwitchRunner("y", false)
	registerLive(mgr, sess, other)
	if err := pinned([]byte("late")); err == nil || len(other.written) != 0 {
		t.Fatalf("pinned write = %v, next agent got %q", err, other.written)
	}
}
