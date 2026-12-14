package handlers

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/session"
)

func newAntigravityTranscriptTest(t *testing.T, harness string) (*database.DB, *database.Session) {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "openpoet-test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	project := &database.Project{
		Name: "agy-transcript-test", Path: "/home/dev/project", Type: "local",
		Backend: string(session.BackendAntigravity), BackendConfig: `{"runtime":"acp"}`,
	}
	if err := db.CreateProject(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	sess := &database.Session{
		ID: "agy-session", ProjectID: project.ID, Status: "running", StartTime: time.Now(),
		Backend: string(session.BackendAntigravity), Model: "gemini-4-hydrogen", Effort: "low",
		Harness: harness, ProviderSessionID: "00000000-0000-4000-8000-000000000001",
	}
	if err := db.CreateSession(context.Background(), sess); err != nil {
		t.Fatal(err)
	}
	return db, sess
}

// TestAntigravityACPSessionMessagesReadPersistedTranscript: sessions.messages
// serves an Antigravity ACP session from the transcript its runner persists
// (the rows of a real agy 1.5.25 turn), not from a Claude-style JSONL path
// that never exists for agy.
func TestAntigravityACPSessionMessagesReadPersistedTranscript(t *testing.T) {
	db, sess := newAntigravityTranscriptTest(t, "antigravity/acp")
	ctx := context.Background()
	at := time.Date(2026, 12, 14, 8, 59, 44, 0, time.UTC)
	rows := []database.CodexTranscriptEvent{
		{EventID: 1, Kind: "status", Status: "warning", Title: "Antigravity", Text: "Antigravity model not applied"},
		{EventID: 2, Kind: "user", Text: "Responda exatamente: PONG"},
		{EventID: 3, Kind: "assistant", Text: "PO"},
		{EventID: 3, Kind: "assistant", Text: "NG", Append: true},
		{EventID: 4, Kind: "tokens", Status: "complete", Title: "Token usage", Text: "Input 10509, output 26"},
	}
	for i := range rows {
		rows[i].SessionID = sess.ID
		rows[i].CreatedAt = at.Add(time.Duration(i) * time.Second)
		if err := db.InsertCodexTranscriptEvent(ctx, &rows[i]); err != nil {
			t.Fatal(err)
		}
	}
	h := NewStructuredViewHandler(db, nil, nil)
	service := application.NewSessionMessageService(db, platformSessionEventReader{handler: h})
	result, err := service.Read(ctx, application.SessionMessagesQuery{SessionID: sess.ID})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ role, text string }{{"user", "Responda exatamente: PONG"}, {"assistant", "PONG"}}
	if len(result.Messages) != len(want) {
		t.Fatalf("messages = %+v, want user + assistant", result.Messages)
	}
	for i, message := range result.Messages {
		if message.Role != want[i].role || message.Text != want[i].text {
			t.Fatalf("message %d = %s %q, want %s %q", i, message.Role, message.Text, want[i].role, want[i].text)
		}
	}
}

// TestAntigravityOlderCLISessionReadsItsStoredTranscript: the agy TUI runtime
// was removed; a session recorded with its antigravity/cli harness runs over
// ACP when it is reopened, and its stored transcript is served like any other.
func TestAntigravityOlderCLISessionReadsItsStoredTranscript(t *testing.T) {
	db, sess := newAntigravityTranscriptTest(t, "antigravity/cli")
	ctx := context.Background()
	for i, row := range []database.CodexTranscriptEvent{
		{EventID: 1, Kind: "user", Text: "oi"},
		{EventID: 2, Kind: "assistant", Text: "olá"},
	} {
		row.SessionID, row.CreatedAt = sess.ID, time.Now().Add(time.Duration(i)*time.Second)
		if err := db.InsertCodexTranscriptEvent(ctx, &row); err != nil {
			t.Fatal(err)
		}
	}
	h := NewStructuredViewHandler(db, nil, nil)
	service := application.NewSessionMessageService(db, platformSessionEventReader{handler: h})
	result, err := service.Read(ctx, application.SessionMessagesQuery{SessionID: sess.ID})
	if err != nil || len(result.Messages) != 2 || result.Messages[1].Text != "olá" {
		t.Fatalf("result = %+v err = %v", result, err)
	}
}
