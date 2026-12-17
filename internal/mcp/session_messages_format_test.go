package mcp

import (
	"strings"
	"testing"
)

func TestFormatSessionMessagesAnnouncesStaleTranscript(t *testing.T) {
	body := `{"session_id":"s1","source":"transcript","mode":"list","total":1,"messages":[{"id":"aa","role":"assistant","at":"2026-12-16T23:10:31Z","chars":2,"text":"ok"}],"has_more":false,` +
		`"stale":{"transcript_ends_at":"2026-12-16T23:10:31Z","last_input_at":"2026-12-16T23:49:19Z","reason":"the transcript file stopped being written"}}`
	text, err := FormatSessionMessages([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(text, "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "Session messages: s1") || lines[1] != "STALE TRANSCRIPT: the transcript file stopped being written" {
		t.Fatalf("stale warning not under the header:\n%s", text)
	}
	if !strings.Contains(text, "\nok") {
		t.Fatalf("messages lost:\n%s", text)
	}
	plain, _ := FormatSessionMessages([]byte(`{"session_id":"s1","source":"transcript","mode":"list","messages":[]}`))
	if strings.Contains(plain, "STALE") {
		t.Fatalf("fresh transcript flagged:\n%s", plain)
	}
}
