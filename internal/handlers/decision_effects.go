package handlers

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"slices"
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
	// decisionPromptGraceSetting holds, in seconds, how long a question that
	// ends a turn (decisions_turn_questions=enforce) may stay unanswered
	// before it becomes a card. The default is decisionPromptGraceDefault.
	decisionPromptGraceSetting = "decisions_prompt_grace_seconds"
	decisionPromptGraceDefault = 60 * time.Second
)

// decisionPromptIsOwners reports whether a session's pending question may
// become a card: only the person's own decisions, the agent's question
// (AskUserQuestion) and a plan to approve. Tool and command permissions,
// workspace trust, bypass-permissions and terminal dialogs are answered by
// the operator that drives the session and never become a card, not even
// after a wait or when the operator escalates them.
func decisionPromptIsOwners(q *sessionprompt.Question) bool {
	return sessionprompt.IsOwnerDecision(q)
}

// decisionPromptGrace is how long a question that ended a turn waits for an
// answer before it becomes a card.
func (a *API) decisionPromptGrace(ctx context.Context) time.Duration {
	if a.db == nil {
		return decisionPromptGraceDefault
	}
	value, _ := a.db.GetSetting(ctx, decisionPromptGraceSetting)
	if seconds, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && seconds >= 0 {
		return time.Duration(seconds) * time.Second
	}
	return decisionPromptGraceDefault
}

// decisionSessionInput types a line into a running session.
type decisionSessionInput interface {
	SendInput(ctx context.Context, command application.SendSessionInputCommand) error
}

// decisionQuestionAnswerer answers a session's pending question.
type decisionQuestionAnswerer interface {
	Answer(ctx context.Context, command application.AnswerSessionQuestionCommand) (*application.AnswerSessionQuestionResult, error)
}

// decisionArtifactAnswerer records the answer of an artifact question's
// card in the artifact (ArtifactService).
type decisionArtifactAnswerer interface {
	Questions(ctx context.Context, artifactID string, version int) (application.ArtifactQuestionsView, error)
	PendingDecisionQuestions(ctx context.Context, artifactID string) ([]application.ArtifactQuestionView, error)
	AnswerQuestions(ctx context.Context, command application.AnswerArtifactQuestionsCommand) ([]application.ArtifactAnnotationView, error)
}

// decisionEffects carries committed decision-queue changes out of the
// application service: the UI refresh signal, the answer of an artifact
// question's card recorded in the artifact, and the answer delivered to the
// session that owns the card.
type decisionEffects struct {
	hub       *websocket.Hub
	sessions  decisionSessionInput
	questions decisionQuestionAnswerer
	artifacts decisionArtifactAnswerer
	// declinedQuestions, when set, lists the questions of an artifact whose
	// card the person deleted.
	declinedQuestions func(ctx context.Context, artifactID string) (map[string]bool, error)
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
	if change.Card.Owner.Type == application.DecisionOwnerSession && change.Event == application.DecisionEventDeclined {
		go e.deliverDeclined(context.WithoutCancel(ctx), change)
		return
	}
	if change.Card.Owner.Type != application.DecisionOwnerSession || change.Answer == nil {
		return
	}
	if change.Event != application.DecisionEventAnswered && change.Event != application.DecisionEventComplemented {
		return
	}
	// The answer of an artifact question's card is the answer to that
	// question: it is recorded in the artifact before the request that
	// answered returns, as if given in the artifact's panel.
	note := ""
	if change.Event == application.DecisionEventAnswered {
		note = e.recordArtifactAnswer(ctx, change)
	}
	// Delivery waits on the session; the request that answered must not.
	go e.deliverWithNote(context.WithoutCancel(ctx), change, note)
}

func (e *decisionEffects) deliver(ctx context.Context, change application.DecisionChange) {
	e.deliverWithNote(ctx, change, "")
}

// deliverWithNote delivers the answer; note, when set, is added to the line
// typed into the session (what the answer did in the artifact).
func (e *decisionEffects) deliverWithNote(ctx context.Context, change application.DecisionChange, note string) {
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
		// The card's text is the person's comment on the option they chose;
		// a menu that takes no text (workspace trust, a plain selection) gets
		// the option alone instead of refusing the whole answer.
		_, err := e.questions.Answer(ctx, application.AnswerSessionQuestionCommand{
			SessionID: card.Owner.ID, QuestionID: strings.TrimPrefix(card.DedupeKey, decisionPromptPrefix),
			Answer: answer, Authorization: change.Authorization, TextIsComment: true, FromDecisionCard: true,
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
	err := e.typeIntoSession(ctx, application.SendSessionInputCommand{
		SessionID: card.Owner.ID, Text: decisionSessionMessageWith(change, note),
		Authorization: application.ActionAuthorization{
			Actor: application.Actor{Type: "system", ID: "decision-queue"}, Reason: "decision card " + card.Ref + " " + change.Event,
		},
		RejectIfAwaitingInput: true,
	})
	if err != nil {
		log.Printf("[decisions] %s: the answer did not reach session %s (it can read it with get_decision): %v", card.Ref, card.Owner.ID, err)
	}
}

// decisionSwitchRetry and decisionSwitchWait pace the delivery to a session
// that is switching harnesses.
var (
	decisionSwitchRetry = 5 * time.Second
	decisionSwitchWait  = 3 * time.Minute
)

// typeIntoSession types a line into the session that owns a card. A session
// that is switching harnesses refuses input until the new agent is up; nobody
// is there to resend the person's answer, so it waits for the switch to end.
func (e *decisionEffects) typeIntoSession(ctx context.Context, command application.SendSessionInputCommand) error {
	deadline := time.Now().Add(decisionSwitchWait)
	for {
		err := e.sessions.SendInput(ctx, command)
		if application.ErrorCode(err) != "session_switching" || time.Now().After(deadline) {
			return err
		}
		time.Sleep(decisionSwitchRetry)
		ctx = context.WithoutCancel(ctx) // the switch may outlast the delivery's own wait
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
			Answer: sessionprompt.Answer{Text: decisionPromptContextText(card)}, Authorization: change.Authorization, FromDecisionCard: true,
		})
	case e.sessions != nil:
		err = e.typeIntoSession(ctx, application.SendSessionInputCommand{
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

// deliverDeclined tells the session that owns a card that the person deleted
// it without answering. A card made from the session's pending question
// answers that question with the same words, since the session is blocked
// on it.
func (e *decisionEffects) deliverDeclined(ctx context.Context, change application.DecisionChange) {
	ctx, cancel := context.WithTimeout(ctx, decisionDeliveryWait)
	defer cancel()
	card := change.Card
	if card.Source == decisionPromptSource && e.questions != nil {
		_, err := e.questions.Answer(ctx, application.AnswerSessionQuestionCommand{
			SessionID: card.Owner.ID, QuestionID: strings.TrimPrefix(card.DedupeKey, decisionPromptPrefix),
			Answer: sessionprompt.Answer{Text: decisionDeclinedPromptText(card)}, Authorization: change.Authorization, FromDecisionCard: true,
		})
		if err == nil {
			return
		}
		log.Printf("[decisions] %s: answering the pending question of session %s with the deletion failed (%v); typing it instead", card.Ref, card.Owner.ID, err)
	}
	if e.sessions == nil {
		return
	}
	err := e.typeIntoSession(ctx, application.SendSessionInputCommand{
		SessionID: card.Owner.ID, Text: decisionDeclinedMessage(card),
		Authorization: application.ActionAuthorization{
			Actor: application.Actor{Type: "system", ID: "decision-queue"}, Reason: "decision card " + card.Ref + " declined",
		},
		RejectIfAwaitingInput: true,
	})
	if err != nil {
		log.Printf("[decisions] %s: the deletion did not reach session %s (get_decision shows it): %v", card.Ref, card.Owner.ID, err)
	}
}

// decisionDeclinedMessage is the line typed into a session whose card the
// person deleted. It is neither an answer nor a withdrawal.
func decisionDeclinedMessage(card application.DecisionCardView) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "[OpenPoet decision %s declined] %s Question: %q.", card.Ref, application.DecisionDeclinedMessage, oneLine(card.Question))
	sb.WriteString(" This is NOT an answer and authorizes nothing; it is not a cancellation by you either. Do not take any option as chosen, and do not ask the same question again on your own: go on without it, or tell the person in the chat why it matters.")
	fmt.Fprintf(&sb, " (get_decision %s shows the card.)", card.Ref)
	return truncateRunes(sb.String(), 8000)
}

// decisionDeclinedPromptText answers a session's pending question whose card
// the person deleted.
func decisionDeclinedPromptText(card application.DecisionCardView) string {
	text := fmt.Sprintf("[OpenPoet decision %s declined] %s This is NOT my answer and authorizes nothing. Do not ask me the same question again on your own.",
		card.Ref, application.DecisionDeclinedMessage)
	return truncateRunes(text, 3900)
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
	return decisionSessionMessageWith(change, "")
}

// decisionSessionMessageWith is decisionSessionMessage with a note on what
// the answer did (an artifact question's answer recorded in the artifact).
func decisionSessionMessageWith(change application.DecisionChange, note string) string {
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
	if note != "" {
		sb.WriteString(" ")
		sb.WriteString(note)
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
// returns false when it does not fit one: a question that is not the
// person's decision (decisionPromptIsOwners), more than five options or a
// single one.
func decisionPromptCard(session *database.Session, projectName string, q *sessionprompt.Question) (application.CreateDecisionCommand, bool) {
	if !decisionPromptIsOwners(q) {
		return application.CreateDecisionCommand{}, false
	}
	text, options := q.Text, q.Options
	var title, details string
	if len(q.Questions) > 1 || (len(q.Questions) == 1 && q.Questions[0].MultiSelect) {
		// Several questions at once, or a multi-select: one open card that
		// lists them; the person answers them all in its text.
		if !q.AcceptsText {
			return application.CreateDecisionCommand{}, false
		}
		options = nil
		title, details = decisionPromptGrouped(q)
	} else {
		if len(q.Questions) == 1 {
			text, options = q.Questions[0].Text, q.Questions[0].Options
		}
		if q.Kind == sessionprompt.KindPlanApproval {
			title, details = decisionPromptPlan(text)
		} else {
			title, details = decisionPromptText(text)
		}
	}
	kind := "choice"
	switch {
	case len(options) >= 2 && len(options) <= 5:
	case len(options) == 0 && q.AcceptsText:
		kind = "open"
	default:
		return application.CreateDecisionCommand{}, false
	}
	// A menu that takes no text (workspace trust, a plain selection) is a
	// strict choice: free text could not reach it.
	customAnswer := q.AcceptsText
	command := application.CreateDecisionCommand{
		AllowCustomAnswer: &customAnswer,
		NoContextRequest:  !decisionPromptTakesContextRequest(q),
		Owner:             application.DecisionOwner{Type: application.DecisionOwnerSession, ID: session.ID},
		Front:             projectName, Question: title, Kind: kind,
		Urgency: "today", Effort: "quick", OriginRef: "session:" + session.ID,
		DedupeKey: decisionPromptPrefix + q.ID, Source: decisionPromptSource,
		Authorizes: "só esta resposta à pergunta da sessão", Monitor: true,
		Context: joinParagraphs(details, decisionPromptStopped),
	}
	if session.ProjectID > 0 {
		pid := session.ProjectID
		command.ProjectID = &pid
	}
	buttons := decisionPromptButtons(options)
	var long []sessionprompt.Option
	for _, b := range buttons {
		if b.cut() {
			long = append(long, b.option)
		}
	}
	if len(long) > 0 {
		// An option longer than its button is whole in the context, after the
		// question.
		const heading = "Opções por extenso:\n"
		budget := decisionPromptBudget - utf8.RuneCountInString(heading) - 2 // the blank line
		fit := func(limit int) string {
			if q.Kind == sessionprompt.KindPlanApproval {
				return fitRest(details, limit, decisionPromptMore(0))
			}
			return decisionPromptDetails(text, title, limit)
		}
		room := budget / 2
		if title == decisionPromptUntitled {
			// The question is only here: its room comes before the options'.
			room = max(room, requestRoom(text, budget-lineSize(decisionPromptMore(0)), decisionPromptMore(0)))
		}
		asked := utf8.RuneCountInString(fit(room))
		list := fitBlocks(decisionPromptOptions(long, ""), budget-asked, decisionPromptMore)
		shown := fit(budget - utf8.RuneCountInString(list))
		if strings.HasSuffix(list, decisionPromptMore(0)) { // said once, at the end
			shown = strings.TrimSuffix(shown, decisionPromptMore(0))
		}
		command.Context = joinParagraphs(shown, heading+list, decisionPromptStopped)
	}
	lines := strings.Split(command.Context, "\n")
	for i, b := range buttons {
		command.Options = append(command.Options, b.input(slices.Delete(slices.Clone(buttons), i, i+1), lines))
	}
	return command, true
}

// decisionPromptButton is an option of a prompt as a button of a card.
type decisionPromptButton struct {
	option             sessionprompt.Option // its label as the context shows it, numbered like the button
	whole              string               // the label without the number
	number             string               // "" when the button needs none
	label, consequence string               // what the button shows, without the number
}

// decisionPromptButtons makes the buttons of a prompt's options. The ones that
// read the same have numbers, which tell them apart.
func decisionPromptButtons(options []sessionprompt.Option) []decisionPromptButton {
	buttons := make([]decisionPromptButton, len(options))
	for i, option := range options {
		buttons[i] = newDecisionPromptButton(option)
	}
	same := make([]bool, len(buttons))
	for i, b := range buttons {
		for j, other := range buttons {
			same[i] = same[i] || i != j && b.label == other.label && b.consequence == other.consequence
		}
	}
	for i := range buttons {
		if same[i] && buttons[i].number == "" {
			buttons[i].setNumber()
		}
	}
	return buttons
}

func newDecisionPromptButton(option sessionprompt.Option) decisionPromptButton {
	b := decisionPromptButton{option: option, whole: oneLine(option.Label)}
	b.label = b.whole
	if utf8.RuneCountInString(b.label) > application.MaxDecisionMonitorLabelRunes {
		b.setNumber()
	}
	b.consequence = fitWords(oneLine(option.Description), application.MaxDecisionMonitorConsequenceRunes)
	return b
}

// setNumber puts the option's number before its label. It tells which whole
// text in the context is this button's.
func (b *decisionPromptButton) setNumber() {
	b.number = fmt.Sprintf("%d. ", b.option.Index)
	b.option.Label = b.number + b.whole
	b.label = fitWords(b.whole, application.MaxDecisionMonitorLabelRunes-utf8.RuneCountInString(b.number))
}

func (b decisionPromptButton) cutLabel() bool { return b.label != b.whole }

func (b decisionPromptButton) cutConsequence() bool {
	return b.consequence != oneLine(b.option.Description)
}

func (b decisionPromptButton) cut() bool { return b.cutLabel() || b.cutConsequence() }

// input is the button for the card. A cut text that reads the same as another
// button's says where the whole one is: in a line of the context, when it is there.
func (b decisionPromptButton) input(others []decisionPromptButton, context []string) application.DecisionOptionInput {
	where := " (texto inteiro na sessão)"
	if b.cut() && slices.Contains(context, decisionPromptOptions([]sessionprompt.Option{b.option}, "")[0]) {
		where = " (texto inteiro no card)"
	}
	size := utf8.RuneCountInString(where)
	label, consequence := b.label, b.consequence
	for _, other := range others {
		if other.label != b.label {
			continue
		}
		if b.cutLabel() {
			label = fitWords(b.whole, application.MaxDecisionMonitorLabelRunes-utf8.RuneCountInString(b.number)-size) + where
		} else if b.cutConsequence() && other.consequence == b.consequence {
			consequence = fitWords(oneLine(b.option.Description), application.MaxDecisionMonitorConsequenceRunes-size) + where
		}
	}
	return application.DecisionOptionInput{ID: strconv.Itoa(b.option.Index), Label: b.number + label, Consequence: consequence}
}

// decisionPromptBudget leaves room in the context for the line that says the
// session is stopped.
const (
	decisionPromptStopped = "A sessão está parada e só continua quando você responder."
	decisionPromptBudget  = decisionContextLimit - 100
	// decisionPromptUntitled is the title when the question does not fit one:
	// the question is in the context.
	decisionPromptUntitled = "Responder à pergunta desta sessão?"
)

// decisionPromptText is the title and the details of the card of one
// question. When it is longer than a title, the title is the question proper
// and the rest is in the details; a text that asks more than one thing goes
// whole in the details, under a title that takes no side.
func decisionPromptText(text string) (title, details string) {
	title, whole := decisionTitle(text, decisionTitleLimit)
	switch {
	case title == "" && whole:
		return "A sessão espera uma resposta sua", ""
	case title == "":
		title = decisionPromptUntitled
	}
	return title, decisionPromptDetails(text, title, decisionPromptBudget)
}

// decisionPromptDetails is what a question says under its title, in limit
// characters.
func decisionPromptDetails(text, title string, limit int) string {
	if title == decisionPromptUntitled {
		return fitQuestion(text, limit, decisionPromptMore(0))
	}
	return fitDetails(text, title, limit, decisionPromptMore(0))
}

// planStep matches the start of a list item.
var planStep = regexp.MustCompile(`^\s*(?:[-*•]|\(?\d{1,3}[.)])\s`)

// decisionPromptPlan is the title and the details of the card of a plan to
// approve: the plan's own title and, line by line, the plan.
func decisionPromptPlan(plan string) (title, details string) {
	title = "Aprovar o plano desta sessão?"
	var lines []string
	blank := true   // nothing but empty lines so far
	headed := false // the first line with something is a heading
	fence := ""     // inside a fence a "#" is a comment, not a heading
	for _, line := range strings.Split(strings.ReplaceAll(plan, "\r\n", "\n"), "\n") {
		line = strings.TrimRight(line, " \t")
		mark := strings.TrimSpace(line)
		switch {
		case fence == "" && (strings.HasPrefix(mark, "```") || strings.HasPrefix(mark, "~~~")):
			fence = mark[:len(mark)-len(strings.TrimLeft(mark, mark[:1]))]
		case fence != "" && strings.HasPrefix(mark, fence) && strings.Trim(mark, fence[:1]) == "":
			fence = ""
		}
		if heading := strings.TrimLeft(line, "#"); fence == "" && heading != line && strings.HasPrefix(heading, " ") {
			line = strings.TrimSpace(heading) // a card draws no headings
			headed = headed || (blank && line != "")
		} else if fence == "" && heading == "" {
			line = "" // nor empty ones
		}
		blank = blank && strings.TrimSpace(line) == ""
		lines = append(lines, line)
	}
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	if len(lines) == 0 {
		return title, ""
	}
	name := oneLine(lines[0])
	// A heading, or a first line that says something whole, names the plan; its first step does not.
	titled := headed || !planStep.MatchString(lines[0]) && splitSentences(strings.Join(lines, "\n"))[0] == strings.TrimSpace(lines[0])
	for _, prefix := range []string{"Plano:", "Plan:"} {
		name = strings.TrimSpace(strings.TrimPrefix(name, prefix))
	}
	if named := "Aprovar o plano «" + name + "»?"; titled && name != "" && !strings.HasPrefix(name, "```") && !strings.HasPrefix(name, "~~~") && utf8.RuneCountInString(named) <= decisionTitleLimit {
		title, lines = named, lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	return title, fitRest(strings.Join(lines, "\n"), decisionPromptBudget, "O plano continua na sessão.")
}

// decisionPromptGrouped is the title and the details of the one card made
// from a prompt that asks several questions, or a multi-select: every
// question and its options, so the card can be answered without the terminal.
func decisionPromptGrouped(q *sessionprompt.Question) (title, details string) {
	if len(q.Questions) == 1 {
		const many = " (pode escolher mais de uma)"
		text := q.Questions[0].Text
		title, whole := decisionTitle(text, decisionTitleLimit-utf8.RuneCountInString(many))
		const heading = "Opções:"
		rest := ""
		if !whole {
			// The options and the question come before the explanation.
			all, _ := decisionPromptOptionList(q.Questions[0].Options, "", decisionPromptBudget)
			room := max(decisionPromptBudget-utf8.RuneCountInString(heading+all+decisionPromptMore(0))-2, decisionPromptBudget/2)
			if title != "" {
				rest = fitDetails(text, title, room, decisionPromptMore(0))
			} else {
				// What it asks comes before what its options mean, not before their names.
				names := 0
				for _, option := range q.Questions[0].Options {
					names += utf8.RuneCountInString("\n- " + oneLine(option.Label))
				}
				limit := decisionPromptBudget - utf8.RuneCountInString(heading+decisionPromptMore(0)) - names - 2
				rest = fitQuestion(text, max(room, requestRoom(text, limit, decisionPromptMore(0))), decisionPromptMore(0))
			}
		}
		left := decisionPromptBudget - utf8.RuneCountInString(rest+heading+decisionPromptMore(0)) - 2
		options, complete := decisionPromptOptionList(q.Questions[0].Options, "", left)
		rest, more := strings.CutSuffix(rest, decisionPromptMore(0))
		lines := []string{strings.TrimSpace(rest), heading + options}
		if more || !complete { // said once, at the end
			lines = append(lines, decisionPromptMore(0))
		}
		if title == "" {
			title = "Escolha uma ou mais opções"
		} else {
			title += many
		}
		return title, strings.TrimSpace(strings.Join(lines, "\n"))
	}
	title = fmt.Sprintf("Responder às %d perguntas desta sessão", len(q.Questions))
	var headers []string
	for _, sub := range q.Questions {
		if header := oneLine(sub.Header); header != "" {
			headers = append(headers, header)
		}
	}
	if named := fmt.Sprintf("Responder a %d perguntas: %s", len(q.Questions), strings.Join(headers, ", ")); len(headers) == len(q.Questions) &&
		utf8.RuneCountInString(named) <= decisionTitleLimit {
		title = named
	}
	return title, "Responda a todas no mesmo texto:\n" + decisionPromptQuestions(q.Questions, decisionPromptBudget-40)
}

// decisionPromptQuestions lists questions with their options in limit
// characters. Every question is there; when not everything fits, a question
// loses what its options mean, and then its options.
func decisionPromptQuestions(questions []sessionprompt.SubQuestion, limit int) string {
	limit -= utf8.RuneCountInString(decisionPromptMore(0)) + 1
	const many = " (pode escolher mais de uma)"
	// What goes around each question and the names of the options have their
	// room kept, unless the names leave the questions without it.
	texts, names := make([]string, len(questions)), make([]int, len(questions))
	asked, size := 0, 0
	for i, sub := range questions {
		texts[i] = sub.Text // its lines tell the sentences apart
		limit -= utf8.RuneCountInString(fmt.Sprintf("%d. ", i+1))
		if sub.MultiSelect {
			limit -= utf8.RuneCountInString(many)
		}
		asked += utf8.RuneCountInString(texts[i]) + 1
		for _, option := range sub.Options {
			names[i] += utf8.RuneCountInString("\n   - " + oneLine(option.Label))
		}
		size += names[i]
	}
	if size > limit/2 && size+asked > limit {
		names, size = make([]int, len(questions)), 0
	}
	whole := true
	blocks := fitShares(texts, limit-size)
	for i, block := range blocks {
		whole = whole && block == oneLine(texts[i])
		size += utf8.RuneCountInString(block) + 1
		blocks[i] = fmt.Sprintf("%d. %s", i+1, block)
		if questions[i].MultiSelect {
			blocks[i] += many
		}
	}
	for i, sub := range questions {
		list, complete := decisionPromptOptionList(sub.Options, "   ", limit-size+names[i])
		blocks[i] += list
		size += utf8.RuneCountInString(list) - names[i]
		whole = whole && complete
	}
	if !whole {
		blocks = append(blocks, decisionPromptMore(0))
	}
	return strings.Join(blocks, "\n")
}

// decisionPromptOptionList lists options in limit characters, each on a line
// of its own after a line break: with what each one means, only their names,
// or nothing. It says whether everything is there.
func decisionPromptOptionList(options []sessionprompt.Option, indent string, limit int) (string, bool) {
	labels := make([]sessionprompt.Option, len(options))
	for i, option := range options {
		labels[i] = sessionprompt.Option{Label: option.Label}
	}
	for i, shown := range [][]sessionprompt.Option{options, labels} {
		list := ""
		for _, line := range decisionPromptOptions(shown, indent) {
			list += "\n" + line
		}
		if utf8.RuneCountInString(list) <= limit {
			return list, i == 0
		}
	}
	return "", len(options) == 0
}

func decisionPromptMore(int) string { return "O restante está na sessão." }

// decisionPromptOptions lists options with what each one means.
func decisionPromptOptions(options []sessionprompt.Option, indent string) []string {
	lines := make([]string, 0, len(options))
	for _, option := range options {
		line := indent + "- " + oneLine(option.Label)
		if description := oneLine(option.Description); description != "" {
			line += ": " + description
		}
		lines = append(lines, line)
	}
	return lines
}

// decisionPromptTakesContextRequest reports whether a pending question can
// carry a context request: one that takes free text as the answer the agent
// reads (an "Other" answer, a permission denied with a reason, plan
// feedback).
func decisionPromptTakesContextRequest(q *sessionprompt.Question) bool {
	if q == nil || !q.AcceptsText {
		return false
	}
	switch q.Kind {
	case sessionprompt.KindAskUserQuestion, sessionprompt.KindPlanApproval:
		return true
	}
	return false
}

// syncDecisionPrompt keeps the decision queue in step with a session's
// pending question: a new question becomes a card (once: the dedupe key is
// the question id), and the cards of questions that went away are cancelled.
// q is nil when the session has no pending question or stopped.
func (a *API) syncDecisionPrompt(ctx context.Context, sessionID string, q *sessionprompt.Question) {
	a.syncDecisionPromptState(ctx, sessionID, q, false, true)
}

// syncDecisionPromptState is syncDecisionPrompt for a session that may still
// be running: then a card waiting for context the person asked for is kept,
// and the session's next question brings that same card back. create false
// only cancels the cards of questions that went away. A question that is not
// the person's decision never becomes a card (decisionPromptIsOwners).
func (a *API) syncDecisionPromptState(ctx context.Context, sessionID string, q *sessionprompt.Question, running, create bool) {
	a.ensureDecisionPromptCard(ctx, sessionID, q, running, create, "")
}

// decisionPromptEscalator sends a session's pending question to the
// decision queue at once, for sessions.escalate_prompt. Only the person's
// own decisions can be escalated (decisionPromptIsOwners).
type decisionPromptEscalator struct{ api *API }

func (e decisionPromptEscalator) EscalateQuestion(ctx context.Context, sessionID string, q *sessionprompt.Question, urgency string) (*application.DecisionCardView, error) {
	card := e.api.ensureDecisionPromptCard(ctx, sessionID, q, true, true, urgency)
	if card != nil {
		e.api.escalatedPrompts.Store(q.ID, true)
	}
	return card, nil
}

// decisionPromptEscalated reports whether an operator already sent this
// question to the decision queue.
func (a *API) decisionPromptEscalated(questionID string) bool {
	_, ok := a.escalatedPrompts.Load(questionID)
	return ok
}

// ensureDecisionPromptCard is syncDecisionPromptState returning the card of
// q when one was created, updated or brought back.
func (a *API) ensureDecisionPromptCard(ctx context.Context, sessionID string, q *sessionprompt.Question, running, create bool, urgency string) *application.DecisionCardView {
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Decisions == nil {
		return nil
	}
	decisions := services.Collaboration.Decisions
	system := application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "session-question-monitor"}, Reason: "session question monitor"}
	owner := application.DecisionOwner{Type: application.DecisionOwnerSession, ID: sessionID}
	// A question that is not the person's decision keeps no card: any card
	// of the session's earlier questions is cancelled and none is made.
	if !decisionPromptIsOwners(q) {
		q = nil
	}
	keep := ""
	if q != nil {
		keep = decisionPromptPrefix + q.ID
	}
	if err := decisions.CancelStaleBySource(ctx, owner, decisionPromptSource, keep, "the session's question was answered or went away", running, system); err != nil {
		log.Printf("[decisions] cancelling the prompt cards of session %s failed: %v", sessionID, err)
	}
	if q == nil || a.db == nil || !create {
		return nil
	}
	session, err := a.db.GetSession(ctx, sessionID)
	if err != nil || session == nil {
		return nil
	}
	if !a.decisionPromptsEnabled(ctx, session.ProjectID) {
		return nil
	}
	projectName := ""
	if project, err := a.db.GetProject(ctx, session.ProjectID); err == nil && project != nil {
		projectName = project.Name
	}
	command, fits := decisionPromptCard(session, projectName, q)
	if !fits {
		return nil
	}
	command.Authorization = system
	if urgency != "" {
		command.Urgency = urgency
		if urgency == "now" {
			command.Blocks = "the session is stopped on this prompt"
		}
	}
	if returned, err := decisions.ReturnWithQuestion(ctx, command); err != nil {
		log.Printf("[decisions] the new question of session %s did not bring its card back: %v", sessionID, err)
	} else if returned {
		return nil
	}
	result, err := decisions.Create(ctx, command)
	if application.ErrorCode(err) == "decision_declined" {
		return nil // the person deleted this question's card: it is not asked again
	}
	if err != nil {
		log.Printf("[decisions] the pending question of session %s did not become a card: %v", sessionID, err)
		return nil
	}
	return &result.Card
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
