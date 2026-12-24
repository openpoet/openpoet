package coordinator

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"openpoet/internal/database"
	"openpoet/internal/sessioninput"
)

// Typed session events (docs/automation/session-events.md). They are
// published besides session.awaiting_input, session.turn_completed and
// platform.session.*, which stay as they are.
const (
	EventNeedsInput    = "session.needs_input"
	EventInputResolved = "session.input_resolved"
	EventRunSettled    = "session.run_settled"
)

// InputRequest is what a session stopped to wait for.
type InputRequest struct {
	SessionID  string
	QuestionID string
	// Kind is question or approval; PromptKind the detailed kind
	// (sessionprompt.Kind*).
	Kind       string
	PromptKind string
	Source     string
	ToolName   string
	Excerpt    string
	DetectedAt time.Time
}

// InputResolution says how an InputRequest stopped being pending.
type InputResolution struct {
	Resolution string
	// ResolvedBy is the actor whose answer OpenPoet delivered ("" when the
	// answer did not go through OpenPoet or nobody answered).
	ResolvedBy string
}

// RunSettlement is how one run (a turn of the agent) ended.
type RunSettlement struct {
	SessionID string
	Outcome   string
	// Basis is where the outcome comes from: agent, transcript, process or
	// inferred.
	Basis  string
	Reason string
	TurnID string
	// StartedAt is zero when the start was not seen.
	StartedAt time.Time
	LastInput *sessioninput.LastInput
}

func (c *Coordinator) RecordNeedsInput(request InputRequest) {
	body := inputRequestBody(request)
	body["excerpt"] = request.Excerpt
	if last := c.lastInput(request.SessionID); last != nil {
		body["last_input"] = last
	}
	c.recordMilestone(EventNeedsInput, request.SessionID, body)
}

func (c *Coordinator) RecordInputResolved(request InputRequest, resolution InputResolution) {
	body := inputRequestBody(request)
	body["resolution"] = resolution.Resolution
	if resolution.ResolvedBy != "" {
		body["resolved_by"] = resolution.ResolvedBy
	}
	c.recordMilestone(EventInputResolved, request.SessionID, body)
}

func (c *Coordinator) RecordRunSettled(run RunSettlement) {
	body := map[string]any{
		"session_id": run.SessionID,
		"outcome":    run.Outcome,
		"basis":      run.Basis,
		"reason":     run.Reason,
	}
	if run.TurnID != "" {
		body["turn_id"] = run.TurnID
	}
	if !run.StartedAt.IsZero() {
		body["started_at"] = run.StartedAt.UTC()
	}
	if run.LastInput != nil {
		body["last_input"] = run.LastInput
	}
	c.recordMilestone(EventRunSettled, run.SessionID, body)
}

func inputRequestBody(request InputRequest) map[string]any {
	body := map[string]any{
		"session_id":  request.SessionID,
		"question_id": request.QuestionID,
		"kind":        request.Kind,
		"prompt_kind": request.PromptKind,
		"source":      request.Source,
	}
	if request.ToolName != "" {
		body["tool_name"] = request.ToolName
	}
	if !request.DetectedAt.IsZero() {
		body["detected_at"] = request.DetectedAt.UTC()
	}
	return body
}

// recordMilestone enqueues the event behind the hook messages already
// waiting: the hook path never touches the database, and a run_settled comes
// after the turn_completed of the same Stop.
func (c *Coordinator) recordMilestone(eventType, sessionID string, body map[string]any) {
	c.enqueue(ingestMsg{kind: "milestone", sessionID: sessionID, eventType: eventType, body: body, ts: c.now()})
}

func (c *Coordinator) processMilestone(msg ingestMsg) {
	// An unresolvable session still gets its event, without a project.
	var projectID int64
	if si := c.session(msg.sessionID); si != nil {
		projectID = si.projectID
	}
	msg.body["project_id"] = projectID
	payload, _ := json.Marshal(msg.body)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.queueEventLocked(database.EventOutboxAppend{
		EventID:       uuid.NewString(),
		EventType:     msg.eventType,
		AggregateType: "session",
		AggregateID:   msg.sessionID,
		Actor:         "coordinator",
		SchemaVersion: 1,
		PayloadJSON:   string(payload),
		OccurredAt:    msg.ts.UTC(),
	})
}
