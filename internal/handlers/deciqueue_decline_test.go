package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"openpoet/internal/application"
	"openpoet/internal/deciqueue"
	"openpoet/internal/deciqueue/deciqueuetest"
)

// "Excluir card" from the app: the client advertises decline, closes the card
// as declined (not cancelled) and sends card_gone; free text is the default
// of yes/no cards and arrives as text; a strict choice says so and refuses it.
func TestDeciQueueDeclineAndCustomAnswer(t *testing.T) {
	_, router := deciqueueTestRouter(t)
	person := application.Actor{Type: "user", ID: platformUIActorID}
	session := application.Actor{Type: "session", ID: "sess-x"}
	relay := deciqueuetest.NewRelay(t)
	app := deciqueuetest.NewApp(t, relay)
	if created, _ := artifactRequest(t, router, http.MethodPost, "/api/deciqueue/connections", map[string]any{"link": app.Link()}, &person); created.Code != http.StatusCreated {
		t.Fatalf("connect = %d %s", created.Code, created.Body.String())
	}
	var hello deciqueue.Hello
	_ = json.Unmarshal(app.WaitFor(deciqueue.TypeHello, nil), &hello)
	if !strings.Contains(","+strings.Join(hello.Actions, ",")+",", ",decline,") {
		t.Fatalf("hello does not offer decline: %v", hello.Actions)
	}

	create := func(body map[string]any, who *application.Actor) string {
		t.Helper()
		made, out := artifactRequest(t, router, http.MethodPost, "/api/decisions", body, who)
		if made.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", made.Code, made.Body.String())
		}
		return out["card"].(map[string]any)["id"].(string)
	}
	waitCard := func(id string) deciqueue.Card {
		return cardOf(t, app.WaitFor(deciqueue.TypeCard, func(b json.RawMessage) bool { return cardOf(t, b).ID == id }))
	}

	// A session's yes/no card takes free text by default; the text is text.
	yn := create(map[string]any{"question": "Ship it?", "context": "The build is green and the release notes are written.",
		"kind": "yes_no", "urgency": "whenever", "effort": "quick"}, &session)
	ynCard := waitCard(yn)
	if !ynCard.CustomAnswer {
		t.Fatalf("yes/no card without custom_answer: %+v", ynCard)
	}
	got := app.Result(app.Act(deciqueue.Action{CardID: yn, Action: "answer", Version: deciqueuetest.Int64(ynCard.Version), Text: deciqueuetest.Str("Only after Friday")}))
	if !got.OK || got.Card.Answers[0].OptionID != "" || got.Card.Answers[0].Text != "Only after Friday" {
		t.Fatalf("text answer on yes/no = %+v %+v", got, got.Error)
	}

	// A strict choice says so and refuses text.
	strict := create(map[string]any{"question": "Which region?", "context": "Only two regions have the GPU quota approved for us.",
		"kind": "choice", "options": []map[string]string{{"label": "us-east"}, {"label": "eu-west"}},
		"urgency": "week", "effort": "quick", "allow_custom_answer": false}, &person)
	strictCard := waitCard(strict)
	if strictCard.CustomAnswer {
		t.Fatalf("strict card offers custom answer: %+v", strictCard)
	}
	refused := app.Result(app.Act(deciqueue.Action{CardID: strict, Action: "answer", Version: deciqueuetest.Int64(strictCard.Version), Text: deciqueuetest.Str("Neither")}))
	if refused.OK || refused.Error.Code != "invalid_value" {
		t.Fatalf("text on a strict choice = %+v", refused)
	}

	// Decline: declined (not cancelled), then card_gone with that reason.
	victim := create(map[string]any{"question": "Merge the old branch?", "context": "A branch from last year that nobody remembers is still open here.",
		"kind": "yes_no", "urgency": "week", "effort": "quick"}, &session)
	victimCard := waitCard(victim)
	declined := app.Result(app.Act(deciqueue.Action{OpID: "op-decline", CardID: victim, Action: "decline", Version: deciqueuetest.Int64(victimCard.Version)}))
	if !declined.OK || declined.Card == nil || declined.Card.Status != "declined" || len(declined.Card.Answers) != 0 {
		t.Fatalf("decline = %+v %+v", declined, declined.Error)
	}
	var gone deciqueue.CardGone
	_ = json.Unmarshal(app.WaitFor(deciqueue.TypeCardGone, func(b json.RawMessage) bool {
		var g deciqueue.CardGone
		_ = json.Unmarshal(b, &g)
		return g.ID == victim
	}), &gone)
	if !strings.HasPrefix(gone.Reason, "declined") || !strings.Contains(gone.Reason, "excluído pelo usuário no app") {
		t.Fatalf("card_gone reason = %q", gone.Reason)
	}
	// Once declined, nothing more: a second decline is not actionable.
	again := app.Result(app.Act(deciqueue.Action{CardID: victim, Action: "decline"}))
	if again.OK || again.Error.Code != "not_actionable" {
		t.Fatalf("second decline = %+v", again)
	}
	// The session cannot ask the same question again under the same key.
	if made, _ := artifactRequest(t, router, http.MethodPost, "/api/decisions", map[string]any{"question": "Merge the old branch?",
		"context": "A branch from last year that nobody remembers is still open here.", "kind": "yes_no", "urgency": "week",
		"effort": "quick", "dedupe_key": "x"}, &session); made.Code != http.StatusCreated {
		t.Fatalf("a fresh key = %d", made.Code)
	}
}

// The web's "Excluir card": only the person, any owner, and it is declined.
func TestDeclineDecisionHTTP(t *testing.T) {
	_, router := deciqueueTestRouter(t)
	person := application.Actor{Type: "user", ID: platformUIActorID}
	session := application.Actor{Type: "session", ID: "sess-y"}
	_, out := artifactRequest(t, router, http.MethodPost, "/api/decisions", map[string]any{"question": "Rename it?",
		"context": "The old name clashes with another product in the store.", "kind": "yes_no", "urgency": "week", "effort": "quick"}, &session)
	card := out["card"].(map[string]any)
	id := card["id"].(string)
	if card["allow_custom_answer"] != true {
		t.Fatalf("allow_custom_answer default = %v", card["allow_custom_answer"])
	}
	if denied, _ := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+id+"/decline", map[string]any{}, &session); denied.Code != http.StatusForbidden {
		t.Fatalf("the owner session declined its own card: %d", denied.Code)
	}
	if stale, _ := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+id+"/decline", map[string]any{"version": 99}, &person); stale.Code != http.StatusConflict {
		t.Fatalf("stale decline = %d", stale.Code)
	}
	ok, body := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+id+"/decline", map[string]any{"version": card["version"]}, &person)
	if ok.Code != http.StatusOK || body["status"] != "declined" || body["cancel_reason"] != "excluído pelo usuário na web" {
		t.Fatalf("decline = %d %s", ok.Code, ok.Body.String())
	}
}

// What the owning session reads: the person deleted the card and chose not
// to answer. Not an answer, not a cancellation, and not to be asked again.
func TestDecisionDeclinedMessage(t *testing.T) {
	card := application.DecisionCardView{Ref: "D-7", Question: "Merge the\nold branch?"}
	text := decisionDeclinedMessage(card)
	for _, want := range []string{
		"[OpenPoet decision D-7 declined]", "Card excluído pelo usuário: ele optou por não responder.",
		`"Merge the old branch?"`, "NOT an answer", "authorizes nothing", "not a cancellation", "do not ask the same question again",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("message lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "answered]") || strings.Contains(text, "option") && !strings.Contains(text, "Do not take any option as chosen") {
		t.Fatalf("message reads like an answer: %s", text)
	}
	prompt := decisionDeclinedPromptText(card)
	if !strings.Contains(prompt, "NOT my answer") || !strings.Contains(prompt, "Card excluído pelo usuário") {
		t.Fatalf("prompt text = %s", prompt)
	}
}

// The owning session is told through the same path as answers; a card made
// from its pending question answers that question with the same words.
func TestDecisionDeclineIsDeliveredToTheOwningSession(t *testing.T) {
	input, answerer := &recordingDecisionInput{}, &recordingDecisionAnswerer{}
	effects := &decisionEffects{sessions: input, questions: answerer}
	card := application.DecisionCardView{Ref: "D-12", Question: "Drop it?", Status: "declined",
		Owner: application.DecisionOwner{Type: "session", ID: "sess-a"}}
	effects.deliverDeclined(context.Background(), application.DecisionChange{Event: application.DecisionEventDeclined, Card: card})
	if len(input.commands) != 1 || input.commands[0].SessionID != "sess-a" || !input.commands[0].RejectIfAwaitingInput ||
		!strings.HasPrefix(input.commands[0].Text, "[OpenPoet decision D-12 declined] Card excluído pelo usuário: ele optou por não responder.") {
		t.Fatalf("input = %+v", input.commands)
	}
	prompt := card
	prompt.Source, prompt.DedupeKey = decisionPromptSource, "prompt:q-3"
	effects.deliverDeclined(context.Background(), application.DecisionChange{Event: application.DecisionEventDeclined, Card: prompt})
	if len(answerer.commands) != 1 || answerer.commands[0].QuestionID != "q-3" || answerer.commands[0].Answer.Option != 0 ||
		!strings.Contains(answerer.commands[0].Answer.Text, "NOT my answer") || len(input.commands) != 1 {
		t.Fatalf("prompt = %+v, input = %d", answerer.commands, len(input.commands))
	}
}

// A declined artifact question is not asked again by the monitor.
func TestDeclinedArtifactQuestionIsNotAskedAgain(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	artifact := publishStaleArtifact(t, api, project.ID, staleQuestionsPage)
	api.syncArtifactDecision(ctx, artifact)
	open := sessionCards(t, api, "sess-enf", "queued", "on_desk")
	if len(open) != 1 {
		t.Fatalf("open = %+v", open)
	}
	services, _ := api.platformApplicationServices()
	if _, err := services.Collaboration.Decisions.Decline(ctx, application.DeclineDecisionCommand{Ref: application.DecisionRef{ID: open[0].ID}, Channel: "app", Authorization: stalePerson}); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, artifact)
	api.syncArtifactDecision(ctx, artifact)
	// One card per artifact: the declined card does not come back, and no
	// other card asks its questions.
	if after := sessionCards(t, api, "sess-enf", "queued", "on_desk"); len(after) != 0 {
		t.Fatalf("the declined artifact card came back: %+v", after)
	}
}
