package handlers

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"openpoet/internal/application"
	"openpoet/internal/database"
)

const (
	// decisionTurnSource marks the card made from a turn that ended asking
	// the person something without a card. One open card per session
	// (dedupe key decisionTurnPrefix + session id).
	decisionTurnSource = "turn_question"
	decisionTurnPrefix = "turn:"
	// decisionTurnSetting is how a turn that ends in a question for the
	// person is handled: "observe" (the default) only logs it, "enforce"
	// makes it a card when nobody answered within the grace period, "off"
	// does nothing. decisionTurnSetting + ":" + project id overrides it for
	// one project.
	decisionTurnSetting = "decisions_turn_questions"
)

// turnQuestionTracker remembers, per session, where the current turn started
// and which turn ended in a question, so a card is made only when nobody
// answered in the meantime.
type turnQuestionTracker struct {
	mu sync.Mutex
	// seq grows at every turn boundary of a session: a pending check that
	// finds another value knows the conversation moved on.
	seq map[string]uint64
	// started is when the session's current turn began (its last prompt).
	started map[string]time.Time
}

func (t *turnQuestionTracker) boundary(sessionID string, now time.Time, start bool) uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seq == nil {
		t.seq = map[string]uint64{}
		t.started = map[string]time.Time{}
	}
	t.seq[sessionID]++
	if start {
		t.started[sessionID] = now
	}
	return t.seq[sessionID]
}

func (t *turnQuestionTracker) current(sessionID string) (uint64, time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.seq[sessionID], t.started[sessionID]
}

// ObserveTurnBoundary is the hook tap (HookHandler.OnTurnBoundary). A new
// prompt closes the card of the turn before it (the person answered in the
// session); a turn that ends asking the person something, with no card for
// it, becomes a card once the grace period passes without an answer.
func (a *API) ObserveTurnBoundary(sessionID, eventName string, hookEvent map[string]interface{}) {
	if a == nil || sessionID == "" {
		return
	}
	now := time.Now()
	if eventName == "UserPromptSubmit" {
		a.turnQuestions.boundary(sessionID, now, true)
		go a.cancelTurnDecision(context.Background(), sessionID, "the conversation went on in the session")
		return
	}
	if eventName != "Stop" {
		return
	}
	seq := a.turnQuestions.boundary(sessionID, now, false)
	message, _ := hookEvent["last_assistant_message"].(string)
	question, paragraph, ok := turnEndQuestion(message)
	if !ok {
		return
	}
	go a.handleTurnQuestion(context.Background(), sessionID, seq, question, paragraph)
}

func (a *API) handleTurnQuestion(ctx context.Context, sessionID string, seq uint64, question, paragraph string) {
	if a.db == nil {
		return
	}
	session, err := a.db.GetSession(ctx, sessionID)
	if err != nil || session == nil {
		return
	}
	mode := a.decisionTurnMode(ctx, session.ProjectID)
	if mode == "off" {
		return
	}
	if mode != "enforce" {
		log.Printf("[decisions] observe: session %s ended its turn asking the person %q without a card (decisions_turn_questions=enforce would make it a card)", shortSessionID(sessionID), truncateRunes(question, 120))
		return
	}
	grace := a.decisionPromptGrace(ctx)
	if grace > 0 {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		<-timer.C
	}
	current, started := a.turnQuestions.current(sessionID)
	if current != seq {
		return // the conversation went on: someone answered
	}
	if a.sessionMgr != nil && !a.sessionMgr.IsSessionRunning(sessionID) {
		return
	}
	a.createTurnDecision(ctx, session, started, question, paragraph)
}

// createTurnDecision makes the card of a question that ended a turn begun at
// started, unless the session asked through the queue in that turn or is
// stopped on a prompt.
func (a *API) createTurnDecision(ctx context.Context, session *database.Session, started time.Time, question, paragraph string) {
	sessionID := session.ID
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Decisions == nil {
		return
	}
	decisions := services.Collaboration.Decisions
	owner := application.DecisionOwner{Type: application.DecisionOwnerSession, ID: sessionID}
	cards, err := decisions.List(ctx, application.DecisionListQuery{OwnerType: owner.Type, OwnerID: owner.ID})
	if err != nil {
		return
	}
	for _, card := range cards {
		// The session already asked through the queue in this turn (its own
		// card, its pending prompt, an artifact it published): the question
		// at the end only points at it.
		if card.Source != decisionTurnSource && !card.UpdatedAt.Before(started) {
			return
		}
	}
	if a.decisionPromptPending(ctx, sessionID) {
		return
	}
	projectName := a.projectName(ctx, session.ProjectID)
	command := decisionTurnCard(session.Name, sessionID, projectName, question, paragraph)
	command.Owner = owner
	command.Authorization = application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "turn-question-monitor"}, Reason: "turn question monitor"}
	if session.ProjectID > 0 {
		pid := session.ProjectID
		command.ProjectID = &pid
	}
	if _, err := decisions.Create(ctx, command); err != nil {
		log.Printf("[decisions] the question that ended the turn of session %s did not become a card: %v", shortSessionID(sessionID), err)
	}
}

// decisionPromptPending reports whether the session is stopped on a prompt
// (that prompt has its own card).
func (a *API) decisionPromptPending(ctx context.Context, sessionID string) bool {
	services, ok := a.platformApplicationServices()
	if !ok || services.Execution.SessionQuestions == nil {
		return false
	}
	q, err := services.Execution.SessionQuestions.Pending(ctx, sessionID)
	return err == nil && q != nil
}

func (a *API) cancelTurnDecision(ctx context.Context, sessionID, reason string) {
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Decisions == nil {
		return
	}
	owner := application.DecisionOwner{Type: application.DecisionOwnerSession, ID: sessionID}
	system := application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "turn-question-monitor"}, Reason: "turn question monitor"}
	if err := services.Collaboration.Decisions.CancelOpenByKey(ctx, owner, decisionTurnPrefix+sessionID, reason, system); err != nil {
		log.Printf("[decisions] cancelling the turn card of session %s failed: %v", shortSessionID(sessionID), err)
	}
}

func (a *API) decisionTurnMode(ctx context.Context, projectID int64) string {
	value, _ := a.db.GetSetting(ctx, decisionTurnSetting+":"+strconv.FormatInt(projectID, 10))
	if strings.TrimSpace(value) == "" {
		value, _ = a.db.GetSetting(ctx, decisionTurnSetting)
	}
	switch strings.TrimSpace(value) {
	case "off", "enforce":
		return strings.TrimSpace(value)
	}
	return "observe"
}

// decisionTurnCard builds the card of a question that ended a turn.
func decisionTurnCard(sessionName, sessionID, projectName, question, paragraph string) application.CreateDecisionCommand {
	name := strings.TrimSpace(sessionName)
	if name == "" {
		name = sessionID
	}
	var context strings.Builder
	if paragraph != question {
		context.WriteString(paragraph)
		context.WriteString("\n\n")
	}
	fmt.Fprintf(&context, "Session %q", name)
	if projectName != "" {
		fmt.Fprintf(&context, " in project %q", projectName)
	}
	context.WriteString(" ended its turn asking you this in the chat, without a card. Your answer is typed into the session.")
	return application.CreateDecisionCommand{
		Front: projectName, Question: truncateRunes(question, 200), Context: truncateRunes(context.String(), 700),
		Kind: "open", Urgency: "today", Effort: "quick",
		OriginRef: "session:" + sessionID, DedupeKey: decisionTurnPrefix + sessionID, Source: decisionTurnSource,
		Authorizes: "only the answer to this question",
	}
}

var (
	turnFencePattern      = regexp.MustCompile("(?s)```.*?```|~~~.*?~~~")
	turnInlineCodePattern = regexp.MustCompile("`[^`\n]*`")
	turnCardRefPattern    = regexp.MustCompile(`\bD-\d+\b`)
	turnSentencePattern   = regexp.MustCompile(`[^.!?\n]*\?`)
	// turnAddressPattern is what makes a question one for the person: it
	// asks them for something (an approval, a choice, a go-ahead) or speaks
	// to them. A question without it is rhetorical or a heading
	// ("Why does it fail?").
	turnAddressPattern = regexp.MustCompile(`(?i)\b(voc[êe]s?|vc|tu|te|seu|sua|quer(?:es|em)?|prefere[ms]?|posso|podemos|devo|devemos|aprova[rs]?|aprovo|confirma[rs]?|autoriza[rs]?|sigo|sigam|seguimos|fa[çc]o|qual|quais|ok|you|your|should i|shall i|shall we|should we|do you|would you|want me|can i|may i|go ahead|proceed|approve|confirm|prefer|which)\b`)
)

// turnEndQuestion reports whether the agent's last message ends asking the
// person something, and returns that question and the paragraph it is in.
// It is deliberately narrow: only the last paragraph counts, code and quotes
// are ignored, the paragraph must end in a question addressed to the person,
// and a message that points at a card (D-N) is not a question without one.
func turnEndQuestion(message string) (question, paragraph string, ok bool) {
	text := turnFencePattern.ReplaceAllString(message, " ")
	text = turnInlineCodePattern.ReplaceAllString(text, " ")
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), ">") {
			continue
		}
		lines = append(lines, line)
	}
	paragraphs := strings.Split(strings.Join(lines, "\n"), "\n\n")
	for i := len(paragraphs) - 1; i >= 0; i-- {
		if p := strings.TrimSpace(paragraphs[i]); p != "" {
			paragraph = p
			break
		}
	}
	if paragraph == "" || turnCardRefPattern.MatchString(paragraph) {
		return "", "", false
	}
	end := strings.TrimRight(paragraph, " \t*_)\"'”»")
	if !strings.HasSuffix(end, "?") {
		return "", "", false
	}
	sentences := turnSentencePattern.FindAllString(end, -1)
	if len(sentences) == 0 {
		return "", "", false
	}
	question = strings.TrimSpace(strings.TrimLeft(sentences[len(sentences)-1], " \t-*#>_"))
	if utf8.RuneCountInString(question) < 8 || !turnAddressPattern.MatchString(question) {
		return "", "", false
	}
	return oneLine(question), oneLine(paragraph), true
}
