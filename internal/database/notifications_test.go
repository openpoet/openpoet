package database

import (
	"context"
	"testing"
)

func TestNotificationWithoutSessionIsStoredAndListed(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()
	n := &Notification{Type: "question", Title: "Urgent decision D-1", Link: "/app/decision/D-1"}
	if err := db.CreateNotification(ctx, n); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := db.GetNotification(ctx, n.ID)
	if err != nil || got.SessionID != "" || got.Link != "/app/decision/D-1" {
		t.Fatalf("get = %+v, %v", got, err)
	}
	all, err := db.ListNotifications(ctx, 10)
	if err != nil || len(all) != 1 {
		t.Fatalf("list = %+v, %v", all, err)
	}
	unread, err := db.ListUnreadNotifications(ctx)
	if err != nil || len(unread) != 1 {
		t.Fatalf("unread = %+v, %v", unread, err)
	}
}
