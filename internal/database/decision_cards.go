package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
)

// ErrDecisionCardVersion reports that a decision card changed between the
// read and the write (optimistic concurrency).
var ErrDecisionCardVersion = errors.New("decision card changed concurrently")

// DecisionCard is one question in the decision queue. The rules (ordering,
// the single card on the desk, validation) live in the application service;
// this type is only the stored row.
type DecisionCard struct {
	ID           string        `db:"id"`
	Number       int64         `db:"number"`
	OwnerType    string        `db:"owner_type"`
	OwnerID      string        `db:"owner_id"`
	OwnerAgent   string        `db:"owner_agent"`
	ProjectID    sql.NullInt64 `db:"project_id"`
	Front        string        `db:"front"`
	Question     string        `db:"question"`
	Context      string        `db:"context"`
	Kind         string        `db:"kind"`
	OptionsJSON  string        `db:"options_json"`
	Recommended  string        `db:"recommended"`
	LinkURL      string        `db:"link_url"`
	ArtifactID   string        `db:"artifact_id"`
	ReadMinutes  int           `db:"read_minutes"`
	Urgency      string        `db:"urgency"`
	Effort       string        `db:"effort"`
	DueAt        sql.NullTime  `db:"due_at"`
	Blocks       string        `db:"blocks"`
	Authorizes   string        `db:"authorizes"`
	OriginRef    string        `db:"origin_ref"`
	DedupeKey    string        `db:"dedupe_key"`
	Source       string        `db:"source"`
	Status       string        `db:"status"`
	QueuedAt     time.Time     `db:"queued_at"`
	SnoozedUntil sql.NullTime  `db:"snoozed_until"`
	PresentedAt  sql.NullTime  `db:"presented_at"`
	PresentedVia string        `db:"presented_via"`
	CancelReason string        `db:"cancel_reason"`
	Version      int64         `db:"version"`
	CreatedBy    string        `db:"created_by"`
	CreatedAt    time.Time     `db:"created_at"`
	UpdatedAt    time.Time     `db:"updated_at"`
	ClosedAt     sql.NullTime  `db:"closed_at"`

	// A context request: the person asked the owner for what is missing
	// instead of deciding. The card waits (status snoozed, until
	// ContextReturnBy) and comes back when the owner updates it.
	ContextRequest          string       `db:"context_request"`
	ContextRequestFromAudio bool         `db:"context_request_from_audio"`
	ContextRequestChannel   string       `db:"context_request_channel"`
	ContextRequestedBy      string       `db:"context_requested_by"`
	ContextRequestedAt      sql.NullTime `db:"context_requested_at"`
	ContextRequestCount     int          `db:"context_request_count"`
	ContextDelivery         string       `db:"context_delivery"`
	ContextReceivedAt       sql.NullTime `db:"context_received_at"`
	ContextReturnBy         sql.NullTime `db:"context_return_by"`
	ContextReply            string       `db:"context_reply"`
	ContextReturnedAt       sql.NullTime `db:"context_returned_at"`
	ContextReturnReason     string       `db:"context_return_reason"`
	ContextRequestable      bool         `db:"context_requestable"`
	// Skipping: a skipped card goes behind the cards not skipped in this
	// round; SkipHold > 0 brings it back after that many other cards.
	SkipCount int          `db:"skip_count"`
	SkippedAt sql.NullTime `db:"skipped_at"`
	SkipHold  int          `db:"skip_hold"`
	Important bool         `db:"important"`
	// Declined marks a cancelled card the person deleted without answering.
	Declined bool `db:"declined"`
	// AllowCustomAnswer: the person may answer with their own text instead
	// of an option (false only for a strict choice).
	AllowCustomAnswer bool `db:"allow_custom_answer"`
}

// AwaitingContext reports whether the card waits for the context the person
// asked for.
func (c *DecisionCard) AwaitingContext() bool {
	return c.ContextRequestedAt.Valid && !c.ContextReturnedAt.Valid
}

// DecisionCardAnswer is an answer to a card or a complement sent after it.
type DecisionCardAnswer struct {
	ID          int64     `db:"id"`
	CardID      string    `db:"card_id"`
	Kind        string    `db:"kind"`
	OptionID    string    `db:"option_id"`
	OptionLabel string    `db:"option_label"`
	Text        string    `db:"text"`
	FromAudio   bool      `db:"from_audio"`
	Channel     string    `db:"channel"`
	AnsweredBy  string    `db:"answered_by"`
	CreatedAt   time.Time `db:"created_at"`
}

// DecisionCardFilter selects cards for listings. Empty fields do not filter.
type DecisionCardFilter struct {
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

// decisionCardColumns lists the columns explicitly: a binary rolled back
// after a later additive migration keeps working.
const decisionCardColumns = `id, number, owner_type, owner_id, owner_agent, project_id, front, question,
	context, kind, options_json, recommended, link_url, artifact_id, read_minutes, urgency, effort,
	due_at, blocks, authorizes, origin_ref, dedupe_key, source, status, queued_at, snoozed_until,
	presented_at, presented_via, cancel_reason, version, created_by, created_at, updated_at, closed_at,
	context_request, context_request_from_audio, context_request_channel, context_requested_by, context_requested_at,
	context_request_count, context_delivery, context_received_at, context_return_by, context_reply, context_returned_at,
	context_return_reason, context_requestable, skip_count, skipped_at, skip_hold, important, declined, allow_custom_answer`

// DecisionQueueOrder is the queue order: urgency, then due date (earliest
// first, none last), then the effort of answering (quick first), then the
// time the card entered the queue.
//
// DecisionDeckOrder puts the cards skipped in this round behind the others,
// in the same order among themselves.
const DecisionDeckOrder = `CASE WHEN skipped_at IS NULL THEN 0 ELSE 1 END, ` + DecisionQueueOrder

const DecisionQueueOrder = `CASE urgency WHEN 'now' THEN 0 WHEN 'today' THEN 1 WHEN 'week' THEN 2 ELSE 3 END,
	CASE WHEN due_at IS NULL THEN 1 ELSE 0 END, due_at,
	CASE effort WHEN 'quick' THEN 0 WHEN 'medium' THEN 1 ELSE 2 END,
	queued_at, number`

// DecisionTx is the persistence surface of the decision queue inside one
// transaction. It performs no external effects.
type DecisionTx struct {
	tx *sqlx.Tx
}

// WithDecisionTx runs fn in one immediate transaction and wakes the event
// awaiters after commit.
func (d *DB) WithDecisionTx(ctx context.Context, fn func(*DecisionTx) error) error {
	tx, err := d.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&DecisionTx{tx: tx}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	d.NotifyOutboxAppended()
	return nil
}

func (t *DecisionTx) AppendEventOutbox(ctx context.Context, input EventOutboxAppend) (*EventOutboxEvent, error) {
	return AppendEventOutbox(ctx, t.tx, input)
}

// WakeSnoozed returns snoozed cards whose time has come to the queue, at the
// end of their urgency level (queued_at = the wake time).
func (t *DecisionTx) WakeSnoozed(ctx context.Context, now time.Time) ([]DecisionCard, error) {
	var cards []DecisionCard
	if err := t.tx.SelectContext(ctx, &cards, `SELECT `+decisionCardColumns+` FROM decision_cards
		WHERE status = 'snoozed' AND snoozed_until IS NOT NULL AND snoozed_until <= ?`, DecisionTime(now)); err != nil {
		return nil, err
	}
	for i := range cards {
		card := &cards[i]
		if card.AwaitingContext() {
			// The owner did not bring the context in time: the card comes
			// back with the priority it had.
			card.ContextReturnedAt = sql.NullTime{Time: DecisionTime(now), Valid: true}
			card.ContextReturnReason = "not_received"
			if card.ContextReceivedAt.Valid {
				card.ContextReturnReason = "timeout"
			}
			card.ContextReturnBy = sql.NullTime{}
		} else {
			card.QueuedAt = DecisionTime(card.SnoozedUntil.Time)
		}
		card.Status = "queued"
		card.SnoozedUntil = sql.NullTime{}
		previous := card.Version
		card.Version++
		card.UpdatedAt = DecisionTime(now)
		if err := t.UpdateCard(ctx, card, previous); err != nil {
			return nil, err
		}
	}
	return cards, nil
}

func (t *DecisionTx) NextNumber(ctx context.Context) (int64, error) {
	var number int64
	err := t.tx.GetContext(ctx, &number, `SELECT COALESCE(MAX(number), 0) + 1 FROM decision_cards`)
	return number, err
}

func (t *DecisionTx) InsertCard(ctx context.Context, card *DecisionCard) error {
	_, err := t.tx.NamedExecContext(ctx, `INSERT INTO decision_cards (`+decisionCardColumns+`) VALUES (
		:id, :number, :owner_type, :owner_id, :owner_agent, :project_id, :front, :question,
		:context, :kind, :options_json, :recommended, :link_url, :artifact_id, :read_minutes, :urgency, :effort,
		:due_at, :blocks, :authorizes, :origin_ref, :dedupe_key, :source, :status, :queued_at, :snoozed_until,
		:presented_at, :presented_via, :cancel_reason, :version, :created_by, :created_at, :updated_at, :closed_at,
		:context_request, :context_request_from_audio, :context_request_channel, :context_requested_by, :context_requested_at,
		:context_request_count, :context_delivery, :context_received_at, :context_return_by, :context_reply, :context_returned_at,
		:context_return_reason, :context_requestable, :skip_count, :skipped_at, :skip_hold, :important, :declined, :allow_custom_answer)`, card)
	return err
}

// UpdateCard writes every mutable column when the stored version is still
// previousVersion.
func (t *DecisionTx) UpdateCard(ctx context.Context, card *DecisionCard, previousVersion int64) error {
	result, err := t.tx.NamedExecContext(ctx, `UPDATE decision_cards SET
		front = :front, question = :question, context = :context, options_json = :options_json,
		recommended = :recommended, link_url = :link_url, artifact_id = :artifact_id, read_minutes = :read_minutes,
		urgency = :urgency, effort = :effort, due_at = :due_at, blocks = :blocks, authorizes = :authorizes,
		origin_ref = :origin_ref,
		status = :status, queued_at = :queued_at, snoozed_until = :snoozed_until, presented_at = :presented_at,
		presented_via = :presented_via, cancel_reason = :cancel_reason, version = :version,
		updated_at = :updated_at, closed_at = :closed_at, kind = :kind, dedupe_key = :dedupe_key,
		context_request = :context_request, context_request_from_audio = :context_request_from_audio,
		context_request_channel = :context_request_channel, context_requested_by = :context_requested_by,
		context_requested_at = :context_requested_at, context_request_count = :context_request_count,
		context_delivery = :context_delivery, context_received_at = :context_received_at,
		context_return_by = :context_return_by, context_reply = :context_reply,
		context_returned_at = :context_returned_at, context_return_reason = :context_return_reason,
		context_requestable = :context_requestable, skip_count = :skip_count, skipped_at = :skipped_at,
		skip_hold = :skip_hold, important = :important, declined = :declined,
		allow_custom_answer = :allow_custom_answer
		WHERE id = :id AND version = :previous_version`, struct {
		*DecisionCard
		PreviousVersion int64 `db:"previous_version"`
	}{card, previousVersion})
	if err != nil {
		return err
	}
	if affected, err := result.RowsAffected(); err != nil {
		return err
	} else if affected != 1 {
		return ErrDecisionCardVersion
	}
	return nil
}

func (t *DecisionTx) GetCard(ctx context.Context, id string) (*DecisionCard, error) {
	return getDecisionCard(ctx, t.tx, `id = ?`, id)
}

func (t *DecisionTx) GetCardByNumber(ctx context.Context, number int64) (*DecisionCard, error) {
	return getDecisionCard(ctx, t.tx, `number = ?`, number)
}

// GetOpenCardByDedupe returns the open card of an owner with a dedupe key.
func (t *DecisionTx) GetOpenCardByDedupe(ctx context.Context, ownerType, ownerID, dedupeKey string) (*DecisionCard, error) {
	return getDecisionCard(ctx, t.tx, `owner_type = ? AND owner_id = ? AND dedupe_key = ?
		AND status IN ('queued', 'on_desk', 'snoozed')`, ownerType, ownerID, dedupeKey)
}

// GetDeclinedCardByDedupe returns a card of an owner with a dedupe key that
// the person deleted without answering.
func (t *DecisionTx) GetDeclinedCardByDedupe(ctx context.Context, ownerType, ownerID, dedupeKey string) (*DecisionCard, error) {
	return getDecisionCard(ctx, t.tx, `owner_type = ? AND owner_id = ? AND dedupe_key = ?
		AND status = 'cancelled' AND declined = 1`, ownerType, ownerID, dedupeKey)
}

func (t *DecisionTx) DeskCard(ctx context.Context) (*DecisionCard, error) {
	return getDecisionCard(ctx, t.tx, `status = 'on_desk'`)
}

// DecisionDeckFilter narrows the queue to one deck. Empty fields do not
// filter.
type DecisionDeckFilter struct {
	Effort    string
	Urgent    bool
	UrgentBy  time.Time // with Urgent: due before this time counts as urgent
	Important bool
	Front     string
	ProjectID int64
	ExcludeID string
}

func (f DecisionDeckFilter) where() (string, []any) {
	where := `status = 'queued'`
	args := []any{}
	if f.Effort != "" {
		where += ` AND effort = ?`
		args = append(args, f.Effort)
	}
	if f.Urgent {
		where += ` AND (urgency = 'now' OR (due_at IS NOT NULL AND due_at <= ?))`
		args = append(args, DecisionTime(f.UrgentBy))
	}
	if f.Important {
		where += ` AND important = 1`
	}
	if f.Front != "" {
		where += ` AND front = ?`
		args = append(args, f.Front)
	}
	if f.ProjectID > 0 {
		where += ` AND project_id = ?`
		args = append(args, f.ProjectID)
	}
	if f.ExcludeID != "" {
		where += ` AND id <> ?`
		args = append(args, f.ExcludeID)
	}
	return where, args
}

// HeadOfQueue returns the first queued card in queue order, optionally only
// cards of one effort.
func (t *DecisionTx) HeadOfQueue(ctx context.Context, effort string) (*DecisionCard, error) {
	return t.HeadOfDeck(ctx, DecisionDeckFilter{Effort: effort})
}

// HeadOfDeck returns the first queued card of a deck: the cards skipped in
// this round come after the others.
func (t *DecisionTx) HeadOfDeck(ctx context.Context, filter DecisionDeckFilter) (*DecisionCard, error) {
	where, args := filter.where()
	var card DecisionCard
	err := t.tx.GetContext(ctx, &card, `SELECT `+decisionCardColumns+` FROM decision_cards WHERE `+where+
		` ORDER BY `+DecisionDeckOrder+` LIMIT 1`, args...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &card, nil
}

// CloseSkipRound starts a new round in a deck: its queued cards are no
// longer skipped (their skip count stays).
func (t *DecisionTx) CloseSkipRound(ctx context.Context, filter DecisionDeckFilter) error {
	filter.ExcludeID = ""
	where, args := filter.where()
	_, err := t.tx.ExecContext(ctx, `UPDATE decision_cards SET skipped_at = NULL, skip_hold = 0 WHERE `+where+
		` AND skipped_at IS NOT NULL`, args...)
	return err
}

// CountDownSkipHolds is called when a card other than presentedID is put on
// the desk: every held skip counts one card down, and a card whose hold runs
// out is no longer skipped. It does not change versions: only the order.
func (t *DecisionTx) CountDownSkipHolds(ctx context.Context, presentedID string) error {
	// SET reads the old values: a hold of 1 runs out in this statement.
	_, err := t.tx.ExecContext(ctx, `UPDATE decision_cards SET skip_hold = skip_hold - 1,
		skipped_at = CASE WHEN skip_hold = 1 THEN NULL ELSE skipped_at END
		WHERE skip_hold > 0 AND id <> ? AND status = 'queued'`, presentedID)
	return err
}

// SetContextDelivery records how a context request reached the owner. It is
// bookkeeping about delivery, not a change of the card: the version stays.
func (t *DecisionTx) SetContextDelivery(ctx context.Context, id, delivery string, requestedAt time.Time) (bool, error) {
	result, err := t.tx.ExecContext(ctx, `UPDATE decision_cards SET context_delivery = ?
		WHERE id = ? AND context_requested_at = ?`, delivery, id, DecisionTime(requestedAt))
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	return affected == 1, err
}

func (t *DecisionTx) CountOpenNowByOwner(ctx context.Context, ownerType, ownerID string) (int, error) {
	var count int
	err := t.tx.GetContext(ctx, &count, `SELECT COUNT(*) FROM decision_cards
		WHERE owner_type = ? AND owner_id = ? AND urgency = 'now' AND status IN ('queued', 'on_desk', 'snoozed')`,
		ownerType, ownerID)
	return count, err
}

func (t *DecisionTx) InsertAnswer(ctx context.Context, answer *DecisionCardAnswer) error {
	result, err := t.tx.NamedExecContext(ctx, `INSERT INTO decision_card_answers
		(card_id, kind, option_id, option_label, text, from_audio, channel, answered_by, created_at)
		VALUES (:card_id, :kind, :option_id, :option_label, :text, :from_audio, :channel, :answered_by, :created_at)`, answer)
	if err != nil {
		return err
	}
	answer.ID, err = result.LastInsertId()
	return err
}

func (t *DecisionTx) ListAnswers(ctx context.Context, cardID string) ([]DecisionCardAnswer, error) {
	return listDecisionAnswers(ctx, t.tx, cardID)
}

func (t *DecisionTx) ListCards(ctx context.Context, filter DecisionCardFilter) ([]DecisionCard, error) {
	return listDecisionCards(ctx, t.tx, filter)
}

func (t *DecisionTx) QueueCounts(ctx context.Context) (DecisionQueueCounts, error) {
	return decisionQueueCounts(ctx, t.tx)
}

// DecisionQueueCounts summarizes the open cards.
type DecisionQueueCounts struct {
	Open    int `db:"open" json:"open"`
	Queued  int `db:"queued" json:"queued"`
	Quick   int `db:"quick" json:"quick"`
	Snoozed int `db:"snoozed" json:"snoozed"`
	Now     int `db:"now" json:"now"`
	OnDesk  int `db:"on_desk" json:"on_desk"`
	// AwaitingContext counts the snoozed cards that wait for context the
	// person asked for (they are included in Snoozed too). Skipped counts the
	// queued cards skipped in this round.
	AwaitingContext int `db:"awaiting_context" json:"awaiting_context"`
	Skipped         int `db:"skipped" json:"skipped"`
	Important       int `db:"important" json:"important"`
}

// GetDecisionCard reads a card outside a transaction (by id, or by number
// when id is empty).
func (d *DB) GetDecisionCard(ctx context.Context, id string, number int64) (*DecisionCard, error) {
	if strings.TrimSpace(id) != "" {
		return getDecisionCard(ctx, d.DB, `id = ?`, id)
	}
	return getDecisionCard(ctx, d.DB, `number = ?`, number)
}

func (d *DB) ListDecisionCards(ctx context.Context, filter DecisionCardFilter) ([]DecisionCard, error) {
	return listDecisionCards(ctx, d.DB, filter)
}

func (d *DB) ListDecisionAnswers(ctx context.Context, cardID string) ([]DecisionCardAnswer, error) {
	return listDecisionAnswers(ctx, d.DB, cardID)
}

func (d *DB) DecisionQueueCounts(ctx context.Context) (DecisionQueueCounts, error) {
	return decisionQueueCounts(ctx, d.DB)
}

// DecisionTime normalizes a time for storage: UTC, whole seconds, so stored
// values sort as text in time order.
func DecisionTime(value time.Time) time.Time {
	return value.UTC().Truncate(time.Second)
}

func getDecisionCard(ctx context.Context, q sqlx.QueryerContext, where string, args ...any) (*DecisionCard, error) {
	var card DecisionCard
	err := sqlx.GetContext(ctx, q, &card, `SELECT `+decisionCardColumns+` FROM decision_cards WHERE `+where+` LIMIT 1`, args...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &card, nil
}

func listDecisionCards(ctx context.Context, q sqlx.QueryerContext, filter DecisionCardFilter) ([]DecisionCard, error) {
	clauses := []string{"1 = 1"}
	args := []any{}
	if len(filter.Statuses) > 0 {
		// declined is a cancelled card the person deleted; cancelled alone
		// is a card its owner withdrew.
		var parts []string
		for _, status := range filter.Statuses {
			switch status {
			case "declined":
				parts = append(parts, "(status = 'cancelled' AND declined = 1)")
			case "cancelled":
				parts = append(parts, "(status = 'cancelled' AND declined = 0)")
			default:
				parts = append(parts, "status = ?")
				args = append(args, status)
			}
		}
		clauses = append(clauses, "("+strings.Join(parts, " OR ")+")")
	}
	for _, field := range []struct{ column, value string }{
		{"owner_type", filter.OwnerType}, {"owner_id", filter.OwnerID}, {"owner_agent", filter.OwnerAgent},
		{"origin_ref", filter.OriginRef}, {"dedupe_key", filter.DedupeKey}, {"effort", filter.Effort}, {"artifact_id", filter.ArtifactID},
	} {
		if field.value != "" {
			clauses = append(clauses, field.column+" = ?")
			args = append(args, field.value)
		}
	}
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	args = append(args, limit)
	var cards []DecisionCard
	err := sqlx.SelectContext(ctx, q, &cards, `SELECT `+decisionCardColumns+` FROM decision_cards WHERE `+
		strings.Join(clauses, " AND ")+` ORDER BY CASE status WHEN 'on_desk' THEN 0 WHEN 'queued' THEN 1
		WHEN 'snoozed' THEN 2 ELSE 3 END, `+DecisionQueueOrder+` LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	return cards, nil
}

func listDecisionAnswers(ctx context.Context, q sqlx.QueryerContext, cardID string) ([]DecisionCardAnswer, error) {
	var answers []DecisionCardAnswer
	err := sqlx.SelectContext(ctx, q, &answers, `SELECT id, card_id, kind, option_id, option_label, text, from_audio,
		channel, answered_by, created_at FROM decision_card_answers WHERE card_id = ? ORDER BY id`, cardID)
	return answers, err
}

func decisionQueueCounts(ctx context.Context, q sqlx.QueryerContext) (DecisionQueueCounts, error) {
	var counts DecisionQueueCounts
	err := sqlx.GetContext(ctx, q, &counts, `SELECT
		COUNT(*) AS open,
		COALESCE(SUM(status IN ('queued', 'on_desk')), 0) AS queued,
		COALESCE(SUM(status IN ('queued', 'on_desk') AND effort = 'quick'), 0) AS quick,
		COALESCE(SUM(status = 'snoozed'), 0) AS snoozed,
		COALESCE(SUM(status IN ('queued', 'on_desk') AND urgency = 'now'), 0) AS now,
		COALESCE(SUM(status = 'on_desk'), 0) AS on_desk,
		COALESCE(SUM(status = 'snoozed' AND context_requested_at IS NOT NULL AND context_returned_at IS NULL), 0) AS awaiting_context,
		COALESCE(SUM(status = 'queued' AND skipped_at IS NOT NULL), 0) AS skipped,
		COALESCE(SUM(status IN ('queued', 'on_desk') AND important = 1), 0) AS important
		FROM decision_cards WHERE status IN ('queued', 'on_desk', 'snoozed')`)
	return counts, err
}
