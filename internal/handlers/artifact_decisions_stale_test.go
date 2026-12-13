package handlers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"openpoet/internal/application"
	"openpoet/internal/database"
)

// staleQuestionsPage declares Q1 (answered by the person below), Q2 deferred
// and Q3 decided in the document, and Q4 still open.
const staleQuestionsPage = `<!doctype html><html><body><h1>Plan</h1>
<script type="application/json" id="openpoet-questions">{"questions":[
 {"id":"Q1","prompt":"Ship it today?","type":"single","recommended":"y","options":[{"id":"y","label":"Yes"},{"id":"n","label":"No"}]},
 {"id":"Q2","prompt":"Billing model?","type":"single","status":"deferred","recommended":"a","options":[{"id":"a","label":"A"},{"id":"b","label":"B"}]},
 {"id":"Q3","prompt":"Which gateway?","type":"single","status":"decided","recommended":"x","options":[{"id":"x","label":"X"},{"id":"z","label":"Z"}]},
 {"id":"Q4","prompt":"Which region?","type":"single","recommended":"eu","options":[{"id":"us","label":"US"},{"id":"eu","label":"EU"}]}]}</script></body></html>`

var (
	staleSessionActor = application.ActionAuthorization{Actor: application.Actor{Type: "session", ID: "sess-enf"}}
	stalePerson       = application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "local-ui"}}
)

func publishStaleArtifact(t *testing.T, api *API, projectID int64, page string) application.ArtifactView {
	t.Helper()
	services, _ := api.platformApplicationServices()
	pid := projectID
	published, err := services.Collaboration.Artifacts.Create(context.Background(), application.CreateArtifactCommand{
		Title: "Plan", Content: page, ProjectID: &pid, SessionID: "sess-enf", Authorization: staleSessionActor,
	})
	if err != nil {
		t.Fatal(err)
	}
	return published.Artifact
}

// answerDirectly stores an answer without the notifier, the way an answer
// can exist while the card it settles is still in the queue.
func answerDirectly(t *testing.T, api *API, artifactID, questionID, optionID string) {
	t.Helper()
	answer, _ := json.Marshal(map[string]any{"type": "single", "options": []map[string]string{{"id": optionID, "label": optionID}}})
	anchor, _ := json.Marshal(map[string]string{"type": "question", "question": questionID})
	if err := api.db.UpsertArtifactAnswers(context.Background(), []*database.ArtifactAnnotation{{
		ArtifactID: artifactID, Version: 1, AnchorJSON: string(anchor), Quote: questionID, CreatedBy: "user:local-ui",
		QuestionID: questionID, AnswerJSON: string(answer),
	}}); err != nil {
		t.Fatal(err)
	}
}

func TestDeferredAndDecidedQuestionsDoNotWait(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	artifact := publishStaleArtifact(t, api, project.ID, staleQuestionsPage)
	services, _ := api.platformApplicationServices()

	questions, err := services.Collaboration.Artifacts.Questions(ctx, artifact.ID, 0)
	if err != nil {
		t.Fatal(err)
	}
	statuses := map[string]string{}
	for _, q := range questions.Questions {
		statuses[q.ID] = q.Status
	}
	if statuses["Q1"] != "" || statuses["Q2"] != "deferred" || statuses["Q3"] != "decided" {
		t.Fatalf("stored statuses = %v", statuses)
	}

	// Valid: Q1 and Q4 wait, on the artifact's one card; the deferred and
	// decided ones do not.
	api.syncArtifactDecision(ctx, artifact)
	open := sessionCards(t, api, "sess-enf", "queued", "on_desk")
	if len(open) != 1 || !strings.Contains(open[0].Question, ": 2 decisões") || !strings.Contains(open[0].Context, "Ship it today?") ||
		!strings.Contains(open[0].Context, "Which region?") || strings.Contains(open[0].Context, "Billing model?") || strings.Contains(open[0].Context, "Which gateway?") {
		t.Fatalf("open cards = %+v", open)
	}

	// Answered: with Q1 and Q4 answered nothing waits; the card is cancelled.
	for _, a := range [][2]string{{"Q1", "y"}, {"Q4", "eu"}} {
		if _, err := services.Collaboration.Artifacts.AnswerQuestions(ctx, application.AnswerArtifactQuestionsCommand{ArtifactID: artifact.ID,
			Answers: []application.ArtifactAnswerInput{{Question: a[0], Options: []string{a[1]}}}, Authorization: stalePerson}); err != nil {
			t.Fatal(err)
		}
	}
	api.syncArtifactDecision(ctx, artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("answered and deferred questions kept a card open: %+v", open)
	}
}

func TestOnlyDeferredQuestionsMakeNoCard(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	page := `<html><body><script type="application/json" id="openpoet-questions">{"questions":[
 {"id":"D11","prompt":"Billing model?","type":"single","status":"deferred","recommended":"a","options":[{"id":"a","label":"A"},{"id":"b","label":"B"}]},
 {"id":"NOTES","prompt":"Anything else?","type":"text"}]}</script></body></html>`
	artifact := publishStaleArtifact(t, api, project.ID, page)
	api.syncArtifactDecision(context.Background(), artifact)
	if all := sessionCards(t, api, "sess-enf", "queued", "on_desk", "snoozed", "answered", "cancelled"); len(all) != 0 {
		t.Fatalf("a deferred question (with a free-text one beside it) made a card: %+v", all)
	}
}

func TestUnknownQuestionStatusIsRefused(t *testing.T) {
	_, err := application.ParseArtifactQuestions(`<script type="application/json" id="openpoet-questions">{"questions":[{"id":"Q","prompt":"P","status":"later","recommended":"a","options":[{"id":"a","label":"A"},{"id":"b","label":"B"}]}]}</script>`)
	if err == nil || !strings.Contains(err.Error(), "status") {
		t.Fatalf("an unknown status was accepted: %v", err)
	}
}

func TestClosedSessionGetsNoArtifactCard(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	artifact := publishStaleArtifact(t, api, project.ID, staleQuestionsPage)
	api.syncArtifactDecision(ctx, artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 1 {
		t.Fatalf("a running session's artifact made %d card(s)", len(open))
	}
	if err := api.db.UpdateSessionStatus(ctx, "sess-enf", "stopped"); err != nil {
		t.Fatal(err)
	}
	// The session ended: its open card goes, and no new one comes.
	api.syncArtifactDecision(ctx, artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("a stopped session kept an artifact card: %+v", open)
	}
	cancelled := sessionCards(t, api, "sess-enf", "cancelled")
	if len(cancelled) != 1 || cancelled[0].CancelReason != decisionSessionClosed {
		t.Fatalf("cancelled = %+v", cancelled)
	}
	api.syncArtifactDecision(ctx, artifact)
	if all := sessionCards(t, api, "sess-enf", "queued", "on_desk", "snoozed", "answered", "cancelled"); len(all) != 1 {
		t.Fatalf("a stopped session got a new card: %d cards", len(all))
	}
}

func TestDeskRetiresStaleCardsBeforeShowingThem(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	decisions := services.Collaboration.Decisions
	artifact := publishStaleArtifact(t, api, project.ID, staleQuestionsPage)
	api.syncArtifactDecision(ctx, artifact)
	cards := sessionCards(t, api, "sess-enf", "queued")

	// The questions were answered without the cards hearing of it.
	answerDirectly(t, api, artifact.ID, "Q1", "y")
	answerDirectly(t, api, artifact.ID, "Q4", "eu")
	desk, err := decisions.Next(ctx, application.NextDecisionCommand{Authorization: stalePerson})
	if err != nil {
		t.Fatal(err)
	}
	if desk.Card != nil {
		t.Fatalf("a card whose questions were answered reached the desk: %+v", desk.Card)
	}
	if len(cards) != 1 {
		t.Fatalf("cards = %+v", cards)
	}
	for _, card := range cards {
		got, err := decisions.Get(ctx, application.DecisionRef{ID: card.ID})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "cancelled" || got.CancelReason != decisionArtifactNothingWaits || got.PresentedAt != nil {
			t.Fatalf("stale card = status %s reason %q presented %v", got.Status, got.CancelReason, got.PresentedAt)
		}
	}
}

func TestDeskShowsTheArtifactCardWhileAQuestionStillWaits(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	decisions := services.Collaboration.Decisions
	artifact := publishStaleArtifact(t, api, project.ID, staleQuestionsPage)
	api.syncArtifactDecision(ctx, artifact)
	cards := sessionCards(t, api, "sess-enf", "queued")
	if len(cards) != 1 || cards[0].DedupeKey != decisionArtifactKey(artifact.ID) {
		t.Fatalf("cards = %+v", cards)
	}
	// Q1 is answered without the card hearing of it: Q4 still waits, so the
	// card reaches the desk.
	answerDirectly(t, api, artifact.ID, "Q1", "y")
	desk, err := decisions.Next(ctx, application.NextDecisionCommand{Authorization: stalePerson})
	if err != nil {
		t.Fatal(err)
	}
	if desk.Card == nil || desk.Card.ID != cards[0].ID {
		t.Fatalf("desk = %+v, want the artifact's card", desk.Card)
	}
	// The next sync rewrites it on the desk: one decision left.
	api.syncArtifactDecision(ctx, artifact)
	got, err := decisions.Get(ctx, application.DecisionRef{ID: cards[0].ID})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "on_desk" || !strings.HasSuffix(got.Question, ": 1 decisão esperando você") || strings.Contains(got.Context, "Ship it today?") {
		t.Fatalf("card on the desk = status %s question %q context %q", got.Status, got.Question, got.Context)
	}
}

func TestDeskRetiresCardsOfClosedSessions(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	decisions := services.Collaboration.Decisions
	artifact := publishStaleArtifact(t, api, project.ID, staleQuestionsPage)
	api.syncArtifactDecision(ctx, artifact)
	artifactCard := sessionCards(t, api, "sess-enf", "queued")[0]
	asked, err := decisions.Create(ctx, application.CreateDecisionCommand{
		Owner: application.DecisionOwner{Type: application.DecisionOwnerSession, ID: "sess-enf"}, Question: "Deploy now?", Context: "The tests pass and the change is ready for production.",
		Kind: "yes_no", Urgency: "today", Effort: "quick", Authorizes: "the deploy", Authorization: staleSessionActor,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.db.UpdateSessionStatus(ctx, "sess-enf", "stopped"); err != nil {
		t.Fatal(err)
	}

	// Opening one by number does not show it either.
	if _, err := decisions.Open(ctx, application.OpenDecisionCommand{Ref: application.DecisionRef{ID: asked.Card.ID}, Authorization: stalePerson}); err == nil {
		t.Fatal("a card of a stopped session was opened")
	}
	desk, err := decisions.Next(ctx, application.NextDecisionCommand{Authorization: stalePerson})
	if err != nil {
		t.Fatal(err)
	}
	if desk.Card != nil {
		t.Fatalf("a card of a stopped session reached the desk: %+v", desk.Card)
	}
	for _, id := range []string{artifactCard.ID, asked.Card.ID} {
		got, err := decisions.Get(ctx, application.DecisionRef{ID: id})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "cancelled" || got.CancelReason != decisionSessionClosed || got.PresentedAt != nil {
			t.Fatalf("card %s = status %s reason %q presented %v", got.Ref, got.Status, got.CancelReason, got.PresentedAt)
		}
	}
}

func TestDeskStillShowsValidCards(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	decisions := services.Collaboration.Decisions
	artifact := publishStaleArtifact(t, api, project.ID, staleQuestionsPage)
	api.syncArtifactDecision(ctx, artifact)
	cards := sessionCards(t, api, "sess-enf", "queued")
	desk, err := decisions.Next(ctx, application.NextDecisionCommand{Authorization: stalePerson})
	if err != nil {
		t.Fatal(err)
	}
	if desk.Card == nil || desk.Card.Source != decisionArtifactSource || desk.Card.Status != "on_desk" {
		t.Fatalf("a valid card did not reach the desk: %+v", desk.Card)
	}
	// An automation card (no session) is not checked and comes up as usual.
	for _, card := range cards {
		if _, err := decisions.Answer(ctx, application.AnswerDecisionCommand{Ref: application.DecisionRef{ID: card.ID}, OptionID: card.Options[0].ID, Authorization: stalePerson}); err != nil {
			t.Fatal(err)
		}
	}
	user, err := decisions.Create(ctx, application.CreateDecisionCommand{
		Owner: application.DecisionOwner{Type: application.DecisionOwnerUser, ID: "local-ui"}, Question: "Renew the domain?", Context: "The domain expires next month and renewal costs the usual fee.",
		Kind: "yes_no", Urgency: "today", Effort: "quick", Authorizes: "the renewal", Authorization: stalePerson,
	})
	if err != nil {
		t.Fatal(err)
	}
	desk, err = decisions.Next(ctx, application.NextDecisionCommand{Authorization: stalePerson})
	if err != nil {
		t.Fatal(err)
	}
	if desk.Card == nil || desk.Card.ID != user.Card.ID {
		t.Fatalf("the next card = %+v, want %s", desk.Card, user.Card.Ref)
	}
}
