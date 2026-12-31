package application

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"openpoet/internal/database"
)

// Decision queue: questions for the human, one card on the desk at a time,
// ordered by urgency, due date and the effort of answering. Owners (an
// automation client, a session, the user) create, update and cancel their
// cards; the human answers through the web UI or an automation client acting
// as a channel (WhatsApp). Every change is an event in the outbox.

const (
	DecisionEventCreated      = "decision.created"
	DecisionEventUpdated      = "decision.updated"
	DecisionEventPresented    = "decision.presented"
	DecisionEventSnoozed      = "decision.snoozed"
	DecisionEventAnswered     = "decision.answered"
	DecisionEventComplemented = "decision.complemented"
	DecisionEventCancelled    = "decision.cancelled"
	// A context request: the person asks the owner for what is missing
	// instead of deciding. It is never an answer and authorizes nothing.
	DecisionEventContextRequested = "decision.context_requested"
	DecisionEventContextReceived  = "decision.context_received"
	DecisionEventContextReturned  = "decision.context_returned"
	DecisionEventSkipped          = "decision.skipped"
	// DecisionEventDeclined: the person deleted the card without answering.
	// It is not an answer, not a withdrawal by the owner, and authorizes
	// nothing.
	DecisionEventDeclined = "decision.declined"

	// DecisionStatusDeclined is the status shown for a declined card (stored
	// as cancelled with declined = 1).
	DecisionStatusDeclined = "declined"
	// DecisionDeclinedMessage is what the owner is told.
	DecisionDeclinedMessage = "Card excluído pelo usuário: ele optou por não responder."

	decisionAggregateType = "decision_card"

	DecisionOwnerAutomationClient = "automation_client"
	DecisionOwnerSession          = "session"
	DecisionOwnerUser             = "user"

	maxDecisionQuestionRunes  = MaxDecisionQuestionRunes
	minDecisionContextRunes   = 40
	maxDecisionContextRunes   = 700
	maxDecisionFrontRunes     = 80
	maxDecisionLabelRunes     = 120
	maxDecisionConsequence    = 300
	maxDecisionShortTextRunes = 300
	maxDecisionRefRunes       = 200
	maxDecisionAnswerRunes    = 4000
	maxDecisionLinkBytes      = 2000
	maxDecisionReadMinutes    = 600
	minDecisionOptions        = 2
	maxDecisionOptions        = 5
	maxOpenUrgentPerOwner     = 3
	decisionUrgentWindow      = 24 * time.Hour
	decisionComplementWindow  = 10 * time.Minute
	defaultDecisionSnooze     = 4 * time.Hour
	maxDecisionSnooze         = 30 * 24 * time.Hour
)

var (
	decisionOptionIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	decisionAgentPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,63}$`)
	decisionRefPattern      = regexp.MustCompile(`^(?i)d-?([0-9]{1,9})$`)
	decisionChannelPattern  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

	decisionKinds = map[string]string{
		"choice": "choice", "escolha": "choice",
		"yes_no": "yes_no", "sim_nao": "yes_no", "sim_não": "yes_no",
		"open": "open", "aberta": "open",
		"read": "read", "leitura": "read",
	}
	decisionUrgencies = map[string]string{
		"now": "now", "agora": "now",
		"today": "today", "hoje": "today",
		"week": "week", "semana": "week",
		"whenever": "whenever", "quando_der": "whenever",
	}
	decisionEfforts = map[string]string{
		"quick": "quick", "rapido": "quick", "rápido": "quick",
		"medium": "medium", "medio": "medium", "médio": "medium",
		"long": "long", "longo": "long",
	}
	decisionOpenStatuses = []string{"queued", "on_desk", "snoozed"}
)

// DecisionStore is the persistence the decision service needs.
// *database.DB satisfies it.
type DecisionStore interface {
	WithDecisionTx(ctx context.Context, fn func(*database.DecisionTx) error) error
	GetDecisionCard(ctx context.Context, id string, number int64) (*database.DecisionCard, error)
	ListDecisionCards(ctx context.Context, filter database.DecisionCardFilter) ([]database.DecisionCard, error)
	ListDecisionAnswers(ctx context.Context, cardID string) ([]database.DecisionCardAnswer, error)
	DecisionQueueCounts(ctx context.Context) (database.DecisionQueueCounts, error)
}

// DecisionChange is one committed change, handed to the effects after the
// transaction: UI refresh, push for urgent cards, delivery of the answer to
// the owning session.
type DecisionChange struct {
	Event     string
	Card      DecisionCardView
	Answer    *DecisionAnswerView
	Displaced string
	Fields    []string
	// Authorization is who made the change (the person answering, for
	// decision.answered), so an effect acting on it keeps the same principal.
	Authorization ActionAuthorization
}

// DecisionEffects receives committed changes. Implementations must not block.
type DecisionEffects interface {
	DecisionChanged(ctx context.Context, change DecisionChange)
}

type DecisionService struct {
	store   DecisionStore
	effects DecisionEffects
	now     func() time.Time
	stale   DecisionStaleCheck
}

// DecisionStaleCheck tells why an open card no longer needs the person (the
// session that would get the answer is closed, the question it asks was
// answered elsewhere), or "" while it still does. It runs outside the
// decision transaction, so it may read other services.
type DecisionStaleCheck func(ctx context.Context, card DecisionCardView) string

// decisionStaleActor is who cancels a card the stale check retires.
var decisionStaleActor = ActionAuthorization{Actor: Actor{Type: "system", ID: "decision-desk-check"}, Reason: "card no longer needs the person"}

func NewDecisionService(store DecisionStore, effects DecisionEffects) *DecisionService {
	return &DecisionService{store: store, effects: effects, now: time.Now}
}

func (s *DecisionService) CapabilityServiceName() CapabilityServiceName {
	return "decision_queue"
}

// SetClock replaces the clock (tests).
func (s *DecisionService) SetClock(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// SetStaleCheck installs the check that runs before a card goes to the desk.
func (s *DecisionService) SetStaleCheck(check DecisionStaleCheck) {
	s.stale = check
}

// retireStale cancels, with the check's reason, every open card of a
// session that the stale check says no longer needs the person, so that
// Next and Open never put one on the desk. Only session cards are checked:
// those are the ones whose question or recipient can go away on their own.
func (s *DecisionService) retireStale(ctx context.Context) {
	if s.stale == nil {
		return
	}
	cards, err := s.store.ListDecisionCards(ctx, database.DecisionCardFilter{Statuses: decisionOpenStatuses, OwnerType: DecisionOwnerSession})
	if err != nil {
		return
	}
	now := s.now()
	for _, card := range cards {
		view := decisionView(card, nil, now)
		reason := strings.TrimSpace(s.stale(ctx, view))
		if reason == "" {
			continue
		}
		owner := view.Owner
		// A card closed meanwhile (conflict, not found) is what we wanted.
		_, _ = s.cancel(ctx, CancelDecisionCommand{Ref: DecisionRef{ID: card.ID}, Reason: reason, Authorization: decisionStaleActor}, &owner)
	}
}

// SetEffects replaces the effects receiver.
func (s *DecisionService) SetEffects(effects DecisionEffects) {
	s.effects = effects
}

// DecisionOwner identifies who created a card and receives its answer.
type DecisionOwner struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Agent string `json:"agent,omitempty"`
}

type DecisionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Consequence string `json:"consequence,omitempty"`
}

type DecisionAnswerView struct {
	Kind        string    `json:"kind"`
	OptionID    string    `json:"option_id,omitempty"`
	OptionLabel string    `json:"option_label,omitempty"`
	Text        string    `json:"text,omitempty"`
	FromAudio   bool      `json:"from_audio"`
	Channel     string    `json:"channel"`
	AnsweredBy  string    `json:"answered_by"`
	CreatedAt   time.Time `json:"created_at"`
}

type DecisionCardView struct {
	ID           string           `json:"id"`
	Number       int64            `json:"number"`
	Ref          string           `json:"ref"`
	Owner        DecisionOwner    `json:"owner"`
	ProjectID    *int64           `json:"project_id,omitempty"`
	Front        string           `json:"front"`
	Question     string           `json:"question"`
	Context      string           `json:"context"`
	Kind         string           `json:"kind"`
	Options      []DecisionOption `json:"options"`
	Recommended  string           `json:"recommended,omitempty"`
	Link         string           `json:"link,omitempty"`
	ArtifactID   string           `json:"artifact_id,omitempty"`
	ReadMinutes  int              `json:"read_minutes,omitempty"`
	Urgency      string           `json:"urgency"`
	Effort       string           `json:"effort"`
	DueAt        *time.Time       `json:"due_at,omitempty"`
	Overdue      bool             `json:"overdue"`
	Blocks       string           `json:"blocks,omitempty"`
	Authorizes   string           `json:"authorizes,omitempty"`
	OriginRef    string           `json:"origin_ref,omitempty"`
	DedupeKey    string           `json:"dedupe_key,omitempty"`
	Source       string           `json:"source,omitempty"`
	Status       string           `json:"status"`
	SnoozedUntil *time.Time       `json:"snoozed_until,omitempty"`
	PresentedAt  *time.Time       `json:"presented_at,omitempty"`
	PresentedVia string           `json:"presented_via,omitempty"`
	CancelReason string           `json:"cancel_reason,omitempty"`
	// AllowCustomAnswer: the person may answer with their own text instead
	// of an option. False only for a strict choice.
	AllowCustomAnswer bool                 `json:"allow_custom_answer"`
	Version           int64                `json:"version"`
	CreatedBy         string               `json:"created_by,omitempty"`
	CreatedAt         time.Time            `json:"created_at"`
	UpdatedAt         time.Time            `json:"updated_at"`
	ClosedAt          *time.Time           `json:"closed_at,omitempty"`
	Answers           []DecisionAnswerView `json:"answers,omitempty"`
	// Important is the person's star. SkipCount counts the skips; Skipped
	// says the card was skipped in this round.
	Important bool `json:"important"`
	SkipCount int  `json:"skip_count,omitempty"`
	Skipped   bool `json:"skipped,omitempty"`
	// ContextRequestable says the person can ask the owner for context.
	// AwaitingContext says the card waits for it; ContextRequest is the last
	// request (absent when there was none).
	ContextRequestable bool                        `json:"context_requestable"`
	AwaitingContext    bool                        `json:"awaiting_context"`
	ContextRequest     *DecisionContextRequestView `json:"context_request,omitempty"`
}

// DecisionContextRequestView is the last context request of a card and
// where it stands.
type DecisionContextRequestView struct {
	Text        string    `json:"text"`
	FromAudio   bool      `json:"from_audio"`
	Channel     string    `json:"channel"`
	RequestedBy string    `json:"requested_by"`
	RequestedAt time.Time `json:"requested_at"`
	Count       int       `json:"count"`
	// Delivery: delivered or failed (typed into the owning session),
	// event_only (published for an automation client), or empty (pending).
	Delivery     string     `json:"delivery,omitempty"`
	ReceivedAt   *time.Time `json:"received_at,omitempty"`
	ReturnBy     *time.Time `json:"return_by,omitempty"`
	Reply        string     `json:"reply,omitempty"`
	ReturnedAt   *time.Time `json:"returned_at,omitempty"`
	ReturnReason string     `json:"return_reason,omitempty"`
}

// DecisionOptionInput is an option as a client sends it. ID is optional:
// options without one are numbered "1".."n" in the order given.
type DecisionOptionInput struct {
	ID          string `json:"id,omitempty"`
	Label       string `json:"label"`
	Consequence string `json:"consequence,omitempty"`
}

const (
	// MaxDecisionQuestionRunes is the title of every card.
	MaxDecisionQuestionRunes = 200
	// MaxDecisionMonitorContextRunes is the context of a card OpenPoet writes
	// itself. Who asks writes for the card and stays within 700; a monitor
	// carries texts written elsewhere, which must not arrive cut.
	MaxDecisionMonitorContextRunes     = 4000
	MaxDecisionMonitorLabelRunes       = 300
	MaxDecisionMonitorConsequenceRunes = 1000
)

// decisionLimits are the lengths that depend on who writes the card.
type decisionLimits struct{ context, label, consequence int }

var (
	decisionLimitsAsked   = decisionLimits{maxDecisionContextRunes, maxDecisionLabelRunes, maxDecisionConsequence}
	decisionLimitsMonitor = decisionLimits{MaxDecisionMonitorContextRunes, MaxDecisionMonitorLabelRunes, MaxDecisionMonitorConsequenceRunes}
)

type CreateDecisionCommand struct {
	Owner       DecisionOwner
	ProjectID   *int64
	Front       string
	Question    string
	Context     string
	Kind        string
	Options     []DecisionOptionInput
	Recommended string
	Link        string
	ArtifactID  string
	ReadMinutes int
	Urgency     string
	Effort      string
	DueAt       *time.Time
	Blocks      string
	Authorizes  string
	OriginRef   string
	DedupeKey   string
	Source      string
	// NoContextRequest hides "ask for more context" (a card whose owner
	// cannot be asked, such as a session question that takes no text).
	NoContextRequest bool
	// AllowCustomAnswer, nil by default, lets the person answer with their
	// own text instead of an option. Only an explicit false makes a strict
	// choice (choice and yes_no cards; an open card is always text).
	AllowCustomAnswer *bool
	// AgentName is the name the client's platform gives the owning agent
	// ("João"). It names the agent until a person edits the name in OpenPoet.
	AgentName string
	// OriginLabel is an origin line the client's platform derives (e.g. its
	// own task), shown with the card's origin. Never the asker's free text.
	OriginLabel string
	// Monitor marks a card OpenPoet itself writes from texts that already
	// exist (an artifact's questions, a session's prompt): it takes the longer
	// limits, so those texts arrive whole. Honored only for the system actor;
	// no API exposes it.
	Monitor bool
	// AfterDecline makes the card although the person deleted one with the
	// same dedupe key. It is for the server's own card of an artifact, whose
	// key stays the same while its questions change: the caller has already
	// left out the questions of the deleted card. Honored only for the
	// system actor; no API exposes it.
	AfterDecline bool
	// Authorization is the acting principal.
	Authorization ActionAuthorization
}

// decisionOriginStore keeps where a card comes from (database.DB does).
type decisionOriginStore interface {
	SeedDecisionAgentName(ctx context.Context, ownerID, slug, name string, announced bool) error
	SetDecisionCardOriginLabel(ctx context.Context, cardID, label string) error
}

const (
	maxDecisionAgentNameRunes   = 60
	maxDecisionOriginLabelRunes = 120
)

type DecisionCreateResult struct {
	Card     DecisionCardView `json:"card"`
	Created  bool             `json:"created"`
	Position int              `json:"position"`
}

// DecisionRef names a card by id, or by number (the N of "D-N").
type DecisionRef struct {
	ID     string
	Number int64
}

// ParseDecisionRef accepts a card id, "D-12", "d12" or "12".
func ParseDecisionRef(value string) DecisionRef {
	value = strings.TrimSpace(value)
	if match := decisionRefPattern.FindStringSubmatch(value); match != nil {
		number, _ := strconv.ParseInt(match[1], 10, 64)
		return DecisionRef{Number: number}
	}
	if number, err := strconv.ParseInt(value, 10, 64); err == nil && number > 0 {
		return DecisionRef{Number: number}
	}
	return DecisionRef{ID: value}
}

func (r DecisionRef) empty() bool { return strings.TrimSpace(r.ID) == "" && r.Number <= 0 }

type UpdateDecisionCommand struct {
	Ref             DecisionRef
	ExpectedVersion *int64
	Urgency         *string
	DueAt           *time.Time
	ClearDueAt      bool
	Context         *string
	Blocks          *string
	// Link and ArtifactID replace the document to read ("" clears it).
	Link       *string
	ArtifactID *string
	// ContextReply answers the person's context request in a few lines.
	ContextReply *string
	// Received acknowledges a context request: the card then waits up to
	// 24 hours instead of 30 minutes.
	Received bool
	// Hold keeps a card that waits for context waiting: without it, a new
	// context, link, artifact or reply sends the card back to the queue.
	Hold          bool
	Authorization ActionAuthorization
}

// DeclineDecisionCommand: the person deletes a card from the queue without
// answering it.
type DeclineDecisionCommand struct {
	Ref             DecisionRef
	ExpectedVersion *int64
	// Channel is where the person deleted it (app, web).
	Channel       string
	Authorization ActionAuthorization
}

type CancelDecisionCommand struct {
	Ref           DecisionRef
	Reason        string
	Authorization ActionAuthorization
}

type DecisionListQuery struct {
	// Deck keeps only the cards of one deck (see DecisionDeck).
	Deck       string
	Statuses   []string
	OwnerType  string
	OwnerID    string
	OwnerAgent string
	OriginRef  string
	DedupeKey  string
	ArtifactID string
	Effort     string
	Limit      int
}

type DecisionDeskView struct {
	Card   *DecisionCardView            `json:"card"`
	Counts database.DecisionQueueCounts `json:"counts"`
	// Decks lists the decks with their open cards (a card is in every deck
	// it matches).
	Decks []DecisionDeckCount `json:"decks"`
}

type NextDecisionCommand struct {
	// Deck names the deck the next card comes from (all by default).
	Deck          string
	Effort        string
	Via           string
	Authorization ActionAuthorization
}

type OpenDecisionCommand struct {
	Ref           DecisionRef
	Via           string
	Authorization ActionAuthorization
}

type SnoozeDecisionCommand struct {
	Ref           DecisionRef
	Until         *time.Time
	Authorization ActionAuthorization
}

type AnswerDecisionCommand struct {
	Ref             DecisionRef
	ExpectedVersion *int64
	OptionID        string
	Text            string
	FromAudio       bool
	// Mode, when set, states which answer the person meant to send: "option"
	// (an option and no text) or "text" (text and no option). A request that
	// carries anything else is refused instead of being recorded as some
	// other answer.
	Mode          string
	Channel       string
	Authorization ActionAuthorization
}

type ComplementDecisionCommand struct {
	Ref           DecisionRef
	Text          string
	FromAudio     bool
	Channel       string
	Authorization ActionAuthorization
}

// NormalizeDecisionUrgency maps "agora"/"now"... to the stored value.
func NormalizeDecisionUrgency(value string) (string, bool) {
	normalized, ok := decisionUrgencies[strings.ToLower(strings.TrimSpace(value))]
	return normalized, ok
}

// NormalizeDecisionEffort maps "rapido"/"quick"... to the stored value.
func NormalizeDecisionEffort(value string) (string, bool) {
	normalized, ok := decisionEfforts[strings.ToLower(strings.TrimSpace(value))]
	return normalized, ok
}

// Create validates and stores a new card. A card with the dedupe key of an
// open card of the same owner is not created again: the open card is
// returned (created=false), with any new urgency, due date, context or
// blocker applied as an update.
func (s *DecisionService) Create(ctx context.Context, command CreateDecisionCommand) (*DecisionCreateResult, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	card, err := s.validateNewCard(command)
	if err != nil {
		return nil, err
	}
	if utf8.RuneCountInString(strings.TrimSpace(command.AgentName)) > maxDecisionAgentNameRunes {
		return nil, validationError("decision_agent_name_too_long", "agent_name must be up to 60 characters")
	}
	if utf8.RuneCountInString(strings.TrimSpace(command.OriginLabel)) > maxDecisionOriginLabelRunes {
		return nil, validationError("decision_origin_label_too_long", "origin_label must be up to 120 characters")
	}
	var result *DecisionCreateResult
	var changes []DecisionChange
	err = s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		now := database.DecisionTime(s.now())
		if err := s.wake(ctx, tx, now, &changes); err != nil {
			return err
		}
		if card.DedupeKey != "" {
			existing, err := tx.GetOpenCardByDedupe(ctx, card.OwnerType, card.OwnerID, card.DedupeKey)
			if err != nil {
				return err
			}
			if existing == nil && !(command.AfterDecline && command.Authorization.Actor.Type == "system") {
				declined, err := tx.GetDeclinedCardByDedupe(ctx, card.OwnerType, card.OwnerID, card.DedupeKey)
				if err != nil {
					return err
				}
				if declined != nil {
					return conflictError("decision_declined", fmt.Sprintf("the person deleted D-%d (same dedupe_key) and chose not to answer it: do not ask the same question again on your own", declined.Number))
				}
			}
			if existing != nil {
				updated, err := s.applyDedupeUpdate(ctx, tx, existing, card, command.Authorization, now, &changes)
				if err != nil {
					return err
				}
				position, err := queuePosition(ctx, tx, updated.ID)
				if err != nil {
					return err
				}
				view := decisionView(*updated, nil, s.now())
				result = &DecisionCreateResult{Card: view, Created: false, Position: position}
				return nil
			}
		}
		if card.Urgency == "now" {
			count, err := tx.CountOpenNowByOwner(ctx, card.OwnerType, card.OwnerID)
			if err != nil {
				return err
			}
			if count >= maxOpenUrgentPerOwner {
				return conflictError("decision_too_many_urgent", fmt.Sprintf("this owner already has %d open cards with urgency now", count))
			}
		}
		number, err := tx.NextNumber(ctx)
		if err != nil {
			return err
		}
		card.ID = "dc_" + strings.ReplaceAll(uuid.NewString(), "-", "")
		card.Number = number
		card.Status = "queued"
		card.QueuedAt = now
		card.Version = 1
		card.CreatedBy = command.Authorization.Actor.eventValue()
		card.CreatedAt = now
		card.UpdatedAt = now
		if err := tx.InsertCard(ctx, card); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, DecisionEventCreated, card, command.Authorization, map[string]any{
			"kind": card.Kind, "front": card.Front, "context": card.Context, "options": decodeDecisionOptions(card.OptionsJSON),
			"recommended": card.Recommended, "blocks": card.Blocks, "due_at": nullableTime(card.DueAt),
		}); err != nil {
			return err
		}
		changes = append(changes, DecisionChange{Event: DecisionEventCreated, Card: decisionView(*card, nil, s.now())})
		if card.Urgency == "now" {
			if err := s.preemptDesk(ctx, tx, card, command.Authorization, now, &changes); err != nil {
				return err
			}
		}
		position, err := queuePosition(ctx, tx, card.ID)
		if err != nil {
			return err
		}
		result = &DecisionCreateResult{Card: decisionView(*card, nil, s.now()), Created: true, Position: position}
		return nil
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	if origins, ok := s.store.(decisionOriginStore); ok {
		if name := strings.TrimSpace(command.AgentName); name != "" && command.Owner.Agent != "" {
			_ = origins.SeedDecisionAgentName(ctx, command.Owner.ID, strings.TrimSpace(command.Owner.Agent), name, true)
		}
		if label := strings.TrimSpace(command.OriginLabel); label != "" {
			_ = origins.SetDecisionCardOriginLabel(ctx, result.Card.ID, label)
		}
	}
	s.emit(ctx, changes)
	return result, nil
}

func (s *DecisionService) applyDedupeUpdate(ctx context.Context, tx *database.DecisionTx, existing, incoming *database.DecisionCard, authorization ActionAuthorization, now time.Time, changes *[]DecisionChange) (*database.DecisionCard, error) {
	next := *existing
	var fields []string
	if incoming.Urgency != existing.Urgency {
		next.Urgency = incoming.Urgency
		fields = append(fields, "urgency")
	}
	if incoming.DueAt.Valid && (!existing.DueAt.Valid || !incoming.DueAt.Time.Equal(existing.DueAt.Time)) {
		next.DueAt = incoming.DueAt
		fields = append(fields, "due_at")
	}
	if incoming.Context != existing.Context {
		next.Context = incoming.Context
		fields = append(fields, "context")
	}
	if incoming.Blocks != existing.Blocks && incoming.Blocks != "" {
		next.Blocks = incoming.Blocks
		fields = append(fields, "blocks")
	}
	if len(fields) == 0 {
		return existing, nil
	}
	if err := s.writeUpdate(ctx, tx, existing, &next, fields, authorization, now, changes); err != nil {
		return nil, err
	}
	return &next, nil
}

// writeUpdate validates the merged card, stores it, appends the update event
// and moves an urgent card to the desk.
func (s *DecisionService) writeUpdate(ctx context.Context, tx *database.DecisionTx, previous, next *database.DecisionCard, fields []string, authorization ActionAuthorization, now time.Time, changes *[]DecisionChange) error {
	if err := validateDecisionUrgency(next.Urgency, next.DueAt, next.Blocks, now); err != nil {
		return err
	}
	if next.Urgency == "now" && previous.Urgency != "now" {
		count, err := tx.CountOpenNowByOwner(ctx, next.OwnerType, next.OwnerID)
		if err != nil {
			return err
		}
		if count >= maxOpenUrgentPerOwner {
			return conflictError("decision_too_many_urgent", fmt.Sprintf("this owner already has %d open cards with urgency now", count))
		}
	}
	next.Version = previous.Version + 1
	next.UpdatedAt = now
	if err := tx.UpdateCard(ctx, next, previous.Version); err != nil {
		return err
	}
	changed := map[string]any{"fields": fields, "context": next.Context, "blocks": next.Blocks, "due_at": nullableTime(next.DueAt)}
	for _, field := range fields {
		switch field {
		case "link":
			changed["link"] = next.LinkURL
		case "artifact_id":
			changed["artifact_id"] = next.ArtifactID
		case "context_reply":
			changed["context_reply"] = next.ContextReply
		case "question":
			changed["question"] = next.Question
		case "options":
			changed["options"] = decodeDecisionOptions(next.OptionsJSON)
		case "recommended":
			changed["recommended"] = next.Recommended
		case "origin_ref":
			changed["origin_ref"] = next.OriginRef
		}
	}
	if err := s.appendEvent(ctx, tx, DecisionEventUpdated, next, authorization, changed); err != nil {
		return err
	}
	*changes = append(*changes, DecisionChange{Event: DecisionEventUpdated, Card: decisionView(*next, nil, s.now()), Fields: fields})
	if next.Urgency == "now" && previous.Urgency != "now" && next.Status == "queued" {
		return s.preemptDesk(ctx, tx, next, authorization, now, changes)
	}
	return nil
}

// preemptDesk puts an urgent card on the desk. The card there goes back to
// the queue without losing its position, unless it is urgent too.
func (s *DecisionService) preemptDesk(ctx context.Context, tx *database.DecisionTx, card *database.DecisionCard, authorization ActionAuthorization, now time.Time, changes *[]DecisionChange) error {
	desk, err := tx.DeskCard(ctx)
	if err != nil {
		return err
	}
	if desk != nil && desk.Urgency == "now" {
		return nil
	}
	return s.present(ctx, tx, card, desk, "", authorization, now, changes)
}

// present moves card to the desk, sending the current desk card (if any)
// back to the queue.
func (s *DecisionService) present(ctx context.Context, tx *database.DecisionTx, card, desk *database.DecisionCard, via string, authorization ActionAuthorization, now time.Time, changes *[]DecisionChange) error {
	displaced := ""
	if desk != nil && desk.ID != card.ID {
		previous := desk.Version
		desk.Status = "queued"
		desk.Version++
		desk.UpdatedAt = now
		if err := tx.UpdateCard(ctx, desk, previous); err != nil {
			return err
		}
		displaced = desk.ID
	}
	if err := tx.CountDownSkipHolds(ctx, card.ID); err != nil {
		return err
	}
	previous := card.Version
	card.Status = "on_desk"
	card.SnoozedUntil = sql.NullTime{}
	card.SkippedAt = sql.NullTime{}
	card.SkipHold = 0
	card.PresentedAt = sql.NullTime{Time: now, Valid: true}
	card.PresentedVia = via
	card.Version++
	card.UpdatedAt = now
	if err := tx.UpdateCard(ctx, card, previous); err != nil {
		return err
	}
	payload := map[string]any{"via": via}
	if displaced != "" {
		payload["displaced"] = displaced
		payload["displaced_number"] = desk.Number
	}
	if err := s.appendEvent(ctx, tx, DecisionEventPresented, card, authorization, payload); err != nil {
		return err
	}
	*changes = append(*changes, DecisionChange{Event: DecisionEventPresented, Card: decisionView(*card, nil, s.now()), Displaced: displaced})
	return nil
}

// Update changes urgency, due date, context or blocker of an open card. Only
// the owner (or the local user) may.
func (s *DecisionService) Update(ctx context.Context, command UpdateDecisionCommand) (*DecisionCardView, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	if command.Urgency == nil && command.DueAt == nil && !command.ClearDueAt && command.Context == nil && command.Blocks == nil &&
		command.Link == nil && command.ArtifactID == nil && command.ContextReply == nil && !command.Received {
		return nil, validationError("decision_update_empty", "nothing to update: send urgency, due_at, context, blocks, link, artifact_id, context_reply or received")
	}
	var view *DecisionCardView
	var changes []DecisionChange
	err := s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		now := database.DecisionTime(s.now())
		if err := s.wake(ctx, tx, now, &changes); err != nil {
			return err
		}
		card, err := loadDecisionCard(ctx, tx, command.Ref)
		if err != nil {
			return err
		}
		if err := requireDecisionOwner(card, command.Authorization); err != nil {
			return err
		}
		if err := requireDecisionOpen(card); err != nil {
			return err
		}
		if command.ExpectedVersion != nil && *command.ExpectedVersion != card.Version {
			return conflictError("decision_version_conflict", fmt.Sprintf("the card is at version %d", card.Version))
		}
		next := *card
		var fields []string
		if command.Urgency != nil {
			urgency, ok := NormalizeDecisionUrgency(*command.Urgency)
			if !ok {
				return validationError("decision_urgency_invalid", "urgency must be now, today, week or whenever (agora, hoje, semana, quando_der)")
			}
			if urgency != card.Urgency {
				next.Urgency = urgency
				fields = append(fields, "urgency")
			}
		}
		if command.ClearDueAt && card.DueAt.Valid {
			next.DueAt = sql.NullTime{}
			fields = append(fields, "due_at")
		} else if command.DueAt != nil {
			next.DueAt = sql.NullTime{Time: database.DecisionTime(*command.DueAt), Valid: true}
			fields = append(fields, "due_at")
		}
		if command.Context != nil {
			text, err := decisionText(*command.Context, "context", minDecisionContextRunes, maxDecisionContextRunes)
			if err != nil {
				return err
			}
			if text != card.Context {
				next.Context = text
				fields = append(fields, "context")
			}
		}
		if command.Blocks != nil {
			text, err := decisionText(*command.Blocks, "blocks", 0, maxDecisionShortTextRunes)
			if err != nil {
				return err
			}
			if text != card.Blocks {
				next.Blocks = text
				fields = append(fields, "blocks")
			}
		}
		if command.Link != nil {
			link, err := decisionLink(*command.Link)
			if err != nil {
				return err
			}
			if link != card.LinkURL {
				next.LinkURL = link
				fields = append(fields, "link")
			}
		}
		if command.ArtifactID != nil {
			artifactID, err := decisionPlainText(*command.ArtifactID, "artifact_id", 64)
			if err != nil {
				return err
			}
			if artifactID != card.ArtifactID {
				next.ArtifactID = artifactID
				fields = append(fields, "artifact_id")
			}
		}
		if next.Kind == "read" && next.LinkURL == "" && next.ArtifactID == "" {
			return validationError("decision_link_required", "a read card needs a link or an artifact_id")
		}
		var events []contextEvent
		contextFields, err := s.applyContextUpdate(card, &next, command, now, &events)
		if err != nil {
			return err
		}
		fields = append(fields, contextFields...)
		if len(fields) == 0 {
			v := decisionView(*card, nil, s.now())
			view = &v
			return nil
		}
		if err := s.writeUpdate(ctx, tx, card, &next, fields, command.Authorization, now, &changes); err != nil {
			return err
		}
		for _, event := range events {
			if err := s.appendEvent(ctx, tx, event.name, &next, command.Authorization, event.payload); err != nil {
				return err
			}
			changes = append(changes, DecisionChange{Event: event.name, Card: decisionView(next, nil, s.now()), Fields: fields, Authorization: command.Authorization})
		}
		v := decisionView(next, nil, s.now())
		view = &v
		return nil
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return view, nil
}

// Cancel closes an open card without an answer. Only the owner (or the
// local user) may.
func (s *DecisionService) Cancel(ctx context.Context, command CancelDecisionCommand) (*DecisionCardView, error) {
	return s.cancel(ctx, command, nil)
}

// cancel cancels a card. A non-nil onBehalfOf means the caller selected the
// card by that owner, so a system actor working for the owner may cancel it.
func (s *DecisionService) cancel(ctx context.Context, command CancelDecisionCommand, onBehalfOf *DecisionOwner) (*DecisionCardView, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	reason, err := decisionText(command.Reason, "reason", 1, maxDecisionShortTextRunes)
	if err != nil {
		return nil, err
	}
	var view *DecisionCardView
	var changes []DecisionChange
	err = s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		now := database.DecisionTime(s.now())
		card, err := loadDecisionCard(ctx, tx, command.Ref)
		if err != nil {
			return err
		}
		if onBehalfOf != nil {
			if onBehalfOf.Type != card.OwnerType || onBehalfOf.ID != card.OwnerID {
				return &Error{Kind: ErrorValidation, Code: "decision_not_owner", Message: "the card belongs to another owner"}
			}
		} else if err := requireDecisionOwner(card, command.Authorization); err != nil {
			return err
		}
		if err := requireDecisionOpen(card); err != nil {
			return err
		}
		previous := card.Version
		card.Status = "cancelled"
		card.CancelReason = reason
		card.ClosedAt = sql.NullTime{Time: now, Valid: true}
		card.SnoozedUntil = sql.NullTime{}
		card.Version++
		card.UpdatedAt = now
		if err := tx.UpdateCard(ctx, card, previous); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, DecisionEventCancelled, card, command.Authorization, map[string]any{"reason": reason}); err != nil {
			return err
		}
		v := decisionView(*card, nil, s.now())
		view = &v
		changes = append(changes, DecisionChange{Event: DecisionEventCancelled, Card: v})
		return nil
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return view, nil
}

// Decline closes a card the person deleted from the queue without answering
// it (a lost or meaningless card). Only the person can do it, on a card of
// any owner. The card stays in the table (status cancelled, declined) and is
// shown as status declined; the event decision.declined tells the owner the
// person chose not to answer. It authorizes nothing, and Create refuses the
// same owner and dedupe key afterwards.
func (s *DecisionService) Decline(ctx context.Context, command DeclineDecisionCommand) (*DecisionCardView, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	if command.Authorization.Actor.Type != "user" {
		return nil, validationError("decision_human_only", "only the person can delete a card from the queue; the owner withdraws its own card with cancel")
	}
	channel, err := decisionChannel(command.Channel, command.Authorization)
	if err != nil {
		return nil, err
	}
	reason := "excluído pelo usuário no app"
	if channel == "web" {
		reason = "excluído pelo usuário na web"
	}
	var view *DecisionCardView
	var changes []DecisionChange
	err = s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		now := database.DecisionTime(s.now())
		card, err := loadDecisionCard(ctx, tx, command.Ref)
		if err != nil {
			return err
		}
		if err := requireDecisionOpen(card); err != nil {
			return err
		}
		if command.ExpectedVersion != nil && *command.ExpectedVersion != card.Version {
			return conflictError("decision_version_conflict", fmt.Sprintf("the card is at version %d", card.Version))
		}
		previous := card.Version
		card.Status = "cancelled"
		card.Declined = true
		card.CancelReason = reason
		card.ClosedAt = sql.NullTime{Time: now, Valid: true}
		card.SnoozedUntil = sql.NullTime{}
		card.Version++
		card.UpdatedAt = now
		if err := tx.UpdateCard(ctx, card, previous); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, DecisionEventDeclined, card, command.Authorization, map[string]any{
			"status": DecisionStatusDeclined, "reason": reason, "channel": channel, "message": DecisionDeclinedMessage,
			"authorizes_nothing": true, "ask_again": false,
		}); err != nil {
			return err
		}
		v := decisionView(*card, nil, s.now())
		view = &v
		changes = append(changes, DecisionChange{Event: DecisionEventDeclined, Card: v, Authorization: command.Authorization})
		return nil
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return view, nil
}

// Get returns one card with its answers.
func (s *DecisionService) Get(ctx context.Context, ref DecisionRef) (*DecisionCardView, error) {
	if ref.empty() {
		return nil, validationError("decision_ref_required", "a card id or number (D-N) is required")
	}
	card, err := s.store.GetDecisionCard(ctx, ref.ID, ref.Number)
	if err != nil {
		return nil, err
	}
	if card == nil {
		return nil, notFoundError("decision_not_found", "decision card not found", nil)
	}
	answers, err := s.store.ListDecisionAnswers(ctx, card.ID)
	if err != nil {
		return nil, err
	}
	view := decisionView(*card, answers, s.now())
	return &view, nil
}

// List returns cards in queue order (desk first). Without statuses it lists
// the open cards.
func (s *DecisionService) List(ctx context.Context, query DecisionListQuery) ([]DecisionCardView, error) {
	var statuses []string
	for _, status := range query.Statuses {
		switch status = strings.TrimSpace(status); status {
		case "open":
			statuses = append(statuses, decisionOpenStatuses...)
		case "queued", "on_desk", "snoozed", "answered", "cancelled", DecisionStatusDeclined:
			statuses = append(statuses, status)
		default:
			return nil, validationError("decision_status_invalid", "status must be open, queued, on_desk, snoozed, answered, cancelled or declined")
		}
	}
	if len(statuses) == 0 {
		statuses = decisionOpenStatuses
	}
	effort := ""
	if query.Effort != "" {
		normalized, ok := NormalizeDecisionEffort(query.Effort)
		if !ok {
			return nil, validationError("decision_effort_invalid", "effort must be quick, medium or long (rapido, medio, longo)")
		}
		effort = normalized
	}
	deck, err := ParseDecisionDeck(query.Deck)
	if err != nil {
		return nil, err
	}
	cards, err := s.store.ListDecisionCards(ctx, database.DecisionCardFilter{
		Statuses: statuses, OwnerType: query.OwnerType, OwnerID: query.OwnerID, OwnerAgent: query.OwnerAgent,
		OriginRef: query.OriginRef, DedupeKey: query.DedupeKey, ArtifactID: query.ArtifactID, Effort: effort, Limit: query.Limit,
	})
	if err != nil {
		return nil, err
	}
	now := s.now()
	if deck.id != "" && deck.id != DecisionDeckAll {
		kept := cards[:0]
		for i := range cards {
			if deck.contains(&cards[i], now) {
				kept = append(kept, cards[i])
			}
		}
		cards = kept
	}
	views := make([]DecisionCardView, len(cards))
	for i := range cards {
		views[i] = decisionView(cards[i], nil, now)
		if cards[i].Status == "answered" {
			answers, err := s.store.ListDecisionAnswers(ctx, cards[i].ID)
			if err != nil {
				return nil, err
			}
			views[i].Answers = decisionAnswerViews(answers)
		}
	}
	return views, nil
}

// Desk returns the card on the desk (or none) and the queue counters. It
// changes nothing.
func (s *DecisionService) Desk(ctx context.Context) (*DecisionDeskView, error) {
	cards, err := s.store.ListDecisionCards(ctx, database.DecisionCardFilter{Statuses: []string{"on_desk"}, Limit: 1})
	if err != nil {
		return nil, err
	}
	counts, err := s.store.DecisionQueueCounts(ctx)
	if err != nil {
		return nil, err
	}
	desk := &DecisionDeskView{Counts: counts}
	open, err := s.store.ListDecisionCards(ctx, database.DecisionCardFilter{Statuses: decisionOpenStatuses})
	if err != nil {
		return nil, err
	}
	desk.Decks = decisionDeckCounts(open, s.now())
	if len(cards) > 0 {
		view := decisionView(cards[0], nil, s.now())
		desk.Card = &view
	}
	return desk, nil
}

// Next makes sure a card is on the desk: the one already there, or the head
// of the queue. With an effort filter ("rápidas"), a card on the desk of
// another effort goes back to the queue and the first card of that effort
// comes up.
func (s *DecisionService) Next(ctx context.Context, command NextDecisionCommand) (*DecisionDeskView, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	effort := ""
	if strings.TrimSpace(command.Effort) != "" {
		normalized, ok := NormalizeDecisionEffort(command.Effort)
		if !ok {
			return nil, validationError("decision_effort_invalid", "effort must be quick, medium or long (rapido, medio, longo)")
		}
		effort = normalized
	}
	deck, err := ParseDecisionDeck(command.Deck)
	if err != nil {
		return nil, err
	}
	if effort != "" {
		deck.effort = effort
	}
	via, err := decisionChannel(command.Via, command.Authorization)
	if err != nil {
		return nil, err
	}
	// A card whose question or session went away is cancelled before it
	// can reach the desk, not after the person opened it.
	s.retireStale(ctx)
	var changes []DecisionChange
	err = s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		now := database.DecisionTime(s.now())
		if err := s.wake(ctx, tx, now, &changes); err != nil {
			return err
		}
		desk, err := tx.DeskCard(ctx)
		if err != nil {
			return err
		}
		if desk != nil && deck.matches(desk, now) {
			return nil
		}
		head, err := s.headOfDeck(ctx, tx, deck, "", now)
		if err != nil {
			return err
		}
		if head == nil {
			return nil
		}
		return s.present(ctx, tx, head, desk, via, command.Authorization, now, &changes)
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return s.Desk(ctx)
}

// Open puts a given card (D-N) on the desk; the card there goes back to the
// queue.
func (s *DecisionService) Open(ctx context.Context, command OpenDecisionCommand) (*DecisionDeskView, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	via, err := decisionChannel(command.Via, command.Authorization)
	if err != nil {
		return nil, err
	}
	s.retireStale(ctx)
	var changes []DecisionChange
	err = s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		now := database.DecisionTime(s.now())
		if err := s.wake(ctx, tx, now, &changes); err != nil {
			return err
		}
		card, err := loadDecisionCard(ctx, tx, command.Ref)
		if err != nil {
			return err
		}
		if err := requireDecisionOpen(card); err != nil {
			return err
		}
		if card.Status == "on_desk" {
			return nil
		}
		desk, err := tx.DeskCard(ctx)
		if err != nil {
			return err
		}
		return s.present(ctx, tx, card, desk, via, command.Authorization, now, &changes)
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return s.Desk(ctx)
}

// Snooze ("depois") takes a card off the desk and out of the queue until a
// time (4 hours by default). Without a ref it snoozes the card on the desk.
func (s *DecisionService) Snooze(ctx context.Context, command SnoozeDecisionCommand) (*DecisionCardView, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	var view *DecisionCardView
	var changes []DecisionChange
	err := s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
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
		until := now.Add(defaultDecisionSnooze)
		if command.Until != nil {
			until = database.DecisionTime(*command.Until)
			if !until.After(now) {
				return validationError("decision_snooze_invalid", "until must be in the future")
			}
			if until.Sub(now) > maxDecisionSnooze {
				return validationError("decision_snooze_invalid", "a card can be snoozed for at most 30 days")
			}
		}
		previous := card.Version
		card.Status = "snoozed"
		card.SnoozedUntil = sql.NullTime{Time: until, Valid: true}
		card.Version++
		card.UpdatedAt = now
		if err := tx.UpdateCard(ctx, card, previous); err != nil {
			return err
		}
		if err := s.appendEvent(ctx, tx, DecisionEventSnoozed, card, command.Authorization, map[string]any{"until": until}); err != nil {
			return err
		}
		v := decisionView(*card, nil, s.now())
		view = &v
		changes = append(changes, DecisionChange{Event: DecisionEventSnoozed, Card: v})
		return nil
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return view, nil
}

// Answer records the one answer of a card: an option, free text (also the
// "Other / I'll explain" answer, which is text without an option), or both.
// Without a ref it answers the card on the desk. A second answer is refused.
func (s *DecisionService) Answer(ctx context.Context, command AnswerDecisionCommand) (*DecisionCardView, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	channel, err := decisionChannel(command.Channel, command.Authorization)
	if err != nil {
		return nil, err
	}
	text, err := decisionText(command.Text, "text", 0, maxDecisionAnswerRunes)
	if err != nil {
		return nil, err
	}
	optionID := strings.TrimSpace(command.OptionID)
	switch strings.TrimSpace(command.Mode) {
	case "":
	case "option":
		if optionID == "" {
			return nil, validationError("decision_answer_empty", "choose an option")
		}
		if text != "" {
			return nil, validationError("decision_answer_mode_mismatch", "an option answer carries no text")
		}
	case "text":
		if text == "" {
			return nil, validationError("decision_answer_empty", "write an answer")
		}
		if optionID != "" {
			return nil, validationError("decision_answer_mode_mismatch", "a text answer carries no option")
		}
	default:
		return nil, validationError("decision_answer_mode_invalid", "mode must be option or text")
	}
	var view *DecisionCardView
	var changes []DecisionChange
	err = s.store.WithDecisionTx(ctx, func(tx *database.DecisionTx) error {
		changes = nil
		now := database.DecisionTime(s.now())
		card, err := loadDecisionCardOrDesk(ctx, tx, command.Ref)
		if err != nil {
			return err
		}
		if card.Status == "answered" {
			return conflictError("decision_already_answered", fmt.Sprintf("D-%d was already answered", card.Number))
		}
		if err := requireDecisionOpen(card); err != nil {
			return err
		}
		if command.ExpectedVersion != nil && *command.ExpectedVersion != card.Version {
			return conflictError("decision_version_conflict", fmt.Sprintf("the card is at version %d", card.Version))
		}
		label := ""
		if optionID != "" {
			options := decodeDecisionOptions(card.OptionsJSON)
			option, ok := findDecisionOption(options, optionID)
			if !ok {
				return validationError("decision_option_invalid", "option_id is not one of the card's options")
			}
			optionID, label = option.ID, option.Label
		} else if text == "" {
			return validationError("decision_answer_empty", "choose an option or write an answer")
		} else if !card.AllowCustomAnswer && len(decodeDecisionOptions(card.OptionsJSON)) > 0 {
			return validationError("decision_custom_answer_refused", "this card is a strict choice: choose one of its options")
		}
		previous := card.Version
		card.Status = "answered"
		card.ClosedAt = sql.NullTime{Time: now, Valid: true}
		card.SnoozedUntil = sql.NullTime{}
		card.Version++
		card.UpdatedAt = now
		if err := tx.UpdateCard(ctx, card, previous); err != nil {
			return err
		}
		answer := &database.DecisionCardAnswer{
			CardID: card.ID, Kind: "answer", OptionID: optionID, OptionLabel: label, Text: text,
			FromAudio: command.FromAudio, Channel: channel, AnsweredBy: command.Authorization.Actor.eventValue(), CreatedAt: now,
		}
		if err := tx.InsertAnswer(ctx, answer); err != nil {
			return err
		}
		answerView := decisionAnswerView(*answer)
		if err := s.appendEvent(ctx, tx, DecisionEventAnswered, card, command.Authorization, map[string]any{
			"answer": answerView, "authorizes": card.Authorizes, "context": card.Context,
		}); err != nil {
			return err
		}
		v := decisionView(*card, []database.DecisionCardAnswer{*answer}, s.now())
		view = &v
		changes = append(changes, DecisionChange{Event: DecisionEventAnswered, Card: v, Answer: &answerView, Authorization: command.Authorization})
		return nil
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return view, nil
}

// Complement adds text to an answer within 10 minutes of it.
func (s *DecisionService) Complement(ctx context.Context, command ComplementDecisionCommand) (*DecisionCardView, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	if command.Ref.empty() {
		return nil, validationError("decision_ref_required", "a card id or number (D-N) is required")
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
		card, err := loadDecisionCard(ctx, tx, command.Ref)
		if err != nil {
			return err
		}
		if card.Status != "answered" || !card.ClosedAt.Valid {
			return conflictError("decision_not_answered", "only an answered card takes a complement")
		}
		if now.Sub(card.ClosedAt.Time) > decisionComplementWindow {
			return conflictError("decision_complement_window_closed", "a complement is accepted up to 10 minutes after the answer")
		}
		answer := &database.DecisionCardAnswer{
			CardID: card.ID, Kind: "complement", Text: text, FromAudio: command.FromAudio,
			Channel: channel, AnsweredBy: command.Authorization.Actor.eventValue(), CreatedAt: now,
		}
		if err := tx.InsertAnswer(ctx, answer); err != nil {
			return err
		}
		answerView := decisionAnswerView(*answer)
		if err := s.appendEvent(ctx, tx, DecisionEventComplemented, card, command.Authorization, map[string]any{"complement": answerView}); err != nil {
			return err
		}
		answers, err := tx.ListAnswers(ctx, card.ID)
		if err != nil {
			return err
		}
		v := decisionView(*card, answers, s.now())
		view = &v
		changes = append(changes, DecisionChange{Event: DecisionEventComplemented, Card: v, Answer: &answerView, Authorization: command.Authorization})
		return nil
	})
	if err != nil {
		return nil, mapDecisionStoreError(err)
	}
	s.emit(ctx, changes)
	return view, nil
}

// CancelOpenBySource cancels the open cards of an owner created by one source
// with a dedupe key other than keep (all of them when keep is empty). The
// session question monitor uses it when a session's question goes away.
func (s *DecisionService) CancelOpenBySource(ctx context.Context, owner DecisionOwner, source, keep, reason string, authorization ActionAuthorization) error {
	return s.CancelStaleBySource(ctx, owner, source, keep, reason, false, authorization)
}

func (s *DecisionService) emit(ctx context.Context, changes []DecisionChange) {
	if s.effects == nil {
		return
	}
	for _, change := range changes {
		s.effects.DecisionChanged(ctx, change)
	}
}

func (s *DecisionService) appendEvent(ctx context.Context, tx *database.DecisionTx, eventType string, card *database.DecisionCard, authorization ActionAuthorization, extra map[string]any) error {
	payload := map[string]any{
		"card_id": card.ID, "number": card.Number, "ref": decisionRefLabel(card.Number),
		"owner":    DecisionOwner{Type: card.OwnerType, ID: card.OwnerID, Agent: card.OwnerAgent},
		"question": card.Question, "urgency": card.Urgency, "effort": card.Effort, "status": card.Status,
		"origin_ref": card.OriginRef, "dedupe_key": card.DedupeKey, "source": card.Source, "version": card.Version,
	}
	// project_id lets the event transport apply a client's project_filter.
	if card.ProjectID.Valid {
		payload["project_id"] = card.ProjectID.Int64
	}
	for key, value := range extra {
		payload[key] = value
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	metadata := eventMetadataFromContext(ctx)
	actor := authorization.Actor
	if strings.TrimSpace(actor.Type) == "" {
		actor = metadata.Actor
	}
	_, err = tx.AppendEventOutbox(ctx, database.EventOutboxAppend{
		EventID: uuid.NewString(), EventType: eventType, AggregateType: decisionAggregateType, AggregateID: card.ID,
		Actor: actor.eventValue(), CorrelationID: metadata.CorrelationID, SchemaVersion: 1,
		PayloadJSON: string(data), OccurredAt: s.now().UTC(),
	})
	return err
}

// decisionLimitsFor gives the longer limits to a monitor of the server only.
func decisionLimitsFor(monitor bool, actor Actor) decisionLimits {
	if monitor && actor.Type == "system" {
		return decisionLimitsMonitor
	}
	return decisionLimitsAsked
}

func (s *DecisionService) validateNewCard(command CreateDecisionCommand) (*database.DecisionCard, error) {
	owner := command.Owner
	owner.Type = strings.TrimSpace(owner.Type)
	owner.ID = strings.TrimSpace(owner.ID)
	owner.Agent = strings.ToLower(strings.TrimSpace(owner.Agent))
	switch owner.Type {
	case DecisionOwnerAutomationClient, DecisionOwnerSession, DecisionOwnerUser:
	default:
		return nil, validationError("decision_owner_invalid", "owner type must be automation_client, session or user")
	}
	if owner.ID == "" || utf8.RuneCountInString(owner.ID) > maxDecisionRefRunes {
		return nil, validationError("decision_owner_invalid", "owner id is required")
	}
	if owner.Agent != "" && !decisionAgentPattern.MatchString(owner.Agent) {
		return nil, validationError("decision_agent_invalid", "agent must be a slug (lowercase letters, digits, . _ -, up to 64)")
	}
	limits := decisionLimitsFor(command.Monitor, command.Authorization.Actor)
	question, err := decisionText(command.Question, "question", 1, maxDecisionQuestionRunes)
	if err != nil {
		return nil, err
	}
	contextText, err := decisionText(command.Context, "context", minDecisionContextRunes, limits.context)
	if err != nil {
		return nil, err
	}
	front, err := decisionText(command.Front, "front", 0, maxDecisionFrontRunes)
	if err != nil {
		return nil, err
	}
	kind, ok := decisionKinds[strings.ToLower(strings.TrimSpace(command.Kind))]
	if !ok {
		return nil, validationError("decision_kind_invalid", "kind must be choice, yes_no, open or read (escolha, sim_nao, aberta, leitura)")
	}
	urgency, ok := NormalizeDecisionUrgency(command.Urgency)
	if !ok {
		return nil, validationError("decision_urgency_invalid", "urgency must be now, today, week or whenever (agora, hoje, semana, quando_der)")
	}
	effort, ok := NormalizeDecisionEffort(command.Effort)
	if !ok {
		return nil, validationError("decision_effort_invalid", "effort must be quick, medium or long (rapido, medio, longo)")
	}
	blocks, err := decisionText(command.Blocks, "blocks", 0, maxDecisionShortTextRunes)
	if err != nil {
		return nil, err
	}
	authorizes, err := decisionText(command.Authorizes, "authorizes", 0, maxDecisionShortTextRunes)
	if err != nil {
		return nil, err
	}
	originRef, err := decisionPlainText(command.OriginRef, "origin_ref", maxDecisionRefRunes)
	if err != nil {
		return nil, err
	}
	dedupeKey, err := decisionPlainText(command.DedupeKey, "dedupe_key", maxDecisionRefRunes)
	if err != nil {
		return nil, err
	}
	source, err := decisionPlainText(command.Source, "source", 64)
	if err != nil {
		return nil, err
	}
	options, err := decisionOptions(kind, command.Options, limits)
	if err != nil {
		return nil, err
	}
	recommended, err := decisionRecommended(options, command.Recommended)
	if err != nil {
		return nil, err
	}
	link, err := decisionLink(command.Link)
	if err != nil {
		return nil, err
	}
	artifactID, err := decisionPlainText(command.ArtifactID, "artifact_id", 64)
	if err != nil {
		return nil, err
	}
	if kind == "read" && link == "" && artifactID == "" {
		return nil, validationError("decision_link_required", "a read card needs a link or an artifact_id")
	}
	if command.ReadMinutes < 0 || command.ReadMinutes > maxDecisionReadMinutes {
		return nil, validationError("decision_read_minutes_invalid", "read_minutes must be between 0 and 600")
	}
	var due sql.NullTime
	if command.DueAt != nil {
		due = sql.NullTime{Time: database.DecisionTime(*command.DueAt), Valid: true}
	}
	if err := validateDecisionUrgency(urgency, due, blocks, database.DecisionTime(s.now())); err != nil {
		return nil, err
	}
	optionsJSON, err := json.Marshal(options)
	if err != nil {
		return nil, err
	}
	card := &database.DecisionCard{
		OwnerType: owner.Type, OwnerID: owner.ID, OwnerAgent: owner.Agent, Front: front, Question: question,
		Context: contextText, Kind: kind, OptionsJSON: string(optionsJSON), Recommended: recommended, LinkURL: link,
		ArtifactID: artifactID, ReadMinutes: command.ReadMinutes, Urgency: urgency, Effort: effort, DueAt: due,
		Blocks: blocks, Authorizes: authorizes, OriginRef: originRef, DedupeKey: dedupeKey, Source: source,
		ContextRequestable: !command.NoContextRequest && owner.Type != DecisionOwnerUser,
		AllowCustomAnswer:  command.AllowCustomAnswer == nil || *command.AllowCustomAnswer || kind == "open",
	}
	if command.ProjectID != nil && *command.ProjectID > 0 {
		card.ProjectID = sql.NullInt64{Int64: *command.ProjectID, Valid: true}
	}
	return card, nil
}

// validateDecisionUrgency enforces that "now" is only used with a due date
// within 24 hours or a blocker.
func validateDecisionUrgency(urgency string, due sql.NullTime, blocks string, now time.Time) error {
	if urgency != "now" {
		return nil
	}
	if strings.TrimSpace(blocks) != "" {
		return nil
	}
	if due.Valid && due.Time.Sub(now) <= decisionUrgentWindow {
		return nil
	}
	return validationError("decision_urgency_not_justified", "urgency now needs a due date within 24 hours or blocked work (blocks)")
}

func decisionOptions(kind string, inputs []DecisionOptionInput, limits decisionLimits) ([]DecisionOption, error) {
	if len(inputs) == 0 {
		switch kind {
		case "choice":
			return nil, validationError("decision_options_invalid", "a choice card needs 2 to 5 options")
		case "yes_no":
			return []DecisionOption{{ID: "sim", Label: "Sim"}, {ID: "nao", Label: "Não"}}, nil
		default:
			return []DecisionOption{}, nil
		}
	}
	if len(inputs) < minDecisionOptions || len(inputs) > maxDecisionOptions {
		return nil, validationError("decision_options_invalid", "a card takes 2 to 5 options")
	}
	options := make([]DecisionOption, len(inputs))
	seen := make(map[string]bool, len(inputs))
	for i, input := range inputs {
		label, err := decisionText(input.Label, "option label", 1, limits.label)
		if err != nil {
			return nil, err
		}
		consequence, err := decisionText(input.Consequence, "option consequence", 0, limits.consequence)
		if err != nil {
			return nil, err
		}
		id := strings.ToLower(strings.TrimSpace(input.ID))
		if id == "" {
			id = strconv.Itoa(i + 1)
		}
		if !decisionOptionIDPattern.MatchString(id) {
			return nil, validationError("decision_options_invalid", "option ids are lowercase letters, digits, _ and - (up to 32)")
		}
		if seen[id] {
			return nil, validationError("decision_options_invalid", "option ids must be unique")
		}
		seen[id] = true
		options[i] = DecisionOption{ID: id, Label: label, Consequence: consequence}
	}
	return options, nil
}

// decisionRecommended accepts an option id or its 1-based position.
func decisionRecommended(options []DecisionOption, value string) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "", nil
	}
	if option, ok := findDecisionOption(options, value); ok {
		return option.ID, nil
	}
	if index, err := strconv.Atoi(value); err == nil && index >= 1 && index <= len(options) {
		return options[index-1].ID, nil
	}
	return "", validationError("decision_recommended_invalid", "recommended must be an option id or its position (1..n)")
}

// findDecisionOption finds an option by id, or by its 1-based position.
func findDecisionOption(options []DecisionOption, value string) (DecisionOption, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, option := range options {
		if option.ID == value {
			return option, true
		}
	}
	if index, err := strconv.Atoi(value); err == nil && index >= 1 && index <= len(options) {
		return options[index-1], true
	}
	return DecisionOption{}, false
}

func decisionLink(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	if len(value) > maxDecisionLinkBytes {
		return "", validationError("decision_link_invalid", "link is too long")
	}
	if strings.HasPrefix(value, "/app/") && !strings.ContainsAny(value, " \t\r\n") {
		return value, nil
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return "", validationError("decision_link_invalid", "link must be an http(s) URL or an /app/ path")
	}
	return value, nil
}

func decisionChannel(value string, authorization ActionAuthorization) (string, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		switch authorization.Actor.Type {
		case "user":
			return "web", nil
		case DecisionOwnerAutomationClient:
			return "api", nil
		default:
			return strings.ToLower(strings.TrimSpace(authorization.Actor.Type)), nil
		}
	}
	if !decisionChannelPattern.MatchString(value) {
		return "", validationError("decision_channel_invalid", "channel is a short lowercase name (web, whatsapp, api)")
	}
	return value, nil
}

// decisionText trims, bounds and masks credential-looking text.
func decisionText(value, field string, minRunes, maxRunes int) (string, error) {
	value = strings.TrimSpace(value)
	if !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return "", validationError("decision_text_invalid", field+" must be valid text")
	}
	count := utf8.RuneCountInString(value)
	if count < minRunes {
		if minRunes == 1 {
			return "", validationError("decision_text_invalid", field+" is required")
		}
		return "", validationError("decision_text_invalid", fmt.Sprintf("%s needs at least %d characters (it has %d)", field, minRunes, count))
	}
	if count > maxRunes {
		return "", validationError("decision_text_invalid", fmt.Sprintf("%s takes at most %d characters (it has %d)", field, maxRunes, count))
	}
	return redactReportSecrets(value), nil
}

func decisionPlainText(value, field string, maxRunes int) (string, error) {
	value = strings.TrimSpace(value)
	if strings.ContainsAny(value, "\r\n\x00") || !utf8.ValidString(value) {
		return "", validationError("decision_text_invalid", field+" must be one line of text")
	}
	if utf8.RuneCountInString(value) > maxRunes {
		return "", validationError("decision_text_invalid", fmt.Sprintf("%s takes at most %d characters", field, maxRunes))
	}
	return value, nil
}

func loadDecisionCard(ctx context.Context, tx *database.DecisionTx, ref DecisionRef) (*database.DecisionCard, error) {
	if ref.empty() {
		return nil, validationError("decision_ref_required", "a card id or number (D-N) is required")
	}
	var card *database.DecisionCard
	var err error
	if strings.TrimSpace(ref.ID) != "" {
		card, err = tx.GetCard(ctx, strings.TrimSpace(ref.ID))
	} else {
		card, err = tx.GetCardByNumber(ctx, ref.Number)
	}
	if err != nil {
		return nil, err
	}
	if card == nil {
		return nil, notFoundError("decision_not_found", "decision card not found", nil)
	}
	return card, nil
}

func loadDecisionCardOrDesk(ctx context.Context, tx *database.DecisionTx, ref DecisionRef) (*database.DecisionCard, error) {
	if !ref.empty() {
		return loadDecisionCard(ctx, tx, ref)
	}
	card, err := tx.DeskCard(ctx)
	if err != nil {
		return nil, err
	}
	if card == nil {
		return nil, notFoundError("decision_desk_empty", "no card is on the desk", nil)
	}
	return card, nil
}

// requireDecisionOwner lets the owner, or the local user, change a card.
func requireDecisionOwner(card *database.DecisionCard, authorization ActionAuthorization) error {
	actor := authorization.Actor
	if actor.Type == "user" {
		return nil
	}
	if actor.Type == card.OwnerType && strings.TrimSpace(actor.ID) == card.OwnerID {
		return nil
	}
	return &Error{Kind: ErrorValidation, Code: "decision_not_owner", Message: "only the owner of the card can change or cancel it"}
}

func requireDecisionOpen(card *database.DecisionCard) error {
	switch card.Status {
	case "queued", "on_desk", "snoozed":
		return nil
	case "answered":
		return conflictError("decision_closed", fmt.Sprintf("D-%d was already answered", card.Number))
	default:
		return conflictError("decision_closed", fmt.Sprintf("D-%d is %s", card.Number, card.Status))
	}
}

func queuePosition(ctx context.Context, tx *database.DecisionTx, id string) (int, error) {
	cards, err := tx.ListCards(ctx, database.DecisionCardFilter{Statuses: []string{"on_desk", "queued"}})
	if err != nil {
		return 0, err
	}
	for i, card := range cards {
		if card.ID == id {
			return i + 1, nil
		}
	}
	return 0, nil
}

func mapDecisionStoreError(err error) error {
	if errors.Is(err, database.ErrDecisionCardVersion) {
		return conflictError("decision_version_conflict", "the card changed concurrently; read it again")
	}
	if err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: decision_cards.owner_type") {
		return conflictError("decision_duplicate", "an open card with this dedupe_key already exists")
	}
	return err
}

func decisionRefLabel(number int64) string {
	return "D-" + strconv.FormatInt(number, 10)
}

func decodeDecisionOptions(raw string) []DecisionOption {
	var options []DecisionOption
	if err := json.Unmarshal([]byte(raw), &options); err != nil || options == nil {
		return []DecisionOption{}
	}
	return options
}

func nullableTime(value sql.NullTime) *time.Time {
	if !value.Valid {
		return nil
	}
	t := value.Time.UTC()
	return &t
}

func decisionView(card database.DecisionCard, answers []database.DecisionCardAnswer, now time.Time) DecisionCardView {
	view := DecisionCardView{
		ID: card.ID, Number: card.Number, Ref: decisionRefLabel(card.Number),
		Owner: DecisionOwner{Type: card.OwnerType, ID: card.OwnerID, Agent: card.OwnerAgent},
		Front: card.Front, Question: card.Question, Context: card.Context, Kind: card.Kind,
		Options: decodeDecisionOptions(card.OptionsJSON), Recommended: card.Recommended, Link: card.LinkURL,
		ArtifactID: card.ArtifactID, ReadMinutes: card.ReadMinutes, Urgency: card.Urgency, Effort: card.Effort,
		DueAt: nullableTime(card.DueAt), Blocks: card.Blocks, Authorizes: card.Authorizes, OriginRef: card.OriginRef,
		DedupeKey: card.DedupeKey, Source: card.Source, Status: card.Status, SnoozedUntil: nullableTime(card.SnoozedUntil),
		PresentedAt: nullableTime(card.PresentedAt), PresentedVia: card.PresentedVia, CancelReason: card.CancelReason,
		Version: card.Version, CreatedBy: card.CreatedBy, CreatedAt: card.CreatedAt.UTC(), UpdatedAt: card.UpdatedAt.UTC(),
		ClosedAt: nullableTime(card.ClosedAt), Answers: decisionAnswerViews(answers),
	}
	if card.ProjectID.Valid {
		id := card.ProjectID.Int64
		view.ProjectID = &id
	}
	if card.DueAt.Valid && (card.Status == "queued" || card.Status == "on_desk" || card.Status == "snoozed") {
		view.Overdue = card.DueAt.Time.Before(now)
	}
	view.Important = card.Important
	view.AllowCustomAnswer = card.AllowCustomAnswer || card.Kind == "open"
	if card.Status == "cancelled" && card.Declined {
		view.Status = DecisionStatusDeclined
	}
	view.SkipCount = card.SkipCount
	view.Skipped = card.SkippedAt.Valid && card.Status == "queued"
	open := card.Status == "queued" || card.Status == "on_desk" || card.Status == "snoozed"
	view.ContextRequestable = card.ContextRequestable && card.OwnerType != DecisionOwnerUser
	view.AwaitingContext = open && card.AwaitingContext()
	if card.ContextRequestedAt.Valid {
		view.ContextRequest = &DecisionContextRequestView{
			Text: card.ContextRequest, FromAudio: card.ContextRequestFromAudio, Channel: card.ContextRequestChannel,
			RequestedBy: card.ContextRequestedBy, RequestedAt: card.ContextRequestedAt.Time.UTC(), Count: card.ContextRequestCount,
			Delivery: card.ContextDelivery, ReceivedAt: nullableTime(card.ContextReceivedAt), ReturnBy: nullableTime(card.ContextReturnBy),
			Reply: card.ContextReply, ReturnedAt: nullableTime(card.ContextReturnedAt), ReturnReason: card.ContextReturnReason,
		}
	}
	return view
}

func decisionAnswerViews(answers []database.DecisionCardAnswer) []DecisionAnswerView {
	if len(answers) == 0 {
		return nil
	}
	views := make([]DecisionAnswerView, len(answers))
	for i, answer := range answers {
		views[i] = decisionAnswerView(answer)
	}
	return views
}

func decisionAnswerView(answer database.DecisionCardAnswer) DecisionAnswerView {
	return DecisionAnswerView{
		Kind: answer.Kind, OptionID: answer.OptionID, OptionLabel: answer.OptionLabel, Text: answer.Text,
		FromAudio: answer.FromAudio, Channel: answer.Channel, AnsweredBy: answer.AnsweredBy, CreatedAt: answer.CreatedAt.UTC(),
	}
}
