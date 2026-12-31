package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"openpoet/internal/application"
	"openpoet/internal/coordinator"
	"openpoet/internal/database"
	"openpoet/internal/sessionprompt"
)

type milestoneRecorder struct {
	mu     sync.Mutex
	events []string // "needs h_1 approval/tool_permission", ...
	runs   []coordinator.RunSettlement
}

func (r *milestoneRecorder) add(event string) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
}
func (r *milestoneRecorder) RecordNeedsInput(q coordinator.InputRequest) {
	r.add("needs " + q.QuestionID + " " + q.Kind + "/" + q.PromptKind)
}
func (r *milestoneRecorder) RecordInputResolved(q coordinator.InputRequest, res coordinator.InputResolution) {
	r.add(strings.TrimSpace("resolved " + q.QuestionID + " " + res.Resolution + " " + res.ResolvedBy))
}
func (r *milestoneRecorder) RecordRunSettled(run coordinator.RunSettlement) {
	r.mu.Lock()
	r.runs = append(r.runs, run)
	r.mu.Unlock()
	r.add("settled " + run.Outcome + " " + run.Basis + " " + run.Reason)
}

func (r *milestoneRecorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...)
}

// want waits for exactly these events (runs are settled in the background)
// and then makes sure no other one follows.
func (r *milestoneRecorder) want(t *testing.T, events ...string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for len(r.list()) < len(events) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	if got := r.list(); strings.Join(got, "\n") != strings.Join(events, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(events, "\n"))
	}
}

// milestoneHarness adds the typed events to the turn harness: hooks over
// HTTP, a fake transcript, a fake screen and a movable clock.
type milestoneHarness struct {
	*turnHarness
	events *milestoneRecorder
	screen string
	status string
	skew   time.Duration
}

func newMilestoneHarness(t *testing.T) *milestoneHarness {
	t.Helper()
	h := &milestoneHarness{turnHarness: newTurnHarness(t), events: &milestoneRecorder{}}
	m := h.hook.milestones
	m.transcript = h.transcripts.SessionTranscript
	m.screen = func(string) string { return h.screen }
	m.status = func(string) string { return h.status }
	m.lastInput = h.hook.LastSessionInput
	m.now = func() time.Time { return time.Now().Add(h.skew) }
	h.hook.SetMilestoneSink(h.events)
	return h
}

func (h *milestoneHarness) stop(t *testing.T, status string) {
	t.Helper()
	event := map[string]any{"hook_event_name": "Stop"}
	if status != "" {
		event["turn_status"] = status
	}
	h.post(t, event)
}

// quiet moves the clock and lets the question monitor look at the screen.
func (h *milestoneHarness) quiet(d time.Duration) {
	m := h.hook.milestones
	m.mu.Lock()
	h.skew += d
	m.mu.Unlock()
	m.checkScreens()
}

// look is one tick of the question monitor.
func (h *milestoneHarness) look() {
	h.hook.milestones.observeInput(turnTestSession, h.hook.pendingHookQuestion(turnTestSession))
}

// park posts a PermissionRequest and returns once it is parked; the returned
// function waits for the hook's answer.
func (h *milestoneHarness) park(t *testing.T, ctx context.Context, tool, input string) (string, func()) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/hooks/permission", strings.NewReader(
		`{"hook_event_name":"PermissionRequest","tool_name":"`+tool+`","tool_input":`+input+`}`)).WithContext(ctx)
	req.Header.Set("X-Session-ID", turnTestSession)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.hook.HandlePermission(httptest.NewRecorder(), req)
	}()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if q := h.hook.pendingHookQuestion(turnTestSession); q != nil {
			return q.ID, func() { <-done }
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("permission request was not parked")
	return "", nil
}

func (h *milestoneHarness) effects() *platformEffects {
	return &platformEffects{api: &API{hookHandler: h.hook}}
}

func TestNeedsInputTellsQuestionsFromApprovals(t *testing.T) {
	for _, c := range []struct{ tool, input, kind string }{
		{"Bash", `{"command":"ls"}`, "approval/tool_permission"},
		{"ExitPlanMode", `{"plan":"1. do it"}`, "approval/plan_approval"},
		{"AskUserQuestion", `{"questions":[{"question":"Which?","options":[{"label":"A"},{"label":"B"}]}]}`, "question/ask_user_question"},
	} {
		h := newMilestoneHarness(t)
		ctx, cancel := context.WithCancel(context.Background())
		id, wait := h.park(t, ctx, c.tool, c.input)
		h.look()
		h.look() // the same question is announced once
		h.events.want(t, "needs "+id+" "+c.kind)
		cancel()
		wait()
	}
}

// Answered from the UI: the resolution names who answered.
func TestInputResolvedByTheUI(t *testing.T) {
	h := newMilestoneHarness(t)
	id, wait := h.park(t, context.Background(), "Bash", `{"command":"ls"}`)
	h.look()
	service := application.NewHookResponseService(h.hook, h.effects())
	auth := application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "local-ui"}, Reason: "ok", Approved: true, ApprovedBy: "local-ui"}
	if err := service.RespondPermission(context.Background(), application.RespondPermissionCommand{
		SessionID: turnTestSession, Response: application.HookPermissionResponse{Behavior: "allow"}, Authorization: auth,
	}); err != nil {
		t.Fatal(err)
	}
	wait()
	h.look()
	h.look()
	h.events.want(t, "needs "+id+" approval/tool_permission", "resolved "+id+" answered user:local-ui")
}

// Answered through sessions.answer_prompt (automation or a decision card).
func TestInputResolvedByAutomation(t *testing.T) {
	h := newMilestoneHarness(t)
	id, wait := h.park(t, context.Background(), "Bash", `{"command":"ls"}`)
	h.look()
	store := &turnTestStore{session: database.Session{ID: turnTestSession, Status: "running"}}
	service := application.NewSessionQuestionService(store, platformSessionQuestions{hook: h.hook}, h.effects())
	if _, err := service.Answer(context.Background(), application.AnswerSessionQuestionCommand{
		SessionID: turnTestSession, QuestionID: id, Answer: sessionprompt.Answer{Option: 1}, Authorization: turnOperator(),
	}); err != nil {
		t.Fatal(err)
	}
	wait()
	h.look()
	h.look()
	h.events.want(t, "needs "+id+" approval/tool_permission", "resolved "+id+" answered automation_client:operator")
}

// Another channel: the person answers in the terminal and the agent drops
// its hook request, so OpenPoet never carries the answer.
func TestInputResolvedOutsideOpenPoet(t *testing.T) {
	h := newMilestoneHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	id, wait := h.park(t, ctx, "Bash", `{"command":"ls"}`)
	h.look()
	cancel()
	wait()
	h.look()
	h.look()
	h.events.want(t, "needs "+id+" approval/tool_permission", "resolved "+id+" outside")
}

func TestInputResolvedByTimeoutAndDismissal(t *testing.T) {
	h := newMilestoneHarness(t)
	h.hook.permissionTimeout = 80 * time.Millisecond
	first, wait := h.park(t, context.Background(), "Bash", `{"command":"ls"}`)
	h.look()
	wait()
	h.look()
	h.look()

	h.hook.permissionTimeout = time.Minute
	second, wait := h.park(t, context.Background(), "Bash", `{"command":"ls"}`)
	h.look()
	if err := h.hook.RespondPermission(context.Background(), turnTestSession, application.HookPermissionResponse{Behavior: "passthrough"}); err != nil {
		t.Fatal(err)
	}
	wait()
	h.look()
	h.look()
	h.events.want(t,
		"needs "+first+" approval/tool_permission", "resolved "+first+" timeout",
		"needs "+second+" approval/tool_permission", "resolved "+second+" dismissed")
}

func TestTerminalQuestionTransitions(t *testing.T) {
	h := newMilestoneHarness(t)
	m := h.hook.milestones
	trust := &sessionprompt.Question{ID: "t_trust", Source: sessionprompt.SourceTerminal, Kind: sessionprompt.KindWorkspaceTrust}
	menu := &sessionprompt.Question{ID: "t_menu", Source: sessionprompt.SourceTerminal, Kind: sessionprompt.KindSelection}
	m.observeInput("s2", trust)
	m.observeInput("s2", nil) // a repaint: back on the next look
	m.observeInput("s2", trust)
	m.observeInput("s2", menu) // one dialog straight after another
	m.dropEndedInputs(map[string]bool{"s2": true})
	m.dropEndedInputs(map[string]bool{})
	h.events.want(t,
		"needs t_trust approval/workspace_trust", "resolved t_trust outside",
		"needs t_menu question/selection", "resolved t_menu session_ended")
}

func TestRunSettledByTheAgent(t *testing.T) {
	h := newMilestoneHarness(t)
	h.prompt(t, "first")
	h.stop(t, "")
	for _, status := range []string{"completed", "failed", "interrupted"} {
		h.post(t, map[string]any{"hook_event_name": "mode_changed", "mode": "executing", "turn_id": "t-" + status, "prompt": "go"})
		h.stop(t, status)
	}
	h.stop(t, "") // the start was not seen (server restarted mid-turn)
	h.events.want(t, "settled completed agent Stop", "settled completed agent Stop",
		"settled failed agent Stop", "settled interrupted agent Stop", "settled completed agent Stop")
	runs := h.events.runs
	if runs[0].StartedAt.IsZero() || runs[2].TurnID != "t-failed" || !runs[4].StartedAt.IsZero() {
		t.Fatalf("runs = %+v", runs)
	}
	if runs[0].LastInput == nil {
		t.Fatal("run_settled lacks last_input")
	}
}

func TestRunSettledCopilotIdle(t *testing.T) {
	h := newMilestoneHarness(t)
	mode := func(event map[string]any) {
		event["hook_event_name"] = "mode_changed"
		h.hook.applyHookEvent(turnTestSession, "acp", event, 0, "")
	}
	mode(map[string]any{"mode": "idle"}) // startup
	mode(map[string]any{"mode": "executing"})
	h.hook.applyHookEvent(turnTestSession, "acp", map[string]any{"hook_event_name": "userPromptSubmitted"}, 0, "")
	mode(map[string]any{"mode": "idle", "turn_status": "interrupted"})
	h.hook.applyHookEvent(turnTestSession, "acp", map[string]any{"hook_event_name": "sessionEnd"}, 0, "")
	h.events.want(t, "settled interrupted agent mode_changed=idle")
}

// An Esc sends no hook at all. The screen suggests it, the transcript proves
// it, and the turn state that guards sends does not change.
func TestRunSettledInterruptedByEsc(t *testing.T) {
	h := newMilestoneHarness(t)
	h.prompt(t, turnPrompt)
	h.preTool(t, "Bash", "toolu_A")
	h.transcripts.set(tPrompt(turnPrompt), tToolUse("Bash", "toolu_A"))
	h.screen = "⎿ Interrupted · What should Claude do instead?" // an older turn's
	h.quiet(10 * time.Second)
	h.events.want(t)

	h.transcripts.set(tPrompt(turnPrompt), tToolUse("Bash", "toolu_A"), tToolResult("toolu_A", true, "rejected"), tInterrupt(true))
	h.quiet(10 * time.Second)
	h.events.want(t, "settled interrupted transcript screen")
	if !h.turnOpen(t) {
		t.Fatal("settling the run closed the turn")
	}
	turn, _ := h.hook.SessionTurnState(turnTestSession)
	if got := h.hook.milestones.turnReason(turnTestSession, turn); got != turnReasonRunSettled {
		t.Fatalf("stored turn reason = %q", got)
	}

	// The next prompt is a run of its own.
	h.prompt(t, "again")
	if got := h.hook.milestones.turnReason(turnTestSession, turn); got != turn.Reason {
		t.Fatalf("stored turn reason after a new prompt = %q", got)
	}
	h.stop(t, "")
	h.events.want(t, "settled interrupted transcript screen", "settled completed agent Stop")
}

func TestRunNotCheckedWithoutASignOnScreen(t *testing.T) {
	h := newMilestoneHarness(t)
	h.prompt(t, turnPrompt)
	h.transcripts.onRead = func() { t.Error("transcript read with nothing on screen") }
	h.screen = "✻ Working… (45s · esc to interrupt)"
	h.quiet(time.Hour)
	h.events.want(t)
}

// The Esc was missed on screen: the prompt that follows settles the run.
func TestRunSettledByTheNextPrompt(t *testing.T) {
	h := newMilestoneHarness(t)
	h.prompt(t, "continue")
	h.transcripts.set(tPrompt("continue"), tReply("working", ""), tInterrupt(false))
	h.prompt(t, "do the other thing")
	h.events.want(t, "settled interrupted transcript UserPromptSubmit")
	h.stop(t, "")
	h.events.want(t, "settled interrupted transcript UserPromptSubmit", "settled completed agent Stop")
}

// A prompt typed while the agent works joins the run.
func TestPromptTypedMidRunIsTheSameRun(t *testing.T) {
	h := newMilestoneHarness(t)
	h.prompt(t, turnPrompt)
	started := h.hook.milestones.runs[turnTestSession].startedAt
	h.transcripts.set(tPrompt(turnPrompt), tToolUse("Bash", "toolu_A"), tToolResult("toolu_A", false, "ok"))
	h.prompt(t, "and also this")
	h.events.want(t)
	h.stop(t, "")
	h.events.want(t, "settled completed agent Stop")
	if !h.events.runs[0].StartedAt.Equal(started) {
		t.Fatalf("run started at %v, want %v", h.events.runs[0].StartedAt, started)
	}
}

func TestRunSettledFailedByAPIError(t *testing.T) {
	h := newMilestoneHarness(t)
	h.prompt(t, turnPrompt)
	failed := tReply("API Error: Server error mid-response.", "stop_sequence")
	failed.Message.Model = "<synthetic>"
	h.transcripts.set(tPrompt(turnPrompt), failed)
	h.screen = "⎿ API Error: Server error mid-response."
	h.quiet(10 * time.Second)
	h.events.want(t, "settled failed transcript screen")
}

func TestRunSettledByIdleNotification(t *testing.T) {
	idle := map[string]any{"hook_event_name": "Notification", "message": "Claude is waiting for your input"}
	h := newMilestoneHarness(t)
	h.prompt(t, turnPrompt)
	h.transcripts.reason = "not_found"
	h.post(t, idle)
	h.events.want(t, "settled interrupted inferred Notification(idle)")

	h = newMilestoneHarness(t)
	h.prompt(t, turnPrompt)
	h.transcripts.set(tPrompt(turnPrompt), tReply("done", "end_turn"))
	h.post(t, idle)
	h.post(t, idle)
	h.events.want(t, "settled completed transcript Notification(idle)")
}

func TestRunSettledWhenTheSessionEnds(t *testing.T) {
	for status, want := range map[string]string{
		"stopped":   "settled cancelled process session_stopped",
		"error":     "settled failed process session_error",
		"completed": "settled interrupted process agent_exited",
		"running":   "settled interrupted process connection_lost",
	} {
		h := newMilestoneHarness(t)
		h.status = status
		h.prompt(t, turnPrompt)
		h.hook.ClearSession(turnTestSession)
		h.hook.ClearSession(turnTestSession)
		h.events.want(t, want)
	}
}

func TestRunSettledByReconcile(t *testing.T) {
	h := newMilestoneHarness(t)
	h.prompt(t, turnPrompt)
	h.effects().RecordSessionTurnReconciliation(context.Background(), application.SessionTurnReconciliation{
		SessionID: turnTestSession, Outcome: "refused", Evidence: application.TurnEvidenceToolRunning})
	h.effects().RecordSessionTurnReconciliation(context.Background(), application.SessionTurnReconciliation{
		SessionID: turnTestSession, Outcome: "reconciled", Evidence: application.TurnEvidenceInterrupted})
	h.events.want(t, "settled interrupted transcript reconciled")
}

// A Stop delivered after the next prompt belongs to the run before it.
func TestLateStopKeepsTheNewRunOpen(t *testing.T) {
	h := newMilestoneHarness(t)
	h.prompt(t, "one")
	late := h.clock.Add(int64(time.Millisecond))
	h.transcripts.set(tPrompt("one"), tReply("done", "end_turn"))
	h.prompt(t, "two")
	h.postWith(t, map[string]any{"hook_event_name": "Stop"}, "late", late)
	h.stop(t, "")
	h.events.want(t, "settled completed agent Stop", "settled completed agent Stop")
	if !h.events.runs[0].StartedAt.IsZero() || h.events.runs[1].StartedAt.IsZero() {
		t.Fatalf("runs = %+v", h.events.runs)
	}
}

// A restart says nothing while it stops the sessions; the next boot settles
// the open questions and the runs that were open, once.
func TestRestartSettlesWhatWasOpen(t *testing.T) {
	ctx := context.Background()
	h := newMilestoneHarness(t)
	m := h.hook.milestones
	stopping := false
	m.shuttingDown = func() bool { return stopping }
	h.prompt(t, turnPrompt)
	m.observeInput("s2", &sessionprompt.Question{ID: "t_menu", Kind: sessionprompt.KindSelection})
	stopping = true
	m.observeInput("s2", nil)
	m.dropEndedInputs(map[string]bool{})
	h.hook.ClearSession(turnTestSession)
	h.events.want(t, "needs t_menu question/selection")

	db, err := database.New(filepath.Join(t.TempDir(), "restart.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	at := time.Now().Add(-time.Minute)
	appendEvent := func(id, eventType, sessionID, questionID string, at time.Time) {
		tx, err := db.BeginTxx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		payload, _ := json.Marshal(map[string]any{"question_id": questionID, "kind": "question", "prompt_kind": "selection"})
		if _, err := database.AppendEventOutbox(ctx, tx, database.EventOutboxAppend{EventID: id, EventType: eventType,
			AggregateType: "session", AggregateID: sessionID, Actor: "coordinator", PayloadJSON: string(payload), OccurredAt: at}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	appendEvent("1", coordinator.EventNeedsInput, "s1", "q1", at)
	appendEvent("2", coordinator.EventInputResolved, "s1", "q1", at)
	appendEvent("3", coordinator.EventNeedsInput, "s2", "t_menu", at)
	appendEvent("4", coordinator.EventNeedsInput, "s3", "new", time.Now().Add(time.Minute)) // asked after the boot
	unresolved, err := db.ListUnresolvedInputEvents(ctx, time.Now())
	if err != nil || len(unresolved) != 1 {
		t.Fatalf("unresolved = %+v, %v", unresolved, err)
	}

	next := newMilestoneHarness(t)
	open := func(reason string) database.SessionRestartState {
		return database.SessionRestartState{TurnOpen: true, TurnReason: reason, TurnSince: sql.NullTime{Time: at, Valid: true}}
	}
	next.hook.milestones.settleRestart(unresolved, sessions("mid", "esc", "again", "idle", "unknown"), map[string]database.SessionRestartState{
		"mid": open("UserPromptSubmit"), "esc": open(turnReasonRunSettled), "again": open(turnReasonContinuation), "idle": {},
	})
	next.events.want(t, "resolved t_menu server_restart", "settled interrupted process server_restart")
	if run := next.events.runs[0]; run.SessionID != "mid" || !run.StartedAt.Equal(at) {
		t.Fatalf("run = %+v", run)
	}
}

// The recovery stores the settled mark and hands the boot what was open.
func TestRestartRecoveryCarriesTheSettledRun(t *testing.T) {
	h := newRecoveryHarness(t)
	before := h.process()
	before.turnReason = func(id string, turn application.SessionTurnState) string {
		if id == "esc" {
			return turnReasonRunSettled
		}
		return turn.Reason
	}
	h.turn(before, "esc", true, "UserPromptSubmit")
	h.turn(before, "mid", true, "UserPromptSubmit")
	before.PersistAwaitingInput("esc", false)
	before.SnapshotForShutdown([]string{"esc", "mid"})
	if !before.stopping.Load() {
		t.Fatal("the shutdown snapshot does not silence the events")
	}
	h.reset()
	after := h.process()
	var reasons map[string]database.SessionRestartState
	after.settleOpen = func(_ context.Context, _ time.Time, _ []database.Session, states map[string]database.SessionRestartState) {
		reasons = map[string]database.SessionRestartState{}
		for id, state := range states {
			reasons[id] = state
		}
	}
	after.RunBoot(context.Background(), sessions("esc", "mid"))
	h.waitPrompts(2)
	if reasons["esc"].TurnReason != turnReasonRunSettled || reasons["mid"].TurnReason != "UserPromptSubmit" {
		t.Fatalf("states at boot = %+v", reasons)
	}
}
