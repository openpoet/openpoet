package handlers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"unicode/utf8"

	"openpoet/internal/application"
)

const (
	// decisionArtifactSource marks the cards made from the questions an
	// artifact asks the person: one card per open question, with the dedupe
	// key decisionArtifactPrefix + artifact id + ":" + question id, whatever
	// the version. A card whose key is only decisionArtifactPrefix + artifact
	// id is a legacy card (one per artifact) and is replaced on the next sync.
	decisionArtifactSource = "artifact_questions"
	decisionArtifactPrefix = "artifact:"
	// decisionArtifactsSetting turns the cards made from artifact questions
	// off ("off") globally; decisionArtifactsSetting + ":" + project id does
	// it for one project. Both default to on.
	decisionArtifactsSetting = "decisions_artifact_questions"

	// Reasons a card of a session is cancelled because it no longer needs
	// the person.
	decisionArtifactNothingWaits   = "no question of the artifact waits for an answer any more"
	decisionArtifactQuestionClosed = "this question of the artifact no longer waits for an answer"
	decisionArtifactQuestionEdited = "the question changed in a new version of the artifact"
	decisionArtifactLegacyReplaced = "replaced by one card per question of the artifact"
	decisionSessionClosed          = "the session that asked is no longer open"

	// decisionArtifactAuthorizes is what the answer of a question card
	// authorizes.
	decisionArtifactAuthorizes = "só o que esta pergunta do Artifact decide"
)

// decisionArtifactKey is the dedupe key of the card of one question.
func decisionArtifactKey(artifactID, questionID string) string {
	return decisionArtifactPrefix + artifactID + ":" + questionID
}

// decisionArtifactQuestionID returns the question a card of an artifact
// asks, or "" for a legacy card (one per artifact) or a card of another
// source.
func decisionArtifactQuestionID(card application.DecisionCardView) string {
	if card.Source != decisionArtifactSource || card.ArtifactID == "" {
		return ""
	}
	prefix := decisionArtifactPrefix + card.ArtifactID + ":"
	if !strings.HasPrefix(card.DedupeKey, prefix) {
		return ""
	}
	return strings.TrimPrefix(card.DedupeKey, prefix)
}

// syncArtifactDecision keeps the decision queue in step with the questions
// an artifact asks: each question that waits for the person has one open
// card of the session that published the artifact, linked to it and with
// the question's own options; the card of a question that no longer waits
// (answered, settled, removed in a new version) is cancelled, and so is a
// legacy card made for the whole artifact. An artifact published outside a
// session has no owner a card could report back to, and gets none.
func (a *API) syncArtifactDecision(ctx context.Context, artifact application.ArtifactView) {
	if a == nil || artifact.ID == "" || artifact.SessionID == "" || artifact.Review != nil {
		return
	}
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Decisions == nil || services.Collaboration.Artifacts == nil {
		return
	}
	decisions := services.Collaboration.Decisions
	system := application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "artifact-question-monitor"}, Reason: "artifact question monitor"}
	owner := application.DecisionOwner{Type: application.DecisionOwnerSession, ID: artifact.SessionID}

	pending, err := services.Collaboration.Artifacts.PendingDecisionQuestions(ctx, artifact.ID)
	if err != nil {
		log.Printf("[decisions] reading the questions of artifact %s failed: %v", artifact.ID, err)
		return
	}
	// The answer goes to the session that published the artifact; a session
	// that ended cannot act on it, so its artifact asks nobody.
	sessionOpen := len(pending) == 0 || a.decisionSessionOpen(ctx, artifact.SessionID)
	wanted := make(map[string]string, len(pending))
	if sessionOpen {
		for _, q := range pending {
			wanted[decisionArtifactKey(artifact.ID, q.ID)] = decisionArtifactOrigin(artifact.ID, q)
		}
	}

	// Cancel what no longer asks: the legacy card of the artifact, the card
	// of a question that no longer waits, and the card of a question whose
	// wording or options changed (it is asked again below).
	open, err := decisions.List(ctx, application.DecisionListQuery{OwnerType: owner.Type, OwnerID: owner.ID, Statuses: []string{"open"}})
	if err != nil {
		log.Printf("[decisions] listing the cards of session %s failed: %v", artifact.SessionID, err)
		return
	}
	for _, card := range open {
		if card.Source != decisionArtifactSource || card.ArtifactID != artifact.ID {
			continue
		}
		reason := ""
		origin, asked := wanted[card.DedupeKey]
		switch {
		case !sessionOpen:
			reason = decisionSessionClosed
		case len(pending) == 0:
			reason = decisionArtifactNothingWaits
		case decisionArtifactQuestionID(card) == "":
			reason = decisionArtifactLegacyReplaced
		case !asked:
			reason = decisionArtifactQuestionClosed
		case card.OriginRef != origin:
			reason = decisionArtifactQuestionEdited
		}
		if reason == "" {
			continue
		}
		if err := decisions.CancelOpenByKey(ctx, owner, card.DedupeKey, reason, system); err != nil {
			log.Printf("[decisions] cancelling %s of artifact %s failed: %v", card.Ref, artifact.ID, err)
		}
	}
	if len(wanted) == 0 {
		return
	}
	var projectID int64
	if artifact.ProjectID != nil {
		projectID = *artifact.ProjectID
	}
	if a.db != nil && !a.decisionArtifactsEnabled(ctx, projectID) {
		return
	}
	projectName := a.projectName(ctx, projectID)
	for _, q := range pending {
		key := decisionArtifactKey(artifact.ID, q.ID)
		origin := wanted[key]
		// The person already answered this card for this same question (an
		// answer the artifact could not take, such as free text on a choice):
		// asking again would repeat the question. A changed question asks
		// again.
		answered, err := decisions.List(ctx, application.DecisionListQuery{
			OwnerType: owner.Type, OwnerID: owner.ID, DedupeKey: key, Statuses: []string{"answered"},
		})
		if err == nil && decisionArtifactAnsweredFor(answered, origin) {
			continue
		}
		// The person deleted this question's card without answering: it is
		// not asked again (decisions.create would refuse it anyway).
		if declined, err := decisions.List(ctx, application.DecisionListQuery{
			OwnerType: owner.Type, OwnerID: owner.ID, DedupeKey: key, Statuses: []string{application.DecisionStatusDeclined}, Limit: 1,
		}); err == nil && len(declined) > 0 {
			continue
		}
		command := decisionArtifactCard(artifact, q, projectName)
		command.Owner, command.OriginRef, command.DedupeKey = owner, origin, key
		command.Authorization = system
		if artifact.ProjectID != nil {
			pid := *artifact.ProjectID
			command.ProjectID = &pid
		}
		if _, err := decisions.Create(ctx, command); err != nil {
			log.Printf("[decisions] question %s of artifact %s did not become a card: %v", q.ID, artifact.ID, err)
		}
	}
}

func decisionArtifactAnsweredFor(cards []application.DecisionCardView, origin string) bool {
	for _, card := range cards {
		if card.OriginRef == origin {
			return true
		}
	}
	return false
}

// decisionArtifactChoiceFits reports whether a choice question fits a
// choice card (2 to 5 options); otherwise its card is open and lists the
// options in the context.
func decisionArtifactChoiceFits(q application.ArtifactQuestionView) bool {
	return q.Type != application.ArtifactQuestionText && len(q.Options) >= 2 && len(q.Options) <= 5
}

// decisionArtifactOptionIDs are the ids of a question's options on its card:
// the artifact's own ids, lowercased, when all of them fit a card option id
// and stay distinct; their positions ("1".."n") otherwise. The answer is
// mapped back by position (decisionArtifactChosenOption).
func decisionArtifactOptionIDs(options []application.ArtifactQuestionOption) []string {
	ids := make([]string, len(options))
	seen := make(map[string]bool, len(options))
	own := true
	for i, option := range options {
		id := strings.ToLower(option.ID)
		if !decisionArtifactOptionIDPattern(id) || seen[id] {
			own = false
			break
		}
		seen[id] = true
		ids[i] = id
	}
	if !own {
		for i := range options {
			ids[i] = strconv.Itoa(i + 1)
		}
	}
	return ids
}

// decisionArtifactOptionIDPattern mirrors the decision service's option id
// rule: lowercase letters, digits, '_' and '-', up to 32, starting with a
// letter or digit.
func decisionArtifactOptionIDPattern(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	for i, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case (r == '_' || r == '-') && i > 0:
		default:
			return false
		}
	}
	return true
}

// decisionArtifactCard builds the card of one open question of an artifact.
// A single choice becomes a choice card with the question's options. A
// multiple choice too: the card takes one answer, so it picks one option;
// marking several is done in the artifact, and the context says so. A text
// question becomes an open card. A choice with a single option or more
// than five becomes an open card that lists the options; the answer is
// matched to one of them by number, id or name.
func decisionArtifactCard(artifact application.ArtifactView, q application.ArtifactQuestionView, projectName string) application.CreateDecisionCommand {
	title := oneLine(artifact.Title)
	if title == "" {
		title = artifact.ID
	}
	prompt := oneLine(q.Prompt)
	var context strings.Builder
	// The question is capped at 200 runes; a longer one goes whole as the
	// context's first paragraph.
	if utf8.RuneCountInString(prompt) > 200 {
		context.WriteString(prompt)
		context.WriteString("\n\n")
	}
	fmt.Fprintf(&context, "Pergunta %s do Artifact «%s». Você também pode responder no próprio Artifact.", q.ID, title)
	command := application.CreateDecisionCommand{
		Front:      projectName,
		Question:   truncateRunes(prompt, 200),
		Kind:       "open",
		ArtifactID: artifact.ID,
		Urgency:    "today",
		Effort:     "medium",
		Authorizes: decisionArtifactAuthorizes,
		Source:     decisionArtifactSource,
	}
	switch {
	case q.Type == application.ArtifactQuestionText:
	case decisionArtifactChoiceFits(q):
		command.Kind = "choice"
		ids := decisionArtifactOptionIDs(q.Options)
		for i, option := range q.Options {
			command.Options = append(command.Options, application.DecisionOptionInput{ID: ids[i], Label: truncateRunes(oneLine(option.Label), 120)})
		}
		if q.Type == application.ArtifactQuestionMulti {
			context.WriteString(" Esta pergunta aceita mais de uma opção: aqui você escolhe uma; para marcar várias, responda no Artifact.")
		}
	default:
		context.WriteString("\nOpções (responda com o número ou o nome):")
		for i, option := range q.Options {
			fmt.Fprintf(&context, "\n%d. %s", i+1, oneLine(option.Label))
		}
		if q.Type == application.ArtifactQuestionMulti {
			context.WriteString("\nPara escolher várias, separe por vírgula.")
		}
	}
	command.Context = truncateRunes(context.String(), 700)
	return command
}

// decisionArtifactOrigin names the artifact, the question and what it asks
// (type, wording, options), so an answered card is not asked again for the
// same question, and a question changed in a new version is asked again.
func decisionArtifactOrigin(artifactID string, q application.ArtifactQuestionView) string {
	var sb strings.Builder
	sb.WriteString(q.Type)
	sb.WriteString("\n")
	sb.WriteString(q.Prompt)
	for _, option := range q.Options {
		sb.WriteString("\n")
		sb.WriteString(option.ID)
		sb.WriteString("\t")
		sb.WriteString(option.Label)
	}
	sum := sha256.Sum256([]byte(sb.String()))
	return decisionArtifactKey(artifactID, q.ID) + "#" + hex.EncodeToString(sum[:])[:12]
}

// decisionArtifactChosenOption maps the option chosen on a question's card
// back to the question's option: by position, checking that the card's
// option is that same option (the question may have changed since).
func decisionArtifactChosenOption(card application.DecisionCardView, q application.ArtifactQuestionView, optionID string) (application.ArtifactQuestionOption, bool) {
	if len(card.Options) != len(q.Options) {
		return application.ArtifactQuestionOption{}, false
	}
	ids := decisionArtifactOptionIDs(q.Options)
	for i, option := range card.Options {
		if option.ID != optionID {
			continue
		}
		if ids[i] != option.ID || truncateRunes(oneLine(q.Options[i].Label), 120) != option.Label {
			return application.ArtifactQuestionOption{}, false
		}
		return q.Options[i], true
	}
	return application.ArtifactQuestionOption{}, false
}

// decisionArtifactOptionsFromText matches a free-text answer to a choice's
// options: each part (one, or several separated by commas for a multiple
// choice) must be an option's number, id or name. Any part that matches
// nothing makes the whole text no choice.
func decisionArtifactOptionsFromText(q application.ArtifactQuestionView, text string) []application.ArtifactQuestionOption {
	text = strings.TrimSpace(text)
	if text == "" || q.Type == application.ArtifactQuestionText {
		return nil
	}
	parts := []string{text}
	if q.Type == application.ArtifactQuestionMulti {
		parts = strings.Split(text, ",")
	}
	chosen := map[string]bool{}
	for _, part := range parts {
		part = strings.TrimSuffix(strings.TrimSpace(part), ".")
		if part == "" {
			continue
		}
		found := false
		for i, option := range q.Options {
			if part == strconv.Itoa(i+1) || strings.EqualFold(part, option.ID) || strings.EqualFold(part, oneLine(option.Label)) {
				chosen[option.ID], found = true, true
				break
			}
		}
		if !found {
			return nil
		}
	}
	var options []application.ArtifactQuestionOption
	for _, option := range q.Options {
		if chosen[option.ID] {
			options = append(options, option)
		}
	}
	if q.Type == application.ArtifactQuestionSingle && len(options) != 1 {
		return nil
	}
	return options
}

func (a *API) decisionArtifactsEnabled(ctx context.Context, projectID int64) bool {
	if value, _ := a.db.GetSetting(ctx, fmt.Sprintf("%s:%d", decisionArtifactsSetting, projectID)); strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value) != "off"
	}
	value, _ := a.db.GetSetting(ctx, decisionArtifactsSetting)
	return strings.TrimSpace(value) != "off"
}

func (a *API) projectName(ctx context.Context, projectID int64) string {
	if a.db == nil || projectID <= 0 {
		return ""
	}
	if project, err := a.db.GetProject(ctx, projectID); err == nil && project != nil {
		return project.Name
	}
	return ""
}

// decisionSessionOpen reports whether a session can still get the answer of
// its card: it runs in the session manager, or (while the manager is still
// bringing sessions back after a restart) the database marks it running. A
// session the database no longer knows is closed; a failed read is not
// taken as closed.
func (a *API) decisionSessionOpen(ctx context.Context, sessionID string) bool {
	if a.sessionMgr != nil && a.sessionMgr.IsSessionRunning(sessionID) {
		return true
	}
	if a.db == nil {
		return a.sessionMgr == nil
	}
	session, err := a.db.GetSession(ctx, sessionID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && session == nil) {
		return false
	}
	if err != nil {
		return true
	}
	return session.Status == "running"
}

// decisionCardStale is the check the decision queue runs before it puts a
// card on the desk: a card of a session that ended, or of an artifact
// question that no longer waits, is cancelled with the reason this returns
// instead of being shown. A legacy card (one per artifact) whose questions
// still wait is replaced by the cards of its questions.
func (a *API) decisionCardStale(ctx context.Context, card application.DecisionCardView) string {
	if a == nil || card.Owner.Type != application.DecisionOwnerSession {
		return ""
	}
	if !a.decisionSessionOpen(ctx, card.Owner.ID) {
		return decisionSessionClosed
	}
	if card.Source != decisionArtifactSource || card.ArtifactID == "" {
		return ""
	}
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Artifacts == nil {
		return ""
	}
	pending, err := services.Collaboration.Artifacts.PendingDecisionQuestions(ctx, card.ArtifactID)
	if application.ErrorIsKind(err, application.ErrorNotFound) || (err == nil && len(pending) == 0) {
		return decisionArtifactNothingWaits
	}
	if err != nil {
		return ""
	}
	questionID := decisionArtifactQuestionID(card)
	if questionID == "" {
		// Legacy card: the sync cancels it and asks each question instead.
		if artifact, err := services.Collaboration.Artifacts.Get(ctx, card.ArtifactID); err == nil {
			a.syncArtifactDecision(ctx, artifact)
		}
		return decisionArtifactLegacyReplaced
	}
	for _, q := range pending {
		if q.ID != questionID {
			continue
		}
		if card.OriginRef != "" && card.OriginRef != decisionArtifactOrigin(card.ArtifactID, q) {
			// The sync cancels it and asks the question as it is now.
			if artifact, err := services.Collaboration.Artifacts.Get(ctx, card.ArtifactID); err == nil {
				a.syncArtifactDecision(ctx, artifact)
			}
			return decisionArtifactQuestionEdited
		}
		return ""
	}
	return decisionArtifactQuestionClosed
}

// recordArtifactAnswer records the answer of an artifact question's card in
// the artifact, as the answer to that question, the way the artifact's
// panel would: the option chosen (with the card's text as its comment), or
// the text of a text question. A text answer to a choice counts when it
// names the options (number, id or name). It returns the note for the line
// the owning session gets, which names the question and says what was
// recorded; "" for a card that is not an artifact question's.
func (e *decisionEffects) recordArtifactAnswer(ctx context.Context, change application.DecisionChange) string {
	card, answer := change.Card, change.Answer
	questionID := decisionArtifactQuestionID(card)
	if questionID == "" || answer == nil {
		return ""
	}
	where := fmt.Sprintf("This answers question %s of artifact %s", questionID, card.ArtifactID)
	if e.artifacts == nil {
		return where + "; it was not recorded in the artifact."
	}
	questions, err := e.artifacts.Questions(ctx, card.ArtifactID, 0)
	if err != nil {
		log.Printf("[decisions] %s: reading the questions of artifact %s failed: %v", card.Ref, card.ArtifactID, err)
		return where + "; it could not be recorded in the artifact (read the card with get_decision)."
	}
	var question *application.ArtifactQuestionView
	for i := range questions.Questions {
		if questions.Questions[i].ID == questionID {
			question = &questions.Questions[i]
			break
		}
	}
	if question == nil {
		return where + ", which its current version no longer declares; nothing was recorded in the artifact."
	}
	where = fmt.Sprintf("This answers question %s (%q) of artifact %s", question.ID, oneLine(question.Prompt), card.ArtifactID)
	input := application.ArtifactAnswerInput{Question: question.ID}
	var chosen []application.ArtifactQuestionOption
	switch {
	case question.Type == application.ArtifactQuestionText:
		if strings.TrimSpace(answer.Text) == "" {
			return where + "; the answer has no text, so nothing was recorded in the artifact."
		}
		input.Text = answer.Text
	case answer.OptionID != "":
		option, ok := decisionArtifactChosenOption(card, *question, answer.OptionID)
		if !ok {
			return where + "; the question's options changed since the card was made, so nothing was recorded in the artifact."
		}
		chosen = []application.ArtifactQuestionOption{option}
		if question.Comment {
			input.Comment = answer.Text
		}
	default:
		chosen = decisionArtifactOptionsFromText(*question, answer.Text)
		if len(chosen) == 0 {
			return where + "; the text names none of its options, so nothing was recorded in the artifact: act on the text."
		}
	}
	for _, option := range chosen {
		input.Options = append(input.Options, option.ID)
	}
	if _, err := e.artifacts.AnswerQuestions(ctx, application.AnswerArtifactQuestionsCommand{
		ArtifactID: card.ArtifactID, Answers: []application.ArtifactAnswerInput{input}, Authorization: change.Authorization,
	}); err != nil {
		log.Printf("[decisions] %s: recording the answer of question %s in artifact %s failed: %v", card.Ref, question.ID, card.ArtifactID, err)
		return where + "; recording it in the artifact failed."
	}
	if len(chosen) == 0 {
		return where + "; it was recorded in the artifact as the text answer (list_artifact_annotations shows it)."
	}
	labels := make([]string, 0, len(chosen))
	for _, option := range chosen {
		labels = append(labels, fmt.Sprintf("%s %q", option.ID, oneLine(option.Label)))
	}
	return where + "; it was recorded in the artifact as the choice of option " + strings.Join(labels, ", ") + " (list_artifact_annotations shows it)."
}
