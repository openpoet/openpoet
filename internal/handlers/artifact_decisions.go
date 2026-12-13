package handlers

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"time"

	"openpoet/internal/application"
)

const (
	// decisionArtifactSource marks the card made from the questions an
	// artifact asks the person: ONE card per artifact (dedupe key
	// decisionArtifactPrefix + artifact id), whatever the number of questions
	// and the version. It says what the artifact is, how many decisions wait,
	// links to it, and offers "Vou responder no Artifact" or "Seguir com as
	// recomendações". A card whose key is decisionArtifactPrefix + artifact
	// id + ":" + question id is a legacy card (one per question, December
	// 2026) and is merged into the artifact's card.
	decisionArtifactSource = "artifact_questions"
	decisionArtifactPrefix = "artifact:"
	// decisionArtifactsSetting turns the cards made from artifact questions
	// off ("off") globally; decisionArtifactsSetting + ":" + project id does
	// it for one project. Both default to on.
	decisionArtifactsSetting = "decisions_artifact_questions"

	// Reasons a card of a session is cancelled because it no longer needs
	// the person.
	decisionArtifactNothingWaits = "no question of the artifact waits for an answer any more"
	decisionArtifactMerged       = "merged into the single card of the artifact"
	decisionSessionClosed        = "the session that asked is no longer open"

	// The answers of an artifact's card.
	decisionArtifactOptionAnswerThere = "artifact"
	decisionArtifactOptionFollow      = "recommended"
	decisionArtifactOptionProceed     = "proceed"

	// decisionArtifactAuthorizes is what the answer of an artifact's card
	// authorizes.
	decisionArtifactAuthorizes = "só as decisões pendentes deste Artifact"

	// decisionArtifactVersionMark separates the artifact key from the
	// version an artifact card was last made for, in its origin_ref.
	decisionArtifactVersionMark = "@v"
)

// decisionArtifactKey is the dedupe key of the card of an artifact.
func decisionArtifactKey(artifactID string) string {
	return decisionArtifactPrefix + artifactID
}

// decisionArtifactLegacyQuestionID returns the question a legacy card (one
// per question) of an artifact asks, or "" for the artifact's own card or a
// card of another source.
func decisionArtifactLegacyQuestionID(card application.DecisionCardView) string {
	if card.Source != decisionArtifactSource || card.ArtifactID == "" {
		return ""
	}
	prefix := decisionArtifactKey(card.ArtifactID) + ":"
	if !strings.HasPrefix(card.DedupeKey, prefix) {
		return ""
	}
	return strings.TrimPrefix(card.DedupeKey, prefix)
}

// decisionArtifactOrigin names the artifact and the version whose questions
// the card shows. After "Vou responder no Artifact" the card comes back only
// for a question that version did not declare.
func decisionArtifactOrigin(artifactID string, version int) string {
	return decisionArtifactKey(artifactID) + decisionArtifactVersionMark + strconv.Itoa(version)
}

// decisionArtifactOriginVersion reads the version of an artifact card's
// origin; false for an origin of another form (a card made before).
func decisionArtifactOriginVersion(artifactID, origin string) (int, bool) {
	rest, ok := strings.CutPrefix(origin, decisionArtifactKey(artifactID)+decisionArtifactVersionMark)
	if !ok {
		return 0, false
	}
	version, err := strconv.Atoi(rest)
	return version, err == nil && version > 0
}

// decisionArtifactOldOrigin is the origin of the cards made per artifact
// before December 12, 2026: a hash of the ids of the questions that waited.
func decisionArtifactOldOrigin(artifactID string, pending []application.ArtifactQuestionView) string {
	ids := make([]string, 0, len(pending))
	for _, q := range pending {
		ids = append(ids, q.ID)
	}
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	return decisionArtifactKey(artifactID) + "#" + hex.EncodeToString(sum[:])[:12]
}

// syncArtifactDecision keeps the decision queue in step with the questions
// an artifact asks. While some wait for the person, the session that
// published the artifact owns ONE open card for it; a new question, an
// answer or a new version rewrites that card in place (same number). When
// none waits, or the session ended, the card is cancelled. Legacy cards of
// the artifact (one per question) are merged into it. The card is not made
// again after the person declined it, nor after they said they would answer
// in the artifact, unless a question appears that the artifact did not ask
// then. An artifact published outside a session has no owner a card could
// report back to, and gets none.
func (a *API) syncArtifactDecision(ctx context.Context, artifact application.ArtifactView) {
	if a == nil || artifact.ID == "" || artifact.SessionID == "" || artifact.Review != nil {
		return
	}
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Decisions == nil || services.Collaboration.Artifacts == nil {
		return
	}
	decisions, artifacts := services.Collaboration.Decisions, services.Collaboration.Artifacts
	system := application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "artifact-question-monitor"}, Reason: "artifact question monitor"}
	owner := application.DecisionOwner{Type: application.DecisionOwnerSession, ID: artifact.SessionID}
	key := decisionArtifactKey(artifact.ID)

	pending, err := artifacts.PendingDecisionQuestions(ctx, artifact.ID)
	if err != nil {
		log.Printf("[decisions] reading the questions of artifact %s failed: %v", artifact.ID, err)
		return
	}
	// The answer goes to the session that published the artifact; a session
	// that ended cannot act on it, so its artifact asks nobody.
	sessionOpen := len(pending) == 0 || a.decisionSessionOpen(ctx, artifact.SessionID)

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
		switch {
		case card.DedupeKey != key:
			reason = decisionArtifactMerged
		case !sessionOpen:
			reason = decisionSessionClosed
		case len(pending) == 0:
			reason = decisionArtifactNothingWaits
		}
		if reason == "" {
			continue
		}
		if err := decisions.CancelOpenByKey(ctx, owner, card.DedupeKey, reason, system); err != nil {
			log.Printf("[decisions] cancelling %s of artifact %s failed: %v", card.Ref, artifact.ID, err)
		}
	}
	if !sessionOpen || len(pending) == 0 {
		return
	}
	var projectID int64
	if artifact.ProjectID != nil {
		projectID = *artifact.ProjectID
	}
	if a.db != nil && !a.decisionArtifactsEnabled(ctx, projectID) {
		return
	}
	declared, err := artifacts.Questions(ctx, artifact.ID, 0)
	if err != nil {
		log.Printf("[decisions] reading the questions of artifact %s failed: %v", artifact.ID, err)
		return
	}
	if title := strings.TrimSpace(artifact.Title); title == "" || artifact.Summary == "" {
		// The notifier may pass a partial view (annotations changed): the
		// card names the artifact by its stored title and summary.
		if stored, err := artifacts.Get(ctx, artifact.ID); err == nil {
			artifact.Title, artifact.Summary = stored.Title, stored.Summary
		}
	}
	command := decisionArtifactCard(artifact, pending, a.projectName(ctx, projectID))
	origin := decisionArtifactOrigin(artifact.ID, declared.Version)

	refreshed, err := decisions.RefreshOpenByKey(ctx, owner, key, application.RefreshDecisionCommand{
		Question: &command.Question, Context: &command.Context, Options: command.Options,
		Recommended: &command.Recommended, OriginRef: &origin,
	}, system)
	if err != nil {
		log.Printf("[decisions] updating the card of artifact %s failed: %v", artifact.ID, err)
		return
	}
	if refreshed {
		return
	}
	// The person deleted the artifact's card: it does not come back
	// (decisions.create would refuse it anyway).
	if declined, err := decisions.List(ctx, application.DecisionListQuery{
		OwnerType: owner.Type, OwnerID: owner.ID, DedupeKey: key, Statuses: []string{application.DecisionStatusDeclined}, Limit: 1,
	}); err == nil && len(declined) > 0 {
		return
	}
	if a.decisionArtifactAlreadyAsked(ctx, owner, artifact.ID, pending) {
		return
	}
	command.Owner, command.OriginRef, command.DedupeKey = owner, origin, key
	command.Authorization = system
	if artifact.ProjectID != nil {
		pid := *artifact.ProjectID
		command.ProjectID = &pid
	}
	if _, err := decisions.Create(ctx, command); err != nil && application.ErrorCode(err) != "decision_declined" {
		log.Printf("[decisions] the questions of artifact %s did not become a card: %v", artifact.ID, err)
	}
}

// decisionArtifactAlreadyAsked reports whether the person already answered
// a card of this artifact that asked every question still waiting: the
// artifact's card (any answer, "Vou responder no Artifact" included) covers
// the questions declared in the version it was made for; a legacy card per
// question covers its question; a card made before December 12 covers the
// same set of questions. Asking again would repeat what the person already
// handled; a question none of them covered makes a new card.
func (a *API) decisionArtifactAlreadyAsked(ctx context.Context, owner application.DecisionOwner, artifactID string, pending []application.ArtifactQuestionView) bool {
	services, ok := a.platformApplicationServices()
	if !ok {
		return false
	}
	answered, err := services.Collaboration.Decisions.List(ctx, application.DecisionListQuery{
		OwnerType: owner.Type, OwnerID: owner.ID, Statuses: []string{"answered"},
	})
	if err != nil {
		return false
	}
	covered := map[string]bool{}
	versions := map[int]bool{}
	oldOrigin := decisionArtifactOldOrigin(artifactID, pending)
	for _, card := range answered {
		if card.Source != decisionArtifactSource || card.ArtifactID != artifactID {
			continue
		}
		if questionID := decisionArtifactLegacyQuestionID(card); questionID != "" {
			covered[questionID] = true
			continue
		}
		if card.DedupeKey != decisionArtifactKey(artifactID) {
			continue
		}
		if version, ok := decisionArtifactOriginVersion(artifactID, card.OriginRef); ok {
			versions[version] = true
		} else if card.OriginRef == oldOrigin {
			return true
		}
	}
	for version := range versions {
		questions, err := services.Collaboration.Artifacts.Questions(ctx, artifactID, version)
		if err != nil {
			continue
		}
		for _, q := range questions.Questions {
			covered[q.ID] = true
		}
	}
	if len(covered) == 0 {
		return false
	}
	for _, q := range pending {
		if !covered[q.ID] {
			return false
		}
	}
	return true
}

// decisionArtifactCard builds the card of an artifact's pending questions:
// what the artifact is, how many decisions wait, each one with the option
// recommended, and two answers. When a choice waits, "Seguir com as
// recomendações" records the recommended option of each one in the artifact
// (the recommended answer of the card). When only free-text questions wait,
// there is nothing to recommend: the second answer lets the session go on
// without them. The person may also answer in their own words.
func decisionArtifactCard(artifact application.ArtifactView, pending []application.ArtifactQuestionView, projectName string) application.CreateDecisionCommand {
	title := oneLine(artifact.Title)
	if title == "" {
		title = artifact.ID
	}
	count := "1 decisão esperando você"
	if len(pending) != 1 {
		count = fmt.Sprintf("%d decisões esperando você", len(pending))
	}
	question := truncateRunes("«"+truncateRunes(title, 150)+"»", 160) + ": " + count

	choices := 0
	for _, q := range pending {
		if q.Type != application.ArtifactQuestionText {
			choices++
		}
	}
	var head strings.Builder
	fmt.Fprintf(&head, "Artifact «%s»", title)
	if summary := oneLine(artifact.Summary); summary != "" {
		fmt.Fprintf(&head, ": %s", truncateRunes(summary, 220))
	}
	head.WriteString("\n")
	if len(pending) == 1 {
		head.WriteString("Decisão pendente:")
	} else {
		head.WriteString("Decisões pendentes:")
	}
	tail := "\nAbra o Artifact para ver as opções e os prós e contras de cada uma."
	budget := 700 - len([]rune(head.String())) - len([]rune(tail))
	var lines strings.Builder
	for i, q := range pending {
		line := "\n• " + truncateRunes(oneLine(q.Prompt), 110)
		if recommended := decisionArtifactRecommendedLabels(q); recommended != "" {
			line += " → recomendado: " + truncateRunes(recommended, 70)
		} else if q.Type == application.ArtifactQuestionText {
			line += " (resposta em texto)"
		}
		rest := fmt.Sprintf("\n… e mais %d.", len(pending)-i)
		if len([]rune(lines.String()))+len([]rune(line)) > budget-len([]rune(rest)) {
			lines.WriteString(rest)
			break
		}
		lines.WriteString(line)
	}
	context := head.String() + lines.String() + tail

	command := application.CreateDecisionCommand{
		Front:      projectName,
		Question:   question,
		Context:    truncateRunes(context, 700),
		Kind:       "choice",
		ArtifactID: artifact.ID,
		Urgency:    "today",
		Effort:     "medium",
		Authorizes: decisionArtifactAuthorizes,
		Source:     decisionArtifactSource,
	}
	if len(pending) == 1 {
		command.Effort = "quick"
	}
	answerThere := application.DecisionOptionInput{ID: decisionArtifactOptionAnswerThere, Label: "Vou responder no Artifact",
		Consequence: "Nada é decidido agora. O card sai da fila e só volta se o Artifact ganhar uma pergunta nova."}
	if choices == 0 {
		command.Options = []application.DecisionOptionInput{answerThere, {ID: decisionArtifactOptionProceed, Label: "Seguir sem essas respostas",
			Consequence: "A sessão segue sem as respostas em texto que o Artifact pede."}}
		return command
	}
	follow := fmt.Sprintf("Grava no Artifact a opção recomendada de cada uma das %d decisões pendentes, e a sessão segue com elas.", choices)
	if choices == 1 {
		follow = "Grava no Artifact a opção recomendada da decisão pendente, e a sessão segue com ela."
	}
	command.Options = []application.DecisionOptionInput{answerThere, {ID: decisionArtifactOptionFollow, Label: "Seguir com as recomendações", Consequence: follow}}
	command.Recommended = decisionArtifactOptionFollow
	return command
}

// decisionArtifactRecommendedLabels names the options a question recommends
// ("" when it declares none).
func decisionArtifactRecommendedLabels(q application.ArtifactQuestionView) string {
	var labels []string
	for _, id := range q.Recommended {
		for _, option := range q.Options {
			if option.ID == id {
				labels = append(labels, oneLine(option.Label))
				break
			}
		}
	}
	return strings.Join(labels, " + ")
}

// decisionCardStale is the check the decision queue runs before it puts a
// card on the desk: a card of a session that ended, or of an artifact
// whose questions no longer wait, is cancelled with the reason this returns
// instead of being shown. A legacy card (one per question) is merged into
// the artifact's card.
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
	if card.DedupeKey != decisionArtifactKey(card.ArtifactID) {
		// Legacy card: the sync merges it into the artifact's card.
		if artifact, err := services.Collaboration.Artifacts.Get(ctx, card.ArtifactID); err == nil {
			a.syncArtifactDecision(ctx, artifact)
		}
		return decisionArtifactMerged
	}
	return ""
}

// StartArtifactCardMerge merges the legacy question cards still open into
// one card per artifact, shortly after the server starts (the sessions are
// back by then). Call it once the platform services are configured.
func (a *API) StartArtifactCardMerge(ctx context.Context) {
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(20 * time.Second):
		}
		a.mergeLegacyArtifactCards(ctx)
	}()
}

// mergeLegacyArtifactCards merges, once, the legacy cards still open (one
// per question of an artifact) into one card per artifact. It runs when the
// server starts; the check before the desk does the same for a card it
// meets later.
func (a *API) mergeLegacyArtifactCards(ctx context.Context) {
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Decisions == nil || services.Collaboration.Artifacts == nil {
		return
	}
	open, err := services.Collaboration.Decisions.List(ctx, application.DecisionListQuery{Statuses: []string{"open"}})
	if err != nil {
		log.Printf("[decisions] listing the open cards to merge failed: %v", err)
		return
	}
	done := map[string]bool{}
	for _, card := range open {
		if decisionArtifactLegacyQuestionID(card) == "" || done[card.ArtifactID] {
			continue
		}
		done[card.ArtifactID] = true
		artifact, err := services.Collaboration.Artifacts.Get(ctx, card.ArtifactID)
		if err != nil {
			log.Printf("[decisions] reading artifact %s to merge its cards failed: %v", card.ArtifactID, err)
			continue
		}
		a.syncArtifactDecision(ctx, artifact)
		log.Printf("[decisions] merged the question cards of artifact %s into one card", card.ArtifactID)
	}
}

// recordArtifactAnswer acts on the answer of an artifact's card and
// returns the note for the line the owning session gets ("" for a card that
// is not an artifact's). "Seguir com as recomendações" records, as the
// person's answers in the artifact, the recommended option of each choice
// still waiting; a choice that declares no recommendation (published before
// the field existed) is left to the session, which is told to follow the
// recommendation written in the page. The other answers record nothing.
// A legacy card (one per question) records its option as before.
func (e *decisionEffects) recordArtifactAnswer(ctx context.Context, change application.DecisionChange) string {
	card, answer := change.Card, change.Answer
	if card.Source != decisionArtifactSource || card.ArtifactID == "" || answer == nil {
		return ""
	}
	if decisionArtifactLegacyQuestionID(card) != "" {
		return e.recordArtifactQuestionAnswer(ctx, change)
	}
	if card.DedupeKey != decisionArtifactKey(card.ArtifactID) {
		return ""
	}
	where := fmt.Sprintf("This is the card of artifact %s.", card.ArtifactID)
	switch answer.OptionID {
	case decisionArtifactOptionAnswerThere:
		return where + " The person will answer the questions in the artifact itself: wait for the answers (openpoet_list_artifact_annotations lists them, and you are told when they arrive); nothing was decided."
	case decisionArtifactOptionProceed:
		return where + " The person chose to go on without the free-text answers the artifact asks: go on with your own judgment and say so in the artifact."
	case "":
		return where + " The person answered in their own words: nothing was recorded in the artifact. Act on the text; to record an answer, publish a new version that marks the question \"decided\"."
	case decisionArtifactOptionFollow:
	default:
		return where
	}
	if e.artifacts == nil {
		return where + " The recommendations could not be recorded in the artifact: follow the recommended option of each pending question."
	}
	pending, err := e.artifacts.PendingDecisionQuestions(ctx, card.ArtifactID)
	if err != nil {
		log.Printf("[decisions] %s: reading the questions of artifact %s failed: %v", card.Ref, card.ArtifactID, err)
		return where + " The recommendations could not be recorded in the artifact: follow the recommended option of each pending question."
	}
	var inputs []application.ArtifactAnswerInput
	var recorded, unrecorded []string
	for _, q := range pending {
		if q.Type == application.ArtifactQuestionText {
			continue
		}
		if len(q.Recommended) == 0 {
			unrecorded = append(unrecorded, fmt.Sprintf("%s (%q)", q.ID, oneLine(q.Prompt)))
			continue
		}
		inputs = append(inputs, application.ArtifactAnswerInput{Question: q.ID, Options: append([]string(nil), q.Recommended...)})
		recorded = append(recorded, fmt.Sprintf("%s=%s (%q)", q.ID, strings.Join(q.Recommended, "+"), decisionArtifactRecommendedLabels(q)))
	}
	var sb strings.Builder
	sb.WriteString(where)
	sb.WriteString(" The person chose to follow the recommendations.")
	if len(inputs) > 0 {
		if _, err := e.artifacts.AnswerQuestions(ctx, application.AnswerArtifactQuestionsCommand{
			ArtifactID: card.ArtifactID, Answers: inputs, Authorization: change.Authorization,
		}); err != nil {
			log.Printf("[decisions] %s: recording the recommendations in artifact %s failed: %v", card.Ref, card.ArtifactID, err)
			fmt.Fprintf(&sb, " Recording them in the artifact failed: act on them anyway: %s.", strings.Join(recorded, ", "))
		} else {
			fmt.Fprintf(&sb, " Recorded in the artifact as the person's answers: %s (openpoet_list_artifact_annotations shows them).", strings.Join(recorded, ", "))
		}
	}
	if len(unrecorded) > 0 {
		fmt.Fprintf(&sb, " These questions declare no recommended option, so nothing was recorded for them: %s. Follow the recommendation you wrote in the page for each, and publish a new version that declares them \"status\":\"decided\".", strings.Join(unrecorded, ", "))
	}
	return sb.String()
}

// recordArtifactQuestionAnswer records the answer of a legacy card (one per
// question of an artifact) in
// the artifact, as the answer to that question, the way the artifact's
// panel would: the option chosen (with the card's text as its comment), or
// the text of a text question. A text answer to a choice counts when it
// names the options (number, id or name). It returns the note for the line
// the owning session gets, which names the question and says what was
// recorded; "" for a card that is not an artifact question's.
func (e *decisionEffects) recordArtifactQuestionAnswer(ctx context.Context, change application.DecisionChange) string {
	card, answer := change.Card, change.Answer
	questionID := decisionArtifactLegacyQuestionID(card)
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
