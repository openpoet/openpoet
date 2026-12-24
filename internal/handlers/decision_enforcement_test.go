package handlers

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/sessionprompt"
)

func TestDecisionPromptIsOwnersOnlyForTheAgentsQuestionAndPlanApproval(t *testing.T) {
	for kind, want := range map[string]bool{
		sessionprompt.KindAskUserQuestion:   true,
		sessionprompt.KindPlanApproval:      true,
		sessionprompt.KindWorkspaceTrust:    false,
		sessionprompt.KindBypassPermissions: false,
		sessionprompt.KindToolPermission:    false,
		sessionprompt.KindConfirm:           false,
		sessionprompt.KindSelection:         false,
		"something_new":                     false,
	} {
		if got := decisionPromptIsOwners(&sessionprompt.Question{Kind: kind}); got != want {
			t.Errorf("decisionPromptIsOwners(%s) = %v, want %v", kind, got, want)
		}
	}
}

func TestPromptCardGateSendsOnlyThePersonsDecisions(t *testing.T) {
	gate := newPromptCardGate()

	ask := &sessionprompt.Question{ID: "h_ask", Kind: sessionprompt.KindAskUserQuestion}
	if !gate.changed("s1", ask) {
		t.Fatal("the agent's own question must become a card at once")
	}
	if gate.waiting("s1", ask) {
		t.Fatal("a question already sent must not be sent again")
	}
	plan := &sessionprompt.Question{ID: "h_plan", Kind: sessionprompt.KindPlanApproval}
	if !gate.changed("s1", plan) {
		t.Fatal("a plan to approve must become a card at once")
	}

	for _, kind := range []string{
		sessionprompt.KindToolPermission, sessionprompt.KindWorkspaceTrust, sessionprompt.KindBypassPermissions,
		sessionprompt.KindConfirm, sessionprompt.KindSelection, "something_new", "",
	} {
		q := &sessionprompt.Question{ID: "q_" + kind, Kind: kind}
		if gate.changed("s1", q) {
			t.Fatalf("a %q prompt must not become a card when it appears", kind)
		}
		// However long it waits unanswered, it never becomes a card.
		for i := 0; i < 3; i++ {
			if gate.waiting("s1", q) {
				t.Fatalf("a %q prompt must never become a card while it waits", kind)
			}
		}
	}
	if gate.changed("s1", nil) || gate.waiting("s1", nil) {
		t.Fatal("no question, no card")
	}
	gate.forget("s1")
	if !gate.changed("s1", ask) {
		t.Fatal("a forgotten session sends its question again")
	}
}

func TestDecisionPromptCardGroupsSeveralQuestionsAndMultiSelect(t *testing.T) {
	session := &database.Session{ID: "sess-1", Name: "web", ProjectID: 3}
	several := &sessionprompt.Question{ID: "h_1", Kind: sessionprompt.KindAskUserQuestion, AcceptsText: true,
		Questions: []sessionprompt.SubQuestion{
			{Text: "Which database?", Options: []sessionprompt.Option{{Index: 1, Label: "Postgres"}, {Index: 2, Label: "SQLite"}}},
			{Text: "Which region?", Options: []sessionprompt.Option{{Index: 1, Label: "us-east"}, {Index: 2, Label: "eu-west"}}},
		}}
	command, fits := decisionPromptCard(session, "web", several)
	if !fits || command.Kind != "open" || len(command.Options) != 0 {
		t.Fatalf("several questions = %+v fits=%v", command, fits)
	}
	if !strings.Contains(command.Question, "2 questions") ||
		!strings.Contains(command.Context, "1. Which database? [Postgres / SQLite]") || !strings.Contains(command.Context, "2. Which region? [us-east / eu-west]") {
		t.Fatalf("grouped card = %q / %q", command.Question, command.Context)
	}
	multi := &sessionprompt.Question{ID: "h_2", Kind: sessionprompt.KindAskUserQuestion, AcceptsText: true,
		Questions: []sessionprompt.SubQuestion{{Text: "Which checks?", MultiSelect: true, Options: []sessionprompt.Option{{Index: 1, Label: "lint"}, {Index: 2, Label: "test"}}}}}
	command, fits = decisionPromptCard(session, "web", multi)
	if !fits || command.Kind != "open" || !strings.Contains(command.Question, "one or more") || !strings.Contains(command.Context, "[lint / test]") {
		t.Fatalf("multi-select card = %+v fits=%v", command, fits)
	}
}

func TestOneTextAnswersEveryQuestionOfAGroupedPrompt(t *testing.T) {
	q := &sessionprompt.Question{Kind: sessionprompt.KindAskUserQuestion, Questions: []sessionprompt.SubQuestion{{Text: "A?"}, {Text: "B?"}}}
	answers, err := askUserAnswers(q, sessionprompt.Answer{Text: "Postgres in eu-west"})
	if err != nil {
		t.Fatal(err)
	}
	if len(answers) != 2 || !strings.HasSuffix(answers["A?"], "Postgres in eu-west") || !strings.HasSuffix(answers["B?"], "Postgres in eu-west") {
		t.Fatalf("answers = %v", answers)
	}
	if _, err := askUserAnswers(q, sessionprompt.Answer{Option: 1}); err == nil {
		t.Fatal("an option cannot answer several questions")
	}
}

func decisionEnforcementFixture(t *testing.T) (*API, *database.Project) {
	t.Helper()
	api, _ := decisionTestRouter(t)
	ctx := context.Background()
	project := &database.Project{Name: "enforce", Path: "/home/dev/enforce", Type: "local", Backend: "claude_code", BackendConfig: "{}"}
	if err := api.db.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	if err := api.db.CreateSession(ctx, &database.Session{ID: "sess-enf", ProjectID: project.ID, Status: "running", Name: "worker", StartTime: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return api, project
}

func sessionCards(t *testing.T, api *API, sessionID string, statuses ...string) []application.DecisionCardView {
	t.Helper()
	services, _ := api.platformApplicationServices()
	cards, err := services.Collaboration.Decisions.List(context.Background(), application.DecisionListQuery{
		OwnerType: application.DecisionOwnerSession, OwnerID: sessionID, Statuses: statuses,
	})
	if err != nil {
		t.Fatal(err)
	}
	return cards
}

func TestOperatorPromptCannotBeEscalatedToACard(t *testing.T) {
	api, _ := decisionEnforcementFixture(t)
	ctx := context.Background()
	trust := &sessionprompt.Question{ID: "t_trust", Source: sessionprompt.SourceTerminal, Kind: sessionprompt.KindWorkspaceTrust,
		Text: "Is this a project you trust?", Options: []sessionprompt.Option{{Index: 1, Label: "No, exit"}, {Index: 2, Label: "Yes"}}}
	card, err := decisionPromptEscalator{api: api}.EscalateQuestion(ctx, "sess-enf", trust, "now")
	if err != nil || card != nil || api.decisionPromptEscalated("t_trust") {
		t.Fatalf("escalating workspace trust = %+v, %v", card, err)
	}
	if cards := sessionCards(t, api, "sess-enf"); len(cards) != 0 {
		t.Fatalf("an escalated workspace trust made %d card(s)", len(cards))
	}
	// The agent's own question can be escalated with another urgency.
	ask := &sessionprompt.Question{ID: "h_ask", Source: sessionprompt.SourceHook, Kind: sessionprompt.KindAskUserQuestion, AcceptsText: true,
		Text: "Which database?", Options: []sessionprompt.Option{{Index: 1, Label: "Postgres"}, {Index: 2, Label: "SQLite"}}}
	card, err = decisionPromptEscalator{api: api}.EscalateQuestion(ctx, "sess-enf", ask, "now")
	if err != nil || card == nil || card.Urgency != "now" || card.Source != decisionPromptSource || !api.decisionPromptEscalated("h_ask") {
		t.Fatalf("escalating the agent's question = %+v, %v", card, err)
	}
	// The question went away (answered): its card is cancelled.
	api.syncDecisionPromptState(ctx, "sess-enf", nil, true, false)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk", "snoozed"); len(open) != 0 {
		t.Fatalf("the card of an answered question stayed open: %+v", open)
	}
}

// artifactPage declares the questions of a test artifact.
func artifactPage(questions string) string {
	return `<!doctype html><html><body><h1>Plan</h1>
<script type="application/json" id="openpoet-questions">{"questions":[` + questions + `]}</script></body></html>`
}

const (
	artifactQ1   = `{"id":"Q1","prompt":"Ship it today?","type":"single","recommended":"y","options":[{"id":"y","label":"Yes"},{"id":"n","label":"No"}]}`
	artifactQ2   = `{"id":"Q2","prompt":"Which region?","type":"single","recommended":"eu","options":[{"id":"us","label":"US"},{"id":"eu","label":"EU"}]}`
	artifactQ3   = `{"id":"Q3","prompt":"Which triggers?","type":"multi","recommended":["form","chat"],"options":[{"id":"form","label":"Form"},{"id":"chat","label":"Chat"},{"id":"mail","label":"Mail"}]}`
	artifactNote = `{"id":"NOTES","prompt":"Anything else?","type":"text"}`
)

var (
	artifactSessionActor = application.ActionAuthorization{Actor: application.Actor{Type: "session", ID: "sess-enf"}}
	artifactPerson       = application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "local-ui"}}
)

func publishArtifact(t *testing.T, api *API, projectID int64, title, page string) application.ArtifactView {
	t.Helper()
	services, _ := api.platformApplicationServices()
	pid := projectID
	published, err := services.Collaboration.Artifacts.Create(context.Background(), application.CreateArtifactCommand{
		Title: title, Summary: "Plano de rollout da versão nova", Content: page, ProjectID: &pid, SessionID: "sess-enf", Authorization: artifactSessionActor,
	})
	if err != nil {
		t.Fatal(err)
	}
	return published.Artifact
}

func republishArtifact(t *testing.T, api *API, artifact application.ArtifactView, page string) application.ArtifactView {
	t.Helper()
	services, _ := api.platformApplicationServices()
	published, err := services.Collaboration.Artifacts.Update(context.Background(), application.UpdateArtifactCommand{
		ArtifactID: artifact.ID, Content: page, SessionID: "sess-enf", Authorization: artifactSessionActor,
	})
	if err != nil {
		t.Fatal(err)
	}
	return published.Artifact
}

func answerInArtifact(t *testing.T, api *API, artifactID, questionID string, options ...string) {
	t.Helper()
	services, _ := api.platformApplicationServices()
	if _, err := services.Collaboration.Artifacts.AnswerQuestions(context.Background(), application.AnswerArtifactQuestionsCommand{ArtifactID: artifactID,
		Answers: []application.ArtifactAnswerInput{{Question: questionID, Options: options}}, Authorization: artifactPerson}); err != nil {
		t.Fatal(err)
	}
}

func openArtifactCard(t *testing.T, api *API) application.DecisionCardView {
	t.Helper()
	open := sessionCards(t, api, "sess-enf", "queued", "on_desk")
	if len(open) != 1 {
		t.Fatalf("open cards = %d, want one: %+v", len(open), open)
	}
	return open[0]
}

// waitForArtifactCard waits for the card a publication makes in the
// background. Creating it is the last thing that work does.
func waitForArtifactCard(t *testing.T, api *API) application.DecisionCardView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && len(sessionCards(t, api, "sess-enf", "queued", "on_desk")) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	return openArtifactCard(t, api)
}

func TestArtifactQuestionsBecomeOneCardPerArtifact(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	artifact := publishArtifact(t, api, project.ID, "Rollout plan", artifactPage(artifactQ1+","+artifactQ2+","+artifactNote))
	api.syncArtifactDecision(ctx, artifact)
	card := openArtifactCard(t, api)
	if card.DedupeKey != decisionArtifactKey(artifact.ID) || card.ArtifactID != artifact.ID || card.Source != decisionArtifactSource ||
		card.Kind != "choice" || card.Authorizes != decisionArtifactAuthorizes || !card.AllowCustomAnswer {
		t.Fatalf("artifact card = %+v", card)
	}
	if card.Question != "«Rollout plan»: 2 decisões esperando você" {
		t.Fatalf("question = %q", card.Question)
	}
	if len(card.Options) != 2 || card.Options[0].ID != decisionArtifactOptionAnswerThere || card.Options[0].Label != "Vou responder no Artifact" ||
		card.Options[1].ID != decisionArtifactOptionFollow || card.Options[1].Label != "Seguir com as recomendações" || card.Recommended != decisionArtifactOptionFollow {
		t.Fatalf("options = %+v recommended %q", card.Options, card.Recommended)
	}
	for _, want := range []string{"Artifact «Rollout plan»: Plano de rollout da versão nova", "Ship it today? → recomendado: Yes", "Which region? → recomendado: EU", "Abra o Artifact"} {
		if !strings.Contains(card.Context, want) {
			t.Fatalf("context lacks %q: %s", want, card.Context)
		}
	}
	if strings.Contains(card.Context, "Anything else?") {
		t.Fatalf("a free-text question beside choices is listed: %s", card.Context)
	}

	// Publishing again does not make more cards.
	api.syncArtifactDecision(ctx, artifact)
	if again := openArtifactCard(t, api); again.ID != card.ID || again.Version != card.Version {
		t.Fatalf("a second sync changed the card: %+v", again)
	}

	// An answer in the artifact rewrites the same card.
	answerInArtifact(t, api, artifact.ID, "Q1", "y")
	api.syncArtifactDecision(ctx, artifact)
	updated := openArtifactCard(t, api)
	if updated.ID != card.ID || updated.Number != card.Number || updated.Question != "«Rollout plan»: 1 decisão esperando você" ||
		strings.Contains(updated.Context, "Ship it today?") || updated.Version <= card.Version {
		t.Fatalf("after answering Q1 the card = %+v", updated)
	}

	// Every choice answered in the artifact: the card closes by itself.
	answerInArtifact(t, api, artifact.ID, "Q2", "us")
	api.syncArtifactDecision(ctx, artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("every choice is answered but %d card(s) stayed open", len(open))
	}
	cancelled := sessionCards(t, api, "sess-enf", "cancelled")
	if len(cancelled) != 1 || cancelled[0].ID != card.ID || cancelled[0].CancelReason != decisionArtifactNothingWaits {
		t.Fatalf("cancelled = %+v", cancelled)
	}

	// The agent resolves the answers it acted on: nothing is asked again.
	services, _ := api.platformApplicationServices()
	answers, err := services.Collaboration.Artifacts.ListAnnotations(ctx, artifact.ID, "open")
	if err != nil {
		t.Fatal(err)
	}
	for _, answer := range answers {
		if _, err := services.Collaboration.Artifacts.ResolveAnnotation(ctx, application.ResolveArtifactAnnotationCommand{ArtifactID: artifact.ID, AnnotationID: answer.ID,
			ResolutionNote: "done", Authorization: artifactSessionActor}); err != nil {
			t.Fatal(err)
		}
	}
	api.syncArtifactDecision(ctx, artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("resolving the answers asked the artifact's questions again: %+v", open)
	}

	// An artifact published outside a session has no owner for a card.
	pid := project.ID
	orphan, err := services.Collaboration.Artifacts.Create(ctx, application.CreateArtifactCommand{Title: "Chat page", Content: artifactPage(artifactQ1), ProjectID: &pid,
		Authorization: artifactPerson})
	if err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, orphan.Artifact)
	if all := sessionCards(t, api, ""); len(all) != 0 {
		t.Fatalf("an artifact without a session made a card: %+v", all)
	}
}

func TestNewQuestionUpdatesTheOpenArtifactCard(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	artifact := publishArtifact(t, api, project.ID, "Rollout plan", artifactPage(artifactQ1))
	api.syncArtifactDecision(ctx, artifact)
	card := openArtifactCard(t, api)
	if card.Effort != "quick" || card.OriginRef != decisionArtifactOrigin(artifact.ID, 1) {
		t.Fatalf("card of one question = %+v", card)
	}
	artifact = republishArtifact(t, api, artifact, artifactPage(artifactQ1+","+artifactQ2+","+artifactQ3))
	api.syncArtifactDecision(ctx, artifact)
	updated := openArtifactCard(t, api)
	if updated.ID != card.ID || updated.Question != "«Rollout plan»: 3 decisões esperando você" || updated.OriginRef != decisionArtifactOrigin(artifact.ID, 2) ||
		!strings.Contains(updated.Context, "Which triggers? → recomendado: Form + Chat") || !strings.Contains(updated.Options[1].Consequence, "3 decisões") {
		t.Fatalf("after a new version the card = %+v", updated)
	}
	if all := sessionCards(t, api, "sess-enf", "queued", "on_desk", "snoozed", "answered", "cancelled"); len(all) != 1 {
		t.Fatalf("a new question opened another card: %d cards", len(all))
	}
}

func TestFollowingTheRecommendationsAnswersEveryPendingQuestion(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	artifacts, decisions := services.Collaboration.Artifacts, services.Collaboration.Decisions
	artifact := publishArtifact(t, api, project.ID, "Go or not", artifactPage(artifactQ1+","+artifactQ3+","+artifactNote))
	api.syncArtifactDecision(ctx, artifact)
	card := openArtifactCard(t, api)

	// The effect of the answer, run here with a recorder for the session's
	// line (the queue runs the same effect when the person answers).
	input := &recordingDecisionInput{}
	effects := &decisionEffects{sessions: input, artifacts: artifacts}
	answer := application.DecisionAnswerView{Kind: "answer", OptionID: decisionArtifactOptionFollow, OptionLabel: "Seguir com as recomendações", Channel: "web"}
	change := application.DecisionChange{Event: application.DecisionEventAnswered, Card: card, Answer: &answer, Authorization: artifactPerson}
	note := effects.recordArtifactAnswer(ctx, change)
	effects.deliverWithNote(ctx, change, note)

	annotations, err := artifacts.ListAnnotations(ctx, artifact.ID, "open")
	if err != nil {
		t.Fatal(err)
	}
	chosen := map[string][]string{}
	for _, annotation := range annotations {
		if annotation.Kind != "answer" || annotation.Answer == nil {
			t.Fatalf("annotation = %+v", annotation)
		}
		for _, option := range annotation.Answer.Options {
			chosen[annotation.QuestionID] = append(chosen[annotation.QuestionID], option.ID)
		}
	}
	if strings.Join(chosen["Q1"], ",") != "y" || strings.Join(chosen["Q3"], ",") != "form,chat" || len(chosen) != 2 {
		t.Fatalf("recorded answers = %v", chosen)
	}
	if pending, _ := artifacts.PendingDecisionQuestions(ctx, artifact.ID); len(pending) != 0 {
		t.Fatalf("pending after following the recommendations = %+v", pending)
	}
	if len(input.commands) != 1 {
		t.Fatalf("input = %+v", input.commands)
	}
	for _, want := range []string{"answered]", "Seguir com as recomendações", "Recorded in the artifact", `Q1=y ("Yes")`, `Q3=form+chat ("Form + Chat")`} {
		if !strings.Contains(input.commands[0].Text, want) {
			t.Errorf("message lacks %q: %s", want, input.commands[0].Text)
		}
	}
	// Answered through the queue, the card closes and nothing is asked again.
	if _, err := decisions.Answer(ctx, application.AnswerDecisionCommand{Ref: application.DecisionRef{ID: card.ID}, OptionID: decisionArtifactOptionFollow, Authorization: artifactPerson}); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("a card was made after following the recommendations: %+v", open)
	}
}

func TestQuestionsWithoutARecommendationAreLeftToTheSession(t *testing.T) {
	// A question stored before recommendations were required (no
	// recommended value): following the recommendations records nothing
	// for it and tells the session what to do.
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	artifact := publishArtifact(t, api, project.ID, "Old plan", artifactPage(artifactQ1))
	if _, err := api.db.ExecContext(ctx, `UPDATE artifact_questions SET recommended_json = '[]' WHERE artifact_id = ?`, artifact.ID); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, artifact)
	card := openArtifactCard(t, api)
	if !strings.Contains(card.Context, "• Ship it today?\n") && !strings.HasSuffix(strings.Split(card.Context, "\nAbra")[0], "Ship it today?") {
		t.Fatalf("context = %q", card.Context)
	}
	answered, err := services.Collaboration.Decisions.Answer(ctx, application.AnswerDecisionCommand{Ref: application.DecisionRef{ID: card.ID}, OptionID: decisionArtifactOptionFollow, Authorization: artifactPerson})
	if err != nil {
		t.Fatal(err)
	}
	effects := &decisionEffects{artifacts: services.Collaboration.Artifacts}
	note := effects.recordArtifactAnswer(ctx, application.DecisionChange{Event: application.DecisionEventAnswered, Card: *answered, Answer: &answered.Answers[0], Authorization: artifactPerson})
	if !strings.Contains(note, `declare no recommended option`) || !strings.Contains(note, `Q1 ("Ship it today?")`) || strings.Contains(note, "Recorded in the artifact") {
		t.Fatalf("note = %s", note)
	}
}

func TestAnsweringInTheArtifactTakesTheCardOutUntilANewQuestion(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	decisions := services.Collaboration.Decisions
	artifact := publishArtifact(t, api, project.ID, "Rollout plan", artifactPage(artifactQ1+","+artifactQ2))
	api.syncArtifactDecision(ctx, artifact)
	card := openArtifactCard(t, api)
	answered, err := decisions.Answer(ctx, application.AnswerDecisionCommand{Ref: application.DecisionRef{ID: card.ID}, OptionID: decisionArtifactOptionAnswerThere, Authorization: artifactPerson})
	if err != nil {
		t.Fatal(err)
	}
	effects := &decisionEffects{artifacts: services.Collaboration.Artifacts}
	note := effects.recordArtifactAnswer(ctx, application.DecisionChange{Event: application.DecisionEventAnswered, Card: *answered, Answer: &answered.Answers[0], Authorization: artifactPerson})
	if !strings.Contains(note, "will answer the questions in the artifact") {
		t.Fatalf("note = %s", note)
	}
	if pending, _ := services.Collaboration.Artifacts.PendingDecisionQuestions(ctx, artifact.ID); len(pending) != 2 {
		t.Fatalf("pending = %+v", pending)
	}
	// The same questions, and one of them answered: no card.
	api.syncArtifactDecision(ctx, artifact)
	answerInArtifact(t, api, artifact.ID, "Q1", "n")
	api.syncArtifactDecision(ctx, artifact)
	artifact = republishArtifact(t, api, artifact, artifactPage(artifactQ1+","+artifactQ2))
	api.syncArtifactDecision(ctx, artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("the card came back without a new question: %+v", open)
	}
	// A new question brings the card back, with what waits now.
	artifact = republishArtifact(t, api, artifact, artifactPage(artifactQ1+","+artifactQ2+","+artifactQ3))
	api.syncArtifactDecision(ctx, artifact)
	back := openArtifactCard(t, api)
	if back.ID == card.ID || back.Question != "«Rollout plan»: 2 decisões esperando você" || !strings.Contains(back.Context, "Which triggers?") {
		t.Fatalf("card after a new question = %+v", back)
	}
}

func declineCard(t *testing.T, api *API, card application.DecisionCardView) {
	t.Helper()
	services, _ := api.platformApplicationServices()
	if _, err := services.Collaboration.Decisions.Decline(context.Background(), application.DeclineDecisionCommand{Ref: application.DecisionRef{ID: card.ID}, Channel: "web", Authorization: artifactPerson}); err != nil {
		t.Fatal(err)
	}
}

func TestDeclinedArtifactQuestionDoesNotComeBack(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	artifact := publishArtifact(t, api, project.ID, "Rollout plan", artifactPage(artifactQ1))
	api.syncArtifactDecision(ctx, artifact)
	card := openArtifactCard(t, api)
	declineCard(t, api, card)

	// The same question, in the same version or a new one, stays out.
	api.syncArtifactDecision(ctx, artifact)
	artifact = republishArtifact(t, api, artifact, strings.Replace(artifactPage(artifactQ1), "<body>", "<body><p>More text.</p>", 1))
	api.syncArtifactDecision(ctx, artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk", "snoozed"); artifact.CurrentVersion != 2 || len(open) != 0 {
		t.Fatalf("v%d: a declined question came back: %+v", artifact.CurrentVersion, open)
	}

	// A new question makes a card, without the declined one.
	artifact = republishArtifact(t, api, artifact, artifactPage(artifactQ1+","+artifactQ2))
	api.syncArtifactDecision(ctx, artifact)
	back := openArtifactCard(t, api)
	if back.ID == card.ID || back.Question != "«Rollout plan»: 1 decisão esperando você" ||
		!strings.Contains(back.Context, "Which region?") || strings.Contains(back.Context, "Ship it today?") {
		t.Fatalf("card after a new question = %+v", back)
	}
	// Syncing again keeps it as it is.
	api.syncArtifactDecision(ctx, artifact)
	if again := openArtifactCard(t, api); again.ID != back.ID || again.Version != back.Version {
		t.Fatalf("a second sync changed the card: %+v", again)
	}

	// Following the recommendations answers only what the card showed.
	if _, err := services.Collaboration.Decisions.Answer(ctx, application.AnswerDecisionCommand{Ref: application.DecisionRef{ID: back.ID},
		OptionID: decisionArtifactOptionFollow, Channel: "web", Authorization: artifactPerson}); err != nil {
		t.Fatal(err)
	}
	effects := &decisionEffects{artifacts: services.Collaboration.Artifacts, declinedQuestions: api.declinedArtifactQuestions}
	effects.recordArtifactAnswer(ctx, application.DecisionChange{Card: back, Answer: &application.DecisionAnswerView{OptionID: decisionArtifactOptionFollow}, Authorization: artifactPerson})
	answers, err := services.Collaboration.Artifacts.ListAnnotations(ctx, artifact.ID, "all")
	if err != nil {
		t.Fatal(err)
	}
	if len(answers) != 1 || answers[0].QuestionID != "Q2" {
		t.Fatalf("answers = %+v", answers)
	}

	// Declining the second card too leaves nothing to ask.
	artifact = republishArtifact(t, api, artifact, artifactPage(artifactQ1+","+artifactQ2+","+artifactQ3))
	api.syncArtifactDecision(ctx, artifact)
	declineCard(t, api, openArtifactCard(t, api))
	api.syncArtifactDecision(ctx, artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk", "snoozed"); len(open) != 0 {
		t.Fatalf("declined questions came back: %+v", open)
	}
}

func TestCancelledArtifactCardDoesNotBlockANewOne(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	artifact := publishArtifact(t, api, project.ID, "Rollout plan", artifactPage(artifactQ1))
	api.syncArtifactDecision(ctx, artifact)
	card := openArtifactCard(t, api)
	if err := services.Collaboration.Decisions.CancelOpenByKey(ctx, card.Owner, card.DedupeKey, "duplicate", artifactSessionActor); err != nil {
		t.Fatal(err)
	}
	artifact = republishArtifact(t, api, artifact, artifactPage(artifactQ2))
	api.syncArtifactDecision(ctx, artifact)
	if back := openArtifactCard(t, api); back.ID == card.ID || !strings.Contains(back.Context, "Which region?") {
		t.Fatalf("card after a cancelled one = %+v", back)
	}
}

// A document created by a session that ended and taken over by another one:
// the card belongs to the session that published the questions.
func TestArtifactCardBelongsToTheSessionThatPublishedTheVersion(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	if err := api.db.CreateSession(ctx, &database.Session{ID: "sess-next", ProjectID: project.ID, Status: "running", Name: "next", StartTime: time.Now()}); err != nil {
		t.Fatal(err)
	}
	next := application.ActionAuthorization{Actor: application.Actor{Type: "session", ID: "sess-next"}}
	artifact := publishArtifact(t, api, project.ID, "Rollout plan", artifactPage(artifactQ1))
	api.syncArtifactDecision(ctx, artifact)
	first := openArtifactCard(t, api)

	// Taken over while the creator still runs: one card, for the new owner.
	published, err := services.Collaboration.Artifacts.Update(ctx, application.UpdateArtifactCommand{ArtifactID: artifact.ID,
		Content: artifactPage(artifactQ1 + "," + artifactQ2), SessionID: "sess-next", Authorization: next})
	if err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("the former owner kept a card: %+v", open)
	}
	open := sessionCards(t, api, "sess-next", "queued", "on_desk")
	if len(open) != 1 || open[0].ID == first.ID || open[0].Question != "«Rollout plan»: 2 decisões esperando você" {
		t.Fatalf("cards of the new owner = %+v", open)
	}

	// The creator ended: a new version still gets its card.
	if err := api.db.UpdateSessionStatus(ctx, "sess-enf", "stopped"); err != nil {
		t.Fatal(err)
	}
	if err := services.Collaboration.Decisions.CancelOpenByKey(ctx, open[0].Owner, open[0].DedupeKey, "duplicate", next); err != nil {
		t.Fatal(err)
	}
	if published, err = services.Collaboration.Artifacts.Update(ctx, application.UpdateArtifactCommand{ArtifactID: artifact.ID,
		Content: artifactPage(artifactQ3), SessionID: "sess-next", Authorization: next}); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "sess-next", "queued", "on_desk"); len(open) != 1 {
		t.Fatalf("cards after the creator ended = %+v", open)
	}

	// The publisher ended too, and nobody else is open: no card stays.
	if err := api.db.UpdateSessionStatus(ctx, "sess-next", "stopped"); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("cards with every session closed = %+v", open)
	}
}

// The versions published before the server learned the rules get no card
// after the fact; the next version published does.
func TestVersionsPublishedBeforeGetNoCardAfterTheFact(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	artifact := publishArtifact(t, api, project.ID, "Rollout plan", artifactPage(artifactQ1))
	if err := api.db.SetSetting(ctx, database.SettingArtifactCardsSince, time.Now().UTC().Add(time.Minute).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, artifact)
	if all := sessionCards(t, api, "", "queued", "on_desk", "cancelled"); len(all) != 0 {
		t.Fatalf("an old version got a card: %+v", all)
	}
	if err := api.db.SetSetting(ctx, database.SettingArtifactCardsSince, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	artifact = republishArtifact(t, api, artifact, artifactPage(artifactQ1+","+artifactQ2))
	api.syncArtifactDecision(ctx, artifact)
	card := openArtifactCard(t, api)

	// A card an old version already has is kept up to date.
	if err := api.db.SetSetting(ctx, database.SettingArtifactCardsSince, time.Now().UTC().Add(time.Minute).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	answerInArtifact(t, api, artifact.ID, "Q1", "y")
	api.syncArtifactDecision(ctx, artifact)
	if kept := openArtifactCard(t, api); kept.ID != card.ID || kept.Question != "«Rollout plan»: 1 decisão esperando você" {
		t.Fatalf("card of an old version = %+v", kept)
	}
}

func TestOwnWordsOnTheArtifactCardRecordNothing(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	artifact := publishArtifact(t, api, project.ID, "Rollout plan", artifactPage(artifactQ1))
	api.syncArtifactDecision(ctx, artifact)
	card := openArtifactCard(t, api)
	answered, err := services.Collaboration.Decisions.Answer(ctx, application.AnswerDecisionCommand{Ref: application.DecisionRef{ID: card.ID}, Text: "só depois da reunião", Authorization: artifactPerson})
	if err != nil {
		t.Fatal(err)
	}
	effects := &decisionEffects{artifacts: services.Collaboration.Artifacts}
	note := effects.recordArtifactAnswer(ctx, application.DecisionChange{Event: application.DecisionEventAnswered, Card: *answered, Answer: &answered.Answers[0], Authorization: artifactPerson})
	if !strings.Contains(note, "own words") {
		t.Fatalf("note = %s", note)
	}
	if annotations, _ := services.Collaboration.Artifacts.ListAnnotations(ctx, artifact.ID, "all"); len(annotations) != 0 {
		t.Fatalf("free text was recorded in the artifact: %+v", annotations)
	}
	api.syncArtifactDecision(ctx, artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("the answered card was asked again: %+v", open)
	}
}

func TestTextOnlyArtifactCardOffersToGoOn(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	artifact := publishArtifact(t, api, project.ID, "Notes", artifactPage(artifactNote))
	api.syncArtifactDecision(ctx, artifact)
	card := openArtifactCard(t, api)
	if len(card.Options) != 2 || card.Options[1].ID != decisionArtifactOptionProceed || card.Recommended != "" ||
		!strings.Contains(card.Context, "Anything else? (resposta em texto)") {
		t.Fatalf("text-only card = %+v", card)
	}
}

func TestArtifactCardTextIsPortugueseAndFits(t *testing.T) {
	artifact := application.ArtifactView{ID: "art1", Title: strings.Repeat("Relatório muito longo ", 20)}
	var pending []application.ArtifactQuestionView
	for i := 0; i < 40; i++ {
		pending = append(pending, application.ArtifactQuestionView{ID: fmt.Sprintf("Q%d", i), Prompt: strings.Repeat("Pergunta comprida ", 12), Type: "single",
			Options: []application.ArtifactQuestionOption{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}}, Recommended: []string{"a"}})
	}
	card := decisionArtifactCard(artifact, pending, "web")
	if n := len([]rune(card.Question)); n > 200 || !strings.HasSuffix(card.Question, ": 40 decisões esperando você") {
		t.Fatalf("question (%d runes) = %q", n, card.Question)
	}
	if n := len([]rune(card.Context)); n > 700 || !strings.Contains(card.Context, "… e mais") || !strings.HasSuffix(card.Context, "prós e contras de cada uma.") {
		t.Fatalf("context (%d runes) = %q", n, card.Context)
	}
	for _, english := range []string{"Approve", "artifact's", "open question", "Answer each", "Decide the"} {
		if strings.Contains(card.Question+card.Context+card.Authorizes+card.Options[0].Label+card.Options[1].Label+card.Options[1].Consequence, english) {
			t.Fatalf("card has English text %q: %+v", english, card)
		}
	}
}

func TestLegacyQuestionCardsAreMergedIntoOneCard(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	decisions := services.Collaboration.Decisions
	artifact := publishArtifact(t, api, project.ID, "Rollout plan", artifactPage(artifactQ1+","+artifactQ2))
	system := application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "artifact-question-monitor"}}
	pid := project.ID
	legacy := func(questionID string) string {
		t.Helper()
		created, err := decisions.Create(ctx, application.CreateDecisionCommand{
			Owner: application.DecisionOwner{Type: application.DecisionOwnerSession, ID: "sess-enf"}, ProjectID: &pid,
			Question: "Pergunta " + questionID, Context: "Pergunta " + questionID + " do Artifact «Rollout plan». Você também pode responder no próprio Artifact.",
			Kind: "choice", Options: []application.DecisionOptionInput{{ID: "a", Label: "A"}, {ID: "b", Label: "B"}},
			ArtifactID: artifact.ID, Urgency: "today", Effort: "medium", Source: decisionArtifactSource,
			DedupeKey: decisionArtifactKey(artifact.ID) + ":" + questionID, OriginRef: decisionArtifactKey(artifact.ID) + ":" + questionID + "#old", Authorization: system,
		})
		if err != nil {
			t.Fatal(err)
		}
		return created.Card.ID
	}
	checkMerged := func(ids ...string) {
		t.Helper()
		for _, id := range ids {
			got, err := decisions.Get(ctx, application.DecisionRef{ID: id})
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != "cancelled" || got.CancelReason != decisionArtifactMerged {
				t.Fatalf("legacy card = status %s reason %q", got.Status, got.CancelReason)
			}
		}
		card := openArtifactCard(t, api)
		if card.DedupeKey != decisionArtifactKey(artifact.ID) || card.Question != "«Rollout plan»: 2 decisões esperando você" {
			t.Fatalf("merged card = %+v", card)
		}
	}

	// At start-up.
	first, second := legacy("Q1"), legacy("Q2")
	api.mergeLegacyArtifactCards(ctx)
	checkMerged(first, second)
	merged := openArtifactCard(t, api)
	api.mergeLegacyArtifactCards(ctx)
	if again := openArtifactCard(t, api); again.ID != merged.ID {
		t.Fatalf("a second merge made another card: %+v", again)
	}

	// Before the desk shows one, when no merge ran.
	if err := decisions.CancelOpenByKey(ctx, merged.Owner, merged.DedupeKey, "test", system); err != nil {
		t.Fatal(err)
	}
	third := legacy("Q1")
	desk, err := decisions.Next(ctx, application.NextDecisionCommand{Authorization: artifactPerson})
	if err != nil {
		t.Fatal(err)
	}
	if desk.Card == nil || desk.Card.DedupeKey != decisionArtifactKey(artifact.ID) {
		t.Fatalf("desk = %+v, want the artifact's card", desk.Card)
	}
	checkMerged(third)
}

func TestAnsweredLegacyQuestionCardIsNotAskedAgain(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	decisions := services.Collaboration.Decisions
	artifact := publishArtifact(t, api, project.ID, "Go or not", artifactPage(artifactQ1))
	pid := project.ID
	system := application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "artifact-question-monitor"}}
	// Publishing makes the artifact's card in the background. Let that end and
	// drop its card first: it must not merge the legacy card made below, nor
	// ask the question next to it.
	current := waitForArtifactCard(t, api)
	if err := decisions.CancelOpenByKey(ctx, current.Owner, current.DedupeKey, "test", system); err != nil {
		t.Fatal(err)
	}
	created, err := decisions.Create(ctx, application.CreateDecisionCommand{
		Owner: application.DecisionOwner{Type: application.DecisionOwnerSession, ID: "sess-enf"}, ProjectID: &pid,
		Question: "Ship it today?", Context: "Pergunta Q1 do Artifact «Go or not». Você também pode responder no próprio Artifact.",
		Kind: "choice", Options: []application.DecisionOptionInput{{ID: "y", Label: "Yes"}, {ID: "n", Label: "No"}},
		ArtifactID: artifact.ID, Urgency: "today", Effort: "medium", Source: decisionArtifactSource,
		DedupeKey: decisionArtifactKey(artifact.ID) + ":Q1", Authorization: system,
	})
	if err != nil {
		t.Fatal(err)
	}
	// A text that names no option could not be the artifact's answer: the
	// question still waits there, but it is not asked again.
	if _, err := decisions.Answer(ctx, application.AnswerDecisionCommand{Ref: application.DecisionRef{ID: created.Card.ID}, Text: "ask me tomorrow", Authorization: artifactPerson}); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("an answered legacy question was asked again: %+v", open)
	}
}

func TestTurnEndQuestionCatchesOnlyQuestionsForThePerson(t *testing.T) {
	asks := []string{
		"Implementei a mudança e os testes passaram.\n\nPosso fazer o deploy agora?",
		"Done.\n\nShould I push this to main?",
		"Três caminhos possíveis, detalhados acima.\n\nQual você prefere: A, B ou C?",
		"Plano publicado.\n\n**Aprova o plano?**",
		"All set. Do you want me to open the PR?",
	}
	for _, message := range asks {
		if _, _, ok := turnEndQuestion(message); !ok {
			t.Errorf("missed the question in %q", message)
		}
	}
	quiet := []string{
		"Implementei a mudança. Os testes passaram e o commit está na main.",
		"Abri o card D-42 com a pergunta do deploy. Respondo assim que você decidir?",
		"Por que o teste falhava?\n\nO timeout era curto demais; corrigi.",
		"Veja o exemplo:\n\n```\nread -p \"Continue? (y/n)\"\n```",
		"Resumo final.\n\n> Posso fazer o deploy?",
		"O que acontece se o cache expirar? É o que o teste novo cobre?",
		"",
		"?",
	}
	for _, message := range quiet {
		if q, _, ok := turnEndQuestion(message); ok {
			t.Errorf("false positive %q in %q", q, message)
		}
	}
	question, paragraph, _ := turnEndQuestion("Feito.\n\nO deploy fica para depois. Posso fazer o deploy agora?")
	if question != "Posso fazer o deploy agora?" || !strings.HasPrefix(paragraph, "O deploy fica") {
		t.Fatalf("question=%q paragraph=%q", question, paragraph)
	}
}

func TestTurnQuestionBecomesACardUnlessTheSessionAskedThroughTheQueue(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	session, _ := api.db.GetSession(ctx, "sess-enf")
	started := time.Now().Add(-time.Minute)
	api.createTurnDecision(ctx, session, started, "Posso fazer o deploy agora?", "Testes verdes. Posso fazer o deploy agora?")
	open := sessionCards(t, api, "sess-enf", "queued", "on_desk")
	if len(open) != 1 || open[0].Source != decisionTurnSource || open[0].Kind != "open" || open[0].Question != "Posso fazer o deploy agora?" ||
		!strings.Contains(open[0].Context, "Testes verdes") || open[0].ProjectID == nil || *open[0].ProjectID != project.ID {
		t.Fatalf("turn card = %+v", open)
	}
	// A second question in another turn updates the same card.
	api.createTurnDecision(ctx, session, time.Now(), "E o rollback, faço também?", "E o rollback, faço também?")
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 1 {
		t.Fatalf("open turn cards = %d, want 1", len(open))
	}
	// The conversation goes on in the session: the card is cancelled.
	api.cancelTurnDecision(ctx, "sess-enf", "the conversation went on in the session")
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("turn card stayed open: %+v", open)
	}

	// The session opened its own card in this turn: the question at the end
	// only points at it.
	services, _ := api.platformApplicationServices()
	if _, err := services.Collaboration.Decisions.Create(ctx, application.CreateDecisionCommand{
		Owner: application.DecisionOwner{Type: application.DecisionOwnerSession, ID: "sess-enf"}, Question: "Deploy now?",
		Context: "All tests are green and the change is on main; the deploy restarts production.", Kind: "yes_no", Urgency: "today", Effort: "quick",
		Authorization: application.ActionAuthorization{Actor: application.Actor{Type: "session", ID: "sess-enf"}},
	}); err != nil {
		t.Fatal(err)
	}
	api.createTurnDecision(ctx, session, time.Now().Add(-time.Minute), "Posso fazer o deploy?", "Posso fazer o deploy?")
	for _, card := range sessionCards(t, api, "sess-enf", "queued", "on_desk") {
		if card.Source == decisionTurnSource {
			t.Fatalf("a turn card was made although the session asked through the queue: %+v", card)
		}
	}
}

func TestDecisionTurnModeDefaultsToObserve(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	if mode := api.decisionTurnMode(ctx, project.ID); mode != "observe" {
		t.Fatalf("default mode = %q", mode)
	}
	if err := api.db.SetSetting(ctx, decisionTurnSetting, "enforce"); err != nil {
		t.Fatal(err)
	}
	if mode := api.decisionTurnMode(ctx, project.ID); mode != "enforce" {
		t.Fatalf("global mode = %q", mode)
	}
	if err := api.db.SetSetting(ctx, decisionTurnSetting+":"+strconv.FormatInt(project.ID, 10), "off"); err != nil {
		t.Fatal(err)
	}
	if mode := api.decisionTurnMode(ctx, project.ID); mode != "off" {
		t.Fatalf("project mode = %q", mode)
	}
	if grace := api.decisionPromptGrace(ctx); grace != 60*time.Second {
		t.Fatalf("default grace = %v", grace)
	}
	if err := api.db.SetSetting(ctx, decisionPromptGraceSetting, "5"); err != nil {
		t.Fatal(err)
	}
	if grace := api.decisionPromptGrace(ctx); grace != 5*time.Second {
		t.Fatalf("grace = %v", grace)
	}
}
