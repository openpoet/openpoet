package application

import (
	"testing"
	"time"

	"openpoet/internal/jsonlview"
)

func TestRunOutcomeFromTranscriptWithTheNextPrompt(t *testing.T) {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	entry := func(minute int, kind, text, stop, model string) *jsonlview.SessionEvent {
		return &jsonlview.SessionEvent{Type: kind, Timestamp: base.Add(time.Duration(minute) * time.Minute),
			Message: &jsonlview.EventMessage{Role: kind, StopReason: stop, Model: model,
				ContentBlocks: []jsonlview.ContentBlock{{Type: "text", Text: text}}}}
	}
	prompt := func(minute int, text string) *jsonlview.SessionEvent { return entry(minute, "user", text, "", "") }
	interrupt := func(minute int) *jsonlview.SessionEvent {
		return entry(minute, "user", "[Request interrupted by user]", "", "")
	}
	reply := func(minute int, stop string) *jsonlview.SessionEvent {
		return entry(minute, "assistant", "text", stop, "claude-haiku-5-5")
	}
	filler := entry(3, "assistant", "No response requested.", "stop_sequence", "<synthetic>")
	apiError := entry(3, "assistant", "API Error: 503", "stop_sequence", "<synthetic>")
	since := base.Add(2 * time.Minute)

	for name, c := range map[string]struct {
		events  []*jsonlview.SessionEvent
		prompts []string
		next    string
		want    string
	}{
		"next prompt already written": {[]*jsonlview.SessionEvent{prompt(2, "one"), interrupt(3), filler, prompt(4, "two")}, []string{"one"}, "two", RunInterrupted},
		"next prompt not written yet": {[]*jsonlview.SessionEvent{prompt(2, "one"), interrupt(3)}, []string{"one"}, "two", RunInterrupted},
		"failed request":              {[]*jsonlview.SessionEvent{prompt(2, "one"), apiError, prompt(4, "two")}, []string{"one"}, "two", RunFailed},
		"typed while working":         {[]*jsonlview.SessionEvent{prompt(2, "one"), reply(3, "tool_use"), prompt(4, "two")}, []string{"one"}, "two", ""},
		"finished before it":          {[]*jsonlview.SessionEvent{prompt(2, "one"), reply(3, "end_turn"), prompt(4, "two")}, []string{"one"}, "two", RunCompleted},
		"same text, interrupted":      {[]*jsonlview.SessionEvent{prompt(2, "go"), interrupt(3), prompt(4, "go")}, []string{"go"}, "go", RunInterrupted},
		"same text, older interruption": {
			[]*jsonlview.SessionEvent{prompt(0, "go"), interrupt(1), prompt(2, "go"), reply(3, "tool_use")}, []string{"go"}, "go", ""},
		"anchored on an earlier prompt": {[]*jsonlview.SessionEvent{prompt(2, "one"), interrupt(3)}, []string{"one", "queued, never written"}, "", RunInterrupted},
		"no prompt found":               {[]*jsonlview.SessionEvent{prompt(2, "other"), interrupt(3)}, []string{"one"}, "", ""},
	} {
		if got := RunOutcomeFromTranscript(c.events, c.prompts, c.next, since); got != c.want {
			t.Errorf("%s: outcome = %q, want %q", name, got, c.want)
		}
	}
}
