package monitoring

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"openpoet/internal/database"
)

// The monitor's alerts reach the automation feed that myLifeOS reads: one
// platform.alert.opened when the incident is announced and one
// platform.alert.resolved when it normalizes.
func TestOutboxPublisherFeedsAutomationEvents(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "outbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	pub := &OutboxPublisher{Instance: "test:8080"}

	clock := &fakeClock{t: time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)}
	m := New(Config{Publisher: pub, Now: clock.Now})
	m.Report(Event{Component: "mcp", Key: "antigravity:7", Summary: "MCP não carregado", Project: "demo", ProjectID: 7,
		SessionID: "s1", Resolution: ResolveOnSignal})
	clock.Add(time.Minute)
	m.Evaluate() // no database yet: kept for retry
	pub.SetDB(db)
	clock.Add(6 * time.Minute)
	m.Evaluate()
	m.Resolve("mcp", "antigravity:7")
	clock.Add(6 * time.Minute)
	m.Evaluate()
	if err := m.SendTest(""); err != nil {
		t.Fatal(err)
	}

	events, _, err := db.ReadEventOutboxPage(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, e := range events {
		types = append(types, e.EventType)
	}
	if len(events) != 3 || types[0] != EventAlertOpened || types[1] != EventAlertResolved || types[2] != EventAlertTest {
		t.Fatalf("events = %v", types)
	}
	var p map[string]any
	if err := json.Unmarshal([]byte(events[0].PayloadJSON), &p); err != nil {
		t.Fatal(err)
	}
	if p["origin"] != "openpoet" || p["incident_id"] != "mcp:antigravity:7" || p["severity"] != "alert" ||
		p["project_id"] != float64(7) || p["project"] != "demo" || p["instance"] != "test:8080" {
		t.Fatalf("payload %v", p)
	}
	if events[0].AggregateType != "alert" || events[0].AggregateID != "mcp:antigravity:7" || events[0].Actor != "system:monitoring" {
		t.Fatalf("event %+v", events[0])
	}
}
