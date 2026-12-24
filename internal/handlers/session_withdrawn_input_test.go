package handlers

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"openpoet/internal/coordinator"
	"openpoet/internal/database"
)

// parkNext parks a permission while another one may be held already.
func (h *milestoneHarness) parkNext(t *testing.T, ctx context.Context, previous string) (string, func()) {
	t.Helper()
	_, wait := h.park(t, ctx, "Bash", `{"command":"next"}`)
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if q := h.hook.pendingHookQuestion(turnTestSession); q != nil && q.ID != previous {
			return q.ID, wait
		}
	}
	t.Fatal("the second permission was not parked")
	return "", nil
}

// An interrupt ends the turn and the agent withdraws its permission: the
// question is over, and the session takes a prompt again.
func TestInterruptedPermissionResolvesAndTakesInput(t *testing.T) {
	h := newMilestoneHarness(t)
	h.prompt(t, turnPrompt)
	ctx, withdraw := context.WithCancel(context.Background())
	id, wait := h.park(t, ctx, "Bash", `{"command":"ls"}`)
	h.look()
	if code := applicationCode(h.send(true)); code != "session_awaiting_input" {
		t.Fatalf("send with the permission open = %q", code)
	}
	withdraw()
	wait()
	h.stop(t, "interrupted")
	h.look()
	h.look()
	h.look()
	h.events.want(t, "needs "+id+" approval/tool_permission",
		"settled interrupted agent Stop", "resolved "+id+" outside")
	if err := h.send(false); err != nil {
		t.Fatalf("send after the interrupted turn: %v", err)
	}
}

// With two permissions asked, the end of one leaves the other open, and the
// session still refuses a prompt.
func TestWithdrawnPermissionLeavesTheOtherOpen(t *testing.T) {
	h := newMilestoneHarness(t)
	h.prompt(t, turnPrompt)
	ctx, withdraw := context.WithCancel(context.Background())
	first, waitFirst := h.park(t, ctx, "Bash", `{"command":"ls"}`)
	h.look()
	secondCtx, cancel := context.WithCancel(context.Background())
	second, waitSecond := h.parkNext(t, secondCtx, first)
	withdraw()
	waitFirst()
	for range 3 {
		h.look()
	}
	h.events.want(t, "needs "+first+" approval/tool_permission",
		"resolved "+first+" outside", "needs "+second+" approval/tool_permission")
	if q := h.hook.pendingHookQuestion(turnTestSession); q == nil || q.ID != second {
		t.Fatalf("open permission = %+v, want %s", q, second)
	}
	if code := applicationCode(h.send(true)); code != "session_awaiting_input" {
		t.Fatalf("send with the other permission open = %q", code)
	}
	cancel()
	waitSecond()
}

// The server stops after the agent withdrew the permission and before the
// event went out: the next boot publishes it once, and later boots do not.
func TestRestartBeforeAWithdrawnPermissionWasPublished(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(filepath.Join(t.TempDir(), "restart.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	inputEvents := func() []string {
		events, err := db.ListEventOutboxAfter(ctx, 0, 50)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, event := range events {
			for _, resolution := range []string{inputOutside, inputServerRestart} {
				if strings.Contains(event.PayloadJSON, `"resolution":"`+resolution+`"`) {
					out = append(out, event.EventType+" "+resolution)
				}
			}
			if event.EventType == coordinator.EventNeedsInput {
				out = append(out, event.EventType)
			}
		}
		return out
	}
	want := func(events ...string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for len(inputEvents()) < len(events) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if got := inputEvents(); strings.Join(got, ",") != strings.Join(events, ",") {
			t.Fatalf("events = %v, want %v", got, events)
		}
	}

	before := newMilestoneHarness(t)
	coord := coordinator.New(db)
	coord.Start()
	before.hook.SetMilestoneSink(coord)
	stopping := false
	before.hook.milestones.shuttingDown = func() bool { return stopping }
	hookCtx, withdraw := context.WithCancel(ctx)
	_, wait := before.park(t, hookCtx, "Bash", `{"command":"ls"}`)
	before.look()
	want(coordinator.EventNeedsInput)
	withdraw()
	wait()
	before.look() // not gone for long enough yet
	stopping = true
	before.look()
	coord.Stop()
	want(coordinator.EventNeedsInput)

	for range 2 {
		boot := newMilestoneHarness(t)
		coord := coordinator.New(db)
		coord.Start()
		boot.hook.SetMilestoneSink(coord)
		unresolved, err := db.ListUnresolvedInputEvents(ctx, time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		boot.hook.milestones.settleRestart(unresolved, sessions(turnTestSession), map[string]database.SessionRestartState{turnTestSession: {}})
		boot.look()
		boot.look()
		want(coordinator.EventNeedsInput, coordinator.EventInputResolved+" "+inputServerRestart)
		if err := boot.send(false); err != nil {
			t.Fatalf("send after the restart: %v", err)
		}
		coord.Stop()
	}
}
