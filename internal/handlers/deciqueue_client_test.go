package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/application"
	"openpoet/internal/deciqueue"
	"openpoet/internal/deciqueue/deciqueuetest"
)

func deciqueueTestRouter(t *testing.T) (*API, http.Handler) {
	t.Helper()
	api, services := platformCompositionFixture(t)
	if err := api.ConfigurePlatformServices(services); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Route("/api", func(r chi.Router) {
		r.Post("/decisions", api.CreateDecision)
		r.Post("/decisions/{ref}/cancel", api.CancelDecision)
		r.Post("/decisions/{ref}/decline", api.DeclineDecision)
		r.Get("/deciqueue/connections", api.ListDeciQueueConnections)
		r.Post("/deciqueue/connections", api.ConnectDeciQueue)
		r.Delete("/deciqueue/connections/{id}", api.DisconnectDeciQueue)
		r.Post("/artifacts", api.CreateArtifact)
	})
	router.Get(deciqueueOncePath+"{ticket}", api.OpenDeciQueueOnce)
	t.Cleanup(func() {
		state := api.deciqueue()
		state.mu.Lock()
		for _, loop := range state.loops {
			loop.cancel()
		}
		state.mu.Unlock()
	})
	return api, router
}

func cardOf(t *testing.T, raw json.RawMessage) deciqueue.Card {
	t.Helper()
	var card deciqueue.Card
	if err := json.Unmarshal(raw, &card); err != nil {
		t.Fatal(err)
	}
	return card
}

func TestDeciQueueClientEndToEnd(t *testing.T) {
	t.Setenv(application.PublicBaseURLEnv, "https://openpoet.example.com")
	_, router := deciqueueTestRouter(t)
	person := application.Actor{Type: "user", ID: platformUIActorID}
	session := application.Actor{Type: "session", ID: "sess-x"}
	relay := deciqueuetest.NewRelay(t)
	app := deciqueuetest.NewApp(t, relay)

	if denied, _ := artifactRequest(t, router, http.MethodPost, "/api/deciqueue/connections", map[string]any{"link": app.Link()}, &session); denied.Code != http.StatusForbidden {
		t.Fatalf("a session connected the app: %d", denied.Code)
	}
	if bad, _ := artifactRequest(t, router, http.MethodPost, "/api/deciqueue/connections", map[string]any{"link": "https://example.com/x"}, &person); bad.Code != http.StatusBadRequest {
		t.Fatalf("a bad link = %d", bad.Code)
	}
	created, conn := artifactRequest(t, router, http.MethodPost, "/api/deciqueue/connections", map[string]any{"link": app.Link()}, &person)
	if created.Code != http.StatusCreated {
		t.Fatalf("connect = %d %s", created.Code, created.Body.String())
	}
	if again, _ := artifactRequest(t, router, http.MethodPost, "/api/deciqueue/connections", map[string]any{"link": app.Link()}, &person); again.Code != http.StatusConflict {
		t.Fatalf("a used link connected again: %d", again.Code)
	}

	var hello deciqueue.Hello
	_ = json.Unmarshal(app.WaitFor(deciqueue.TypeHello, nil), &hello)
	if hello.Name != "OpenPoet" || hello.Contract != 1 {
		t.Fatalf("hello = %+v", hello)
	}

	// A card created in OpenPoet reaches the app, with its options and recommendation.
	made, body := artifactRequest(t, router, http.MethodPost, "/api/decisions", map[string]any{
		"question": "Which account?", "context": "Two billing accounts exist and only one has the billing role.",
		"kind": "choice", "options": []map[string]string{{"label": "018A34", "consequence": "Bills the main account"}, {"label": "02B1"}}, "recommended": "1",
		"urgency": "today", "effort": "quick",
	}, &person)
	if made.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", made.Code, made.Body.String())
	}
	id := body["card"].(map[string]any)["id"].(string)
	card := cardOf(t, app.WaitFor(deciqueue.TypeCard, func(b json.RawMessage) bool { return cardOf(t, b).ID == id }))
	if card.Kind != "choice" || len(card.Options) != 2 || !card.Options[0].Recommended || card.Options[0].Consequence == "" {
		t.Fatalf("card = %+v", card)
	}
	var queue deciqueue.Queue
	_ = json.Unmarshal(app.WaitFor(deciqueue.TypeQueue, func(b json.RawMessage) bool {
		var q deciqueue.Queue
		_ = json.Unmarshal(b, &q)
		return len(q.Order) == 1
	}), &queue)
	if queue.Order[0] != id || len(queue.Decks) == 0 {
		t.Fatalf("queue = %+v", queue)
	}

	// Both an option and a text is refused; text alone is text, never an option (D-33).
	both := app.Result(app.Act(deciqueue.Action{CardID: id, Action: "answer", Version: deciqueuetest.Int64(card.Version), OptionID: deciqueuetest.Str("1"), Text: deciqueuetest.Str("x")}))
	if both.OK || both.Error.Code != "invalid_value" {
		t.Fatalf("option and text = %+v", both)
	}
	stale := app.Result(app.Act(deciqueue.Action{CardID: id, Action: "answer", Version: deciqueuetest.Int64(card.Version - 1), Text: deciqueuetest.Str("Neither")}))
	if stale.OK || stale.Error.Code != "version_changed" {
		t.Fatalf("stale version = %+v", stale)
	}
	answer := deciqueue.Action{OpID: "op-answer", CardID: id, Action: "answer", Version: deciqueuetest.Int64(card.Version), Text: deciqueuetest.Str("Neither"), FromAudio: func() *bool { b := true; return &b }()}
	got := app.Result(app.Act(answer))
	if !got.OK || got.Card == nil || got.Card.Status != "answered" || got.Card.Answers[0].OptionID != "" || got.Card.Answers[0].Text != "Neither" || got.Card.Answers[0].Channel != "app" {
		t.Fatalf("answer = %+v", got)
	}
	if got.Card.ComplementUntil == nil {
		t.Fatal("an answered card does not say until when it takes a complement")
	}
	// The same op_id gets the same result, and does not answer twice.
	replay := app.Result(app.Act(answer))
	if !replay.OK || replay.Card.Version != got.Card.Version {
		t.Fatalf("replay = %+v", replay)
	}
	app.WaitFor(deciqueue.TypeCardGone, func(b json.RawMessage) bool {
		var gone deciqueue.CardGone
		_ = json.Unmarshal(b, &gone)
		return gone.ID == id
	})

	// Context request, snooze and cancel elsewhere.
	_, second := artifactRequest(t, router, http.MethodPost, "/api/decisions", map[string]any{
		"question": "Ship it?", "context": "The build is green and the release notes are written.", "kind": "yes_no",
		"urgency": "whenever", "effort": "quick",
	}, &session)
	id2 := second["card"].(map[string]any)["id"].(string)
	c2 := cardOf(t, app.WaitFor(deciqueue.TypeCard, func(b json.RawMessage) bool { return cardOf(t, b).ID == id2 }))
	if !c2.CanRequestContext || card.CanRequestContext {
		t.Fatalf("can_request_context: session card %v, person card %v", c2.CanRequestContext, card.CanRequestContext)
	}
	asked := app.Result(app.Act(deciqueue.Action{CardID: id2, Action: "request_context", Version: deciqueuetest.Int64(c2.Version), Text: deciqueuetest.Str("Which release?")}))
	if !asked.OK || asked.Card.Status != "awaiting_context" || asked.Card.ContextRequest == nil || asked.Card.ContextRequest.Text != "Which release?" {
		t.Fatalf("request_context = %+v %+v", asked, asked.Error)
	}
	_, third := artifactRequest(t, router, http.MethodPost, "/api/decisions", map[string]any{
		"question": "Rename it?", "context": "The old name clashes with another product in the store.", "kind": "open",
		"urgency": "week", "effort": "medium",
	}, &person)
	id3 := third["card"].(map[string]any)["id"].(string)
	cardOf(t, app.WaitFor(deciqueue.TypeCard, func(b json.RawMessage) bool { return cardOf(t, b).ID == id3 }))
	snoozed := app.Result(app.Act(deciqueue.Action{CardID: id3, Action: "snooze", Minutes: func() *int { m := 60; return &m }()}))
	if !snoozed.OK || snoozed.Card.Status != "snoozed" || snoozed.Card.SnoozedUntil == nil {
		t.Fatalf("snooze = %+v", snoozed)
	}
	if cancel, _ := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+id3+"/cancel", map[string]any{"reason": "no longer needed"}, &person); cancel.Code != http.StatusOK {
		t.Fatalf("cancel = %d %s", cancel.Code, cancel.Body.String())
	}
	app.WaitFor(deciqueue.TypeCardGone, func(b json.RawMessage) bool {
		var gone deciqueue.CardGone
		_ = json.Unmarshal(b, &gone)
		return gone.ID == id3
	})

	// A card about an artifact opens through a one-time, read-only URL.
	published, artifact := artifactRequest(t, router, http.MethodPost, "/api/artifacts", map[string]any{
		"title": "Plan", "html": "<!doctype html><html><body><h1>The plan to read</h1></body></html>",
	}, &session)
	if published.Code != http.StatusCreated {
		t.Fatalf("artifact = %d %s", published.Code, published.Body.String())
	}
	artifactID := artifact["artifact"].(map[string]any)["id"].(string)
	_, fourth := artifactRequest(t, router, http.MethodPost, "/api/decisions", map[string]any{
		"question": "Approve the plan?", "context": "The plan is in the artifact; it changes the release order.", "kind": "read",
		"artifact_id": artifactID, "urgency": "today", "effort": "medium",
	}, &session)
	id4 := fourth["card"].(map[string]any)["id"].(string)
	c4 := cardOf(t, app.WaitFor(deciqueue.TypeCard, func(b json.RawMessage) bool { return cardOf(t, b).ID == id4 }))
	if c4.Link == nil || !c4.Link.Protected {
		t.Fatalf("artifact link = %+v", c4.Link)
	}
	opened := app.Result(app.Act(deciqueue.Action{CardID: id4, Action: "open_link"}))
	if !opened.OK || !strings.Contains(opened.URL, deciqueueOncePath) {
		t.Fatalf("open_link = %+v", opened)
	}
	path := opened.URL[strings.Index(opened.URL, deciqueueOncePath):]
	first := httptest.NewRecorder()
	router.ServeHTTP(first, httptest.NewRequest(http.MethodGet, path, nil))
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "The plan to read") ||
		!strings.HasPrefix(first.Header().Get("Content-Security-Policy"), "sandbox allow-scripts") ||
		strings.Contains(first.Body.String(), "data-openpoet-bridge") || first.Header().Get("Set-Cookie") != "" {
		t.Fatalf("first open = %d %q %v", first.Code, first.Body.String(), first.Header())
	}
	again := httptest.NewRecorder()
	router.ServeHTTP(again, httptest.NewRequest(http.MethodGet, path, nil))
	if again.Code != http.StatusGone {
		t.Fatalf("again open = %d, want 410", again.Code)
	}

	// Disconnecting deletes the mailbox.
	connID := conn["id"].(string)
	if del, _ := artifactRequest(t, router, http.MethodDelete, "/api/deciqueue/connections/"+connID, nil, &person); del.Code != http.StatusNoContent {
		t.Fatalf("disconnect = %d", del.Code)
	}
	time.Sleep(100 * time.Millisecond)
	listed, list := artifactRequest(t, router, http.MethodGet, "/api/deciqueue/connections", nil, &person)
	if listed.Code != http.StatusOK || list["connections"].([]any)[0].(map[string]any)["status"] != "ended" {
		t.Fatalf("connections = %v", list)
	}
}
