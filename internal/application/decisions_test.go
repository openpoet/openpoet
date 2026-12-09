package application

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"openpoet/internal/database"
)

type recordedDecisionEffects struct{ changes []DecisionChange }

func (r *recordedDecisionEffects) DecisionChanged(_ context.Context, change DecisionChange) {
	r.changes = append(r.changes, change)
}

type decisionFixture struct {
	db      *database.DB
	service *DecisionService
	effects *recordedDecisionEffects
	clock   time.Time
}

func newDecisionFixture(t *testing.T) *decisionFixture {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "decisions.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	f := &decisionFixture{db: db, effects: &recordedDecisionEffects{}, clock: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	f.service = NewDecisionService(db, f.effects)
	f.service.SetClock(func() time.Time { return f.clock })
	return f
}

var (
	decisionClient = ActionAuthorization{Actor: Actor{Type: DecisionOwnerAutomationClient, ID: "client-a"}, Reason: "test"}
	decisionOther  = ActionAuthorization{Actor: Actor{Type: DecisionOwnerAutomationClient, ID: "client-b"}, Reason: "test"}
	decisionHuman  = ActionAuthorization{Actor: Actor{Type: "user", ID: "local-ui"}, Reason: "test"}
)

const decisionContext = "Contexto autossuficiente com mais de quarenta caracteres para o card."

func (f *decisionFixture) create(t *testing.T, mutate func(*CreateDecisionCommand)) *DecisionCreateResult {
	t.Helper()
	command := CreateDecisionCommand{
		Owner:    DecisionOwner{Type: DecisionOwnerAutomationClient, ID: "client-a", Agent: "assistant"},
		Question: "Aprovo o orçamento?", Context: decisionContext, Kind: "escolha",
		Options: []DecisionOptionInput{{Label: "A", Consequence: "mais barato"}, {Label: "B"}},
		Urgency: "semana", Effort: "rapido", Authorization: decisionClient,
	}
	if mutate != nil {
		mutate(&command)
	}
	result, err := f.service.Create(context.Background(), command)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	return result
}

func TestDecisionCreateNormalizesClientFields(t *testing.T) {
	f := newDecisionFixture(t)
	result := f.create(t, func(c *CreateDecisionCommand) { c.Recommended = "2"; c.OriginRef = "ain:example-1" })
	card := result.Card
	if !result.Created || card.Number != 1 || card.Ref != "D-1" || result.Position != 1 {
		t.Fatalf("result = %+v", result)
	}
	if card.Kind != "choice" || card.Urgency != "week" || card.Effort != "quick" || card.Status != "queued" {
		t.Fatalf("normalized = %s/%s/%s/%s", card.Kind, card.Urgency, card.Effort, card.Status)
	}
	if len(card.Options) != 2 || card.Options[0].ID != "1" || card.Options[1].ID != "2" || card.Recommended != "2" {
		t.Fatalf("options = %+v recommended=%q", card.Options, card.Recommended)
	}
	if card.Owner.Agent != "assistant" || card.OriginRef != "ain:example-1" {
		t.Fatalf("owner/origin = %+v %q", card.Owner, card.OriginRef)
	}
	yesNo := f.create(t, func(c *CreateDecisionCommand) { c.Kind = "sim_nao"; c.Options = nil })
	if len(yesNo.Card.Options) != 2 || yesNo.Card.Options[0].ID != "sim" {
		t.Fatalf("yes_no options = %+v", yesNo.Card.Options)
	}
}

func TestDecisionCreateValidation(t *testing.T) {
	f := newDecisionFixture(t)
	cases := map[string]func(*CreateDecisionCommand){
		"short context":     func(c *CreateDecisionCommand) { c.Context = "curto" },
		"long question":     func(c *CreateDecisionCommand) { c.Question = strings.Repeat("x", 201) },
		"one option":        func(c *CreateDecisionCommand) { c.Options = c.Options[:1] },
		"read without link": func(c *CreateDecisionCommand) { c.Kind = "leitura"; c.Options = nil },
		"bad recommended":   func(c *CreateDecisionCommand) { c.Recommended = "9" },
		"now unjustified":   func(c *CreateDecisionCommand) { c.Urgency = "agora" },
		"bad urgency":       func(c *CreateDecisionCommand) { c.Urgency = "ontem" },
	}
	for name, mutate := range cases {
		command := CreateDecisionCommand{
			Owner: DecisionOwner{Type: DecisionOwnerAutomationClient, ID: "client-a"}, Question: "Q?", Context: decisionContext,
			Kind: "choice", Options: []DecisionOptionInput{{Label: "A"}, {Label: "B"}}, Urgency: "today", Effort: "quick",
			Authorization: decisionClient,
		}
		mutate(&command)
		if _, err := f.service.Create(context.Background(), command); !ErrorIsKind(err, ErrorValidation) {
			t.Errorf("%s: err = %v, want validation", name, err)
		}
	}
	due := f.clock.Add(3 * time.Hour)
	f.create(t, func(c *CreateDecisionCommand) { c.Urgency = "agora"; c.DueAt = &due })
	f.create(t, func(c *CreateDecisionCommand) { c.Urgency = "agora"; c.Blocks = "deploy da semana" })
}

func TestDecisionQueueOrderAndUrgentPreemption(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	long := f.create(t, func(c *CreateDecisionCommand) { c.Urgency = "today"; c.Effort = "longo" })
	quick := f.create(t, func(c *CreateDecisionCommand) { c.Urgency = "today"; c.Effort = "rapido" })
	later := f.create(t, func(c *CreateDecisionCommand) { c.Urgency = "quando_der" })
	cards, err := f.service.List(ctx, DecisionListQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if cards[0].ID != quick.Card.ID || cards[1].ID != long.Card.ID || cards[2].ID != later.Card.ID {
		t.Fatalf("order = %s %s %s", cards[0].Ref, cards[1].Ref, cards[2].Ref)
	}
	desk, err := f.service.Next(ctx, NextDecisionCommand{Authorization: decisionHuman})
	if err != nil || desk.Card == nil || desk.Card.ID != quick.Card.ID {
		t.Fatalf("next = %+v, %v", desk, err)
	}
	urgent := f.create(t, func(c *CreateDecisionCommand) { c.Urgency = "agora"; c.Blocks = "pedreiro" })
	if urgent.Card.Status != "on_desk" {
		t.Fatalf("urgent status = %s", urgent.Card.Status)
	}
	displaced, _ := f.service.Get(ctx, DecisionRef{ID: quick.Card.ID})
	if displaced.Status != "queued" {
		t.Fatalf("displaced status = %s", displaced.Status)
	}
	if _, err := f.service.Answer(ctx, AnswerDecisionCommand{OptionID: "1", Authorization: decisionHuman}); err != nil {
		t.Fatal(err)
	}
	desk, _ = f.service.Next(ctx, NextDecisionCommand{Authorization: decisionHuman})
	if desk.Card == nil || desk.Card.ID != quick.Card.ID {
		t.Fatalf("displaced card lost its place: %+v", desk.Card)
	}
}

func TestDecisionNextQuickFilterAndSnooze(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	long := f.create(t, func(c *CreateDecisionCommand) { c.Urgency = "today"; c.Effort = "long" })
	quick := f.create(t, func(c *CreateDecisionCommand) { c.Urgency = "week"; c.Effort = "quick" })
	desk, _ := f.service.Next(ctx, NextDecisionCommand{Authorization: decisionHuman})
	if desk.Card.ID != long.Card.ID {
		t.Fatalf("head = %s", desk.Card.Ref)
	}
	desk, _ = f.service.Next(ctx, NextDecisionCommand{Effort: "rapido", Authorization: decisionHuman})
	if desk.Card.ID != quick.Card.ID {
		t.Fatalf("quick head = %s", desk.Card.Ref)
	}
	snoozed, err := f.service.Snooze(ctx, SnoozeDecisionCommand{Authorization: decisionHuman})
	if err != nil || snoozed.Status != "snoozed" || snoozed.ID != quick.Card.ID {
		t.Fatalf("snooze = %+v, %v", snoozed, err)
	}
	desk, _ = f.service.Next(ctx, NextDecisionCommand{Effort: "quick", Authorization: decisionHuman})
	if desk.Card != nil {
		t.Fatalf("snoozed card came back early: %s", desk.Card.Ref)
	}
	f.clock = f.clock.Add(5 * time.Hour)
	desk, _ = f.service.Next(ctx, NextDecisionCommand{Effort: "quick", Authorization: decisionHuman})
	if desk.Card == nil || desk.Card.ID != quick.Card.ID {
		t.Fatalf("snoozed card did not wake: %+v", desk.Card)
	}
	opened, err := f.service.Open(ctx, OpenDecisionCommand{Ref: ParseDecisionRef(long.Card.Ref), Authorization: decisionHuman})
	if err != nil || opened.Card.ID != long.Card.ID {
		t.Fatalf("open D-N = %+v, %v", opened, err)
	}
}

func TestDecisionAnswerOnceComplementAndEvents(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	card := f.create(t, func(c *CreateDecisionCommand) { c.Authorizes = "aceitar o orçamento" }).Card
	answered, err := f.service.Answer(ctx, AnswerDecisionCommand{Ref: DecisionRef{ID: card.ID}, OptionID: "2", Text: "pode seguir", Channel: "whatsapp", FromAudio: true, Authorization: decisionOther})
	if err != nil {
		t.Fatal(err)
	}
	if answered.Status != "answered" || len(answered.Answers) != 1 || answered.Answers[0].OptionLabel != "B" || answered.Answers[0].Channel != "whatsapp" {
		t.Fatalf("answered = %+v", answered)
	}
	if _, err := f.service.Answer(ctx, AnswerDecisionCommand{Ref: DecisionRef{ID: card.ID}, Text: "outra", Authorization: decisionHuman}); !ErrorIsKind(err, ErrorConflict) {
		t.Fatalf("second answer err = %v", err)
	}
	if _, err := f.service.Complement(ctx, ComplementDecisionCommand{Ref: DecisionRef{Number: card.Number}, Text: "e avise o pedreiro", Authorization: decisionHuman}); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(11 * time.Minute)
	if _, err := f.service.Complement(ctx, ComplementDecisionCommand{Ref: DecisionRef{Number: card.Number}, Text: "tarde", Authorization: decisionHuman}); !ErrorIsKind(err, ErrorConflict) {
		t.Fatalf("late complement err = %v", err)
	}
	events, _, err := f.db.ReadEventOutboxPage(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, event := range events {
		if event.AggregateType == "decision_card" {
			types = append(types, event.EventType)
		}
	}
	want := []string{DecisionEventCreated, DecisionEventAnswered, DecisionEventComplemented}
	if strings.Join(types, ",") != strings.Join(want, ",") {
		t.Fatalf("events = %v", types)
	}
	if !strings.Contains(events[len(events)-2].PayloadJSON, `"authorizes":"aceitar o orçamento"`) {
		t.Fatalf("answered payload = %s", events[len(events)-2].PayloadJSON)
	}
}

func TestDecisionDedupeOwnershipAndCancel(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	first := f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = "reforma" })
	again := f.create(t, func(c *CreateDecisionCommand) {
		c.DedupeKey = "reforma"
		c.Urgency = "hoje"
		c.Context = decisionContext + " Atualizado."
	})
	if again.Created || again.Card.ID != first.Card.ID || again.Card.Urgency != "today" || !strings.HasSuffix(again.Card.Context, "Atualizado.") {
		t.Fatalf("dedupe = %+v", again)
	}
	urgency := "agora"
	if _, err := f.service.Update(ctx, UpdateDecisionCommand{Ref: DecisionRef{ID: first.Card.ID}, Urgency: &urgency, Authorization: decisionClient}); !ErrorIsKind(err, ErrorValidation) {
		t.Fatalf("unjustified now update err = %v", err)
	}
	blocks := "obra parada"
	updated, err := f.service.Update(ctx, UpdateDecisionCommand{Ref: DecisionRef{ID: first.Card.ID}, Urgency: &urgency, Blocks: &blocks, Authorization: decisionClient})
	if err != nil || updated.Urgency != "now" {
		t.Fatalf("update = %+v, %v", updated, err)
	}
	if current, _ := f.service.Get(ctx, DecisionRef{ID: first.Card.ID}); current.Status != "on_desk" {
		t.Fatalf("updated-to-now card not on desk: %s", current.Status)
	}
	if _, err := f.service.Cancel(ctx, CancelDecisionCommand{Ref: DecisionRef{ID: first.Card.ID}, Reason: "x", Authorization: decisionOther}); err == nil {
		t.Fatal("another client cancelled the card")
	}
	cancelled, err := f.service.Cancel(ctx, CancelDecisionCommand{Ref: DecisionRef{ID: first.Card.ID}, Reason: "resolvido por fora", Authorization: decisionClient})
	if err != nil || cancelled.Status != "cancelled" {
		t.Fatalf("cancel = %+v, %v", cancelled, err)
	}
	fresh := f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = "reforma" })
	if !fresh.Created || fresh.Card.Number != 2 {
		t.Fatalf("dedupe key not reusable after cancel: %+v", fresh)
	}
	desk, _ := f.service.Desk(ctx)
	if desk.Card != nil || desk.Counts.Open != 1 {
		t.Fatalf("desk = %+v", desk)
	}
}

func TestDecisionUrgentLimitPerOwner(t *testing.T) {
	f := newDecisionFixture(t)
	for i := 0; i < maxOpenUrgentPerOwner; i++ {
		f.create(t, func(c *CreateDecisionCommand) { c.Urgency = "now"; c.Blocks = "algo" })
	}
	_, err := f.service.Create(context.Background(), CreateDecisionCommand{
		Owner: DecisionOwner{Type: DecisionOwnerAutomationClient, ID: "client-a"}, Question: "Q?", Context: decisionContext,
		Kind: "open", Urgency: "now", Effort: "quick", Blocks: "algo", Authorization: decisionClient,
	})
	if ErrorCode(err) != "decision_too_many_urgent" {
		t.Fatalf("err = %v", err)
	}
}

func TestParseDecisionRef(t *testing.T) {
	for input, want := range map[string]DecisionRef{
		"D-12": {Number: 12}, "d12": {Number: 12}, "7": {Number: 7}, "dc_abc": {ID: "dc_abc"},
	} {
		if got := ParseDecisionRef(input); got != want {
			t.Errorf("%s = %+v, want %+v", input, got, want)
		}
	}
}

func TestDecisionEventsCarryTheProjectForScopedClients(t *testing.T) {
	f := newDecisionFixture(t)
	res, err := f.db.ExecContext(context.Background(), `INSERT INTO projects (name, path, type) VALUES ('demo', '/home/dev/demo', 'local')`)
	if err != nil {
		t.Fatal(err)
	}
	projectID, _ := res.LastInsertId()
	f.create(t, func(c *CreateDecisionCommand) { c.ProjectID = &projectID })
	f.create(t, func(c *CreateDecisionCommand) { c.Question = "Sem projeto?"; c.DedupeKey = "other" })
	var payloads []string
	if err := f.db.SelectContext(context.Background(), &payloads,
		`SELECT payload_json FROM event_outbox WHERE event_type = ? ORDER BY sequence`, DecisionEventCreated); err != nil {
		t.Fatal(err)
	}
	if len(payloads) != 2 {
		t.Fatalf("payloads = %v", payloads)
	}
	if !strings.Contains(payloads[0], fmt.Sprintf(`"project_id":%d`, projectID)) || strings.Contains(payloads[1], "project_id") {
		t.Fatalf("project_id not carried as expected: %v", payloads)
	}
}

func TestDecisionMonitorCancelsStalePromptCardsOfASession(t *testing.T) {
	f := newDecisionFixture(t)
	session := DecisionOwner{Type: DecisionOwnerSession, ID: "session-1"}
	system := ActionAuthorization{Actor: Actor{Type: "system", ID: "session-question-monitor"}, Reason: "test"}
	prompt := func(key string) *DecisionCreateResult {
		return f.create(t, func(c *CreateDecisionCommand) {
			c.Owner = session
			c.Question = "Pergunta " + key
			c.DedupeKey = "prompt:" + key
			c.Source = "session_prompt"
			c.Authorization = system
		})
	}
	first := prompt("q1")
	second := prompt("q2")
	other := f.create(t, func(c *CreateDecisionCommand) {
		c.Question = "De outro dono"
		c.Source = "session_prompt"
		c.DedupeKey = "prompt:q1"
	})

	if err := f.service.CancelOpenBySource(context.Background(), session, "session_prompt", "prompt:q2", "went away", system); err != nil {
		t.Fatalf("cancel stale: %v", err)
	}
	statusOf := func(id string) string {
		view, err := f.service.Get(context.Background(), DecisionRef{ID: id})
		if err != nil {
			t.Fatal(err)
		}
		return view.Status
	}
	if statusOf(first.Card.ID) != "cancelled" || statusOf(second.Card.ID) == "cancelled" || statusOf(other.Card.ID) == "cancelled" {
		t.Fatalf("statuses: first=%s second=%s other=%s", statusOf(first.Card.ID), statusOf(second.Card.ID), statusOf(other.Card.ID))
	}
	if err := f.service.CancelOpenBySource(context.Background(), session, "session_prompt", "", "session ended", system); err != nil {
		t.Fatalf("cancel all: %v", err)
	}
	if statusOf(second.Card.ID) != "cancelled" {
		t.Fatal("the last prompt card stayed open after the session ended")
	}
}

// A text answer is recorded as text and never as an option, the event carries
// the exact text, and mode refuses a request that mixes or lacks the answer
// (a reported bug: free text recorded as option 1).
func TestDecisionAnswerModeKeepsTextAndOptionApart(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	card := f.create(t, nil).Card
	ref := DecisionRef{ID: card.ID}
	refused := []AnswerDecisionCommand{
		{Ref: ref, Authorization: decisionHuman},
		{Ref: ref, Text: "   ", Authorization: decisionHuman},
		{Ref: ref, Mode: "text", Authorization: decisionHuman},
		{Ref: ref, Mode: "text", Text: "  ", Authorization: decisionHuman},
		{Ref: ref, Mode: "text", Text: "explico", OptionID: "1", Authorization: decisionHuman},
		{Ref: ref, Mode: "option", Authorization: decisionHuman},
		{Ref: ref, Mode: "option", OptionID: "1", Text: "junto", Authorization: decisionHuman},
		{Ref: ref, Mode: "other", Text: "x", Authorization: decisionHuman},
	}
	for i, command := range refused {
		if _, err := f.service.Answer(ctx, command); !ErrorIsKind(err, ErrorValidation) {
			t.Fatalf("command %d err = %v, want a validation error", i, err)
		}
	}
	const dictated = "É outra conta; o ID é 01B2C3, ditado pelo teclado"
	answered, err := f.service.Answer(ctx, AnswerDecisionCommand{Ref: ref, Mode: "text", Text: "  " + dictated + " ", FromAudio: true, Channel: "web", Authorization: decisionHuman})
	if err != nil {
		t.Fatal(err)
	}
	got := answered.Answers[0]
	if got.OptionID != "" || got.OptionLabel != "" || got.Text != dictated || !got.FromAudio {
		t.Fatalf("answer = %+v", got)
	}
	events, _, err := f.db.ReadEventOutboxPage(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var payload string
	for _, event := range events {
		if event.EventType == DecisionEventAnswered {
			payload = event.PayloadJSON
		}
	}
	if !strings.Contains(payload, `"text":"`+dictated+`"`) || strings.Contains(payload, `"option_id":"1"`) {
		t.Fatalf("answered event payload = %s", payload)
	}
	other := f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = "second" }).Card
	byOption, err := f.service.Answer(ctx, AnswerDecisionCommand{Ref: DecisionRef{ID: other.ID}, Mode: "option", OptionID: "2", Authorization: decisionHuman})
	if err != nil || byOption.Answers[0].OptionID != "2" || byOption.Answers[0].Text != "" {
		t.Fatalf("option answer = %+v, %v", byOption, err)
	}
}
