package application

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// The person deletes a card of any owner without answering: it leaves the
// queue in its own state (declined, not cancelled), the owner gets an event
// that says the person chose not to answer, and the same question is not
// asked again under the same key.
func TestDecisionDeclineIsItsOwnStateAndBlocksTheSameKey(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	card := f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = "orcamento" }).Card
	ref := DecisionRef{ID: card.ID}

	// Only the person declines: not the owner, not another client.
	for _, auth := range []ActionAuthorization{decisionClient, decisionOther} {
		if _, err := f.service.Decline(ctx, DeclineDecisionCommand{Ref: ref, Channel: "app", Authorization: auth}); !ErrorIsKind(err, ErrorValidation) {
			t.Fatalf("decline by %s err = %v", auth.Actor.ID, err)
		}
	}
	stale := card.Version - 1
	if _, err := f.service.Decline(ctx, DeclineDecisionCommand{Ref: ref, ExpectedVersion: &stale, Channel: "app", Authorization: decisionHuman}); ErrorCode(err) != "decision_version_conflict" {
		t.Fatalf("stale decline err = %v", err)
	}

	f.effects.changes = nil
	version := card.Version
	declined, err := f.service.Decline(ctx, DeclineDecisionCommand{Ref: ref, ExpectedVersion: &version, Channel: "app", Authorization: decisionHuman})
	if err != nil {
		t.Fatal(err)
	}
	if declined.Status != DecisionStatusDeclined || declined.CancelReason != "excluído pelo usuário no app" || len(declined.Answers) != 0 {
		t.Fatalf("declined = %+v", declined)
	}
	if len(f.effects.changes) != 1 || f.effects.changes[0].Event != DecisionEventDeclined || f.effects.changes[0].Answer != nil {
		t.Fatalf("changes = %+v", f.effects.changes)
	}

	// The row stays (audit), with its own status in reads and listings.
	got, err := f.service.Get(ctx, ref)
	if err != nil || got.Status != DecisionStatusDeclined {
		t.Fatalf("get = %+v, %v", got, err)
	}
	listed, err := f.service.List(ctx, DecisionListQuery{Statuses: []string{"declined"}})
	if err != nil || len(listed) != 1 || listed[0].ID != card.ID {
		t.Fatalf("declined list = %+v, %v", listed, err)
	}
	if cancelled, _ := f.service.List(ctx, DecisionListQuery{Statuses: []string{"cancelled"}}); len(cancelled) != 0 {
		t.Fatalf("a declined card is listed as cancelled: %+v", cancelled)
	}
	if open, _ := f.service.List(ctx, DecisionListQuery{}); len(open) != 0 {
		t.Fatalf("a declined card is still open: %+v", open)
	}

	// The event the owner reads (myLifeOS: /events) says it plainly.
	events, _, err := f.db.ReadEventOutboxPage(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	for _, event := range events {
		if event.EventType == DecisionEventCancelled {
			t.Fatalf("a decline was published as a cancellation: %s", event.PayloadJSON)
		}
		if event.EventType == DecisionEventDeclined {
			_ = json.Unmarshal([]byte(event.PayloadJSON), &payload)
		}
	}
	if payload["status"] != "declined" || payload["message"] != "Card excluído pelo usuário: ele optou por não responder." ||
		payload["authorizes_nothing"] != true || payload["ask_again"] != false || payload["channel"] != "app" {
		t.Fatalf("declined payload = %+v", payload)
	}

	// Nothing more happens to it.
	if _, err := f.service.Answer(ctx, AnswerDecisionCommand{Ref: ref, OptionID: "1", Authorization: decisionHuman}); !ErrorIsKind(err, ErrorConflict) {
		t.Fatalf("answer after decline err = %v", err)
	}
	if _, err := f.service.Decline(ctx, DeclineDecisionCommand{Ref: ref, Authorization: decisionHuman}); !ErrorIsKind(err, ErrorConflict) {
		t.Fatalf("second decline err = %v", err)
	}

	// The same owner and key is refused; another key, or another owner, asks.
	again := CreateDecisionCommand{
		Owner:    DecisionOwner{Type: DecisionOwnerAutomationClient, ID: "client-a", Agent: "assistant"},
		Question: "Aprovo o orçamento?", Context: decisionContext, Kind: "sim_nao", Urgency: "semana", Effort: "rapido",
		DedupeKey: "orcamento", Authorization: decisionClient,
	}
	if _, err := f.service.Create(ctx, again); ErrorCode(err) != "decision_declined" || !strings.Contains(err.Error(), card.Ref) {
		t.Fatalf("re-ask with the declined key err = %v", err)
	}
	again.DedupeKey = "orcamento-v2"
	if result, err := f.service.Create(ctx, again); err != nil || !result.Created {
		t.Fatalf("new key = %+v, %v", result, err)
	}
	f.create(t, func(c *CreateDecisionCommand) {
		c.Owner = DecisionOwner{Type: DecisionOwnerAutomationClient, ID: "client-b"}
		c.Authorization = decisionOther
		c.DedupeKey = "orcamento"
	})
}

// A cancelled card (the owner withdrew it) is not a declined one, and its
// key can be asked again.
func TestDecisionCancelIsNotDecline(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	card := f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = "k" }).Card
	cancelled, err := f.service.Cancel(ctx, CancelDecisionCommand{Ref: DecisionRef{ID: card.ID}, Reason: "resolvido", Authorization: decisionClient})
	if err != nil || cancelled.Status != "cancelled" {
		t.Fatalf("cancel = %+v, %v", cancelled, err)
	}
	if listed, _ := f.service.List(ctx, DecisionListQuery{Statuses: []string{"declined"}}); len(listed) != 0 {
		t.Fatalf("cancelled listed as declined: %+v", listed)
	}
	f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = "k" })
}

// Free text is the default of every card, yes/no and choice included; only an
// explicit false makes a strict choice. Text arrives as text, never option 1.
func TestDecisionCustomAnswerIsTheDefault(t *testing.T) {
	f := newDecisionFixture(t)
	ctx := context.Background()
	yesNo := f.create(t, func(c *CreateDecisionCommand) { c.Kind = "yes_no"; c.Options = nil; c.DedupeKey = "yn" }).Card
	choice := f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = "ch" }).Card
	for _, card := range []DecisionCardView{yesNo, choice} {
		if !card.AllowCustomAnswer {
			t.Fatalf("%s (%s) does not take free text by default", card.Ref, card.Kind)
		}
		answered, err := f.service.Answer(ctx, AnswerDecisionCommand{Ref: DecisionRef{ID: card.ID}, Mode: "text", Text: "depende do prazo", Authorization: decisionHuman})
		if err != nil {
			t.Fatalf("%s text answer: %v", card.Ref, err)
		}
		if a := answered.Answers[0]; a.OptionID != "" || a.OptionLabel != "" || a.Text != "depende do prazo" {
			t.Fatalf("%s answer = %+v (text turned into an option)", card.Ref, a)
		}
	}

	strict := false
	locked := f.create(t, func(c *CreateDecisionCommand) { c.DedupeKey = "strict"; c.AllowCustomAnswer = &strict }).Card
	if locked.AllowCustomAnswer {
		t.Fatalf("strict card = %+v", locked)
	}
	if _, err := f.service.Answer(ctx, AnswerDecisionCommand{Ref: DecisionRef{ID: locked.ID}, Mode: "text", Text: "outra coisa", Authorization: decisionHuman}); ErrorCode(err) != "decision_custom_answer_refused" {
		t.Fatalf("text on a strict choice err = %v", err)
	}
	if _, err := f.service.Answer(ctx, AnswerDecisionCommand{Ref: DecisionRef{ID: locked.ID}, Mode: "option", OptionID: "1", Authorization: decisionHuman}); err != nil {
		t.Fatalf("option on a strict choice: %v", err)
	}
	// An open card is always text, whatever the flag says.
	open := f.create(t, func(c *CreateDecisionCommand) {
		c.Kind = "open"
		c.Options = nil
		c.DedupeKey = "open"
		c.AllowCustomAnswer = &strict
	}).Card
	if !open.AllowCustomAnswer {
		t.Fatalf("open card refuses text: %+v", open)
	}
}
