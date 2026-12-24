package coordinator

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"openpoet/internal/database"
	"openpoet/internal/sessioninput"
)

// The typed events reach the outbox with their payload and the project the
// scoped consumers filter by, next to the events that already existed.
func TestTypedSessionEventsReachTheOutbox(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "milestones.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := New(db)
	c.resolveSession = func(_ context.Context, id string) (*sessionInfo, error) {
		return localSession(id, 42, "/home/dev/project", 0), nil
	}
	c.LastInput = func(string) (sessioninput.LastInput, bool) {
		return sessioninput.LastInput{Source: sessioninput.SourceHuman}, true
	}
	request := InputRequest{SessionID: "s1", QuestionID: "h_1", Kind: "approval", PromptKind: "tool_permission",
		Source: "hook", ToolName: "Bash", Excerpt: "The agent wants to use Bash", DetectedAt: time.Now()}
	c.RecordNeedsInput(request)
	c.RecordInputResolved(request, InputResolution{Resolution: "answered", ResolvedBy: "user:local-ui"})
	c.OnHookEvent("s1", "Stop", map[string]interface{}{})
	c.RecordRunSettled(RunSettlement{SessionID: "s1", Outcome: "completed", Basis: "agent", Reason: "Stop", TurnID: "t1",
		StartedAt: time.Now(), LastInput: &sessioninput.LastInput{Source: sessioninput.SourceHuman}})
	c.RecordRunSettled(RunSettlement{SessionID: "s1", Outcome: "interrupted", Basis: "process", Reason: "server_restart"})
	for len(c.ch) > 0 {
		c.process(<-c.ch)
	}
	c.flushOnce()

	events, err := db.ListEventOutboxAfter(context.Background(), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{EventNeedsInput, EventInputResolved, "session.turn_completed", EventRunSettled, EventRunSettled}
	if len(events) != len(want) {
		t.Fatalf("events = %+v", events)
	}
	payloads := make([]map[string]any, len(events))
	for i, event := range events {
		payloads[i] = eventPayload(t, event.PayloadJSON)
		if event.EventType != want[i] || event.AggregateType != "session" || event.AggregateID != "s1" ||
			event.SchemaVersion != 1 || payloads[i]["project_id"] != float64(42) || payloads[i]["session_id"] != "s1" {
			t.Fatalf("event %d = %+v", i, event)
		}
	}
	needed, resolved, settled, bare := payloads[0], payloads[1], payloads[3], payloads[4]
	for _, key := range []string{"question_id", "kind", "prompt_kind", "source", "tool_name", "detected_at"} {
		if needed[key] == nil || needed[key] != resolved[key] {
			t.Fatalf("%s: needs_input %v, input_resolved %v", key, needed[key], resolved[key])
		}
	}
	if needed["excerpt"] == nil || needed["last_input"] == nil || resolved["resolution"] != "answered" || resolved["resolved_by"] != "user:local-ui" {
		t.Fatalf("needs_input = %v, input_resolved = %v", needed, resolved)
	}
	if settled["outcome"] != "completed" || settled["basis"] != "agent" || settled["reason"] != "Stop" ||
		settled["turn_id"] != "t1" || settled["started_at"] == nil || settled["last_input"] == nil {
		t.Fatalf("run_settled = %v", settled)
	}
	for _, key := range []string{"turn_id", "started_at", "last_input"} {
		if _, present := bare[key]; present {
			t.Fatalf("run_settled carries an unknown %s: %v", key, bare)
		}
	}
}
