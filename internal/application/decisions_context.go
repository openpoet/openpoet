package application

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"openpoet/internal/database"
)

// Context requests, skipping and decks.
//
// A context request is the person saying "I can't decide this yet: tell me
// X". It is not an answer: the card does not close. It leaves the queue
// (status snoozed) and the request goes to the owner, which acknowledges it
// (received) and sends the card back by updating its context, link, artifact
// or reply. A card whose owner does not acknowledge within 30 minutes, or
// does not bring the context within 24 hours of acknowledging, comes back on
// its own with the priority it had.
//
// Skipping puts the card on the desk at the back of the deck: the cards not
// skipped in this round come first. An urgent card (urgency now, or due
// within 24 hours) comes back after the next three cards instead. When only
// skipped cards are left, the round closes and the usual order applies again.
//
// A deck is a named filter over the open cards, so a card is in every deck it
// matches: all, urgent, quick, important, waiting (cards out of the queue),
// skipped, and one deck per front ("front:<name>").

const (
	decisionContextAckWindow    = 30 * time.Minute
	decisionContextReturnWindow = 24 * time.Hour
	maxDecisionContextReply     = 700
	decisionSkipHoldUrgent      = 3
	decisionWakeInterval        = 30 * time.Second

	DecisionDeckAll       = "all"
	DecisionDeckUrgent    = "urgent"
	DecisionDeckQuick     = "quick"
	DecisionDeckImportant = "important"
	DecisionDeckWaiting   = "waiting"
	DecisionDeckSkipped   = "skipped"
	decisionDeckFront     = "front:"

	// Context delivery states.
	DecisionContextDelivered = "delivered"
	DecisionContextFailed    = "failed"
	DecisionContextEventOnly = "event_only"

	// DecisionEventContextDelivery is a UI refresh signal, not an outbox
	// event: how a context request reached the owner changed.
	DecisionEventContextDelivery = "decision.context_delivery"
)

var decisionSystemAuthorization = ActionAuthorization{Actor: Actor{Type: "system", ID: "decision-queue"}, Reason: "decision queue"}

type RequestDecisionContextCommand struct {
	Ref             DecisionRef
	ExpectedVersion *int64
	Text            string
	FromAudio       bool
	Channel         string
	Authorization   ActionAuthorization
}

type SkipDecisionCommand struct {
	// Ref is the card to skip; empty skips the card on the desk.
	Ref DecisionRef
	// Deck is where the next card comes from (all by default).
	Deck          string
	Via           string
	Authorization ActionAuthorization
}

// DecisionSkipResult is the skipped card and the desk after it.
type DecisionSkipResult struct {
	Skipped DecisionCardView  `json:"skipped"`
	Desk    *DecisionDeskView `json:"desk"`
}

type MarkDecisionCommand struct {
	Ref           DecisionRef
	Important     bool
	Authorization ActionAuthorization
}

// DecisionDeckCount is one deck and how many open cards it has. Flow decks
// feed the desk one card at a time; list decks (waiting, skipped) are browsed.
type DecisionDeckCount struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Count int    `json:"count"`
	Flow  bool   `json:"flow"`
}

// DecisionDeck is a parsed deck name.
type DecisionDeck struct {
	id     string
	front  string
	effort string
}

// ParseDecisionDeck accepts all (or empty), urgent, quick, important,
// waiting, skipped and front:<name>, plus the Portuguese names.
func ParseDecisionDeck(value string) (DecisionDeck, error) {
	raw := strings.TrimSpace(value)
	lower := strings.ToLower(raw)
	switch lower {
	case "", DecisionDeckAll, "todos", "todas":
		return DecisionDeck{id: DecisionDeckAll}, nil
	case DecisionDeckUrgent, "urgentes", "urgente":
		return DecisionDeck{id: DecisionDeckUrgent}, nil
	case DecisionDeckQuick, "rapidos", "rápidos", "rapidas", "rápidas":
		return DecisionDeck{id: DecisionDeckQuick, effort: "quick"}, nil
	case DecisionDeckImportant, "importantes":
		return DecisionDeck{id: DecisionDeckImportant}, nil
	case DecisionDeckWaiting, "em_espera", "espera":
		return DecisionDeck{id: DecisionDeckWaiting}, nil
	case DecisionDeckSkipped, "pulados":
		return DecisionDeck{id: DecisionDeckSkipped}, nil
	}
	if strings.HasPrefix(lower, decisionDeckFront) {
		front := strings.TrimSpace(raw[len(decisionDeckFront):])
		if front != "" && len(front) <= 4*maxDecisionFrontRunes {
			return DecisionDeck{id: decisionDeckFront + front, front: front}, nil
		}
	}
	return DecisionDeck{}, validationError("decision_deck_invalid", "deck must be all, urgent, quick, important, waiting, skipped or front:<name>")
}

// ID returns the canonical deck name.
func (d DecisionDeck) ID() string { return d.id }

func decisionUrgentBy(now time.Time) time.Time { return now.Add(decisionUrgentWindow) }

func decisionCardUrgent(card *database.DecisionCard, now time.Time) bool {
	return card.Urgency == "now" || (card.DueAt.Valid && !card.DueAt.Time.After(decisionUrgentBy(now)))
}

// matches reports whether a card meets the deck's criteria, whatever its
// status (used for the card on the desk).
func (d DecisionDeck) matches(card *database.DecisionCard, now time.Time) bool {
	if d.effort != "" && card.Effort != d.effort {
		return false
	}
	switch d.id {
	case DecisionDeckUrgent:
		return decisionCardUrgent(card, now)
	case DecisionDeckImportant:
		return card.Important
	}
	if d.front != "" {
		return card.Front == d.front
	}
	return true
}

// contains reports whether an open card is listed in the deck.
func (d DecisionDeck) contains(card *database.DecisionCard, now time.Time) bool {
	switch d.id {
	case DecisionDeckWaiting:
		return card.Status == "snoozed"
	case DecisionDeckSkipped:
		return card.Status == "queued" && card.SkippedAt.Valid
	}
	if card.Status != "queued" && card.Status != "on_desk" {
		return false
	}
	return d.matches(card, now)
}

// filter is the deck as a queue filter. The list decks feed the desk like
// "all".
func (d DecisionDeck) filter(now time.Time) database.DecisionDeckFilter {
	filter := database.DecisionDeckFilter{Effort: d.effort, Front: d.front}
	switch d.id {
	case DecisionDeckUrgent:
		filter.Urgent, filter.UrgentBy = true, decisionUrgentBy(now)
	case DecisionDeckImportant:
		filter.Important = true
	}
	return filter
}

// headOfDeck returns the next card of a deck, other than exclude when there
// is another one. When only skipped cards are left the round closes first.
func (s *DecisionService) headOfDeck(ctx context.Context, tx *database.DecisionTx, deck DecisionDeck, exclude string, now time.Time) (*database.DecisionCard, error) {
	filter := deck.filter(now)
	filter.ExcludeID = exclude
	head, err := tx.HeadOfDeck(ctx, filter)
	if err != nil {
		return nil, err
	}
	if head != nil && !head.SkippedAt.Valid {
		return head, nil
	}
	if err := tx.CloseSkipRound(ctx, deck.filter(now)); err != nil {
		return nil, err
	}
	if head == nil && exclude != "" {
		filter.ExcludeID = ""
	}
	return tx.HeadOfDeck(ctx, filter)
}

func decisionDeckCounts(cards []database.DecisionCard, now time.Time) []DecisionDeckCount {
	decks := []DecisionDeckCount{
		{ID: DecisionDeckAll, Label: "All", Flow: true},
		{ID: DecisionDeckUrgent, Label: "Urgent", Flow: true},
		{ID: DecisionDeckQuick, Label: "Quick", Flow: true},
		{ID: DecisionDeckImportant, Label: "Important", Flow: true},
		{ID: DecisionDeckWaiting, Label: "Waiting"},
		{ID: DecisionDeckSkipped, Label: "Skipped"},
	}
	parsed := make([]DecisionDeck, len(decks))
	for i, deck := range decks {
		parsed[i], _ = ParseDecisionDeck(deck.ID)
	}
	fronts := map[string]int{}
	for i := range cards {
		card := &cards[i]
		for j := range decks {
			if parsed[j].contains(card, now) {
				decks[j].Count++
			}
		}
		if card.Front != "" && (card.Status == "queued" || card.Status == "on_desk") {
			fronts[card.Front]++
		}
	}
	names := make([]string, 0, len(fronts))
	for name := range fronts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		decks = append(decks, DecisionDeckCount{ID: decisionDeckFront + name, Label: name, Count: fronts[name], Flow: true})
	}
	return decks
}

// contextEvent is an event decided while merging an update, appended after
// the update itself.
type contextEvent struct {
	name    string
	payload map[string]any
}

// applyContextUpdate merges the context request fields of an update: the
// acknowledgement, the reply, and the return of a card that waits for
// context when the owner brought something (unless Hold).
func (s *DecisionService) applyContextUpdate(card, next *database.DecisionCard, command UpdateDecisionCommand, now time.Time, events *[]contextEvent) ([]string, error) {
	var fields []string
	awaiting := card.AwaitingContext()
	if (command.Received || command.ContextReply != nil) && !card.ContextRequestedAt.Valid {
		return nil, validationError("decision_no_context_request", "the card has no context request: received and context_reply answer one")
	}
	if command.Received && awaiting && !card.ContextReceivedAt.Valid {
		next.ContextReceivedAt = sql.NullTime{Time: now, Valid: true}
		next.ContextReturnBy = sql.NullTime{Time: now.Add(decisionContextReturnWindow), Valid: true}
		if next.Status == "snoozed" {
			next.SnoozedUntil = next.ContextReturnBy
		}
		fields = append(fields, "context_received")
		*events = append(*events, contextEvent{DecisionEventContextReceived, map[string]any{
			"received_at": now, "return_by": next.ContextReturnBy.Time,
		}})
	}
	if command.ContextReply != nil {
		reply, err := decisionText(*command.ContextReply, "context_reply", 0, maxDecisionContextReply)
		if err != nil {
			return nil, err
		}
		if reply != card.ContextReply {
			next.ContextReply = reply
			fields = append(fields, "context_reply")
		}
	}
	brought := []string{}
	for _, field := range []struct {
		name    string
		changed bool
	}{
		{"context", next.Context != card.Context},
		{"link", next.LinkURL != card.LinkURL},
		{"artifact_id", next.ArtifactID != card.ArtifactID},
		{"context_reply", next.ContextReply != card.ContextReply},
	} {
		if field.changed {
			brought = append(brought, field.name)
		}
	}
	if awaiting && !command.Hold && len(brought) > 0 {
		if !next.ContextReceivedAt.Valid {
			next.ContextReceivedAt = sql.NullTime{Time: now, Valid: true}
		}
		next.ContextReturnedAt = sql.NullTime{Time: now, Valid: true}
		next.ContextReturnReason = "updated"
		next.ContextReturnBy = sql.NullTime{}
		if next.Status == "snoozed" {
			// Back to the queue with the priority it had (queued_at kept).
			next.Status = "queued"
			next.SnoozedUntil = sql.NullTime{}
		}
		fields = append(fields, "context_returned")
		*events = append(*events, contextEvent{DecisionEventContextReturned, map[string]any{
			"reason": "updated", "changed_fields": brought, "context_reply": next.ContextReply,
			"context": next.Context, "link": next.LinkURL, "artifact_id": next.ArtifactID,
		}})
	}
	return fields, nil
}

// RequestContext records that the person needs more context before deciding
// and takes the card out of the queue until the owner brings it. It never
// answers the card.
func (s *DecisionService) RequestContext(ctx context.Context, command RequestDecisionContextCommand) (*DecisionCardView, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	channel, err := decisionChannel(command.Channel, command.Authorization)
	if err != nil {
		return nil, err
	}
	text, err := decisionText(command.Text, "text", 1, maxDecisionAnswerRunes)
	if err != nil {
		return nil, err
	}
	var view *DecisionCardView
	var changes []DecisionChange
	err = s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		now := database.DecisionTime(s.now())
		if err := s.wake(ctx, tx, now, &changes); err != nil {
			return err
		}
		card, err := loadDecisionCardOrDesk(ctx, tx, command.Ref)
		if err != nil {
			return err
		}
		if err := requireDecisionOpen(card); err != nil {
			return err
		}
		if command.ExpectedVersion != nil && *command.ExpectedVersion != card.Version {
			return conflictError("decision_version_conflict", fmt.Sprintf("the card is at version %d", card.Version))
		}
		if card.OwnerType == DecisionOwnerUser || !card.ContextRequestable {
			return validationError("decision_context_unsupported", fmt.Sprintf("D-%d has no owner that can be asked for context", card.Number))
		}
		if card.AwaitingContext() {
			return conflictError("decision_context_already_requested", fmt.Sprintf("D-%d already waits for the context you asked for", card.Number))
		}
		previous := card.Version
		returnBy := now.Add(decisionContextAckWindow)
		card.Status = "snoozed"
		card.SnoozedUntil = sql.NullTime{Time: returnBy, Valid: true}
		card.SkippedAt, card.SkipHold = sql.NullTime{}, 0
		card.ContextRequest = text
		card.ContextRequestFromAudio = command.FromAudio
		card.ContextRequestChannel = channel
		card.ContextRequestedBy = command.Authorization.Actor.eventValue()
		card.ContextRequestedAt = sql.NullTime{Time: now, Valid: true}
		card.ContextRequestCount++
		card.ContextDelivery = ""
		if card.OwnerType == DecisionOwnerAutomationClient {
			card.ContextDelivery = DecisionContextEventOnly
		}
		card.ContextReceivedAt = sql.NullTime{}
		card.ContextReturnBy = sql.NullTime{Time: returnBy, Valid: true}
		card.ContextReply = ""
		card.ContextReturnedAt = sql.NullTime{}
		card.ContextReturnReason = ""
		card.Version++
		card.UpdatedAt = now
		if err := tx.UpdateCard(ctx, card, previous); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, DecisionEventContextRequested, card, command.Authorization, map[string]any{
			"request": map[string]any{
				"text": text, "from_audio": command.FromAudio, "channel": channel,
				"requested_by": card.ContextRequestedBy, "requested_at": now,
			},
			"request_count": card.ContextRequestCount, "return_by": returnBy,
			"kind": card.Kind, "front": card.Front, "context": card.Context, "link": card.LinkURL, "artifact_id": card.ArtifactID,
			"options": decodeDecisionOptions(card.OptionsJSON), "recommended": card.Recommended, "authorizes": card.Authorizes,
		}); err != nil {
			return err
		}
		v := decisionView(*card, nil, s.now())
		view = &v
		changes = append(changes, DecisionChange{Event: DecisionEventContextRequested, Card: v, Authorization: command.Authorization})
		return nil
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return view, nil
}

// Skip puts a card at the back of the deck and the next card on the desk. A
// card that waits for context (opened from the waiting deck) goes back to
// waiting instead.
func (s *DecisionService) Skip(ctx context.Context, command SkipDecisionCommand) (*DecisionSkipResult, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	deck, err := ParseDecisionDeck(command.Deck)
	if err != nil {
		return nil, err
	}
	via, err := decisionChannel(command.Via, command.Authorization)
	if err != nil {
		return nil, err
	}
	var skipped DecisionCardView
	var changes []DecisionChange
	err = s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		now := database.DecisionTime(s.now())
		if err := s.wake(ctx, tx, now, &changes); err != nil {
			return err
		}
		card, err := loadDecisionCardOrDesk(ctx, tx, command.Ref)
		if err != nil {
			return err
		}
		if err := requireDecisionOpen(card); err != nil {
			return err
		}
		if card.Status == "snoozed" {
			return conflictError("decision_not_in_queue", fmt.Sprintf("D-%d is not in the queue", card.Number))
		}
		previous := card.Version
		event, payload := DecisionEventSkipped, map[string]any{}
		if card.AwaitingContext() && card.ContextReturnBy.Valid && card.ContextReturnBy.Time.After(now) {
			card.Status = "snoozed"
			card.SnoozedUntil = card.ContextReturnBy
			event, payload = DecisionEventSnoozed, map[string]any{"until": card.ContextReturnBy.Time, "awaiting_context": true}
		} else {
			card.Status = "queued"
			card.SkipCount++
			card.SkippedAt = sql.NullTime{Time: now, Valid: true}
			card.SkipHold = 0
			if decisionCardUrgent(card, now) {
				card.SkipHold = decisionSkipHoldUrgent
			}
			payload = map[string]any{"skip_count": card.SkipCount, "hold": card.SkipHold, "deck": deck.id}
		}
		card.Version++
		card.UpdatedAt = now
		if err := tx.UpdateCard(ctx, card, previous); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, event, card, command.Authorization, payload); err != nil {
			return err
		}
		skipped = decisionView(*card, nil, s.now())
		changes = append(changes, DecisionChange{Event: event, Card: skipped, Authorization: command.Authorization})
		desk, err := tx.DeskCard(ctx)
		if err != nil {
			return err
		}
		if desk != nil {
			return nil
		}
		head, err := s.headOfDeck(ctx, tx, deck, card.ID, now)
		if err != nil || head == nil {
			return err
		}
		if head.ID == card.ID {
			// The only card of the deck: it comes back as it is now.
			head = card
			if fresh, err := tx.GetCard(ctx, card.ID); err == nil && fresh != nil {
				head = fresh
			}
		}
		return s.present(ctx, tx, head, nil, via, command.Authorization, now, &changes)
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	desk, err := s.Desk(ctx)
	if err != nil {
		return nil, err
	}
	return &DecisionSkipResult{Skipped: skipped, Desk: desk}, nil
}

// Mark sets or clears the person's "important" star on an open card.
func (s *DecisionService) Mark(ctx context.Context, command MarkDecisionCommand) (*DecisionCardView, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	var view *DecisionCardView
	var changes []DecisionChange
	err := s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		now := database.DecisionTime(s.now())
		card, err := loadDecisionCard(ctx, tx, command.Ref)
		if err != nil {
			return err
		}
		if err := requireDecisionOpen(card); err != nil {
			return err
		}
		if card.Important != command.Important {
			previous := card.Version
			card.Important = command.Important
			card.Version++
			card.UpdatedAt = now
			if err := tx.UpdateCard(ctx, card, previous); err != nil {
				return err
			}
			if err := s.appendEvent(ctx, tx, DecisionEventUpdated, card, command.Authorization, map[string]any{
				"fields": []string{"important"}, "important": card.Important,
			}); err != nil {
				return err
			}
			changes = append(changes, DecisionChange{Event: DecisionEventUpdated, Card: decisionView(*card, nil, s.now()), Fields: []string{"important"}})
		}
		v := decisionView(*card, nil, s.now())
		view = &v
		return nil
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return view, nil
}

// wake returns the snoozed cards whose time has come to the queue; a card
// that waited for context in vain comes back with a context_returned event.
func (s *DecisionService) wake(ctx context.Context, tx *database.DecisionTx, now time.Time, changes *[]DecisionChange) error {
	cards, err := tx.WakeSnoozed(ctx, now)
	if err != nil {
		return err
	}
	for i := range cards {
		card := &cards[i]
		if !card.ContextReturnedAt.Valid || !card.ContextReturnedAt.Time.Equal(now) {
			continue
		}
		if card.ContextReturnReason != "not_received" && card.ContextReturnReason != "timeout" {
			continue
		}
		if err := s.appendEvent(ctx, tx, DecisionEventContextReturned, card, decisionSystemAuthorization, map[string]any{
			"reason": card.ContextReturnReason, "changed_fields": []string{},
		}); err != nil {
			return err
		}
		*changes = append(*changes, DecisionChange{Event: DecisionEventContextReturned, Card: decisionView(*card, nil, s.now()), Authorization: decisionSystemAuthorization})
	}
	return nil
}

// Wake runs the snooze clock once: snoozed cards whose time has come go back
// to the queue.
func (s *DecisionService) Wake(ctx context.Context) error {
	var changes []DecisionChange
	err := s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		return s.wake(ctx, tx, database.DecisionTime(s.now()), &changes)
	})
	if err != nil {
		return err
	}
	s.emit(ctx, changes)
	return nil
}

// RunWaker runs Wake every 30 seconds until ctx ends, so a card waiting for
// context comes back on time even when nobody touches the queue.
func (s *DecisionService) RunWaker(ctx context.Context) {
	ticker := time.NewTicker(decisionWakeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.Wake(ctx); err != nil {
				log.Printf("[decisions] waking snoozed cards failed: %v", err)
			}
		}
	}
}

// RecordContextDelivery records how the context request made at requestedAt
// reached the owner (delivered or failed). A newer request is left alone.
func (s *DecisionService) RecordContextDelivery(ctx context.Context, cardID string, requestedAt time.Time, delivery string) error {
	var changes []DecisionChange
	err := s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		updated, err := tx.SetContextDelivery(ctx, cardID, delivery, requestedAt)
		if err != nil || !updated {
			return err
		}
		card, err := tx.GetCard(ctx, cardID)
		if err != nil || card == nil {
			return err
		}
		changes = append(changes, DecisionChange{Event: DecisionEventContextDelivery, Card: decisionView(*card, nil, s.now())})
		return nil
	})
	if err != nil {
		return err
	}
	s.emit(ctx, changes)
	return nil
}

// ReturnWithQuestion is for cards made from a session's pending question:
// after a context request the session answers and asks again, and the new
// question brings the same card (D-N) back to the queue instead of a new
// one. It reports false when the owner has no card waiting for context.
func (s *DecisionService) ReturnWithQuestion(ctx context.Context, command CreateDecisionCommand) (bool, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return false, err
	}
	incoming, err := s.validateNewCard(command)
	if err != nil {
		return false, err
	}
	returned := false
	var changes []DecisionChange
	err = s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		returned = false
		now := database.DecisionTime(s.now())
		cards, err := tx.ListCards(ctx, database.DecisionCardFilter{
			Statuses: decisionOpenStatuses, OwnerType: incoming.OwnerType, OwnerID: incoming.OwnerID,
		})
		if err != nil {
			return err
		}
		var card *database.DecisionCard
		for i := range cards {
			if cards[i].Source == incoming.Source && cards[i].AwaitingContext() {
				card = &cards[i]
				break
			}
		}
		if card == nil {
			return nil
		}
		next := *card
		next.Question, next.Context, next.Kind = incoming.Question, incoming.Context, incoming.Kind
		next.OptionsJSON, next.Recommended, next.DedupeKey = incoming.OptionsJSON, incoming.Recommended, incoming.DedupeKey
		next.Authorizes, next.ContextRequestable = incoming.Authorizes, incoming.ContextRequestable
		if !next.ContextReceivedAt.Valid {
			next.ContextReceivedAt = sql.NullTime{Time: now, Valid: true}
		}
		next.ContextReturnedAt = sql.NullTime{Time: now, Valid: true}
		next.ContextReturnReason = "reasked"
		next.ContextReturnBy = sql.NullTime{}
		if next.Status == "snoozed" {
			next.Status = "queued"
			next.SnoozedUntil = sql.NullTime{}
		}
		fields := []string{"question", "options", "context", "context_returned"}
		if err := s.writeUpdate(ctx, tx, card, &next, fields, command.Authorization, now, &changes); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, DecisionEventContextReturned, &next, command.Authorization, map[string]any{
			"reason": "reasked", "changed_fields": []string{"question", "options", "context"}, "context": next.Context,
		}); err != nil {
			return err
		}
		changes = append(changes, DecisionChange{Event: DecisionEventContextReturned, Card: decisionView(next, nil, s.now()), Authorization: command.Authorization})
		returned = true
		return nil
	})
	if err != nil {
		return false, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return returned, nil
}

// CancelStaleBySource is CancelOpenBySource that can keep the cards waiting
// for context: a running session that answered a context request no longer
// shows the question, but its card waits for the question to come again.
func (s *DecisionService) CancelStaleBySource(ctx context.Context, owner DecisionOwner, source, keep, reason string, keepAwaiting bool, authorization ActionAuthorization) error {
	cards, err := s.store.ListDecisionCards(ctx, database.DecisionCardFilter{
		Statuses: decisionOpenStatuses, OwnerType: owner.Type, OwnerID: owner.ID,
	})
	if err != nil {
		return err
	}
	for _, card := range cards {
		if card.Source != source || (keep != "" && card.DedupeKey == keep) || (keepAwaiting && card.AwaitingContext()) {
			continue
		}
		// The cards were selected by owner, so the monitor (a system actor)
		// cancels them on the owner's behalf.
		if _, err := s.cancel(ctx, CancelDecisionCommand{Ref: DecisionRef{ID: card.ID}, Reason: reason, Authorization: authorization}, &owner); err != nil &&
			!ErrorIsKind(err, ErrorConflict) && !ErrorIsKind(err, ErrorNotFound) {
			return err
		}
	}
	return nil
}

// CancelOpenByKey cancels the open cards of an owner with one dedupe key.
// The artifact monitor uses it when an artifact no longer has questions
// waiting for the person.
func (s *DecisionService) CancelOpenByKey(ctx context.Context, owner DecisionOwner, dedupeKey, reason string, authorization ActionAuthorization) error {
	if strings.TrimSpace(dedupeKey) == "" {
		return nil
	}
	cards, err := s.store.ListDecisionCards(ctx, database.DecisionCardFilter{
		Statuses: decisionOpenStatuses, OwnerType: owner.Type, OwnerID: owner.ID,
	})
	if err != nil {
		return err
	}
	for _, card := range cards {
		if card.DedupeKey != dedupeKey {
			continue
		}
		if _, err := s.cancel(ctx, CancelDecisionCommand{Ref: DecisionRef{ID: card.ID}, Reason: reason, Authorization: authorization}, &owner); err != nil &&
			!ErrorIsKind(err, ErrorConflict) && !ErrorIsKind(err, ErrorNotFound) {
			return err
		}
	}
	return nil
}

// RefreshDecisionCommand is what a monitor rewrites in the open card it
// keeps for one thing (an artifact): the question, the context, the options
// of a choice card, the recommended option and the origin reference. A nil
// field is kept.
type RefreshDecisionCommand struct {
	Question    *string
	Context     *string
	Options     []DecisionOptionInput
	Recommended *string
	OriginRef   *string
	// Monitor has the meaning it has in CreateDecisionCommand.
	Monitor bool
}

// RefreshOpenByKey rewrites, in place, the open card of an owner with a
// dedupe key, so the thing it asks about can change without a second card.
// It returns false when no card of that key is open. The card keeps its
// number, its place in the queue and its kind; a card on the desk stays
// there with the new text. It is meant for the monitors that own cards on
// behalf of a session (the authorization is a system actor), like
// CancelOpenByKey.
func (s *DecisionService) RefreshOpenByKey(ctx context.Context, owner DecisionOwner, dedupeKey string, command RefreshDecisionCommand, authorization ActionAuthorization) (bool, error) {
	if strings.TrimSpace(dedupeKey) == "" {
		return false, nil
	}
	if err := requireActionActor(authorization); err != nil {
		return false, err
	}
	limits := decisionLimitsFor(command.Monitor, authorization.Actor)
	found := false
	var changes []DecisionChange
	err := s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		found = false
		card, err := tx.GetOpenCardByDedupe(ctx, owner.Type, owner.ID, dedupeKey)
		if err != nil || card == nil {
			return err
		}
		found = true
		next := *card
		var fields []string
		if command.Question != nil {
			question, err := decisionText(*command.Question, "question", 1, maxDecisionQuestionRunes)
			if err != nil {
				return err
			}
			if question != card.Question {
				next.Question = question
				fields = append(fields, "question")
			}
		}
		if command.Context != nil {
			text, err := decisionText(*command.Context, "context", minDecisionContextRunes, limits.context)
			if err != nil {
				return err
			}
			if text != card.Context {
				next.Context = text
				fields = append(fields, "context")
			}
		}
		options := decodeDecisionOptions(card.OptionsJSON)
		if command.Options != nil {
			if card.Kind != "choice" {
				return validationError("decision_options_invalid", "only a choice card has options to rewrite")
			}
			normalized, err := decisionOptions(card.Kind, command.Options, limits)
			if err != nil {
				return err
			}
			encoded, err := json.Marshal(normalized)
			if err != nil {
				return err
			}
			if string(encoded) != card.OptionsJSON {
				next.OptionsJSON = string(encoded)
				options = normalized
				fields = append(fields, "options")
			}
		}
		if command.Recommended != nil || command.Options != nil {
			value := card.Recommended
			if command.Recommended != nil {
				value = *command.Recommended
			}
			recommended, err := decisionRecommended(options, value)
			if err != nil {
				return err
			}
			if recommended != card.Recommended {
				next.Recommended = recommended
				fields = append(fields, "recommended")
			}
		}
		if command.OriginRef != nil {
			originRef, err := decisionPlainText(*command.OriginRef, "origin_ref", maxDecisionRefRunes)
			if err != nil {
				return err
			}
			if originRef != card.OriginRef {
				next.OriginRef = originRef
				fields = append(fields, "origin_ref")
			}
		}
		if len(fields) == 0 {
			return nil
		}
		return s.writeUpdate(ctx, tx, card, &next, fields, authorization, database.DecisionTime(s.now()), &changes)
	})
	if err != nil {
		return found, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return found, nil
}
