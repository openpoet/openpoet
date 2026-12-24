package database

import (
	"context"
	"time"
)

// ListUnresolvedInputEvents returns the session.needs_input events from
// before a given time with no session.input_resolved for the same question
// after them: the questions a previous process left open.
func (d *DB) ListUnresolvedInputEvents(ctx context.Context, before time.Time) ([]EventOutboxEvent, error) {
	var events []EventOutboxEvent
	err := d.SelectContext(ctx, &events, `
		SELECT needed.* FROM event_outbox needed
		WHERE needed.event_type = 'session.needs_input'
		  AND needed.occurred_at < ?
		  AND NOT EXISTS (
			SELECT 1 FROM event_outbox resolved
			WHERE resolved.aggregate_type = needed.aggregate_type
			  AND resolved.aggregate_id = needed.aggregate_id
			  AND resolved.sequence > needed.sequence
			  AND resolved.event_type = 'session.input_resolved'
			  AND json_extract(resolved.payload_json, '$.question_id') = json_extract(needed.payload_json, '$.question_id')
		  )
		ORDER BY needed.sequence`, before.UTC())
	return events, err
}
