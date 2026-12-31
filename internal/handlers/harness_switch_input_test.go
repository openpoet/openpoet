package handlers

import (
	"context"
	"strings"
	"testing"
	"time"

	"openpoet/internal/application"
)

// Text sent during a switch used to disappear with a line in the server log.
func TestTerminalInputDuringSwitchIsReturnedToTheSender(t *testing.T) {
	f := newSwitchFixture(t)
	f.goLive(t)
	release := f.mgr.BeginSessionSwitch(f.sess.ID)
	send, next := f.dial(t) // a view that opens in the middle of the switch
	if msg := next("session_switching"); msg.Data["active"] != true {
		t.Fatalf("state on connect = %v", msg.Data)
	}
	for _, kind := range []string{"input", "submit_line", "type_line"} {
		text := "keep this " + kind
		send(kind, text)
		msg := next("input_rejected")
		if msg.Data["text"] != text || msg.Data["kind"] != kind || msg.Data["code"] != "session_switching" {
			t.Fatalf("%s: rejection = %v", kind, msg.Data)
		}
	}
	// One rejection per message, and no Enter for a text that did not go in:
	// the next one received belongs to the next message sent.
	if got := f.runner.text(); got != "" {
		t.Fatalf("the agent being replaced received %q", got)
	}
	release()
	if msg := next("session_switching"); msg.Data["active"] != false {
		t.Fatalf("state after the switch = %v", msg.Data)
	}
	send("submit_line", "now it goes")
	deadline := time.Now().Add(10 * time.Second)
	for f.runner.text() != "now it goes\r" {
		if time.Now().After(deadline) {
			t.Fatalf("after the switch the agent received %q", f.runner.text())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type switchingInput struct {
	refusals int
	calls    int
	ctxErr   error
}

func (s *switchingInput) SendInput(ctx context.Context, _ application.SendSessionInputCommand) error {
	s.calls++
	s.ctxErr = ctx.Err()
	if s.calls <= s.refusals {
		return &application.Error{Kind: application.ErrorConflict, Code: "session_switching", Message: "switching"}
	}
	return nil
}

func TestDecisionAnswerWaitsForTheSwitch(t *testing.T) {
	retry, wait := decisionSwitchRetry, decisionSwitchWait
	defer func() { decisionSwitchRetry, decisionSwitchWait = retry, wait }()
	decisionSwitchRetry, decisionSwitchWait = time.Millisecond, 10*time.Second

	card := application.DecisionCardView{Ref: "D-4", Question: "Drop it?", Owner: application.DecisionOwner{Type: "session", ID: "s"}, Status: "answered"}
	input := &switchingInput{refusals: 3}
	(&decisionEffects{sessions: input}).deliver(context.Background(), application.DecisionChange{
		Event: application.DecisionEventAnswered, Card: card, Answer: &application.DecisionAnswerView{OptionID: "sim", OptionLabel: "Sim"}})
	if input.calls != 4 || input.ctxErr != nil {
		t.Fatalf("answer sent %d times, want it delivered on the 4th (ctx %v)", input.calls, input.ctxErr)
	}

	decisionSwitchWait = 0
	input = &switchingInput{refusals: 100}
	err := (&decisionEffects{sessions: input}).typeIntoSession(context.Background(), application.SendSessionInputCommand{SessionID: "s"})
	if application.ErrorCode(err) != "session_switching" {
		t.Fatalf("a switch that never ends must be reported, got %v", err)
	}
}

// A message takes several writes and pauses. If another agent takes the session
// in the middle, the rest of the message goes to nobody.
func TestTerminalMessageIsNeverSplitBetweenTwoAgents(t *testing.T) {
	long := strings.Repeat("a long line typed by hand ", 12)
	for kind, data := range map[string]any{
		"submit_line":  "one line",
		"type_line":    long,
		"complex_edit": map[string]any{"backspaces": 400, "text": "new text"},
	} {
		t.Run(kind, func(t *testing.T) {
			f := newSwitchFixture(t)
			f.goLive(t)
			// The state of a switch is sent once the server listens to the view:
			// what arrives before that is dropped.
			ready := f.mgr.BeginSessionSwitch(f.sess.ID)
			send, next := f.dial(t)
			next("session_switching")
			ready()
			send(kind, data)
			for deadline := time.Now().Add(10 * time.Second); f.runner.text() == ""; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the message never reached the agent")
				}
			}
			release := f.mgr.BeginSessionSwitch(f.sess.ID)
			replacement := &recordingRunner{done: make(chan struct{})}
			t.Cleanup(func() { _ = replacement.Stop() })
			f.mgr.RegisterRunningRunnerForTest(f.sess, replacement)
			release()
			if msg := next("input_rejected"); msg.Data["kind"] != kind || msg.Data["erased"] != true {
				t.Fatalf("rejection = %v", msg.Data)
			}
			time.Sleep(200 * time.Millisecond)
			if got := replacement.text(); got != "" {
				t.Fatalf("the next agent received %q", got)
			}
			if got := f.runner.text(); strings.Contains(got, "\r") || strings.Contains(got, "new text") {
				t.Fatalf("the old agent received the end of the message: %q", got)
			}
		})
	}
}
