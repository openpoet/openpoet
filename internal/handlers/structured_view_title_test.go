package handlers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"openpoet/internal/jsonlview"
)

func TestStructuredViewReadsTheProgramsTitle(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	db, project, session, hub := newClaudeStructuredViewTest(t)
	handler := NewStructuredViewHandler(db, hub, nil)
	titles := make(chan string, 8)
	found := false
	handler.SetTitleRecorder(func(_ context.Context, id, title string) error {
		if id != session.ID {
			t.Errorf("title for %s", id)
		}
		found = true
		titles <- title
		return nil
	}, func(context.Context, string) bool { return !found })
	model := ""
	handler.SetEffectiveModelRecorder(func(_ context.Context, _, value string) error { model = value; return nil })

	id := session.ProviderSessionID
	if id == "" {
		id = session.ID
	}
	path := jsonlview.ResolveJSONLPath(project.Path, id)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	// A line longer than what the early read fetches: it starts in its middle.
	transcript := `{"type":"assistant","message":{"role":"assistant","model":"claude-opus-5-5","content":[{"type":"text","text":"` +
		strings.Repeat("x", int(titleTranscriptTailBytes)) + `"}]}}` + "\n" +
		`{"type":"ai-title","aiTitle":"Repair login","sessionId":"` + id + `"}` + "\n"
	if err := os.WriteFile(path, []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}

	delays := titleWatchDelays
	titleWatchDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { titleWatchDelays = delays })
	handler.WatchForTitle(session.ID)
	handler.WatchForTitle(session.ID) // the second request changes nothing
	select {
	case title := <-titles:
		if title != "Repair login" {
			t.Fatalf("title = %q", title)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no title during the turn")
	}

	handler.ReconcileEffectiveModel(context.Background(), session.ID)
	if title := <-titles; title != "Repair login" || model != "claude-opus-5-5" {
		t.Fatalf("at the end of the turn: title %q, model %q", title, model)
	}
	time.Sleep(20 * time.Millisecond)
	if len(titles) != 0 {
		t.Fatalf("%d extra reads", len(titles))
	}
}
