package application

import (
	"context"
	"testing"
	"time"

	"openpoet/internal/database"
	"openpoet/internal/jsonlview"
	"openpoet/internal/sessioninput"
)

type fakeLastInputs map[string]sessioninput.LastInput

func (f fakeLastInputs) LastSessionInput(sessionID string) (sessioninput.LastInput, bool) {
	input, ok := f[sessionID]
	return input, ok
}

// The agent's transcript file stopped being written (the disk filled up and
// cut it mid-record) while the agent kept accepting inputs: the read must
// say the transcript lags them instead of passing it off as the whole
// conversation.
func TestSessionMessagesFlagsTranscriptThatLagsAcceptedInput(t *testing.T) {
	session := &database.Session{ID: "s1", ProjectID: 1, Backend: "claude_code"}
	events := []*jsonlview.SessionEvent{
		transcriptEvent(0, "user", textBlock("first")),
		transcriptEvent(10, "assistant", textBlock("answer")),
	}
	endsAt := transcriptStart.Add(10 * time.Minute)
	acceptedAt := endsAt.Add(39 * time.Minute)
	service := messagesExecutor(fakeTranscripts{events: events}, session)
	service.now = func() time.Time { return acceptedAt.Add(20 * time.Minute) }
	service.SetLastInputs(fakeLastInputs{"s1": {Source: "automation", CommandID: "cmd-1", At: acceptedAt}})

	for _, payload := range []string{`{}`, `{"search":"answer"}`} {
		result, err := runMessages(t, service, payload)
		if err != nil {
			t.Fatalf("%s: %v", payload, err)
		}
		if result.Stale == nil {
			t.Fatalf("%s: stale not flagged though input %s is after transcript end %s", payload, acceptedAt, endsAt)
		}
		if result.Stale.TranscriptEndsAt == nil || !result.Stale.TranscriptEndsAt.Equal(endsAt) || !result.Stale.LastInputAt.Equal(acceptedAt) || result.Stale.LastInputCommand != "cmd-1" || result.Stale.Reason == "" {
			t.Fatalf("%s: stale = %+v", payload, result.Stale)
		}
	}
}

func TestSessionMessagesStaleNeedsAnInputBeyondTheTranscript(t *testing.T) {
	session := &database.Session{ID: "s1", ProjectID: 1, Backend: "claude_code"}
	events := []*jsonlview.SessionEvent{transcriptEvent(0, "user", textBlock("hi")), transcriptEvent(1, "assistant", textBlock("hello"))}
	endsAt := transcriptStart.Add(time.Minute)
	cases := map[string]struct {
		inputs SessionLastInputPort
		now    time.Time
	}{
		"no input port":                 {nil, endsAt.Add(time.Hour)},
		"no recorded input":             {fakeLastInputs{}, endsAt.Add(time.Hour)},
		"input already in transcript":   {fakeLastInputs{"s1": {At: endsAt.Add(-30 * time.Second)}}, endsAt.Add(time.Hour)},
		"input within the grace":        {fakeLastInputs{"s1": {At: endsAt.Add(30 * time.Second)}}, endsAt.Add(time.Hour)},
		"agent may still be writing it": {fakeLastInputs{"s1": {At: endsAt.Add(10 * time.Minute)}}, endsAt.Add(10*time.Minute + 20*time.Second)},
	}
	for name, tc := range cases {
		service := messagesExecutor(fakeTranscripts{events: events}, session)
		service.now = func() time.Time { return tc.now }
		if tc.inputs != nil {
			service.SetLastInputs(tc.inputs)
		}
		result, err := runMessages(t, service, `{}`)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if result.Stale != nil {
			t.Fatalf("%s: unexpected stale %+v", name, result.Stale)
		}
	}
}

func TestSessionMessagesFlagsEmptyTranscriptAfterAcceptedInput(t *testing.T) {
	session := &database.Session{ID: "s1", ProjectID: 1, Backend: "claude_code"}
	acceptedAt := transcriptStart
	service := messagesExecutor(fakeTranscripts{}, session)
	service.now = func() time.Time { return acceptedAt.Add(5 * time.Minute) }
	service.SetLastInputs(fakeLastInputs{"s1": {At: acceptedAt, CommandID: "cmd-2"}})
	result, err := service.Read(context.Background(), SessionMessagesQuery{SessionID: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Stale == nil || result.Stale.TranscriptEndsAt != nil || result.Stale.LastInputCommand != "cmd-2" {
		t.Fatalf("stale = %+v", result.Stale)
	}
}
