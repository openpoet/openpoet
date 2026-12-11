package handlers

import (
	"context"
	"log"
	"slices"
	"sync"
	"time"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/notifications"
	"openpoet/internal/websocket"
)

// decisionPushInterval is the shortest gap between two pushes for urgent
// cards. A burst of urgent cards becomes one push; the rest still land in
// the notification list.
const decisionPushInterval = 2 * time.Minute

// decisionNotifySink is what the urgent-card notifier needs: a full
// notification (stored, broadcast and pushed) and a quiet one (stored and
// broadcast, no push).
type decisionNotifySink interface {
	Send(ctx context.Context, sessionID, notifType, title, body, link string) error
	Store(ctx context.Context, title, body, link string) error
}

// decisionUrgentNotifier tells the person when a card with urgency "now"
// arrives, or an open card is raised to "now". Other changes do not notify:
// the queue and its badge already show them.
type decisionUrgentNotifier struct {
	sink decisionNotifySink
	now  func() time.Time

	mu       sync.Mutex
	lastPush time.Time
}

func newDecisionUrgentNotifier(sink decisionNotifySink) *decisionUrgentNotifier {
	return &decisionUrgentNotifier{sink: sink, now: time.Now}
}

// decisionNeedsUrgentNotice reports whether a change is a new urgent card.
func decisionNeedsUrgentNotice(change application.DecisionChange) bool {
	card := change.Card
	if card.Urgency != "now" || (card.Status != "queued" && card.Status != "on_desk") {
		return false
	}
	switch change.Event {
	case application.DecisionEventCreated:
		return true
	case application.DecisionEventUpdated:
		return slices.Contains(change.Fields, "urgency")
	}
	return false
}

func (n *decisionUrgentNotifier) Notify(ctx context.Context, change application.DecisionChange) {
	if n == nil || n.sink == nil || !decisionNeedsUrgentNotice(change) {
		return
	}
	card := change.Card
	title := "Urgent decision " + card.Ref
	body := card.Front
	if body == "" {
		body = card.Question
	}
	link := "/app/decision/" + card.Ref

	n.mu.Lock()
	now := n.now()
	push := n.lastPush.IsZero() || now.Sub(n.lastPush) >= decisionPushInterval
	if push {
		n.lastPush = now
	}
	n.mu.Unlock()

	ctx = context.WithoutCancel(ctx)
	var err error
	if push {
		err = n.sink.Send(ctx, "", "question", title, body, link)
	} else {
		err = n.sink.Store(ctx, title, body, link)
	}
	if err != nil {
		log.Printf("[Decisions] urgent notification for %s failed: %v", card.Ref, err)
	}
}

// decisionNotificationSink adapts the notification service and the hub.
type decisionNotificationSink struct {
	db            *database.DB
	hub           *websocket.Hub
	notifications *notifications.Service
}

func (s decisionNotificationSink) Send(ctx context.Context, sessionID, notifType, title, body, link string) error {
	return s.notifications.Send(ctx, sessionID, notifType, title, body, link)
}

func (s decisionNotificationSink) Store(ctx context.Context, title, body, link string) error {
	notification := &database.Notification{Type: "question", Title: title, Body: body, Link: link}
	if err := s.db.CreateNotification(ctx, notification); err != nil {
		return err
	}
	if s.hub != nil {
		s.hub.BroadcastNotification(notification)
	}
	s.notifications.BroadcastUnreadCount(ctx)
	return nil
}

// decisionUrgentNotify builds the decision effects' notify hook, or nil when
// the process has no notification service (tests).
func decisionUrgentNotify(services PlatformServices) func(context.Context, application.DecisionChange) {
	if services.Notifications == nil || services.DB == nil {
		return nil
	}
	notifier := newDecisionUrgentNotifier(decisionNotificationSink{db: services.DB, hub: services.Hub, notifications: services.Notifications})
	return notifier.Notify
}

// chainDecisionNotify calls every non-nil receiver of a decision change.
func chainDecisionNotify(receivers ...func(context.Context, application.DecisionChange)) func(context.Context, application.DecisionChange) {
	return func(ctx context.Context, change application.DecisionChange) {
		for _, receive := range receivers {
			if receive != nil {
				receive(ctx, change)
			}
		}
	}
}
