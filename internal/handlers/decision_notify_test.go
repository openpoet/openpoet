package handlers

import (
	"context"
	"testing"
	"time"

	"openpoet/internal/application"
)

type fakeDecisionSink struct {
	pushed []string
	stored []string
}

func (f *fakeDecisionSink) Send(_ context.Context, _, notifType, title, _, link string) error {
	if notifType != "question" {
		panic("unexpected type " + notifType)
	}
	f.pushed = append(f.pushed, title+"|"+link)
	return nil
}

func (f *fakeDecisionSink) Store(_ context.Context, title, _, link string) error {
	f.stored = append(f.stored, title+"|"+link)
	return nil
}

func urgentChange(event, ref, urgency, status string, fields ...string) application.DecisionChange {
	return application.DecisionChange{Event: event, Fields: fields, Card: application.DecisionCardView{
		Ref: ref, Front: "front", Urgency: urgency, Status: status,
	}}
}

func TestDecisionUrgentNotifierFiltersAndThrottles(t *testing.T) {
	sink := &fakeDecisionSink{}
	clock := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	n := newDecisionUrgentNotifier(sink)
	n.now = func() time.Time { return clock }
	ctx := context.Background()

	// Not urgent, not a creation, or already closed: nothing.
	n.Notify(ctx, urgentChange(application.DecisionEventCreated, "D-1", "today", "queued"))
	n.Notify(ctx, urgentChange(application.DecisionEventPresented, "D-2", "now", "on_desk"))
	n.Notify(ctx, urgentChange(application.DecisionEventUpdated, "D-2", "now", "on_desk", "context"))
	n.Notify(ctx, urgentChange(application.DecisionEventCreated, "D-3", "now", "answered"))
	if len(sink.pushed)+len(sink.stored) != 0 {
		t.Fatalf("unexpected notifications: %v %v", sink.pushed, sink.stored)
	}

	n.Notify(ctx, urgentChange(application.DecisionEventCreated, "D-4", "now", "on_desk"))
	clock = clock.Add(time.Minute)
	n.Notify(ctx, urgentChange(application.DecisionEventUpdated, "D-5", "now", "queued", "urgency"))
	clock = clock.Add(decisionPushInterval)
	n.Notify(ctx, urgentChange(application.DecisionEventCreated, "D-6", "now", "queued"))

	wantPushed := []string{"Urgent decision D-4|/app/decision/D-4", "Urgent decision D-6|/app/decision/D-6"}
	if len(sink.pushed) != 2 || sink.pushed[0] != wantPushed[0] || sink.pushed[1] != wantPushed[1] {
		t.Fatalf("pushed = %v", sink.pushed)
	}
	if len(sink.stored) != 1 || sink.stored[0] != "Urgent decision D-5|/app/decision/D-5" {
		t.Fatalf("stored = %v", sink.stored)
	}
}
