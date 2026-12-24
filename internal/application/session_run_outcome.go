package application

import (
	"strings"
	"time"

	"openpoet/internal/jsonlview"
)

// Outcomes of a run (one turn of the agent) in session.run_settled.
const (
	RunCompleted   = "completed"   // the agent finished its turn
	RunFailed      = "failed"      // the turn ended in an error
	RunInterrupted = "interrupted" // the turn was cut short; the session goes on
	RunCancelled   = "cancelled"   // the session was stopped with the turn open
)

const transcriptAPIErrorPrefix = "API Error"

// runClockSlack tolerates small differences between the agent's transcript
// clock and this server's.
const runClockSlack = 2 * time.Second

// RunOutcomeFromTranscript reads how the run opened by prompts (its first
// prompt and any typed while it ran) ended: RunInterrupted, RunFailed,
// RunCompleted, or "" when the transcript does not show an ending.
//
// nextPrompt is the prompt accepted after it, when there is one: what the
// transcript holds from that prompt on belongs to the next run. "" then means
// the prompt was typed while the run was still going.
func RunOutcomeFromTranscript(events []*jsonlview.SessionEvent, prompts []string, nextPrompt string, since time.Time) string {
	outcome, _ := runEnding(events, prompts)
	if strings.TrimSpace(nextPrompt) == "" {
		return outcome
	}
	if outcome != "" {
		return outcome // the next prompt is not in the transcript yet
	}
	next := -1
	for i := len(events) - 1; i >= 0 && next < 0; i-- {
		if event := events[i]; event != nil && event.Message != nil && !event.IsSidechain {
			if text, ok := transcriptPromptText(event); ok && transcriptPromptMatches(text, nextPrompt) {
				next = i
			}
		}
	}
	if next < 0 {
		return ""
	}
	outcome, at := runEnding(events[:next], prompts)
	for _, prompt := range prompts {
		// The same text twice ("continue"): the prompt found may be this
		// run's own, and the ending an older run's.
		if transcriptPromptMatches(prompt, nextPrompt) && at.Before(since.Add(-runClockSlack)) {
			return ""
		}
	}
	return outcome
}

// runEnding classifies the end of the transcript, anchored on the newest of
// the prompts it holds, and says when it was written.
func runEnding(events []*jsonlview.SessionEvent, prompts []string) (string, time.Time) {
	for i := len(prompts) - 1; i >= 0; i-- {
		evidence := ClassifyTurnTranscript(events, prompts[i])
		if evidence.At == nil {
			continue // this prompt is not in the transcript
		}
		switch evidence.Kind {
		case TurnEvidenceInterrupted:
			return RunInterrupted, *evidence.At
		case TurnEvidenceCompleted:
			return RunCompleted, *evidence.At
		case TurnEvidenceInconclusive:
			if transcriptEndsInAPIError(events) {
				return RunFailed, *evidence.At
			}
		}
		return "", *evidence.At
	}
	return "", time.Time{}
}

// transcriptEndsInAPIError reports whether the last thing in the transcript
// is Claude Code giving up on a failed request, which sends no Stop.
func transcriptEndsInAPIError(events []*jsonlview.SessionEvent) bool {
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if event == nil || event.Message == nil || event.IsSidechain || (event.Type != "user" && event.Type != "assistant") {
			continue
		}
		if event.Type != "assistant" || event.Message.Model != transcriptSyntheticModel {
			return false
		}
		text := strings.TrimSpace(transcriptBlocksText(event.Message.ContentBlocks, false))
		if text == "No response requested." {
			continue
		}
		return strings.HasPrefix(text, transcriptAPIErrorPrefix)
	}
	return false
}
