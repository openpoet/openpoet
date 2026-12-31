package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/application"
	"openpoet/internal/notifications"
	"openpoet/internal/session"
	"openpoet/internal/websocket"
)

type WebSocketHandler struct {
	hub     *websocket.Hub
	api     *API
	webpush *notifications.WebPushService
}

func NewWebSocketHandler(hub *websocket.Hub, api *API, webpush *notifications.WebPushService) *WebSocketHandler {
	return &WebSocketHandler{
		hub:     hub,
		api:     api,
		webpush: webpush,
	}
}

// HandleSessionWS handles WebSocket connections for session I/O
func (h *WebSocketHandler) HandleSessionWS(w http.ResponseWriter, r *http.Request) {
	sessionID := chi.URLParam(r, "id")

	// A forced switch leaves the session without a runner for a moment; a view
	// that reconnects then must not give up on it.
	if !h.api.sessionMgr.IsSessionRunning(sessionID) && !h.api.sessionMgr.IsSessionSwitching(sessionID) {
		respondError(w, http.StatusConflict, "Session is not running")
		return
	}

	client, err := websocket.UpgradeAndServe(h.hub, w, r)
	if err != nil {
		log.Printf("WebSocket upgrade failed: %v", err)
		return
	}

	// Subscribe to session channel and hooks channel
	client.Subscribe("session:" + sessionID)
	client.Subscribe("hooks:" + sessionID)

	// Set up input handler to forward to session
	inputError := func(err error) error {
		if errors.Is(err, session.ErrSessionSwitching) {
			return &websocket.InputError{Code: "session_switching", Message: "The session is switching harnesses. Your text was not sent."}
		}
		if err != nil {
			log.Printf("Failed to write to session: %v", err)
			return &websocket.InputError{Code: "input_failed", Message: "The session did not receive your text."}
		}
		return nil
	}
	client.SetInputHandler(func(data []byte) error {
		return inputError(h.api.sessionMgr.WriteToSession(sessionID, data))
	})
	// Each of these is one operation of the manager, so a harness switch never
	// leaves the text with one agent and its Enter with the next.
	client.SetLineHandler(func(line websocket.LineInput) (bool, error) {
		switch {
		case line.Kind == "complex_edit":
			erased, err := h.api.sessionMgr.EditSessionLine(sessionID, line.Backspaces, line.Text)
			return erased, inputError(err)
		case line.Kind == "submit_line" && strings.TrimSpace(line.Text) != "":
			cut, err := h.api.sessionMgr.SubmitLine(sessionID, line.Text, 150*time.Millisecond)
			return cut, inputError(err)
		default: // typed out; without text it is only Enter
			cut, err := h.api.sessionMgr.TypeLine(sessionID, line.Text)
			return cut, inputError(err)
		}
	})
	h.api.sessionMgr.SendSwitchingState(sessionID, client.ID)

	client.SetCodexCommandHandler(func(ctx context.Context, data json.RawMessage) (interface{}, error) {
		return h.api.sessionMgr.HandleCodexCommand(ctx, sessionID, data)
	})

	// Set up resize handler - tracks per-client size and uses minimum
	client.SetResizeHandler(func(rows, cols uint16) {
		if err := h.api.sessionMgr.RegisterClientSize(sessionID, client.ID, rows, cols); err != nil {
			log.Printf("Failed to register client size: %v", err)
		}
	})

	// Hidden/background browser windows should not keep pinning the shared PTY
	// size. They can register their current size again when visible.
	client.SetResizeReleaseHandler(func() {
		h.api.sessionMgr.UnregisterClientSize(sessionID, client.ID)
	})

	// Clean up client size tracking on disconnect
	client.SetDisconnectHandler(func() {
		h.api.sessionMgr.UnregisterClientSize(sessionID, client.ID)
	})
}

// HandleEventsWS handles WebSocket connections for global events
func (h *WebSocketHandler) HandleEventsWS(w http.ResponseWriter, r *http.Request) {
	client, err := websocket.UpgradeAndServe(h.hub, w, r)
	if err != nil {
		log.Printf("WebSocket upgrade failed: %v", err)
		return
	}

	// Subscribe to global events channel
	client.Subscribe("events")
}

// HandlePushSubscribe handles push notification subscription
func (h *WebSocketHandler) HandlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	if h.webpush == nil {
		respondError(w, http.StatusServiceUnavailable, "Push notifications not configured")
		return
	}
	services, ready := h.api.platformApplicationServices()
	if !ready || services.Collaboration.NotificationDelivery == nil {
		respondError(w, http.StatusServiceUnavailable, "platform notification service is unavailable")
		return
	}

	var sub struct {
		Endpoint string `json:"endpoint"`
		Keys     struct {
			P256dh string `json:"p256dh"`
			Auth   string `json:"auth"`
		} `json:"keys"`
	}

	if err := json.NewDecoder(r.Body).Decode(&sub); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}

	if _, err := services.Collaboration.NotificationDelivery.Subscribe(platformUIContext(r), application.PushSubscriptionInput{
		Endpoint: sub.Endpoint,
		P256dh:   sub.Keys.P256dh,
		Auth:     sub.Keys.Auth,
	}, platformUIAuthorization(r)); err != nil {
		respondApplicationError(w, err)
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "subscribed"})
}

// HandlePushUnsubscribe handles push notification unsubscription
func (h *WebSocketHandler) HandlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	if h.webpush == nil {
		respondError(w, http.StatusServiceUnavailable, "Push notifications not configured")
		return
	}
	services, ready := h.api.platformApplicationServices()
	if !ready || services.Collaboration.NotificationDelivery == nil {
		respondError(w, http.StatusServiceUnavailable, "platform notification service is unavailable")
		return
	}

	var sub struct {
		Endpoint string `json:"endpoint"`
	}

	if err := json.NewDecoder(r.Body).Decode(&sub); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}

	if _, err := services.Collaboration.NotificationDelivery.Unsubscribe(
		platformUIContext(r), sub.Endpoint,
		platformUIAuthorization(r),
	); err != nil {
		respondApplicationError(w, err)
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "unsubscribed"})
}

// HandleVAPIDPublicKey returns the VAPID public key for client subscription
func (h *WebSocketHandler) HandleVAPIDPublicKey(w http.ResponseWriter, r *http.Request) {
	if h.webpush == nil {
		respondError(w, http.StatusServiceUnavailable, "Push notifications not configured")
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{
		"publicKey": h.webpush.GetPublicKey(),
	})
}

// HandleNotificationPreference returns the server-side push notification opt-out preference
func (h *WebSocketHandler) HandleNotificationPreference(w http.ResponseWriter, r *http.Request) {
	services, ready := h.api.platformApplicationServices()
	if !ready || services.Collaboration.NotificationDelivery == nil {
		respondError(w, http.StatusServiceUnavailable, "platform notification service is unavailable")
		return
	}
	preference, err := services.Collaboration.NotificationDelivery.Preference(platformUIContext(r))
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]bool{"disabled": preference.Disabled})
}

// HandleSetNotificationPreference sets the server-side push notification opt-out preference
func (h *WebSocketHandler) HandleSetNotificationPreference(w http.ResponseWriter, r *http.Request) {
	services, ready := h.api.platformApplicationServices()
	if !ready || services.Collaboration.NotificationDelivery == nil {
		respondError(w, http.StatusServiceUnavailable, "platform notification service is unavailable")
		return
	}
	var body struct {
		Disabled bool `json:"disabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}

	if _, err := services.Collaboration.NotificationDelivery.SetPreference(
		platformUIContext(r), body.Disabled,
		platformUIAuthorization(r),
	); err != nil {
		respondApplicationError(w, err)
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// HandleTestPush sends a test push notification to all subscriptions
func (h *WebSocketHandler) HandleTestPush(w http.ResponseWriter, r *http.Request) {
	if h.webpush == nil {
		respondError(w, http.StatusServiceUnavailable, "Push notifications not configured")
		return
	}
	services, ready := h.api.platformApplicationServices()
	if !ready || services.Collaboration.NotificationDelivery == nil {
		respondError(w, http.StatusServiceUnavailable, "platform notification service is unavailable")
		return
	}

	_, err := services.Collaboration.NotificationDelivery.Test(
		platformUIContext(r), platformUIAuthorization(r),
	)
	if err != nil {
		respondJSON(w, http.StatusOK, map[string]string{
			"status":  "partial",
			"message": "Some notifications failed: " + err.Error(),
		})
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{
		"status":  "sent",
		"message": "Test notification sent to all subscriptions",
	})
}
