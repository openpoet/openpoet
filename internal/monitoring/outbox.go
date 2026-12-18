package monitoring

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"openpoet/internal/database"
)

// Event types on the automation feed (GET /api/automation/v1/events), read by
// myLifeOS's alert central. One per incident opening and one per resolution;
// the central keys them by origin "openpoet" and the incident id.
const (
	EventAlertOpened   = "platform.alert.opened"
	EventAlertResolved = "platform.alert.resolved"
	EventAlertTest     = "platform.alert.test"
)

// OutboxPublisher appends alert events to the automation event outbox. The
// monitor starts before the database opens, so the database is attached
// later with SetDB; until then publications fail and are retried.
type OutboxPublisher struct {
	db       atomic.Pointer[database.DB]
	Instance string
}

// SetDB attaches the database.
func (p *OutboxPublisher) SetDB(db *database.DB) { p.db.Store(db) }

// AlertPayload is the event payload.
type AlertPayload struct {
	Origin     string `json:"origin"`
	Kind       string `json:"kind"` // opened, resolved, test
	IncidentID string `json:"incident_id"`
	Component  string `json:"component"`
	Key        string `json:"key"`
	Severity   string `json:"severity"`
	Summary    string `json:"summary"`
	Detail     string `json:"detail,omitempty"`
	Project    string `json:"project,omitempty"`
	ProjectID  int64  `json:"project_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	Count      int    `json:"count"`
	FirstSeen  string `json:"first_seen"`
	LastSeen   string `json:"last_seen"`
	ResolvedAt string `json:"resolved_at,omitempty"`
	Instance   string `json:"instance,omitempty"`
}

// PayloadOf renders inc as the event payload.
func PayloadOf(kind string, inc Incident, instance string) AlertPayload {
	p := AlertPayload{
		Origin: "openpoet", Kind: kind, IncidentID: inc.ID, Component: inc.Component, Key: inc.Key,
		Severity: string(inc.Severity), Summary: inc.Summary, Detail: inc.Detail, Project: inc.Project, ProjectID: inc.ProjectID,
		SessionID: inc.SessionID, Count: inc.Count,
		FirstSeen: inc.FirstSeen.UTC().Format(time.RFC3339), LastSeen: inc.LastSeen.UTC().Format(time.RFC3339),
		Instance: instance,
	}
	if kind == KindResolved && !inc.ClosedAt.IsZero() {
		p.ResolvedAt = inc.ClosedAt.UTC().Format(time.RFC3339)
	}
	return p
}

// Publish implements Publisher.
func (p *OutboxPublisher) Publish(kind string, inc Incident) error {
	db := p.db.Load()
	if db == nil {
		return fmt.Errorf("event outbox not ready")
	}
	eventType := map[string]string{KindOpened: EventAlertOpened, KindResolved: EventAlertResolved, KindTest: EventAlertTest}[kind]
	if eventType == "" {
		return fmt.Errorf("unknown alert kind %q", kind)
	}
	payload, err := json.Marshal(PayloadOf(kind, inc, p.Instance))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := database.AppendEventOutbox(ctx, tx, database.EventOutboxAppend{
		EventID:       uuid.NewString(),
		EventType:     eventType,
		AggregateType: "alert",
		AggregateID:   inc.ID,
		Actor:         "system:monitoring",
		SchemaVersion: 1,
		PayloadJSON:   string(payload),
		OccurredAt:    time.Now().UTC(),
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	db.NotifyOutboxAppended()
	return nil
}
