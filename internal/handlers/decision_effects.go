package handlers

import (
	"context"

	"openpoet/internal/application"
	"openpoet/internal/websocket"
)

// decisionEffects carries committed decision-queue changes out of the
// application service: the UI refresh signal over the events channel.
type decisionEffects struct {
	hub *websocket.Hub
}

func (e *decisionEffects) DecisionChanged(_ context.Context, change application.DecisionChange) {
	if e == nil || e.hub == nil {
		return
	}
	e.hub.BroadcastDecisionsChanged(map[string]any{
		"event": change.Event, "card_id": change.Card.ID, "number": change.Card.Number,
		"status": change.Card.Status, "urgency": change.Card.Urgency, "displaced": change.Displaced,
	})
}
