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

func TestArtifactQuestionsBecomeOneCardPerQuestionUntilAnswered(t *testing.T) {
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
	if len(open) != 2 {
		t.Fatalf("open cards = %d, want one per choice", len(open))
	}
	for _, card := range open {
		if card.ArtifactID != published.Artifact.ID || card.Source != decisionArtifactSource || card.Kind != "choice" || len(card.Options) != 2 ||
			!strings.Contains(card.Context, "do Artifact «Rollout plan»") || card.Authorizes != decisionArtifactAuthorizes {
			t.Fatalf("artifact card = %+v", card)
		}
	}
	// Publishing again does not make more cards.
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 2 {
		t.Fatalf("open cards after a second sync = %d", len(open))
	}

	person := application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "local-ui"}}
	if _, err := artifacts.AnswerQuestions(ctx, application.AnswerArtifactQuestionsCommand{ArtifactID: published.Artifact.ID,
		Answers: []application.ArtifactAnswerInput{{Question: "Q1", Options: []string{"y"}}}, Authorization: person}); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	open = sessionCards(t, api, "sess-enf", "queued", "on_desk")
	if len(open) != 1 || open[0].DedupeKey != decisionArtifactKey(published.Artifact.ID, "Q2") {
		t.Fatalf("after answering Q1 in the artifact, open cards = %+v", open)
	}
	cancelled := sessionCards(t, api, "sess-enf", "cancelled")
	if len(cancelled) != 1 || cancelled[0].DedupeKey != decisionArtifactKey(published.Artifact.ID, "Q1") {
		t.Fatalf("cancelled = %+v", cancelled)
	}
	if _, err := artifacts.AnswerQuestions(ctx, application.AnswerArtifactQuestionsCommand{ArtifactID: published.Artifact.ID,
		Answers: []application.ArtifactAnswerInput{{Question: "Q2", Options: []string{"eu"}}}, Authorization: person}); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("every choice is answered (the free-text one does not count) but %d card(s) stayed open", len(open))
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

func TestArtifactQuestionCardsTakeTheQuestionsOwnAnswers(t *testing.T) {
	artifact := application.ArtifactView{ID: "art1", Title: "Pricing plan"}
	single := application.ArtifactQuestionView{ID: "T-A", Prompt: "Which plan ships first?", Type: "single",
		Options: []application.ArtifactQuestionOption{{ID: "Basic", Label: "Basic"}, {ID: "pro.v2", Label: "Pro"}, {ID: "team", Label: "Team"}}}
	card := decisionArtifactCard(artifact, single, "web")
	if card.Kind != "choice" || card.Question != "Which plan ships first?" || card.Front != "web" || card.ArtifactID != "art1" ||
		card.Source != decisionArtifactSource || card.Authorizes != decisionArtifactAuthorizes || card.Recommended != "" {
		t.Fatalf("single card = %+v", card)
	}
	// "pro.v2" is no card option id, so every option goes by its position.
	if len(card.Options) != 3 || card.Options[0].ID != "1" || card.Options[1].Label != "Pro" || card.Options[2].ID != "3" {
		t.Fatalf("single options = %+v", card.Options)
	}
	if card.Context != "Pergunta T-A do Artifact «Pricing plan». Você também pode responder no próprio Artifact." {
		t.Fatalf("single context = %q", card.Context)
	}
	own := single
	own.Options = []application.ArtifactQuestionOption{{ID: "Basic", Label: "Basic"}, {ID: "team", Label: "Team"}}
	if ids := decisionArtifactOptionIDs(own.Options); ids[0] != "basic" || ids[1] != "team" {
		t.Fatalf("own option ids = %v", ids)
	}

	multi := application.ArtifactQuestionView{ID: "T-B", Prompt: "Which triggers?", Type: "multi",
		Options: []application.ArtifactQuestionOption{{ID: "form", Label: "Form"}, {ID: "chat", Label: "Chat"}}}
	card = decisionArtifactCard(artifact, multi, "")
	if card.Kind != "choice" || len(card.Options) != 2 || card.Options[0].ID != "form" || !strings.Contains(card.Context, "mais de uma opção") {
		t.Fatalf("multi card = %+v", card)
	}

	text := application.ArtifactQuestionView{ID: "T-C", Prompt: "Anything else?", Type: "text"}
	card = decisionArtifactCard(artifact, text, "")
	if card.Kind != "open" || len(card.Options) != 0 || !strings.HasPrefix(card.Context, "Pergunta T-C do Artifact") {
		t.Fatalf("text card = %+v", card)
	}

	// More than five options do not fit a choice card: an open card lists them.
	many := application.ArtifactQuestionView{ID: "T-D", Prompt: "Which city?", Type: "single"}
	for _, name := range []string{"Lisboa", "Porto", "Braga", "Faro", "Évora", "Coimbra"} {
		many.Options = append(many.Options, application.ArtifactQuestionOption{ID: strings.ToLower(name), Label: name})
	}
	card = decisionArtifactCard(artifact, many, "")
	if card.Kind != "open" || len(card.Options) != 0 || !strings.Contains(card.Context, "\n6. Coimbra") {
		t.Fatalf("many-options card = %+v", card)
	}
	if got := decisionArtifactOptionsFromText(many, " 2 "); len(got) != 1 || got[0].ID != "porto" {
		t.Fatalf("text 2 = %+v", got)
	}
	if got := decisionArtifactOptionsFromText(many, "faro"); len(got) != 1 || got[0].ID != "faro" {
		t.Fatalf("text faro = %+v", got)
	}
	if got := decisionArtifactOptionsFromText(many, "maybe later"); got != nil {
		t.Fatalf("free text matched %+v", got)
	}

	// Every generated word for the person is Portuguese: no old English text.
	for _, q := range []application.ArtifactQuestionView{single, multi, text, many} {
		card := decisionArtifactCard(artifact, q, "")
		for _, english := range []string{"Approve", "artifact's", "open question", "Answer each"} {
			if strings.Contains(card.Context+card.Authorizes, english) {
				t.Fatalf("card of %s has English text %q: %+v", q.ID, english, card)
			}
		}
	}
}

func TestAnsweringAnArtifactQuestionCardAnswersTheQuestion(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	artifacts, decisions := services.Collaboration.Artifacts, services.Collaboration.Decisions
	page := `<html><body><script type="application/json" id="openpoet-questions">{"questions":[
 {"id":"T-A","prompt":"Ship it today?","type":"single","options":[{"id":"y","label":"Yes"},{"id":"n","label":"No"}]},
 {"id":"T-B","prompt":"Which region?","type":"single","options":[{"id":"us","label":"US"},{"id":"eu","label":"EU"}]}]}</script></body></html>`
	pid := project.ID
	published, err := artifacts.Create(ctx, application.CreateArtifactCommand{Title: "Go or not", Content: page, ProjectID: &pid, SessionID: "sess-enf",
		Authorization: application.ActionAuthorization{Actor: application.Actor{Type: "session", ID: "sess-enf"}}})
	if err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	var cardA, cardB application.DecisionCardView
	for _, card := range sessionCards(t, api, "sess-enf", "queued", "on_desk") {
		switch card.DedupeKey {
		case decisionArtifactKey(published.Artifact.ID, "T-A"):
			cardA = card
		case decisionArtifactKey(published.Artifact.ID, "T-B"):
			cardB = card
		}
	}
	if cardA.ID == "" || cardB.ID == "" {
		t.Fatal("each question did not get its card")
	}

	// Answered in the queue (web or the DeciQueue app, both through the
	// decision service): the option becomes the artifact's answer.
	person := application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "local-ui"}}
	if _, err := decisions.Answer(ctx, application.AnswerDecisionCommand{Ref: application.DecisionRef{ID: cardA.ID}, OptionID: "n", Text: "next week", Authorization: person}); err != nil {
		t.Fatal(err)
	}
	annotations, err := artifacts.ListAnnotations(ctx, published.Artifact.ID, "open")
	if err != nil {
		t.Fatal(err)
	}
	if len(annotations) != 1 || annotations[0].Kind != "answer" || annotations[0].QuestionID != "T-A" || annotations[0].Body != "next week" ||
		annotations[0].Answer == nil || len(annotations[0].Answer.Options) != 1 || annotations[0].Answer.Options[0].ID != "n" {
		t.Fatalf("artifact answers = %+v", annotations)
	}
	pending, err := artifacts.PendingDecisionQuestions(ctx, published.Artifact.ID)
	if err != nil || len(pending) != 1 || pending[0].ID != "T-B" {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 1 || open[0].ID != cardB.ID {
		t.Fatalf("open cards = %+v", open)
	}

	// The session's message names the question and the option.
	input := &recordingDecisionInput{}
	effects := &decisionEffects{sessions: input, artifacts: artifacts}
	answered, err := decisions.Answer(ctx, application.AnswerDecisionCommand{Ref: application.DecisionRef{ID: cardB.ID}, OptionID: "eu", Authorization: person})
	if err != nil {
		t.Fatal(err)
	}
	change := application.DecisionChange{Event: application.DecisionEventAnswered, Card: *answered, Answer: &answered.Answers[0], Authorization: person}
	note := effects.recordArtifactAnswer(ctx, change)
	effects.deliverWithNote(ctx, change, note)
	if len(input.commands) != 1 {
		t.Fatalf("input = %+v", input.commands)
	}
	for _, want := range []string{"answered]", `option eu "EU"`, `question T-B ("Which region?") of artifact ` + published.Artifact.ID, "recorded in the artifact"} {
		if !strings.Contains(input.commands[0].Text, want) {
			t.Errorf("message lacks %q: %s", want, input.commands[0].Text)
		}
	}
	if pending, _ := artifacts.PendingDecisionQuestions(ctx, published.Artifact.ID); len(pending) != 0 {
		t.Fatalf("pending after both cards = %+v", pending)
	}
}

func TestArtifactCardIsNotAskedAgainForTheSameQuestion(t *testing.T) {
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
	// A text that names no option cannot be the artifact's answer: the
	// question still waits there, but the card is not asked again.
	if _, err := services.Collaboration.Decisions.Answer(ctx, application.AnswerDecisionCommand{Ref: application.DecisionRef{ID: card.ID}, Text: "ask me tomorrow",
		Authorization: application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "local-ui"}}}); err != nil {
		t.Fatal(err)
	}
	if pending, _ := services.Collaboration.Artifacts.PendingDecisionQuestions(ctx, published.Artifact.ID); len(pending) != 1 {
		t.Fatalf("pending = %+v", pending)
	}
	api.syncArtifactDecision(ctx, published.Artifact)
	if open := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(open) != 0 {
		t.Fatalf("the answered card was asked again: %+v", open)
	}
}

func TestLegacyArtifactCardIsReplacedByQuestionCards(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	decisions := services.Collaboration.Decisions
	page := `<html><body><script type="application/json" id="openpoet-questions">{"questions":[
 {"id":"Q1","prompt":"Go?","type":"single","options":[{"id":"y","label":"Yes"},{"id":"n","label":"No"}]},
 {"id":"Q2","prompt":"Where?","type":"single","options":[{"id":"us","label":"US"},{"id":"eu","label":"EU"}]}]}</script></body></html>`
	pid := project.ID
	published, err := services.Collaboration.Artifacts.Create(ctx, application.CreateArtifactCommand{Title: "Go or not", Content: page, ProjectID: &pid, SessionID: "sess-enf",
		Authorization: application.ActionAuthorization{Actor: application.Actor{Type: "session", ID: "sess-enf"}}})
	if err != nil {
		t.Fatal(err)
	}
	system := application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "artifact-question-monitor"}}
	legacy := func() string {
		t.Helper()
		created, err := decisions.Create(ctx, application.CreateDecisionCommand{
			Owner: application.DecisionOwner{Type: application.DecisionOwnerSession, ID: "sess-enf"}, ProjectID: &pid,
			Question: "Decide the 2 open question(s) of the artifact", Context: "The artifact asks you to decide two things; answer them in the artifact.",
			Kind: "choice", Options: []application.DecisionOptionInput{{ID: "approve", Label: "Approve as it is"}, {ID: "answered", Label: "I answered in the artifact"}},
			ArtifactID: published.Artifact.ID, Urgency: "today", Effort: "medium", Source: decisionArtifactSource,
			DedupeKey: decisionArtifactPrefix + published.Artifact.ID, OriginRef: decisionArtifactPrefix + published.Artifact.ID + "#old", Authorization: system,
		})
		if err != nil {
			t.Fatal(err)
		}
		return created.Card.ID
	}
	checkReplaced := func(id string) {
		t.Helper()
		got, err := decisions.Get(ctx, application.DecisionRef{ID: id})
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != "cancelled" || got.CancelReason != decisionArtifactLegacyReplaced {
			t.Fatalf("legacy card = status %s reason %q", got.Status, got.CancelReason)
		}
		open := sessionCards(t, api, "sess-enf", "queued", "on_desk")
		if len(open) != 2 {
			t.Fatalf("open cards = %+v", open)
		}
		for _, card := range open {
			if decisionArtifactQuestionID(card) == "" {
				t.Fatalf("a legacy card stayed open: %+v", card)
			}
		}
	}

	// On the next sync.
	first := legacy()
	api.syncArtifactDecision(ctx, published.Artifact)
	checkReplaced(first)

	// Before the desk shows it, when no sync ran.
	for _, card := range sessionCards(t, api, "sess-enf", "queued", "on_desk") {
		if err := decisions.CancelOpenByKey(ctx, card.Owner, card.DedupeKey, "test", system); err != nil {
			t.Fatal(err)
		}
	}
	second := legacy()
	desk, err := decisions.Next(ctx, application.NextDecisionCommand{Authorization: application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "local-ui"}}})
	if err != nil {
		t.Fatal(err)
	}
	if desk.Card == nil || decisionArtifactQuestionID(*desk.Card) == "" {
		t.Fatalf("desk = %+v, want a question card", desk.Card)
	}
	checkReplaced(second)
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
