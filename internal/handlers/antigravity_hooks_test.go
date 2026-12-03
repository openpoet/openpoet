package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func postAntigravityHook(t *testing.T, h *HookHandler, sessionID, event, eventID string, payload map[string]any) antigravityHookResponse {
	t.Helper()
	body, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/api/hooks/antigravity?event="+event, strings.NewReader(string(body)))
	req.Header.Set("X-Session-ID", sessionID)
	req.Header.Set("X-Backend", "antigravity")
	if eventID != "" {
		req.Header.Set(hookEventIDHeader, eventID)
	}
	rr := httptest.NewRecorder()
	h.HandleAntigravityHook(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp antigravityHookResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("response %q: %v", rr.Body.String(), err)
	}
	return resp
}

type recordedToolEvent struct {
	name  string
	event map[string]interface{}
}

func recordToolEvents(h *HookHandler) func() []recordedToolEvent {
	var mu sync.Mutex
	var got []recordedToolEvent
	h.OnToolEvent = func(_ string, eventName string, ev map[string]interface{}) {
		mu.Lock()
		got = append(got, recordedToolEvent{eventName, ev})
		mu.Unlock()
	}
	return func() []recordedToolEvent {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedToolEvent(nil), got...)
	}
}

func TestAntigravityHookRequiresSessionID(t *testing.T) {
	h := newLastInputHookHandler()
	req := httptest.NewRequest(http.MethodPost, "/api/hooks/antigravity?event=Stop", strings.NewReader(`{}`))
	rr := httptest.NewRecorder()
	h.HandleAntigravityHook(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d", rr.Code)
	}
}

func TestAntigravityPreToolUseMapsToolAndAllows(t *testing.T) {
	h := newLastInputHookHandler()
	events := recordToolEvents(h)
	resp := postAntigravityHook(t, h, "s1", "PreToolUse", "", map[string]any{
		"hookEventName":  "PreToolUse",
		"conversationId": "conv-1",
		"toolCall":       map[string]any{"id": "t1", "name": "replace_file_content", "args": map[string]any{"TargetFile": "/home/dev/app/main.go"}},
	})
	if resp.Decision != "allow" {
		t.Fatalf("decision = %q", resp.Decision)
	}
	got := events()
	if len(got) != 1 || got[0].name != "PreToolUse" {
		t.Fatalf("tool events = %+v", got)
	}
	ev := got[0].event
	input := ev["tool_input"].(map[string]interface{})
	if ev["tool_name"] != "Edit" || input["file_path"] != "/home/dev/app/main.go" || input["agy_tool"] != "replace_file_content" || ev["tool_use_id"] != "t1" {
		t.Fatalf("mapped event = %+v", ev)
	}
}

func TestAntigravityPreToolUseDeniesOnConflictGate(t *testing.T) {
	h := newLastInputHookHandler()
	h.GatePreToolUse = func(_ context.Context, _ string, tool string, input map[string]interface{}) (bool, string) {
		return tool == "Write" && input["file_path"] == "/home/dev/a.txt", "held by another session"
	}
	resp := postAntigravityHook(t, h, "s1", "PreToolUse", "", map[string]any{
		"toolCall": map[string]any{"name": "write_to_file", "args": map[string]any{"TargetFile": "/home/dev/a.txt"}},
	})
	if resp.Decision != "deny" || resp.Reason != "held by another session" {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestAntigravityPreInvocationRecordsPromptOnce(t *testing.T) {
	h := newLastInputHookHandler()
	postAntigravityHook(t, h, "s1", "PreInvocation", "", map[string]any{"invocationNum": 0, "lastUserInput": "corrija o teste"})
	if got, ok := h.SubmittedPrompt("s1"); !ok || got != "corrija o teste" {
		t.Fatalf("submitted prompt = %q %v", got, ok)
	}
	postAntigravityHook(t, h, "s1", "PreInvocation", "", map[string]any{"invocationNum": 3, "lastUserInput": "outro"})
	if got, _ := h.SubmittedPrompt("s1"); got != "corrija o teste" {
		t.Fatalf("a later model call must not count as a prompt, got %q", got)
	}
}

func TestAntigravityStopClosesTurnAndDeduplicates(t *testing.T) {
	h := newLastInputHookHandler()
	events := recordToolEvents(h)
	postAntigravityHook(t, h, "s1", "PreInvocation", "", map[string]any{"invocationNum": 0, "lastUserInput": "go"})
	resp := postAntigravityHook(t, h, "s1", "Stop", "ev-1", map[string]any{"terminationReason": "NO_TOOL_CALL", "fullyIdle": true})
	if resp.Decision != "" {
		t.Fatalf("Stop must never block the stop: %+v", resp)
	}
	postAntigravityHook(t, h, "s1", "Stop", "ev-1", map[string]any{"terminationReason": "NO_TOOL_CALL"})
	stops := 0
	for _, e := range events() {
		if e.name == "Stop" {
			stops++
			if e.event["stop_reason"] != "NO_TOOL_CALL" || e.event["fully_idle"] != true {
				t.Fatalf("stop event = %+v", e.event)
			}
		}
	}
	if stops != 1 {
		t.Fatalf("stops applied = %d, want 1 (retry deduplicated)", stops)
	}
	if mode := h.GetSessionMode("s1"); mode != "idle" {
		t.Fatalf("mode after Stop = %q", mode)
	}
}

func TestAntigravityPostToolUseFailure(t *testing.T) {
	h := newLastInputHookHandler()
	events := recordToolEvents(h)
	postAntigravityHook(t, h, "s1", "PostToolUse", "", map[string]any{
		"toolCall": map[string]any{"name": "run_command", "args": map[string]any{"CommandLine": "go test ./..."}},
		"error":    "exit status 1",
	})
	got := events()
	if len(got) != 1 || got[0].name != "PostToolUseFailure" || got[0].event["tool_name"] != "Bash" {
		t.Fatalf("events = %+v", got)
	}
	if got[0].event["tool_input"].(map[string]interface{})["command"] != "go test ./..." {
		t.Fatalf("command not mapped: %+v", got[0].event)
	}
}

func TestAntigravityUnknownEventIsNeutral(t *testing.T) {
	h := newLastInputHookHandler()
	if resp := postAntigravityHook(t, h, "s1", "PostInvocation", "", map[string]any{}); resp.Decision != "" || len(resp.InjectSteps) != 0 {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestAntigravityToolToClaude(t *testing.T) {
	cases := []struct {
		name, wantTool, wantKey, wantValue string
		args                               map[string]interface{}
	}{
		{"view_file", "Read", "file_path", "/a", map[string]interface{}{"AbsolutePath": "/a"}},
		{"write_to_file", "Write", "file_path", "/b", map[string]interface{}{"TargetFile": "/b"}},
		{"multi_replace_file_content", "Edit", "file_path", "/c", map[string]interface{}{"TargetFile": "/c"}},
		{"grep_search", "Grep", "path", "/d", map[string]interface{}{"SearchPath": "/d"}},
		{"list_dir", "Grep", "path", "/e", map[string]interface{}{"DirectoryPath": "/e"}},
		{"run_command", "Bash", "command", "ls", map[string]interface{}{"CommandLine": "ls"}},
		{"browser_open", "browser_open", "file_path", "", map[string]interface{}{"url": "https://example.com"}},
	}
	for _, c := range cases {
		tool, input := antigravityToolToClaude(c.name, c.args)
		if tool != c.wantTool {
			t.Errorf("%s → %s, want %s", c.name, tool, c.wantTool)
		}
		got, _ := input[c.wantKey].(string)
		if got != c.wantValue {
			t.Errorf("%s input[%s] = %q, want %q", c.name, c.wantKey, got, c.wantValue)
		}
		if input["agy_tool"] != c.name {
			t.Errorf("%s lost agy_tool", c.name)
		}
	}
}
