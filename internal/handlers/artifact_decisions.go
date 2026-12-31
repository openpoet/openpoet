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
	"unicode/utf8"

	"openpoet/internal/application"
	"openpoet/internal/database"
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
	decisionArtifactMoved        = "another session published the current version of the artifact"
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
// an artifact asks. While some wait for the person, ONE open card exists for
// the artifact, owned by the session that published its current version (see
// decisionArtifactSession); a new question, an answer or a new version
// rewrites that card in place (same number). When none waits, or no session
// that published the artifact is open, the card is cancelled. A card left
// under another session, and the legacy cards (one per question), are merged
// into it.
//
// The questions of a card the person deleted are never asked again; a
// question that card did not have makes a new card with only the new ones.
// After "Vou responder no Artifact" the card also waits for a question the
// artifact did not ask then. A card its session or an agent cancelled blocks
// nothing. An artifact published outside a session has no owner a card could
// report back to, and gets none.
//
// A version published before the server learned these rules gets no new card
// (see decisionArtifactRecent): the card it has is only kept up to date.
func (a *API) syncArtifactDecision(ctx context.Context, artifact application.ArtifactView) {
	if a == nil || artifact.ID == "" || artifact.Review != nil {
		return
	}
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Decisions == nil || services.Collaboration.Artifacts == nil {
		return
	}
	decisions, artifacts := services.Collaboration.Decisions, services.Collaboration.Artifacts
	system := application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "artifact-question-monitor"}, Reason: "artifact question monitor"}
	key := decisionArtifactKey(artifact.ID)

	// The notifier may pass a partial view (annotations changed) or one that
	// a newer version overtook: the stored artifact is the one that counts.
	stored, err := artifacts.Get(ctx, artifact.ID)
	if err != nil {
		if !application.ErrorIsKind(err, application.ErrorNotFound) {
			log.Printf("[decisions] reading artifact %s failed: %v", artifact.ID, err)
		}
		return
	}
	artifact = stored
	if artifact.Review != nil {
		return
	}
	pending, err := artifacts.PendingDecisionQuestions(ctx, artifact.ID)
	if err != nil {
		log.Printf("[decisions] reading the questions of artifact %s failed: %v", artifact.ID, err)
		return
	}
	declined, err := a.declinedArtifactQuestions(ctx, artifact.ID)
	if err != nil {
		log.Printf("[decisions] reading the deleted cards of artifact %s failed: %v", artifact.ID, err)
		return
	}
	pending = decisionArtifactWithout(pending, declined)
	open, err := decisions.List(ctx, application.DecisionListQuery{ArtifactID: artifact.ID, Statuses: []string{"open"}})
	if err != nil {
		log.Printf("[decisions] listing the cards of artifact %s failed: %v", artifact.ID, err)
		return
	}
	// The answer goes to a session that published the artifact; one that
	// ended cannot act on it, so an artifact with none open asks nobody.
	session, recent := "", a.decisionArtifactRecent(ctx, artifact)
	if len(pending) > 0 {
		session = a.decisionArtifactSession(ctx, artifact, recent)
	}
	owner := application.DecisionOwner{Type: application.DecisionOwnerSession, ID: session}
	merged := false
	for _, card := range open {
		if card.Source != decisionArtifactSource || card.Owner.Type != application.DecisionOwnerSession {
			continue
		}
		reason := ""
		switch {
		case card.DedupeKey != key:
			reason, merged = decisionArtifactMerged, true
		case len(pending) == 0:
			reason = decisionArtifactNothingWaits
		case session == "":
			reason = decisionSessionClosed
		case card.Owner.ID != session:
			reason = decisionArtifactMoved
		}
		if reason == "" {
			continue
		}
		if err := decisions.CancelOpenByKey(ctx, card.Owner, card.DedupeKey, reason, system); err != nil {
			log.Printf("[decisions] cancelling %s of artifact %s failed: %v", card.Ref, artifact.ID, err)
		}
	}
	if len(pending) == 0 || session == "" {
		return
	}
	var projectID int64
	if artifact.ProjectID != nil {
		projectID = *artifact.ProjectID
	}
	if a.db != nil && !a.decisionArtifactsEnabled(ctx, projectID) {
		return
	}
	command := decisionArtifactCard(artifact, pending, a.projectName(ctx, projectID))
	origin := decisionArtifactOrigin(artifact.ID, artifact.CurrentVersion)

	refreshed, err := decisions.RefreshOpenByKey(ctx, owner, key, application.RefreshDecisionCommand{
		Question: &command.Question, Context: &command.Context, Options: command.Options,
		Recommended: &command.Recommended, OriginRef: &origin, Monitor: true,
	}, system)
	if err != nil {
		log.Printf("[decisions] updating the card of artifact %s failed: %v", artifact.ID, err)
		return
	}
	if refreshed {
		return
	}
	if !recent && !merged {
		return
	}
	if a.decisionArtifactAlreadyAsked(ctx, artifact.ID, pending) {
		return
	}
	command.Owner, command.OriginRef, command.DedupeKey = owner, origin, key
	// The questions of a deleted card are out of pending already.
	command.AfterDecline = true
	command.Authorization = system
	if artifact.ProjectID != nil {
		pid := *artifact.ProjectID
		command.ProjectID = &pid
	}
	if _, err := decisions.Create(ctx, command); err != nil {
		log.Printf("[decisions] the questions of artifact %s did not become a card: %v", artifact.ID, err)
	}
}

// decisionArtifactSession returns the session that gets the answers of an
// artifact: the one that published the current version or, when it is
// closed, the last one before it that is still open ("" when none is). The
// session that created the artifact may have ended long before another one
// took the document over. For a version that is not recent it is the
// session that created the artifact, which owns the card made then.
func (a *API) decisionArtifactSession(ctx context.Context, artifact application.ArtifactView, recent bool) string {
	checked := map[string]bool{"": true}
	candidates := make([]string, 0, len(artifact.Versions)+1)
	if recent {
		for _, version := range artifact.Versions { // newest first
			candidates = append(candidates, version.SessionID)
		}
	}
	for _, sessionID := range append(candidates, artifact.SessionID) {
		if checked[sessionID] {
			continue
		}
		checked[sessionID] = true
		if a.decisionSessionOpen(ctx, sessionID) {
			return sessionID
		}
	}
	return ""
}

// decisionArtifactRecent reports whether the current version was published
// after the server began to card every published question. The questions of
// an older version were handled some other way by now: an annotation on it or
// a restart must not fill the queue with them.
func (a *API) decisionArtifactRecent(ctx context.Context, artifact application.ArtifactView) bool {
	if a.db == nil || len(artifact.Versions) == 0 {
		return true
	}
	value, err := a.db.GetSetting(ctx, database.SettingArtifactCardsSince)
	if err != nil {
		return false
	}
	since, err := time.Parse(time.RFC3339, strings.TrimSpace(value))
	return err != nil || !artifact.Versions[0].CreatedAt.Before(since)
}

// declinedArtifactQuestions returns the ids of the questions of an artifact
// whose card the person deleted: they chose not to answer them there, so no
// card asks them again. They can still be answered in the artifact.
func (a *API) declinedArtifactQuestions(ctx context.Context, artifactID string) (map[string]bool, error) {
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Decisions == nil {
		return nil, nil
	}
	cards, err := services.Collaboration.Decisions.List(ctx, application.DecisionListQuery{ArtifactID: artifactID, Statuses: []string{application.DecisionStatusDeclined}})
	if err != nil {
		return nil, err
	}
	return a.decisionArtifactCardQuestions(ctx, artifactID, cards), nil
}

// decisionArtifactCardQuestions returns the ids of the questions the cards
// of an artifact asked: the artifact's card covers those declared in the
// version it was last made for, a legacy card its own question.
func (a *API) decisionArtifactCardQuestions(ctx context.Context, artifactID string, cards []application.DecisionCardView) map[string]bool {
	covered := map[string]bool{}
	services, ok := a.platformApplicationServices()
	if !ok || services.Collaboration.Artifacts == nil {
		return covered
	}
	read := map[int]bool{}
	for _, card := range cards {
		if card.Source != decisionArtifactSource || card.ArtifactID != artifactID {
			continue
		}
		if questionID := decisionArtifactLegacyQuestionID(card); questionID != "" {
			covered[questionID] = true
			continue
		}
		version, ok := decisionArtifactOriginVersion(artifactID, card.OriginRef)
		if !ok || card.DedupeKey != decisionArtifactKey(artifactID) || read[version] {
			continue
		}
		read[version] = true
		questions, err := services.Collaboration.Artifacts.Questions(ctx, artifactID, version)
		if err != nil {
			log.Printf("[decisions] reading the questions of artifact %s version %d failed: %v", artifactID, version, err)
			continue
		}
		for _, q := range questions.Questions {
			covered[q.ID] = true
		}
	}
	return covered
}

// decisionArtifactWithout drops the questions with the given ids.
func decisionArtifactWithout(questions []application.ArtifactQuestionView, ids map[string]bool) []application.ArtifactQuestionView {
	if len(ids) == 0 {
		return questions
	}
	var kept []application.ArtifactQuestionView
	for _, q := range questions {
		if !ids[q.ID] {
			kept = append(kept, q)
		}
	}
	return kept
}

// decisionArtifactAlreadyAsked reports whether the person already answered
// a card of this artifact that asked every question still waiting (any
// answer, "Vou responder no Artifact" included; a card made before December
// 12 covers the same set of questions). Asking again would repeat what the
// person already handled; a question none of them covered makes a new card.
func (a *API) decisionArtifactAlreadyAsked(ctx context.Context, artifactID string, pending []application.ArtifactQuestionView) bool {
	services, ok := a.platformApplicationServices()
	if !ok {
		return false
	}
	answered, err := services.Collaboration.Decisions.List(ctx, application.DecisionListQuery{ArtifactID: artifactID, Statuses: []string{"answered"}})
	if err != nil {
		return false
	}
	oldOrigin := decisionArtifactOldOrigin(artifactID, pending)
	for _, card := range answered {
		if card.Source == decisionArtifactSource && card.DedupeKey == decisionArtifactKey(artifactID) && card.OriginRef == oldOrigin {
			return true
		}
	}
	return len(decisionArtifactWithout(pending, a.decisionArtifactCardQuestions(ctx, artifactID, answered))) == 0
}

// decisionArtifactTitle is what the card of an artifact asks: its first
// pending question, and how many more wait. asked is what it takes from that
// question ("" when it does not fit). The artifact's name is in the card's
// origin, not here.
func decisionArtifactTitle(pending []application.ArtifactQuestionView) (title, asked string) {
	more := ""
	if n := len(pending) - 1; n > 0 {
		more = " (e " + plural(n, "mais 1 decisão", "mais %d decisões") + ")"
	}
	asked, _ = decisionTitle(pending[0].Prompt, decisionTitleLimit-utf8.RuneCountInString(more))
	if asked == "" {
		return plural(len(pending), "Uma decisão deste Artifact espera a sua resposta", "%d decisões deste Artifact esperam a sua resposta"), ""
	}
	return asked + more, asked
}

// decisionNoteLimit keeps many recommended options from taking the card.
const decisionNoteLimit = 1000

// decisionArtifactNote is what is known of a question besides its prompt: the
// recommended answer, set apart by an arrow ("" when there is none). Of many
// options it names the first ones and says how many more there are.
func decisionArtifactNote(q application.ArtifactQuestionView) string {
	labels := decisionArtifactRecommendedLabels(q)
	if len(labels) == 0 {
		return ""
	}
	note, shown := "→ recomendado: "+labels[0], 1
	for _, label := range labels[1:] {
		if utf8.RuneCountInString(note+" + "+label) > decisionNoteLimit {
			break
		}
		note += " + " + label
		shown++
	}
	if left := len(labels) - shown; left > 0 {
		note += plural(left, " + mais 1 opção, no Artifact", " + mais %d opções, no Artifact")
	}
	return note
}

// decisionArtifactContext is what the person needs under the title, in the
// order they read it: the rest of the question in the title and its
// recommendation, the
// other decisions, one per item with its recommendation, and what the
// artifact is about.
func decisionArtifactContext(artifact application.ArtifactView, pending []application.ArtifactQuestionView, asked string) string {
	open := "Abra o Artifact para responder."
	for _, q := range pending {
		if q.Type != application.ArtifactQuestionText {
			open = "Abra o Artifact para ver as opções e os prós e contras."
		}
	}
	first, rest, others := "", "", pending
	if asked != "" {
		first, others = decisionArtifactNote(pending[0]), pending[1:]
		if pending[0].Type == application.ArtifactQuestionText {
			first = "A resposta é em texto livre. Escreva no próprio Artifact para ela ficar gravada lá."
		}
		rest = fitSentences(withoutSentence(pending[0].Prompt, asked), decisionContextLimit/2)
		first = joinParagraphs(rest, first)
	}
	summary := strings.TrimSpace(artifact.Summary)
	for _, q := range pending {
		for _, said := range splitSentences(q.Prompt) {
			summary = withoutSentence(withoutSentence(summary, said), withoutRemark(said))
		}
	}
	if rest != "" {
		summary = withoutSentence(summary, rest)
	}
	summary = withoutSentence(withoutSentence(summary, artifact.Title), artifact.Title+".")
	summary = fitSentences(withoutSentence(summary, asked), decisionSummaryLimit)
	if summary == "" && (asked == "" || pending[0].Type != application.ArtifactQuestionText) { // else it is said already
		summary = open
	}
	list := ""
	if len(others) > 0 {
		lines := make([]string, 0, len(others))
		heading := plural(len(others), "Decisão pendente:", "Decisões pendentes:")
		if asked != "" {
			heading = plural(len(others), "Mais 1 decisão:", "Mais %d decisões:")
		}
		for _, q := range others {
			line := "- " + oneLine(q.Prompt)
			if note := decisionArtifactNote(q); note != "" {
				line += " " + note
			} else if q.Type == application.ArtifactQuestionText {
				line += " (resposta em texto)"
			}
			lines = append(lines, line)
		}
		budget := decisionContextLimit - utf8.RuneCountInString(first) - utf8.RuneCountInString(summary) - 4 - utf8.RuneCountInString(heading) - 1
		list = heading + "\n" + fitBlocks(lines, budget, func(left int) string {
			return plural(left, "Há mais 1 decisão no Artifact.", "Há mais %d decisões no Artifact.")
		})
	}
	context := joinParagraphs(first, list, summary)
	if utf8.RuneCountInString(context) < 40 { // the least a card's context takes
		context = joinParagraphs(context, open)
	}
	return context
}

// decisionArtifactCard builds the card of an artifact's pending questions:
// the first one as the title, the others and what is recommended for each in
// the context, and two answers. When a choice waits, "Seguir com as
// recomendações" records the recommended option of each one in the artifact
// (the recommended answer of the card). When only free-text questions wait,
// there is nothing to recommend: the second answer lets the session go on
// without them. The person may also answer in their own words.
func decisionArtifactCard(artifact application.ArtifactView, pending []application.ArtifactQuestionView, projectName string) application.CreateDecisionCommand {
	question, asked := decisionArtifactTitle(pending)
	choices := 0
	for _, q := range pending {
		if q.Type != application.ArtifactQuestionText {
			choices++
		}
	}

	command := application.CreateDecisionCommand{
		Front:      projectName,
		Question:   question,
		Context:    decisionArtifactContext(artifact, pending, asked),
		Monitor:    true,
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
// (none when it declares none).
func decisionArtifactRecommendedLabels(q application.ArtifactQuestionView) []string {
	var labels []string
	for _, id := range q.Recommended {
		for _, option := range q.Options {
			if option.ID == id {
				labels = append(labels, oneLine(option.Label))
				break
			}
		}
	}
	return labels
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
	ownerOpen := a.decisionSessionOpen(ctx, card.Owner.ID)
	services, ok := a.platformApplicationServices()
	if card.Source != decisionArtifactSource || card.ArtifactID == "" || !ok || services.Collaboration.Artifacts == nil {
		if !ownerOpen {
			return decisionSessionClosed
		}
		return ""
	}
	if !ownerOpen {
		// Another session that published the artifact may still be open:
		// the sync moves the card to it.
		a.syncArtifactDecision(ctx, application.ArtifactView{ID: card.ArtifactID})
		return decisionSessionClosed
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
// per question of an artifact) into one card per artifact, and rewrites the
// cards already open with the texts this version makes. It runs when the
// server starts; the check before the desk merges a card it meets later. A
// card whose session is not open, or whose context the person asked about
// (its text may be the answer), is left as it is.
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
	own := map[string]application.DecisionCardView{} // the card of each artifact, besides the legacy ones
	for _, card := range open {
		if card.Source == decisionArtifactSource && decisionArtifactLegacyQuestionID(card) == "" {
			own[card.ArtifactID] = card
		}
	}
	done := map[string]bool{}
	for _, card := range open {
		if card.Source != decisionArtifactSource || card.ArtifactID == "" || done[card.ArtifactID] {
			continue
		}
		legacy := decisionArtifactLegacyQuestionID(card) != ""
		kept := false
		if listed, ok := own[card.ArtifactID]; ok {
			// Someone may have asked about it, or answered that, since the list;
			// and a sync would cancel the card of a session that is not open.
			now, err := services.Collaboration.Decisions.Get(ctx, application.DecisionRef{ID: listed.ID})
			if err != nil {
				log.Printf("[decisions] reading %s of artifact %s failed: %v", listed.Ref, card.ArtifactID, err)
				continue
			}
			kept = now.ContextRequest != nil || !now.UpdatedAt.Equal(listed.UpdatedAt) || !a.decisionSessionOpen(ctx, listed.Owner.ID)
		}
		if kept {
			if legacy {
				// The artifact's card already asks this question: only the old one goes.
				if err := services.Collaboration.Decisions.CancelOpenByKey(ctx, card.Owner, card.DedupeKey, decisionArtifactMerged,
					application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "artifact-question-monitor"}, Reason: "artifact question monitor"}); err != nil {
					log.Printf("[decisions] cancelling %s of artifact %s failed: %v", card.Ref, card.ArtifactID, err)
				}
			}
			continue
		}
		done[card.ArtifactID] = true
		a.syncArtifactDecision(ctx, application.ArtifactView{ID: card.ArtifactID}) // it reads the stored one
		if legacy {
			log.Printf("[decisions] merged the question cards of artifact %s into one card", card.ArtifactID)
		}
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
	if err == nil && e.declinedQuestions != nil {
		// The card did not show the questions of a card the person deleted:
		// following the recommendations answers only what it showed.
		var declined map[string]bool
		declined, err = e.declinedQuestions(ctx, card.ArtifactID)
		pending = decisionArtifactWithout(pending, declined)
	}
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
		recorded = append(recorded, fmt.Sprintf("%s=%s (%q)", q.ID, strings.Join(q.Recommended, "+"), strings.Join(decisionArtifactRecommendedLabels(q), " + ")))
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
