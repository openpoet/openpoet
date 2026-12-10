package handlers

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/sessionprompt"
	"openpoet/internal/websocket"
)

const (
	// decisionPromptSource marks cards made from a session's pending
	// question; their answer goes back to that question.
	decisionPromptSource = "session_prompt"
	decisionPromptPrefix = "prompt:"
	// decisionPromptsSetting turns the cards made from session questions
	// off ("off") globally; decisionPromptsSetting + ":" + project id does it
	// for one project. Both default to on.
	decisionPromptsSetting = "decisions_session_prompts"
	decisionDeliveryWait   = 30 * time.Second
)

// decisionSessionInput types a line into a running session.
type decisionSessionInput interface {
	SendInput(ctx context.Context, command application.SendSessionInputCommand) error
}

// decisionQuestionAnswerer answers a session's pending question.
type decisionQuestionAnswerer interface {
	Answer(ctx context.Context, command application.AnswerSessionQuestionCommand) (*application.AnswerSessionQuestionResult, error)
}

// decisionEffects carries committed decision-queue changes out of the
// application service: the UI refresh signal, and the answer delivered to
// the session that owns the card.
type decisionEffects struct {
	hub       *websocket.Hub
	sessions  decisionSessionInput
	questions decisionQuestionAnswerer
	// notify, when set, receives every change (urgent-card notifications).
	notify func(context.Context, application.DecisionChange)
	// recordDelivery, when set, records how a context request reached the
	// owning session (DecisionService.RecordContextDelivery).
	recordDelivery func(ctx context.Context, cardID string, requestedAt time.Time, delivery string) error
}

func (e *decisionEffects) DecisionChanged(ctx context.Context, change application.DecisionChange) {
	if e == nil {
		return
	}
	if e.hub != nil {
		e.hub.BroadcastDecisionsChanged(map[string]any{
			"event": change.Event, "card_id": change.Card.ID, "number": change.Card.Number,
			"status": change.Card.Status, "urgency": change.Card.Urgency, "displaced": change.Displaced,
		})
	}
	if e.notify != nil {
		e.notify(ctx, change)
	}
	if change.Card.Owner.Type == application.DecisionOwnerSession && change.Event == application.DecisionEventContextRequested && change.Card.ContextRequest != nil {
		go e.deliverContextRequest(context.WithoutCancel(ctx), change)
		return
	}
	if change.Card.Owner.Type != application.DecisionOwnerSession || change.Answer == nil {
		return
	}
	if change.Event != application.DecisionEventAnswered && change.Event != application.DecisionEventComplemented {
		return
	}
	// Delivery waits on the session; the request that answered must not.
	go e.deliver(context.WithoutCancel(ctx), change)
}

func (e *decisionEffects) deliver(ctx context.Context, change application.DecisionChange) {
	ctx, cancel := context.WithTimeout(ctx, decisionDeliveryWait)
	defer cancel()
	card := change.Card
	if card.Source == decisionPromptSource && change.Event == application.DecisionEventAnswered {
		if e.questions == nil {
			return
		}
		answer := sessionprompt.Answer{Text: change.Answer.Text}
		if index, err := strconv.Atoi(change.Answer.OptionID); err == nil {
			answer.Option = index
		}
		_, err := e.questions.Answer(ctx, application.AnswerSessionQuestionCommand{
			SessionID: card.Owner.ID, QuestionID: strings.TrimPrefix(card.DedupeKey, decisionPromptPrefix),
			Answer: answer, Authorization: change.Authorization,
		})
		if err == nil {
			return
		}
		// A card that came back after a context request may no longer have
		// its question on screen (the session answered without asking
		// again): the answer then goes to the session as a line.
		if card.ContextRequest == nil || e.sessions == nil {
			log.Printf("[decisions] %s: answering the pending question of session %s failed: %v", card.Ref, card.Owner.ID, err)
			return
		}
		log.Printf("[decisions] %s: the question of session %s is gone (%v); typing the answer instead", card.Ref, card.Owner.ID, err)
	}
	if e.sessions == nil {
		return
	}
	err := e.sessions.SendInput(ctx, application.SendSessionInputCommand{
		SessionID: card.Owner.ID, Text: decisionSessionMessage(change),
		Authorization: application.ActionAuthorization{
			Actor: application.Actor{Type: "system", ID: "decision-queue"}, Reason: "decision card " + card.Ref + " " + change.Event,
		},
		RejectIfAwaitingInput: true,
	})
	if err != nil {
		log.Printf("[decisions] %s: the answer did not reach session %s (it can read it with get_decision): %v", card.Ref, card.Owner.ID, err)
	}
}

// deliverContextRequest sends a context request to the session that owns
// the card and records whether it got there. A card made from the session's
// pending question answers that question with the request as text (the
// session is blocked on it, so a typed line would answer the dialog anyway).
func (e *decisionEffects) deliverContextRequest(ctx context.Context, change application.DecisionChange) {
	ctx, cancel := context.WithTimeout(ctx, decisionDeliveryWait)
	defer cancel()
	card := change.Card
	request := card.ContextRequest
	var err error
	switch {
	case card.Source == decisionPromptSource:
		if e.questions == nil {
			return
		}
		_, err = e.questions.Answer(ctx, application.AnswerSessionQuestionCommand{
			SessionID: card.Owner.ID, QuestionID: strings.TrimPrefix(card.DedupeKey, decisionPromptPrefix),
			Answer: sessionprompt.Answer{Text: decisionPromptContextText(card)}, Authorization: change.Authorization,
		})
	case e.sessions != nil:
		err = e.sessions.SendInput(ctx, application.SendSessionInputCommand{
			SessionID: card.Owner.ID, Text: decisionContextRequestMessage(card),
			Authorization: application.ActionAuthorization{
				Actor: application.Actor{Type: "system", ID: "decision-queue"}, Reason: "decision card " + card.Ref + " context request",
			},
			RejectIfAwaitingInput: true,
		})
	default:
		return
	}
	delivery := application.DecisionContextDelivered
	if err != nil {
		delivery = application.DecisionContextFailed
		log.Printf("[decisions] %s: the context request did not reach session %s (the card comes back on its own): %v", card.Ref, card.Owner.ID, err)
	}
	if e.recordDelivery != nil {
		if err := e.recordDelivery(context.WithoutCancel(ctx), card.ID, request.RequestedAt, delivery); err != nil {
			log.Printf("[decisions] %s: recording the context delivery failed: %v", card.Ref, err)
		}
	}
}

// decisionContextRequestMessage is the line typed into a session asked for
// context. It says plainly that nothing was decided.
func decisionContextRequestMessage(card application.DecisionCardView) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[OpenPoet decision %s needs context] The person did NOT decide %q yet. They ask: %q", card.Ref, oneLine(card.Question), oneLine(card.ContextRequest.Text))
	sb.WriteString(" This is not an answer and authorizes nothing. The card left the queue. First confirm you got this:")
	fmt.Fprintf(&sb, " update_decision %s received=true (otherwise it comes back in 30 minutes).", card.Ref)
	fmt.Fprintf(&sb, " Then update it with context, link and/or context_reply and it returns to the queue (within 24 hours it comes back anyway). If the question itself is wrong, cancel_decision %s and ask again.", card.Ref)
	return truncateRunes(sb.String(), 8000)
}

// decisionPromptContextText answers a session's pending question with a
// context request.
func decisionPromptContextText(card application.DecisionCardView) string {
	text := fmt.Sprintf("[OpenPoet decision %s needs context] I have not decided yet: this is NOT my answer. Before deciding I need: %q. "+
		"Reply with that context, then ask me the same question again.", card.Ref, oneLine(card.ContextRequest.Text))
	return truncateRunes(text, 3900)
}

// decisionSessionMessage is the one line typed into the owning session.
func decisionSessionMessage(change application.DecisionChange) string {
	card, answer := change.Card, change.Answer
	var sb strings.Builder
	if change.Event == application.DecisionEventComplemented {
		fmt.Fprintf(&sb, "[OpenPoet decision %s complemented] %q", card.Ref, oneLine(answer.Text))
	} else {
		fmt.Fprintf(&sb, "[OpenPoet decision %s answered] Question: %q Answer:", card.Ref, oneLine(card.Question))
		if answer.OptionLabel != "" {
			fmt.Fprintf(&sb, " option %s %q", answer.OptionID, oneLine(answer.OptionLabel))
		}
		if answer.Text != "" {
			if answer.OptionLabel != "" {
				sb.WriteString(" with the comment")
			}
			fmt.Fprintf(&sb, " %q", oneLine(answer.Text))
		}
		sb.WriteString(".")
		if card.Authorizes != "" {
			fmt.Fprintf(&sb, " This authorizes only: %s.", oneLine(card.Authorizes))
		} else {
			sb.WriteString(" This authorizes only what the card asked.")
		}
	}
	fmt.Fprintf(&sb, " (get_decision %s shows the card.)", card.Ref)
	return truncateRunes(sb.String(), 8000)
}

func oneLine(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func truncateRunes(value string, limit int) string {
	if utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	return string(runes[:limit-1]) + "…"
}

// decisionPromptCard turns a session's pending question into a card, or
// returns false when it does not fit one (several questions at once, a
// multi-select, more than five options or a single one).
func decisionPromptCard(session *database.Session, projectName string, q *sessionprompt.Question) (application.CreateDecisionCommand, bool) {
	text, options := q.Text, q.Options
	if len(q.Questions) > 1 {
		return application.CreateDecisionCommand{}, false
	}
	if len(q.Questions) == 1 {
		if q.Questions[0].MultiSelect {
			return application.CreateDecisionCommand{}, false
		}
		text, options = q.Questions[0].Text, q.Questions[0].Options
	}
	text = oneLine(text)
	if text == "" {
		text = "The session is waiting for an answer"
	}
	kind := "choice"
	switch {
	case len(options) >= 2 && len(options) <= 5:
	case len(options) == 0 && q.AcceptsText:
		kind = "open"
	default:
		return application.CreateDecisionCommand{}, false
	}
	command := application.CreateDecisionCommand{
		NoContextRequest: !decisionPromptTakesContextRequest(q),
		Owner:            application.DecisionOwner{Type: application.DecisionOwnerSession, ID: session.ID},
		Front:            projectName, Question: truncateRunes(text, 200), Kind: kind,
		Urgency: "today", Effort: "quick", OriginRef: "session:" + session.ID,
		DedupeKey: decisionPromptPrefix + q.ID, Source: decisionPromptSource,
		Authorizes: "only this answer to the session's question",
	}
	if session.ProjectID > 0 {
		pid := session.ProjectID
		command.ProjectID = &pid
	}
	for _, option := range options {
		command.Options = append(command.Options, application.DecisionOptionInput{
			ID: strconv.Itoa(option.Index), Label: truncateRunes(oneLine(option.Label), 120),
			Consequence: truncateRunes(oneLine(option.Description), 300),
		})
	}
	name := strings.TrimSpace(session.Name)
	if name == "" {
		name = session.ID
	}
	var context strings.Builder
	// The question is capped at 200 runes; a longer one goes whole as the
	// context's first paragraph, which the web card shows as its title.
	if utf8.RuneCountInString(text) > 200 {
		context.WriteString(text)
		context.WriteString("\n\n")
	}
	fmt.Fprintf(&context, "Session %q", name)
	if projectName != "" {
		fmt.Fprintf(&context, " in project %q", projectName)
	}
	context.WriteString(" is stopped waiting for this answer.")
	if q.ToolName != "" {
		fmt.Fprintf(&context, " Tool: %s", q.ToolName)
		if input := oneLine(q.ToolInput); input != "" {
			fmt.Fprintf(&context, " %s", input)
		}
		context.WriteString(".")
		command.Authorizes = "only this call of " + q.ToolName
	}
	command.Context = truncateRunes(context.String(), 700)
	return command, true
}

// decisionPromptTakesContextRequest reports whether a pending question can
// carry a context request: one that takes free text as the answer the agent
// reads (an "Other" answer, a permission denied with a reason, plan
// feedback). A y/n terminal prompt does not: its text would be typed blind.
func decisionPromptTakesContextRequest(q *sessionprompt.Question) bool {
	if q == nil || !q.AcceptsText {
		return false
	}
	switch q.Kind {
	case sessionprompt.KindAskUserQuestion, sessionprompt.KindToolPermission, sessionprompt.KindPlanApproval:
		return true
	}
	return false
}

// syncDecisionPrompt keeps the decision queue in step with a session's
// pending question: a new question becomes a card (once: the dedupe key is
// the question id), and the cards of questions that went away are cancelled.
// q is nil when the session has no pending question or stopped.
func (a *API) syncDecisionPrompt(ctx context.Context, sessionID string, q *sessionprompt.Question) {
	a.syncDecisionPromptState(ctx, sessionID, q, false)
}

// syncDecisionPromptState is syncDecisionPrompt for a session that may still
// be running: then a card waiting for context the person asked for is kept,
// and the session's next question brings that same card back.
func (a *API) syncDecisionPromptState(ctx context.Context, sessionID string, q *sessionprompt.Question, running bool) {
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Decisions == nil {
		return
	}
	decisions := services.Collaboration.Decisions
	system := application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "session-question-monitor"}, Reason: "session question monitor"}
	owner := application.DecisionOwner{Type: application.DecisionOwnerSession, ID: sessionID}
	keep := ""
	if q != nil {
		keep = decisionPromptPrefix + q.ID
	}
	if err := decisions.CancelStaleBySource(ctx, owner, decisionPromptSource, keep, "the session's question was answered or went away", running, system); err != nil {
		log.Printf("[decisions] cancelling the prompt cards of session %s failed: %v", sessionID, err)
	}
	if q == nil || a.db == nil {
		return
	}
	session, err := a.db.GetSession(ctx, sessionID)
	if err != nil || session == nil {
		return
	}
	if !a.decisionPromptsEnabled(ctx, session.ProjectID) {
		return
	}
	projectName := ""
	if project, err := a.db.GetProject(ctx, session.ProjectID); err == nil && project != nil {
		projectName = project.Name
	}
	command, fits := decisionPromptCard(session, projectName, q)
	if !fits {
		return
	}
	command.Authorization = system
	if returned, err := decisions.ReturnWithQuestion(ctx, command); err != nil {
		log.Printf("[decisions] the new question of session %s did not bring its card back: %v", sessionID, err)
	} else if returned {
		return
	}
	if _, err := decisions.Create(ctx, command); err != nil {
		log.Printf("[decisions] the pending question of session %s did not become a card: %v", sessionID, err)
	}
}

func (a *API) decisionPromptsEnabled(ctx context.Context, projectID int64) bool {
	if value, _ := a.db.GetSetting(ctx, decisionPromptsSetting+":"+strconv.FormatInt(projectID, 10)); strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value) != "off"
	}
	value, _ := a.db.GetSetting(ctx, decisionPromptsSetting)
	return strings.TrimSpace(value) != "off"
}

// reconcileDecisionPrompts cancels the prompt cards of sessions that are no
// longer running (a restart, a session stopped while the monitor was down).
func (a *API) reconcileDecisionPrompts(ctx context.Context, running map[string]bool) {
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Decisions == nil {
		return
	}
	cards, err := services.Collaboration.Decisions.List(ctx, application.DecisionListQuery{OwnerType: application.DecisionOwnerSession})
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, card := range cards {
		if card.Source != decisionPromptSource || running[card.Owner.ID] || seen[card.Owner.ID] {
			continue
		}
		seen[card.Owner.ID] = true
		a.syncDecisionPrompt(ctx, card.Owner.ID, nil)
	}
}
