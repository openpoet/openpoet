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
	"strings"

	"openpoet/internal/application"
)

const (
	// decisionArtifactSource marks the card made from the questions an
	// artifact asks the person; one card per artifact (dedupe key
	// decisionArtifactPrefix + artifact id), whatever its version.
	decisionArtifactSource = "artifact_questions"
	decisionArtifactPrefix = "artifact:"
	// decisionArtifactsSetting turns the cards made from artifact questions
	// off ("off") globally; decisionArtifactsSetting + ":" + project id does
	// it for one project. Both default to on.
	decisionArtifactsSetting = "decisions_artifact_questions"

	// Reasons a card of a session is cancelled because it no longer needs
	// the person.
	decisionArtifactNothingWaits = "no question of the artifact waits for an answer any more"
	decisionSessionClosed        = "the session that asked is no longer open"
)

// decisionArtifactOptions are the two answers of an artifact's card: the
// person approves what the artifact recommends, or answered its questions
// in the artifact itself.
var decisionArtifactOptions = []application.DecisionOptionInput{
	{ID: "approve", Label: "Approve as it is", Consequence: "The agent goes on with what the artifact recommends for each open question."},
	{ID: "answered", Label: "I answered in the artifact", Consequence: "The agent reads the answers in the artifact (list_artifact_annotations) and acts on them."},
}

// syncArtifactDecision keeps the decision queue in step with the questions
// an artifact asks: while some wait for the person, the session that
// published it owns one open card that links to the artifact; when none
// waits (all answered, or a version without questions), that card is
// cancelled. An artifact published outside a session has no owner a card
// could report back to, and gets none.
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
	key := decisionArtifactPrefix + artifact.ID

	pending, err := services.Collaboration.Artifacts.PendingDecisionQuestions(ctx, artifact.ID)
	if err != nil {
		log.Printf("[decisions] reading the questions of artifact %s failed: %v", artifact.ID, err)
		return
	}
	if len(pending) == 0 {
		if err := decisions.CancelOpenByKey(ctx, owner, key, decisionArtifactNothingWaits, system); err != nil {
			log.Printf("[decisions] cancelling the card of artifact %s failed: %v", artifact.ID, err)
		}
		return
	}
	// The answer goes to the session that published the artifact; a session
	// that ended cannot act on it, so its artifact asks nobody.
	if !a.decisionSessionOpen(ctx, artifact.SessionID) {
		if err := decisions.CancelOpenByKey(ctx, owner, key, decisionSessionClosed, system); err != nil {
			log.Printf("[decisions] cancelling the card of artifact %s failed: %v", artifact.ID, err)
		}
		return
	}
	var projectID int64
	if artifact.ProjectID != nil {
		projectID = *artifact.ProjectID
	}
	if a.db != nil && !a.decisionArtifactsEnabled(ctx, projectID) {
		return
	}
	origin := decisionArtifactOrigin(artifact.ID, pending)
	// The person already answered this card for these same questions (for
	// example "approve" and the agent then published a new version): asking
	// again would repeat the question. A new set of questions asks again.
	answered, err := decisions.List(ctx, application.DecisionListQuery{
		OwnerType: owner.Type, OwnerID: owner.ID, DedupeKey: key, Statuses: []string{"answered"},
	})
	if err == nil {
		for _, card := range answered {
			if card.OriginRef == origin {
				return
			}
		}
	}
	command := decisionArtifactCard(artifact, pending, a.projectName(ctx, projectID))
	command.Owner, command.OriginRef, command.DedupeKey = owner, origin, key
	command.Authorization = system
	if artifact.ProjectID != nil {
		pid := *artifact.ProjectID
		command.ProjectID = &pid
	}
	if _, err := decisions.Create(ctx, command); err != nil {
		log.Printf("[decisions] the questions of artifact %s did not become a card: %v", artifact.ID, err)
	}
}

// decisionArtifactCard builds the card of an artifact's open questions.
func decisionArtifactCard(artifact application.ArtifactView, pending []application.ArtifactQuestionView, projectName string) application.CreateDecisionCommand {
	title := oneLine(artifact.Title)
	if title == "" {
		title = artifact.ID
	}
	question := fmt.Sprintf("Decide the %d open question(s) of the artifact %q", len(pending), title)
	if len(pending) == 1 {
		question = fmt.Sprintf("Decide the open question of the artifact %q", title)
	}
	var context strings.Builder
	fmt.Fprintf(&context, "The artifact %q (%s) asks you to decide:", title, artifact.ID)
	for i, q := range pending {
		fmt.Fprintf(&context, "\n%d. %s", i+1, oneLine(q.Prompt))
		if len(q.Options) > 0 {
			labels := make([]string, 0, len(q.Options))
			for _, option := range q.Options {
				labels = append(labels, oneLine(option.Label))
			}
			fmt.Fprintf(&context, " [%s]", strings.Join(labels, " / "))
		}
	}
	context.WriteString("\nAnswer each one in the artifact, or approve what it recommends.")
	return application.CreateDecisionCommand{
		Front:      projectName,
		Question:   truncateRunes(question, 200),
		Context:    truncateRunes(context.String(), 700),
		Kind:       "choice",
		Options:    append([]application.DecisionOptionInput(nil), decisionArtifactOptions...),
		ArtifactID: artifact.ID,
		Urgency:    "today",
		Effort:     "medium",
		Authorizes: "only what the artifact's open questions decide",
		Source:     decisionArtifactSource,
	}
}

// decisionArtifactOrigin names the artifact and the set of questions that
// wait, so an answered card is not asked again for the same questions.
func decisionArtifactOrigin(artifactID string, pending []application.ArtifactQuestionView) string {
	ids := make([]string, 0, len(pending))
	for _, q := range pending {
		ids = append(ids, q.ID)
	}
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	return decisionArtifactPrefix + artifactID + "#" + hex.EncodeToString(sum[:])[:12]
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
// card on the desk: a card of a session that ended, or of an artifact whose
// questions no longer wait, is cancelled with the reason this returns
// instead of being shown.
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
	return ""
}
