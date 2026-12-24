package handlers

import (
	"context"
	"encoding/json"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"openpoet/internal/application"
	"openpoet/internal/coordinator"
	"openpoet/internal/database"
	"openpoet/internal/jsonlview"
	"openpoet/internal/sessioninput"
	"openpoet/internal/sessionprompt"
)

// How a pending question stopped being pending (session.input_resolved).
const (
	inputAnswered      = "answered"       // OpenPoet delivered an answer
	inputDismissed     = "dismissed"      // sent back to the agent's own terminal dialog
	inputTimeout       = "timeout"        // nobody answered; the agent was told deny
	inputOutside       = "outside"        // answered in the terminal, or withdrawn by the agent
	inputSessionEnded  = "session_ended"  // the session ended with it open
	inputServerRestart = "server_restart" // the server restarted with it open
)

// Where a run's outcome comes from (session.run_settled basis).
const (
	runBasisAgent      = "agent"      // the agent reported the end of its turn
	runBasisTranscript = "transcript" // the agent's transcript shows the ending
	runBasisProcess    = "process"    // the agent process or the server stopped
	runBasisInferred   = "inferred"   // back at its prompt without saying how it ended
)

const (
	// turnReasonRunSettled is stored instead of the turn's own reason when an
	// open turn's run already settled (an Esc leaves the turn open), so the
	// next boot does not settle it again.
	turnReasonRunSettled = "run_settled"

	// An interrupted run is looked for after this much hook silence, and
	// again at growing intervals while the screen keeps suggesting it.
	runCheckQuiet      = 3 * time.Second
	runCheckMaxBackoff = time.Minute
	runCheckTimeout    = 30 * time.Second
	maxRunPrompts      = 5
)

// runCutOnScreen matches what Claude Code leaves on screen when a turn ends
// without a Stop hook. It only triggers a transcript read, never an outcome:
// the text may be an older turn's.
var runCutOnScreen = regexp.MustCompile(`(?i)\binterrupted\b|api error`)

// milestoneSink publishes the typed session events (*coordinator.Coordinator).
type milestoneSink interface {
	RecordNeedsInput(coordinator.InputRequest)
	RecordInputResolved(coordinator.InputRequest, coordinator.InputResolution)
	RecordRunSettled(coordinator.RunSettlement)
}

type openInput struct {
	request coordinator.InputRequest
	// gone is set on the first look that no longer sees the question: it is
	// resolved on the next one, so a terminal repaint is not a resolution and
	// an answer being delivered has time to say who gave it.
	gone bool
}

// inputNote is what is known about how a session's question was resolved.
// questionID is empty when only the session is known.
type inputNote struct {
	questionID string
	coordinator.InputResolution
}

type sessionRun struct {
	startedAt time.Time
	// emittedAt is the opening event's time on the agent's host (0 unknown).
	emittedAt int64
	turnID    string
	// prompts are the prompt that opened the run and those typed while it
	// ran; empty for agents that report every ending themselves.
	prompts     []string
	lastEventAt time.Time
	nextCheckAt time.Time
	backoff     time.Duration
	checking    bool
	settled     bool
}

// sessionMilestones turns what OpenPoet sees of a session into the typed
// events session.needs_input, session.input_resolved and session.run_settled.
// It only observes: the turn state that guards sends is kept elsewhere
// (HookHandler.turns) and is never changed from here.
type sessionMilestones struct {
	mu     sync.Mutex
	sink   milestoneSink
	inputs map[string]*openInput
	notes  map[string]inputNote
	runs   map[string]*sessionRun
	// cut holds sessions whose run settled while their turn stayed open.
	cut map[string]bool

	now        func() time.Time
	transcript func(ctx context.Context, sessionID string) ([]*jsonlview.SessionEvent, string, error)
	screen     func(sessionID string) string
	lastInput  func(sessionID string) (sessioninput.LastInput, bool)
	// status reads a session's stored status when its process is gone.
	status func(sessionID string) string
	// shuttingDown (called with mu held) silences the events of a server shutdown: the sessions
	// come back, and the next boot settles what was open.
	shuttingDown func() bool
	// persistTurn stores the session's turn again after cut changed.
	persistTurn func(sessionID string)
}

func newSessionMilestones() *sessionMilestones {
	return &sessionMilestones{
		inputs: map[string]*openInput{}, notes: map[string]inputNote{},
		runs: map[string]*sessionRun{}, cut: map[string]bool{}, now: time.Now,
	}
}

// SetMilestoneSink starts publishing the typed session events.
func (h *HookHandler) SetMilestoneSink(sink milestoneSink) {
	h.milestones.mu.Lock()
	h.milestones.sink = sink
	h.milestones.mu.Unlock()
}

func (m *sessionMilestones) silent() bool {
	return m.sink == nil || m.shuttingDown != nil && m.shuttingDown()
}

// ---------------------------------------------------------------------------
// Pending questions

func inputRequestFrom(sessionID string, q *sessionprompt.Question) coordinator.InputRequest {
	return coordinator.InputRequest{
		SessionID: sessionID, QuestionID: q.ID, Kind: sessionprompt.RequestKind(q), PromptKind: q.Kind,
		Source: q.Source, ToolName: q.ToolName, Excerpt: attentionExcerpt(q.Text), DetectedAt: q.DetectedAt,
	}
}

// observeInput takes the question a running session is stopped on now (nil
// for none). The question monitor calls it on every tick.
func (m *sessionMilestones) observeInput(sessionID string, q *sessionprompt.Question) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.silent() {
		return
	}
	open := m.inputs[sessionID]
	if open != nil && q != nil && q.ID == open.request.QuestionID {
		open.gone = false
		return
	}
	if open != nil {
		if q == nil && !open.gone {
			open.gone = true
			return
		}
		m.resolveInputLocked(open.request, inputOutside)
	}
	if q == nil {
		return
	}
	// A note left by an earlier question never explains this one.
	if note, ok := m.notes[sessionID]; ok && note.questionID != q.ID {
		delete(m.notes, sessionID)
	}
	request := inputRequestFrom(sessionID, q)
	m.inputs[sessionID] = &openInput{request: request}
	m.sink.RecordNeedsInput(request)
}

// dropEndedInputs resolves the questions of sessions no longer running.
func (m *sessionMilestones) dropEndedInputs(running map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.silent() {
		return
	}
	for sessionID, open := range m.inputs {
		if !running[sessionID] {
			m.resolveInputLocked(open.request, inputSessionEnded)
		}
	}
	for sessionID := range m.notes {
		if !running[sessionID] {
			delete(m.notes, sessionID)
		}
	}
}

func (m *sessionMilestones) resolveInputLocked(request coordinator.InputRequest, fallback string) {
	resolution := coordinator.InputResolution{Resolution: fallback}
	if note, ok := m.notes[request.SessionID]; ok && (note.questionID == "" || note.questionID == request.QuestionID) {
		resolution = note.InputResolution
		delete(m.notes, request.SessionID)
	}
	delete(m.inputs, request.SessionID)
	m.sink.RecordInputResolved(request, resolution)
}

// noteInput remembers how a parked hook request was resolved.
func (m *sessionMilestones) noteInput(sessionID, questionID, resolution string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	note := m.notes[sessionID]
	if note.questionID != "" && note.questionID != questionID {
		note = inputNote{}
	}
	note.questionID, note.Resolution = questionID, resolution
	m.notes[sessionID] = note
}

// noteInputActor remembers who answered the session's question. It comes
// from the application services, after the answer was delivered.
func (m *sessionMilestones) noteInputActor(sessionID string, actor application.Actor) {
	m.mu.Lock()
	defer m.mu.Unlock()
	note, noted := m.notes[sessionID]
	if !noted && m.inputs[sessionID] == nil {
		return // the question was never published, or is already resolved
	}
	if note.Resolution == "" {
		note.Resolution = inputAnswered
	}
	note.ResolvedBy = application.EventActorValue(actor)
	m.notes[sessionID] = note
}

// ---------------------------------------------------------------------------
// Runs

func (m *sessionMilestones) touch(sessionID string) {
	m.mu.Lock()
	if run := m.runs[sessionID]; run != nil {
		run.lastEventAt = m.now()
	}
	m.mu.Unlock()
}

// observeHook follows a session's runs through its hook events. It must see
// the event before the turn state and the input attribution do.
func (m *sessionMilestones) observeHook(sessionID, backend, eventName string, hookEvent map[string]interface{}, emittedAt int64) {
	m.touch(sessionID)
	text := func(key string) string { value, _ := hookEvent[key].(string); return value }
	switch eventName {
	case "UserPromptSubmit":
		m.openRun(sessionID, "", text("prompt"), emittedAt)
	case "mode_changed":
		switch text("mode") {
		case "":
		case "idle":
			// Copilot reports the end of a turn this way; it also says idle
			// once at startup, with no run open.
			if m.runOpen(sessionID) {
				m.settleReported(sessionID, text("turn_id"), text("turn_status"), "mode_changed=idle", emittedAt)
			}
		default:
			m.openRun(sessionID, text("turn_id"), "", emittedAt)
		}
	case "Stop":
		// Copilot's sessionEnd arrives as a Stop too, usually between turns.
		if (backend == "copilot" || backend == "acp") && !m.runOpen(sessionID) {
			return
		}
		m.settleReported(sessionID, text("turn_id"), text("turn_status"), "Stop", emittedAt)
	case "Notification":
		if strings.Contains(text("message"), "waiting for your input") {
			m.checkRun(sessionID, "Notification(idle)", true, emittedAt)
		}
	case "SessionStart":
		// A compaction restarts the transcript in the middle of a turn; any
		// other start means the agent is at a fresh prompt.
		if text("source") != "compact" {
			m.settleOpen(sessionID, emittedAt, application.RunInterrupted, runBasisInferred, "SessionStart")
		}
	}
}

func (m *sessionMilestones) runOpen(sessionID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runs[sessionID] != nil
}

func (m *sessionMilestones) openRun(sessionID, turnID, prompt string, emittedAt int64) {
	m.mu.Lock()
	previous := m.runs[sessionID]
	now := m.now()
	if previous != nil && (prompt == "" || len(previous.prompts) == 0) {
		// The same run seen through another event, or an agent that reports
		// every ending itself: a new turn id is the only sign of a new run.
		if turnID == "" || turnID == previous.turnID {
			if prompt != "" {
				previous.prompts = append(previous.prompts, prompt)
			}
			m.mu.Unlock()
			return
		}
	}
	run := &sessionRun{startedAt: now, lastEventAt: now, emittedAt: emittedAt, turnID: turnID}
	if prompt != "" {
		run.prompts = []string{prompt}
	}
	m.runs[sessionID] = run
	wasCut := m.cut[sessionID]
	delete(m.cut, sessionID)
	persist := m.persistTurn
	var last *sessioninput.LastInput
	check := previous != nil && len(previous.prompts) > 0 && prompt != "" && m.transcript != nil && !m.silent()
	if check {
		last = m.lastInputLocked(sessionID)
	}
	m.mu.Unlock()
	if wasCut && persist != nil {
		persist(sessionID)
	}
	if check {
		go m.splitRuns(sessionID, previous, run, prompt, last)
	}
}

// splitRuns decides what a prompt accepted while a run was open means: the
// run before it had been cut (an Esc sends no Stop) and settles now, or the
// prompt was typed into a run that is still going and both are one.
func (m *sessionMilestones) splitRuns(sessionID string, previous, run *sessionRun, prompt string, last *sessioninput.LastInput) {
	outcome := m.readOutcome(sessionID, previous, prompt)
	m.mu.Lock()
	defer m.mu.Unlock()
	switch outcome {
	case application.RunInterrupted, application.RunFailed:
		m.settleRunLocked(sessionID, previous, outcome, runBasisTranscript, "UserPromptSubmit", last)
		return
	case application.RunCompleted:
		return // its own Stop, still on the way, settles it
	}
	if previous.settled {
		return
	}
	// emittedAt stays the newer one: the Stop of both comes after it.
	run.startedAt = previous.startedAt
	run.prompts = append(append([]string(nil), previous.prompts...), run.prompts...)
	if len(run.prompts) > maxRunPrompts {
		run.prompts = run.prompts[len(run.prompts)-maxRunPrompts:]
	}
}

// settleReported settles the run the agent itself says ended. Every Stop
// settles a run, like it completes a turn, even when its start was not seen.
func (m *sessionMilestones) settleReported(sessionID, turnID, status, reason string, emittedAt int64) {
	outcome := application.RunCompleted
	switch status {
	case application.RunFailed, application.RunInterrupted, application.RunCancelled:
		outcome = status
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	run, last := m.runs[sessionID], m.lastInputLocked(sessionID)
	if run != nil && run.openedAfter(emittedAt) {
		run, last = nil, nil // a late delivery of the run before
	}
	if run == nil {
		run = &sessionRun{turnID: turnID}
	}
	if turnID != "" {
		run.turnID = turnID
	}
	m.settleRunLocked(sessionID, run, outcome, runBasisAgent, reason, last)
}

func (r *sessionRun) openedAfter(emittedAt int64) bool {
	return emittedAt > 0 && r.emittedAt > emittedAt
}

func (m *sessionMilestones) settleOpen(sessionID string, emittedAt int64, outcome, basis, reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if run := m.runs[sessionID]; run != nil && !run.openedAfter(emittedAt) {
		m.settleRunLocked(sessionID, run, outcome, basis, reason, m.lastInputLocked(sessionID))
	}
}

// settleReconciled settles the run whose turn sessions.reconcile_turn closed.
func (m *sessionMilestones) settleReconciled(sessionID, evidence string) {
	outcome := application.RunInterrupted
	if evidence == application.TurnEvidenceCompleted {
		outcome = application.RunCompleted
	}
	m.settleOpen(sessionID, 0, outcome, runBasisTranscript, "reconciled")
}

// sessionEnded settles the run a session's process took with it.
func (m *sessionMilestones) sessionEnded(sessionID string) {
	m.mu.Lock()
	delete(m.cut, sessionID)
	run := m.runs[sessionID]
	if run == nil || m.silent() {
		delete(m.runs, sessionID)
		m.mu.Unlock()
		return
	}
	readStatus := m.status
	m.mu.Unlock()
	status := ""
	if readStatus != nil {
		status = readStatus(sessionID)
	}
	outcome, reason := application.RunInterrupted, "agent_exited"
	switch status {
	case "stopped":
		outcome, reason = application.RunCancelled, "session_stopped"
	case "error":
		outcome, reason = application.RunFailed, "session_error"
	case "starting", "running": // a dropped remote connection, being reopened
		reason = "connection_lost"
	}
	m.settleOpen(sessionID, 0, outcome, runBasisProcess, reason)
}

// checkScreens looks for runs that ended without a Stop: the hooks went
// quiet and the screen suggests an interruption or a failed request. The
// transcript decides.
func (m *sessionMilestones) checkScreens() {
	m.mu.Lock()
	now := m.now()
	var due []string
	if m.screen != nil && !m.silent() {
		for sessionID, run := range m.runs {
			if len(run.prompts) > 0 && !run.checking && now.Sub(run.lastEventAt) >= runCheckQuiet && !now.Before(run.nextCheckAt) {
				due = append(due, sessionID)
			}
		}
	}
	m.mu.Unlock()
	for _, sessionID := range due {
		if runCutOnScreen.MatchString(m.screen(sessionID)) {
			m.checkRun(sessionID, "screen", false, 0)
		}
	}
}

// checkRun reads the transcript of an open run in the background and settles
// it when it shows an ending. atPrompt says the agent reported being back at
// its prompt, so the run is over even when the transcript does not tell how.
func (m *sessionMilestones) checkRun(sessionID, reason string, atPrompt bool, emittedAt int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	run := m.runs[sessionID]
	if run == nil || run.openedAfter(emittedAt) || run.checking && !atPrompt || m.silent() {
		return
	}
	run.checking = true
	run.backoff = min(max(2*run.backoff, runCheckQuiet), runCheckMaxBackoff)
	run.nextCheckAt = m.now().Add(run.backoff)
	last := m.lastInputLocked(sessionID)
	go func() {
		outcome := m.readOutcome(sessionID, run, "")
		m.mu.Lock()
		run.checking = false
		current := m.runs[sessionID] == run
		switch {
		case !current:
		case outcome == application.RunInterrupted, outcome == application.RunFailed, outcome != "" && atPrompt:
			m.settleRunLocked(sessionID, run, outcome, runBasisTranscript, reason, last)
		case atPrompt && m.inputs[sessionID] == nil:
			m.settleRunLocked(sessionID, run, application.RunInterrupted, runBasisInferred, reason, last)
		}
		settled := current && run.settled
		if settled {
			m.cut[sessionID] = true
		}
		persist := m.persistTurn
		m.mu.Unlock()
		if settled && persist != nil {
			persist(sessionID)
		}
	}()
}

func (m *sessionMilestones) readOutcome(sessionID string, run *sessionRun, nextPrompt string) string {
	m.mu.Lock()
	read, prompts, since := m.transcript, append([]string(nil), run.prompts...), run.startedAt
	m.mu.Unlock()
	if read == nil || len(prompts) == 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), runCheckTimeout)
	defer cancel()
	events, unavailable, err := read(ctx, sessionID)
	if err != nil || unavailable != "" {
		return ""
	}
	return application.RunOutcomeFromTranscript(events, prompts, nextPrompt, since)
}

func (m *sessionMilestones) lastInputLocked(sessionID string) *sessioninput.LastInput {
	if m.lastInput == nil {
		return nil
	}
	last, ok := m.lastInput(sessionID)
	if !ok {
		return nil
	}
	return &last
}

// settleRunLocked publishes a run's outcome once.
func (m *sessionMilestones) settleRunLocked(sessionID string, run *sessionRun, outcome, basis, reason string, last *sessioninput.LastInput) {
	if run.settled || m.silent() {
		return
	}
	run.settled = true
	if m.runs[sessionID] == run {
		delete(m.runs, sessionID)
	}
	m.sink.RecordRunSettled(coordinator.RunSettlement{
		SessionID: sessionID, Outcome: outcome, Basis: basis, Reason: reason,
		TurnID: run.turnID, StartedAt: run.startedAt, LastInput: last,
	})
}

// ---------------------------------------------------------------------------
// Server restart

// turnReason is the reason a session's turn is stored with.
func (m *sessionMilestones) turnReason(sessionID string, turn application.SessionTurnState) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if turn.Open && m.cut[sessionID] {
		return turnReasonRunSettled
	}
	return turn.Reason
}

// settleRestart settles what the previous server process left open: the
// questions still pending and the runs of the sessions that were mid-turn.
func (m *sessionMilestones) settleRestart(unresolved []database.EventOutboxEvent, sessions []database.Session, states map[string]database.SessionRestartState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.silent() {
		return
	}
	for _, event := range unresolved {
		var payload struct {
			QuestionID string    `json:"question_id"`
			Kind       string    `json:"kind"`
			PromptKind string    `json:"prompt_kind"`
			Source     string    `json:"source"`
			ToolName   string    `json:"tool_name"`
			DetectedAt time.Time `json:"detected_at"`
		}
		if err := json.Unmarshal([]byte(event.PayloadJSON), &payload); err != nil {
			log.Printf("[Milestones] unreadable %s %s: %v", event.EventType, event.EventID, err)
			continue
		}
		m.sink.RecordInputResolved(coordinator.InputRequest{
			SessionID: event.AggregateID, QuestionID: payload.QuestionID, Kind: payload.Kind, PromptKind: payload.PromptKind,
			Source: payload.Source, ToolName: payload.ToolName, DetectedAt: payload.DetectedAt,
		}, coordinator.InputResolution{Resolution: inputServerRestart})
	}
	for _, session := range sessions {
		state, known := states[session.ID]
		if !known || !state.TurnOpen || state.TurnReason == turnReasonRunSettled || state.TurnReason == turnReasonContinuation {
			continue
		}
		m.sink.RecordRunSettled(coordinator.RunSettlement{
			SessionID: session.ID, Outcome: application.RunInterrupted, Basis: runBasisProcess,
			Reason: inputServerRestart, StartedAt: state.TurnSince.Time,
		})
	}
}
