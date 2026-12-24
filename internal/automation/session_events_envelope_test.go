package automation

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"openpoet/internal/coordinator"
	"openpoet/internal/database"
)

// TestSessionEventsShareTheTurnCompletedEnvelope reads each typed session
// event from GET /events, as a consumer does. A consumer that finds no
// aggregate there stops reading the feed, so each one must carry the whole
// session id in the same envelope as session.turn_completed.
func TestSessionEventsShareTheTurnCompletedEnvelope(t *testing.T) {
	db := automationTestDB(t)
	project := automationContractProject(t, db, "envelope")
	const sessionID = "3f0b7c52-8a41-4d7e-9c36-5b1f2e8d9a60"
	if err := db.CreateSession(context.Background(), &database.Session{ID: sessionID, ProjectID: project.ID, Status: "running"}); err != nil {
		t.Fatal(err)
	}

	coord := coordinator.New(db)
	coord.Start()
	t.Cleanup(coord.Stop)
	request := coordinator.InputRequest{SessionID: sessionID, QuestionID: "h_1", Kind: "approval",
		PromptKind: "tool_permission", Source: "hook", ToolName: "Bash", DetectedAt: time.Now()}
	coord.OnHookEvent(sessionID, "Stop", map[string]interface{}{})
	coord.RecordNeedsInput(request)
	coord.RecordInputResolved(request, coordinator.InputResolution{Resolution: "answered", ResolvedBy: "user:local-ui"})
	coord.RecordRunSettled(coordinator.RunSettlement{SessionID: sessionID, Outcome: "completed", Basis: "agent", Reason: "Stop"})
	// The coordinator writes the outbox in the background.
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		stored, err := db.ListEventOutboxAfter(context.Background(), 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(stored) >= 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("events on the outbox = %+v", stored)
		}
	}

	client := provisionEventClient(t, db, "envelope-reader", 43, ScopeEventsRead)
	response := automationRequest(t, automationContractHandler(t, db), client.Token, http.MethodGet, "/events?after=0&limit=100", "", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("events status=%d body=%s", response.Code, response.Body.String())
	}
	var page struct {
		Events []map[string]any `json:"events"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	byType := map[string]map[string]any{}
	for _, event := range page.Events {
		eventType, _ := event["event_type"].(string)
		byType[eventType] = event
	}
	current := byType["session.turn_completed"]
	if current == nil {
		t.Fatalf("no session.turn_completed to compare with: %s", response.Body.String())
	}

	for _, eventType := range []string{coordinator.EventNeedsInput, coordinator.EventInputResolved, coordinator.EventRunSettled} {
		t.Run(eventType, func(t *testing.T) {
			event := byType[eventType]
			if event == nil {
				t.Fatalf("not on the feed: %s", response.Body.String())
			}
			aggregate, _ := event["aggregate"].(map[string]any)
			if !maps.Equal(aggregate, map[string]any{"type": "session", "id": sessionID}) {
				t.Fatalf("aggregate = %v", event["aggregate"])
			}
			got, want := slices.Sorted(maps.Keys(event)), slices.Sorted(maps.Keys(current))
			if !slices.Equal(got, want) {
				t.Fatalf("envelope fields = %v, session.turn_completed has %v", got, want)
			}
			actor, _ := event["actor"].(map[string]any)
			currentActor, _ := current["actor"].(map[string]any)
			if !maps.Equal(actor, currentActor) || event["schema_version"] != current["schema_version"] {
				t.Fatalf("actor = %v, schema_version = %v; session.turn_completed has %v, %v",
					actor, event["schema_version"], currentActor, current["schema_version"])
			}
			payload, _ := event["payload"].(map[string]any)
			if payload["session_id"] != sessionID || payload["project_id"] != float64(project.ID) {
				t.Fatalf("payload = %v", payload)
			}
		})
	}
}
