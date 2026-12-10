package application

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func (f *decisionFixture) get(t *testing.T, ref string) *DecisionCardView {
	t.Helper()
	card, err := f.service.Get(context.Background(), ParseDecisionRef(ref))
	if err != nil {
		t.Fatalf("get %s: %v", ref, err)
	}
	return card
}

func (f *decisionFixture) eventTypes(t *testing.T, cardID string) []string {
	t.Helper()
	var types []string
	if err := f.db.Select(&types, `SELECT event_type FROM event_outbox WHERE aggregate_id = ? ORDER BY sequence`, cardID); err != nil {
		t.Fatal(err)
	}
	return types
}

func (f *decisionFixture) lastPayload(t *testing.T, cardID, eventType string) map[string]any {
	t.Helper()
	var raw string
	if err := f.db.Get(&raw, `SELECT payload_json FROM event_outbox WHERE aggregate_id = ? AND event_type = ? ORDER BY sequence DESC LIMIT 1`, cardID, eventType); err != nil {
		t.Fatalf("%s payload: %v", eventType, err)
	}
	payload := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func (f *decisionFixture) requestContext(t *testing.T, ref, text string) *DecisionCardView {
	t.Helper()
	card, err := f.service.RequestContext(context.Background(), RequestDecisionContextCommand{
		Ref: ParseDecisionRef(ref), Text: text, FromAudio: true, Channel: "web", Authorization: decisionHuman,
	})
	if err != nil {
		t.Fatalf("request context %s: %v", ref, err)
	}
	return card
}

func (f *decisionFixture) next(t *testing.T, deck string) *DecisionCardView {
	t.Helper()
	desk, err := f.service.Next(context.Background(), NextDecisionCommand{Deck: deck, Authorization: decisionHuman})
	if err != nil {
		t.Fatalf("next %s: %v", deck, err)
	}
	return desk.Card
}

func (f *decisionFixture) skip(t *testing.T, deck string) *DecisionSkipResult {
	t.Helper()
	result, err := f.service.Skip(context.Background(), SkipDecisionCommand{Deck: deck, Authorization: decisionHuman})
	if err != nil {
		t.Fatalf("skip: %v", err)
	}
	return result
}

func TestDecisionContextRequestIsNotAnAnswer(t *testing.T) {
	f := newDecisionFixture(t)
	created := f.create(t, nil).Card
	card := f.requestContext(t, "D-1", "Me manda o link do console de faturamento")
	if card.Status != "snoozed" || !card.AwaitingContext || card.ContextRequest == nil {
		t.Fatalf("card = %+v", card)
	}
	request := card.ContextRequest
	if request.Text != "Me manda o link do console de faturamento" || !request.FromAudio || request.Count != 1 ||
		request.Delivery != DecisionContextEventOnly || request.ReturnBy == nil || !request.ReturnBy.Equal(f.clock.Add(30*time.Minute)) {
		t.Fatalf("request = %+v", request)
	}
	if card.Version != created.Version+1 || len(card.Answers) != 0 {
		t.Fatalf("version/answers = %d %+v", card.Version, card.Answers)
	}
	answers, err := f.db.ListDecisionAnswers(context.Background(), card.ID)
	if err != nil || len(answers) != 0 {
		t.Fatalf("answers stored = %+v %v", answers, err)
	}
	types := f.eventTypes(t, card.ID)
	if !contains(types, DecisionEventContextRequested) || contains(types, DecisionEventAnswered) {
		t.Fatalf("events = %v", types)
	}
	payload := f.lastPayload(t, card.ID, DecisionEventContextRequested)
	requestPayload, _ := payload["request"].(map[string]any)
	if requestPayload["text"] != "Me manda o link do console de faturamento" || payload["context"] != decisionContext || payload["return_by"] == nil {
		t.Fatalf("payload = %+v", payload)
	}
	last := f.effects.changes[len(f.effects.changes)-1]
	if last.Event != DecisionEventContextRequested || last.Answer != nil {
		t.Fatalf("change = %+v", last)
	}
	if _, err := f.service.RequestContext(context.Background(), RequestDecisionContextCommand{Ref: ParseDecisionRef("D-1"), Text: "de novo", Authorization: decisionHuman}); ErrorCode(err) != "decision_context_already_requested" {
		t.Fatalf("second request err = %v", err)
	}
	// The card can still be answered (opened from the waiting deck).
	if _, err := f.service.Answer(context.Background(), AnswerDecisionCommand{Ref: ParseDecisionRef("D-1"), OptionID: "1", Authorization: decisionHuman}); err != nil {
		t.Fatalf("answer while waiting: %v", err)
	}
}

func TestDecisionContextRequestNeedsAnOwnerToAsk(t *testing.T) {
	f := newDecisionFixture(t)
	f.create(t, func(c *CreateDecisionCommand) {
		c.Owner = DecisionOwner{Type: DecisionOwnerUser, ID: "local"}
		c.Authorization = decisionHuman
	})
	f.create(t, func(c *CreateDecisionCommand) { c.NoContextRequest = true; c.DedupeKey = "no-text" })
	if f.get(t, "D-1").ContextRequestable || f.get(t, "D-2").ContextRequestable {
		t.Fatal("cards without an owner to ask say they take context requests")
	}
	for _, ref := range []string{"D-1", "D-2"} {
		_, err := f.service.RequestContext(context.Background(), RequestDecisionContextCommand{Ref: ParseDecisionRef(ref), Text: "contexto", Authorization: decisionHuman})
		if ErrorCode(err) != "decision_context_unsupported" {
			t.Fatalf("%s err = %v", ref, err)
		}
	}
	if _, err := f.service.RequestContext(context.Background(), RequestDecisionContextCommand{Ref: ParseDecisionRef("D-1"), Text: " ", Authorization: decisionHuman}); err == nil {
		t.Fatal("empty request accepted")
	}
}

func TestDecisionContextComesBackWithoutAcknowledgement(t *testing.T) {
	f := newDecisionFixture(t)
	first := f.create(t, nil).Card
	f.requestContext(t, first.Ref, "Qual conta?")
	f.clock = f.clock.Add(time.Minute)
	later := f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = "later" }).Card
	f.clock = f.clock.Add(29 * time.Minute)
	if err := f.service.Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	if card := f.get(t, first.Ref); card.Status != "queued" || card.AwaitingContext || card.ContextRequest.ReturnReason != "not_received" || card.ContextRequest.ReturnedAt == nil {
		t.Fatalf("card after the window = %+v %+v", card, card.ContextRequest)
	}
	// It keeps the priority it had: ahead of the card created after it.
	if head := f.next(t, ""); head.ID != first.ID {
		t.Fatalf("head = %s, want %s (later %s)", head.Ref, first.Ref, later.Ref)
	}
	if payload := f.lastPayload(t, first.ID, DecisionEventContextReturned); payload["reason"] != "not_received" {
		t.Fatalf("returned payload = %+v", payload)
	}
}

func TestDecisionContextAcknowledgedThenBroughtBack(t *testing.T) {
	f := newDecisionFixture(t)
	first := f.create(t, nil).Card
	f.requestContext(t, first.Ref, "Me manda o link")
	f.clock = f.clock.Add(5 * time.Minute)
	acked, err := f.service.Update(context.Background(), UpdateDecisionCommand{Ref: ParseDecisionRef(first.Ref), Received: true, Authorization: decisionClient})
	if err != nil {
		t.Fatal(err)
	}
	if acked.Status != "snoozed" || !acked.AwaitingContext || acked.ContextRequest.ReceivedAt == nil ||
		!acked.ContextRequest.ReturnBy.Equal(f.clock.Add(24*time.Hour)) || !acked.SnoozedUntil.Equal(f.clock.Add(24*time.Hour)) {
		t.Fatalf("acknowledged = %+v %+v", acked, acked.ContextRequest)
	}
	// After 30 minutes it still waits: the acknowledgement gave it 24 hours.
	f.clock = f.clock.Add(40 * time.Minute)
	if err := f.service.Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	if card := f.get(t, first.Ref); card.Status != "snoozed" {
		t.Fatalf("status after 40 minutes = %s", card.Status)
	}
	// Hold updates without sending it back.
	held, err := f.service.Update(context.Background(), UpdateDecisionCommand{Ref: ParseDecisionRef(first.Ref), ContextReply: strPtr("Estou buscando"), Hold: true, Authorization: decisionClient})
	if err != nil || held.Status != "snoozed" || !held.AwaitingContext {
		t.Fatalf("held = %+v %v", held, err)
	}
	link := "https://console.example.com/billing"
	back, err := f.service.Update(context.Background(), UpdateDecisionCommand{
		Ref: ParseDecisionRef(first.Ref), Link: &link, ContextReply: strPtr("Link do faturamento: crie a conta e me passe o ID."), Authorization: decisionClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	if back.Status != "queued" || back.AwaitingContext || back.Link != link || back.ContextRequest.ReturnReason != "updated" ||
		back.ContextRequest.Reply != "Link do faturamento: crie a conta e me passe o ID." {
		t.Fatalf("back = %+v %+v", back, back.ContextRequest)
	}
	payload := f.lastPayload(t, first.ID, DecisionEventContextReturned)
	fields, _ := payload["changed_fields"].([]any)
	if payload["reason"] != "updated" || len(fields) != 2 || payload["link"] != link {
		t.Fatalf("returned payload = %+v", payload)
	}
	types := f.eventTypes(t, first.ID)
	if !contains(types, DecisionEventContextReceived) || contains(types, DecisionEventAnswered) {
		t.Fatalf("events = %v", types)
	}
	if _, err := f.service.Update(context.Background(), UpdateDecisionCommand{Ref: ParseDecisionRef(first.Ref), Received: true, Authorization: decisionOther}); ErrorCode(err) != "decision_not_owner" {
		t.Fatalf("another client acknowledged: %v", err)
	}
}

func TestDecisionReceivedNeedsARequest(t *testing.T) {
	f := newDecisionFixture(t)
	f.create(t, nil)
	if _, err := f.service.Update(context.Background(), UpdateDecisionCommand{Ref: ParseDecisionRef("D-1"), Received: true, Authorization: decisionClient}); ErrorCode(err) != "decision_no_context_request" {
		t.Fatalf("err = %v", err)
	}
	bad := "ftp://example.com/x"
	if _, err := f.service.Update(context.Background(), UpdateDecisionCommand{Ref: ParseDecisionRef("D-1"), Link: &bad, Authorization: decisionClient}); ErrorCode(err) != "decision_link_invalid" {
		t.Fatalf("link err = %v", err)
	}
}

func TestDecisionSkipGoesToTheBackOfTheDeck(t *testing.T) {
	f := newDecisionFixture(t)
	for _, key := range []string{"a", "b", "c"} {
		f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = key })
		f.clock = f.clock.Add(time.Second)
	}
	if head := f.next(t, ""); head.Ref != "D-1" {
		t.Fatalf("head = %s", head.Ref)
	}
	result := f.skip(t, "")
	if result.Skipped.Ref != "D-1" || !result.Skipped.Skipped || result.Skipped.SkipCount != 1 || result.Desk.Card.Ref != "D-2" {
		t.Fatalf("first skip = %+v / %+v", result.Skipped, result.Desk.Card)
	}
	if result.Desk.Counts.Skipped != 1 {
		t.Fatalf("counts = %+v", result.Desk.Counts)
	}
	if result = f.skip(t, ""); result.Desk.Card.Ref != "D-3" {
		t.Fatalf("second skip shows %s", result.Desk.Card.Ref)
	}
	// Only skipped cards left: the round closes and the usual order applies.
	if result = f.skip(t, ""); result.Desk.Card.Ref != "D-1" {
		t.Fatalf("third skip shows %s", result.Desk.Card.Ref)
	}
	if card := f.get(t, "D-1"); card.SkipCount != 1 || card.Skipped || card.Status != "on_desk" {
		t.Fatalf("D-1 after the round = %+v", card)
	}
	if types := f.eventTypes(t, f.get(t, "D-1").ID); !contains(types, DecisionEventSkipped) {
		t.Fatalf("events = %v", types)
	}
}

func TestDecisionSkipAloneComesBack(t *testing.T) {
	f := newDecisionFixture(t)
	f.create(t, nil)
	f.next(t, "")
	result := f.skip(t, "")
	if result.Desk.Card == nil || result.Desk.Card.Ref != "D-1" || result.Desk.Card.SkipCount != 1 {
		t.Fatalf("desk = %+v", result.Desk.Card)
	}
}

func TestDecisionSkippedUrgentCardComesBackAfterThree(t *testing.T) {
	f := newDecisionFixture(t)
	f.create(t, func(c *CreateDecisionCommand) { c.Urgency = "agora"; c.Blocks = "obra parada"; c.DedupeKey = "u" })
	for i := 0; i < 4; i++ {
		f.clock = f.clock.Add(time.Second)
		f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = string(rune('a' + i)) })
	}
	if head := f.next(t, ""); head.Ref != "D-1" {
		t.Fatalf("head = %s", head.Ref)
	}
	if result := f.skip(t, ""); result.Desk.Card.Ref != "D-2" {
		t.Fatalf("after the urgent skip = %s", result.Desk.Card.Ref)
	}
	for _, want := range []string{"D-3", "D-4", "D-1"} {
		desk, _ := f.service.Desk(context.Background())
		if _, err := f.service.Answer(context.Background(), AnswerDecisionCommand{Ref: ParseDecisionRef(desk.Card.Ref), OptionID: "1", Authorization: decisionHuman}); err != nil {
			t.Fatal(err)
		}
		if head := f.next(t, ""); head.Ref != want {
			t.Fatalf("next = %s, want %s", head.Ref, want)
		}
	}
}

func TestDecisionDecks(t *testing.T) {
	f := newDecisionFixture(t)
	f.create(t, func(c *CreateDecisionCommand) { c.Effort = "longo"; c.Front = "Casa"; c.DedupeKey = "a" })
	f.create(t, func(c *CreateDecisionCommand) {
		c.Effort = "medio"
		due := f.clock.Add(3 * time.Hour)
		c.DueAt = &due
		c.DedupeKey = "b"
	})
	f.create(t, func(c *CreateDecisionCommand) { c.Effort = "rapido"; c.Front = "Casa"; c.DedupeKey = "c" })
	f.create(t, func(c *CreateDecisionCommand) { c.Effort = "longo"; c.DedupeKey = "d" })
	if _, err := f.service.Mark(context.Background(), MarkDecisionCommand{Ref: ParseDecisionRef("D-4"), Important: true, Authorization: decisionHuman}); err != nil {
		t.Fatal(err)
	}
	f.requestContext(t, "D-1", "falta o orçamento")

	if head := f.next(t, "urgent"); head.Ref != "D-2" {
		t.Fatalf("urgent head = %s", head.Ref)
	}
	if head := f.next(t, "rapidos"); head.Ref != "D-3" {
		t.Fatalf("quick head = %s", head.Ref)
	}
	if head := f.next(t, "important"); head.Ref != "D-4" {
		t.Fatalf("important head = %s", head.Ref)
	}
	if head := f.next(t, "front:Casa"); head.Ref != "D-3" {
		t.Fatalf("front head = %s", head.Ref)
	}
	desk, err := f.service.Desk(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, deck := range desk.Decks {
		counts[deck.ID] = deck.Count
	}
	want := map[string]int{"all": 3, "urgent": 1, "quick": 1, "important": 1, "waiting": 1, "skipped": 0, "front:Casa": 1}
	for id, count := range want {
		if counts[id] != count {
			t.Errorf("deck %s = %d, want %d (all: %+v)", id, counts[id], count, desk.Decks)
		}
	}
	if desk.Counts.AwaitingContext != 1 || desk.Counts.Important != 1 {
		t.Fatalf("counts = %+v", desk.Counts)
	}
	waiting, err := f.service.List(context.Background(), DecisionListQuery{Deck: "waiting"})
	if err != nil || len(waiting) != 1 || waiting[0].Ref != "D-1" {
		t.Fatalf("waiting = %+v %v", waiting, err)
	}
	if _, err := f.service.Next(context.Background(), NextDecisionCommand{Deck: "nope", Authorization: decisionHuman}); ErrorCode(err) != "decision_deck_invalid" {
		t.Fatalf("bad deck err = %v", err)
	}
}

func TestDecisionWaitingCardOpenedAndSkippedGoesBackToWaiting(t *testing.T) {
	f := newDecisionFixture(t)
	f.create(t, nil)
	f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = "b" })
	f.requestContext(t, "D-1", "falta contexto")
	if _, err := f.service.Open(context.Background(), OpenDecisionCommand{Ref: ParseDecisionRef("D-1"), Authorization: decisionHuman}); err != nil {
		t.Fatal(err)
	}
	if card := f.get(t, "D-1"); card.Status != "on_desk" || !card.AwaitingContext {
		t.Fatalf("opened = %+v", card)
	}
	result := f.skip(t, "")
	if result.Skipped.Status != "snoozed" || !result.Skipped.AwaitingContext || result.Skipped.SkipCount != 0 {
		t.Fatalf("skipped waiting card = %+v", result.Skipped)
	}
	if !result.Skipped.SnoozedUntil.Equal(f.clock.Add(30 * time.Minute)) {
		t.Fatalf("snoozed until %v", result.Skipped.SnoozedUntil)
	}
	if result.Desk.Card == nil || result.Desk.Card.Ref != "D-2" {
		t.Fatalf("desk = %+v", result.Desk.Card)
	}
}

func TestDecisionPromptCardComesBackWithTheNewQuestion(t *testing.T) {
	f := newDecisionFixture(t)
	session := DecisionOwner{Type: DecisionOwnerSession, ID: "s1"}
	system := ActionAuthorization{Actor: Actor{Type: "system", ID: "session-question-monitor"}, Reason: "test"}
	prompt := func(key, question string) CreateDecisionCommand {
		return CreateDecisionCommand{
			Owner: session, Question: question, Context: decisionContext, Kind: "choice",
			Options: []DecisionOptionInput{{ID: "1", Label: "Sim"}, {ID: "2", Label: "Não"}},
			Urgency: "today", Effort: "quick", DedupeKey: key, Source: "session_prompt", Authorization: system,
		}
	}
	if _, err := f.service.Create(context.Background(), prompt("prompt:q1", "Rodo a migração?")); err != nil {
		t.Fatal(err)
	}
	f.requestContext(t, "D-1", "Quantas linhas a tabela tem?")
	// The question went away (the session got the request as its answer):
	// a running session keeps the waiting card.
	if err := f.service.CancelStaleBySource(context.Background(), session, "session_prompt", "", "went away", true, system); err != nil {
		t.Fatal(err)
	}
	if card := f.get(t, "D-1"); card.Status != "snoozed" {
		t.Fatalf("kept card = %s", card.Status)
	}
	returned, err := f.service.ReturnWithQuestion(context.Background(), prompt("prompt:q2", "Rodo a migração? São 2 milhões de linhas."))
	if err != nil || !returned {
		t.Fatalf("returned = %v %v", returned, err)
	}
	card := f.get(t, "D-1")
	if card.Status != "queued" || card.DedupeKey != "prompt:q2" || card.Question != "Rodo a migração? São 2 milhões de linhas." ||
		card.ContextRequest.ReturnReason != "reasked" || card.AwaitingContext {
		t.Fatalf("card = %+v %+v", card, card.ContextRequest)
	}
	cards, _ := f.service.List(context.Background(), DecisionListQuery{})
	if len(cards) != 1 {
		t.Fatalf("open cards = %d", len(cards))
	}
	if returned, err := f.service.ReturnWithQuestion(context.Background(), prompt("prompt:q3", "Outra?")); err != nil || returned {
		t.Fatalf("second return = %v %v", returned, err)
	}
	// A stopped session cancels it.
	f.requestContext(t, "D-1", "mais uma coisa")
	if err := f.service.CancelStaleBySource(context.Background(), session, "session_prompt", "", "session ended", false, system); err != nil {
		t.Fatal(err)
	}
	if card := f.get(t, "D-1"); card.Status != "cancelled" {
		t.Fatalf("stopped session card = %s", card.Status)
	}
}

func TestDecisionContextDeliveryIsRecorded(t *testing.T) {
	f := newDecisionFixture(t)
	session := ActionAuthorization{Actor: Actor{Type: DecisionOwnerSession, ID: "s1"}, Reason: "test"}
	f.create(t, func(c *CreateDecisionCommand) {
		c.Owner = DecisionOwner{Type: DecisionOwnerSession, ID: "s1"}
		c.Authorization = session
	})
	card := f.requestContext(t, "D-1", "link?")
	if card.ContextRequest.Delivery != "" {
		t.Fatalf("delivery before = %q", card.ContextRequest.Delivery)
	}
	if err := f.service.RecordContextDelivery(context.Background(), card.ID, card.ContextRequest.RequestedAt, DecisionContextDelivered); err != nil {
		t.Fatal(err)
	}
	got := f.get(t, "D-1")
	if got.ContextRequest.Delivery != DecisionContextDelivered || got.Version != card.Version {
		t.Fatalf("after = %q v%d (was v%d)", got.ContextRequest.Delivery, got.Version, card.Version)
	}
	// A stale delivery (an older request) changes nothing.
	if err := f.service.RecordContextDelivery(context.Background(), card.ID, card.ContextRequest.RequestedAt.Add(-time.Hour), DecisionContextFailed); err != nil {
		t.Fatal(err)
	}
	if got := f.get(t, "D-1"); got.ContextRequest.Delivery != DecisionContextDelivered {
		t.Fatalf("stale delivery applied: %q", got.ContextRequest.Delivery)
	}
}

func strPtr(value string) *string { return &value }
