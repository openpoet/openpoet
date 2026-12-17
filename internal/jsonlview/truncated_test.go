package jsonlview

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A full disk cuts the agent's append at a block boundary, leaving a record
// without its end and nothing after it. The complete records still parse and
// the cut one is dropped without an error, so the transcript simply ends
// early: readers must not take that end for the end of the conversation.
func TestParseFileDropsRecordCutByFullDisk(t *testing.T) {
	complete := `{"type":"user","uuid":"u1","timestamp":"2026-12-16T23:10:00Z","message":{"role":"user","content":"before"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","timestamp":"2026-12-16T23:10:31Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}]}}` + "\n"
	cut := `{"type":"user","uuid":"u2","timestamp":"2026-12-16T23:49:19Z","message":{"role":"user","content":"` + strings.Repeat("x", 4096)
	data := (complete + cut)[:4096]
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	events, err := ParseFile(path)
	if err != nil {
		t.Fatalf("cut record must not fail the read: %v", err)
	}
	if len(events) != 2 || events[1].UUID != "a1" {
		t.Fatalf("events = %d, want the 2 complete records", len(events))
	}
}
