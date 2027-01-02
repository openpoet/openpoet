package notifications

import (
	"maps"
	"testing"

	"openpoet/internal/database"
)

// web/sw.js reads these names: tests/service-worker-push-unit.js covers what it
// does with them.
func TestPushData(t *testing.T) {
	for _, session := range []string{"", "a"} {
		got := pushData(&database.Notification{ID: 42, SessionID: session, Type: "question", Title: "title", Link: "/app/decision/D-1"})
		want := map[string]string{"notification_id": "42", "session_id": session, "type": "question", "link": "/app/decision/D-1"}
		if !maps.Equal(got, want) {
			t.Errorf("pushData = %v, want %v", got, want)
		}
	}
}
