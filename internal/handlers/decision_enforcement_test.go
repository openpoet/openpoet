package handlers

import (
	"context"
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

func TestPromptCardGateWaitsTheGracePeriodForRoutinePrompts(t *testing.T) {
	grace := 60 * time.Second
	start := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	gate := newPromptCardGate()

	ask := &sessionprompt.Question{ID: "h_ask", Kind: sessionprompt.KindAskUserQuestion}
	if !gate.changed("s1", ask, start, grace) {
		t.Fatal("the agent's own question must become a card at once")
	}
	if gate.waiting("s1", ask, start.Add(2*time.Minute), grace) {
		t.Fatal("a question already sent must not be sent again")
	}

	trust := &sessionprompt.Question{ID: "t_trust", Kind: sessionprompt.KindWorkspaceTrust}
	if gate.changed("s1", trust, start, grace) {
		t.Fatal("a routine prompt must not become a card when it appears")
	}
	if gate.waiting("s1", trust, start.Add(59*time.Second), grace) {
		t.Fatal("a routine prompt must wait the whole grace period")
	}
	// The operator answers within the grace period: the question goes away.
	if gate.changed("s1", nil, start.Add(5*time.Second), grace) {
		t.Fatal("no question, no card")
	}
	if gate.waiting("s1", nil, start.Add(2*time.Minute), grace) {
		t.Fatal("an answered prompt must never become a card")
	}

	perm := &sessionprompt.Question{ID: "h_perm", Kind: sessionprompt.KindToolPermission}
	gate.changed("s1", perm, start, grace)
	if !gate.waiting("s1", perm, start.Add(60*time.Second), grace) {
		t.Fatal("a routine prompt nobody answered must become a card after the grace period")
	}
	if gate.waiting("s1", perm, start.Add(61*time.Second), grace) {
		t.Fatal("once only")
	}
	gate.forget("s1")
	if gate.waiting("s1", perm, start.Add(10*time.Minute), grace) {
		t.Fatal("a forgotten session has no start time: nothing is due")
	}
	if !newPromptCardGate().changed("s2", perm, start, 0) {
		t.Fatal("a grace period of 0 sends routine prompts at once")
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

func TestRoutinePromptBecomesACardOnlyWhenAskedTo(t *testing.T) {
	api, _ := decisionEnforcementFixture(t)
	ctx := context.Background()
	trust := &sessionprompt.Question{ID: "t_trust", Source: sessionprompt.SourceTerminal, Kind: sessionprompt.KindWorkspaceTrust,
		Text: "Is this a project you trust?", Options: []sessionprompt.Option{{Index: 1, Label: "No, exit"}, {Index: 2, Label: "Yes"}}}
	api.syncDecisionPromptState(ctx, "sess-enf", trust, true, false)
	if cards := sessionCards(t, api, "sess-enf"); len(cards) != 0 {
		t.Fatalf("a routine prompt in its grace period made %d card(s)", len(cards))
	}
	// The operator escalates it: a card now, with the urgency it chose.
	card, err := decisionPromptEscalator{api: api}.EscalateQuestion(ctx, "sess-enf", trust, "now")
	if err != nil || card == nil {
		t.Fatalf("escalate = %v, %v", card, err)
	}
	if card.Urgency != "now" || card.Source != decisionPromptSource || !api.decisionPromptEscalated("t_trust") {
		t.Fatalf("escalated card = %+v", card)
	}
	// The question went away (answered): its card is cancelled.
	api.syncDecisionPromptState(ctx, "sess-enf", nil, true, false)
	if open := sessionCards(t, api, "sess-enf"); len(open) != 0 {
		t.Fatalf("the card of an answered prompt stayed open: %+v", open)
	}
}

func TestArtifactQuestionsBecomeOneCardUntilAnswered(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	artifacts := services.Collaboration.Artifacts
	sessionActor := application.ActionAuthorization{Actor: application.Actor{Type: "session", ID: "sess-enf"}}
	page := `<!doctype html><html><body><h1>Plan</h1>
<script type="application/json" id="openpoet-questions">{"questions":[
 {"id":"Q1","prompt":"Ship it today?","type":"single","options":[{"id":"y","label":"Yes"},{"id":"n","label":"No"}]},
 {"id":"Q2","prompt":"Which region?","type":"single","options":[{"id":"us","label":"US"},{"id":"eu","label":"EU"}]},
 {"id":"NOTES","prompt":"Anything else?","type":"text"}]}</script></body></html>`
	pid := project.ID
	published, err := artifacts.Create(ctx, application.CreateArtifactCommand{Title: "Rollout plan", Content: page, ProjectID: &pid, SessionID: "sess-enf", Authorization: sessionActor})
	if err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	open := sessionCards(t, api, "sess-enf", "queued", "on_desk")
	if len(open) != 1 {
		t.Fatalf("open cards = %d, want 1", len(open))
	}
	card := open[0]
	if card.ArtifactID != published.Artifact.ID || card.Source != decisionArtifactSource || card.Kind != "choice" || len(card.Options) != 2 ||
		!strings.Contains(card.Context, "Ship it today?") || strings.Contains(card.Context, "Anything else?") {
		t.Fatalf("artifact card = %+v", card)
	}
	// Publishing again does not make a second card.
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 1 {
		t.Fatalf("open cards after a second sync = %d", len(open))
	}

	person := application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "local-ui"}}
	if _, err := artifacts.AnswerQuestions(ctx, application.AnswerArtifactQuestionsCommand{ArtifactID: published.Artifact.ID,
		Answers: []application.ArtifactAnswerInput{{Question: "Q1", Options: []string{"y"}}}, Authorization: person}); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 1 {
		t.Fatalf("one question still waits: open cards = %d", len(open))
	}
	if _, err := artifacts.AnswerQuestions(ctx, application.AnswerArtifactQuestionsCommand{ArtifactID: published.Artifact.ID,
		Answers: []application.ArtifactAnswerInput{{Question: "Q2", Options: []string{"eu"}}}, Authorization: person}); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("every choice is answered (the free-text one does not count) but %d card(s) stayed open", len(open))
	}
	if cancelled := sessionCards(t, api, "sess-enf", "cancelled"); len(cancelled) != 1 || cancelled[0].CancelReason == "" {
		t.Fatalf("cancelled = %+v", cancelled)
	}

	// The agent resolves the answers it acted on: the questions do not wait
	// again, and no new card is made.
	answers, err := artifacts.ListAnnotations(ctx, published.Artifact.ID, "open")
	if err != nil {
		t.Fatal(err)
	}
	for _, answer := range answers {
		if _, err := artifacts.ResolveAnnotation(ctx, application.ResolveArtifactAnnotationCommand{ArtifactID: published.Artifact.ID, AnnotationID: answer.ID,
			ResolutionNote: "done", Authorization: sessionActor}); err != nil {
			t.Fatal(err)
		}
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("resolving the answers asked the artifact's questions again: %+v", open)
	}

	// An artifact published outside a session has no owner for a card.
	orphan, err := artifacts.Create(ctx, application.CreateArtifactCommand{Title: "Chat page", Content: page, ProjectID: &pid,
		Authorization: application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "local-ui"}}})
	if err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, orphan.Artifact)
	if all := sessionCards(t, api, ""); len(all) != 0 {
		t.Fatalf("an artifact without a session made a card: %+v", all)
	}
}

func TestArtifactCardIsNotAskedAgainForTheSameQuestions(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	page := `<html><body><script type="application/json" id="openpoet-questions">{"questions":[{"id":"Q1","prompt":"Go?","type":"single","options":[{"id":"y","label":"Yes"},{"id":"n","label":"No"}]}]}</script></body></html>`
	pid := project.ID
	published, err := services.Collaboration.Artifacts.Create(ctx, application.CreateArtifactCommand{Title: "Go or not", Content: page, ProjectID: &pid, SessionID: "sess-enf",
		Authorization: application.ActionAuthorization{Actor: application.Actor{Type: "session", ID: "sess-enf"}}})
	if err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	card := sessionCards(t, api, "sess-enf", "queued", "on_desk")[0]
	if _, err := services.Collaboration.Decisions.Answer(ctx, application.AnswerDecisionCommand{Ref: application.DecisionRef{ID: card.ID}, OptionID: "approve",
		Authorization: application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "local-ui"}}}); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("the approved card was asked again: %+v", open)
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
