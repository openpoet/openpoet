package session

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func requireCodexTranscriptStatus(t *testing.T, r *CodexRunner, title, text string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, event := range r.transcript {
		if event.Kind == "status" && event.Title == title && strings.Contains(event.Text, text) {
			return
		}
	}
	t.Fatalf("missing transcript status title=%q text containing %q in %#v", title, text, r.transcript)
}

func TestCodexRunnerBareEscapeInterruptsActiveTurn(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler:    func(b []byte) { out.Write(b) },
		activeTurnID:     "turn-1",
		interruptedTurns: make(map[string]bool),
	}

	if _, err := r.Write([]byte("\x1b")); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(time.Second)
	for {
		r.mu.Lock()
		activeTurnID := r.activeTurnID
		interrupted := r.interruptedTurns["turn-1"]
		r.mu.Unlock()
		if activeTurnID == "" && interrupted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ESC did not interrupt turn: activeTurnID=%q interrupted=%v", activeTurnID, interrupted)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(out.String(), "^ESC") {
		t.Fatalf("ESC output = %q, want marker", out.String())
	}
}

func TestCodexRunnerConsumesTerminalEscapeSequencesWithoutInterrupting(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler:    func(b []byte) { out.Write(b) },
		activeTurnID:     "turn-1",
		interruptedTurns: make(map[string]bool),
	}

	if _, err := r.Write([]byte("\x1b[A")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)

	r.mu.Lock()
	activeTurnID := r.activeTurnID
	interrupted := r.interruptedTurns["turn-1"]
	buffer := string(r.inputBuffer)
	r.mu.Unlock()
	if activeTurnID != "turn-1" || interrupted {
		t.Fatalf("CSI sequence interrupted turn: activeTurnID=%q interrupted=%v", activeTurnID, interrupted)
	}
	if buffer != "" {
		t.Fatalf("CSI sequence leaked into input buffer: %q", buffer)
	}
}

func TestCodexApprovalDecisionFromHookResponse(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "allow",
			raw:  `{"hookSpecificOutput":{"decision":{"behavior":"allow"}}}`,
			want: "accept",
		},
		{
			name: "allow always preserves original behavior",
			raw:  `{"hookSpecificOutput":{"decision":{"behavior":"allow","originalBehavior":"allowAlways"}}}`,
			want: "acceptForSession",
		},
		{
			name: "deny",
			raw:  `{"hookSpecificOutput":{"decision":{"behavior":"deny"}}}`,
			want: "decline",
		},
		{
			name: "unknown",
			raw:  `{"hookSpecificOutput":{"decision":{"behavior":"ask"}}}`,
			want: "cancel",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := codexApprovalDecisionFromHookResponse(json.RawMessage(tt.raw))
			if got != tt.want {
				t.Fatalf("decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCodexLegacyReviewDecision(t *testing.T) {
	tests := []struct {
		decision string
		want     string
	}{
		{decision: "accept", want: "approved"},
		{decision: "acceptForSession", want: "approved_for_session"},
		{decision: "decline", want: "denied"},
		{decision: "cancel", want: "abort"},
	}

	for _, tt := range tests {
		t.Run(tt.decision, func(t *testing.T) {
			got := codexLegacyReviewDecision(tt.decision)
			if got != tt.want {
				t.Fatalf("legacy decision = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCodexApprovalCacheKey(t *testing.T) {
	tests := []struct {
		name     string
		toolName string
		payload  map[string]interface{}
		wantKey  string
		wantOK   bool
	}{
		{
			name:     "bash command",
			toolName: "Bash",
			payload:  map[string]interface{}{"command": "go test ./..."},
			wantKey:  "Bash:go test ./...",
			wantOK:   true,
		},
		{
			name:     "bash legacy argv command",
			toolName: "Bash",
			payload:  map[string]interface{}{"command": []interface{}{"go", "test", "./internal/session"}},
			wantKey:  "Bash:go test ./internal/session",
			wantOK:   true,
		},
		{
			name:     "bash nested command action",
			toolName: "Bash",
			payload:  map[string]interface{}{"action": map[string]interface{}{"command": "rg Codex"}},
			wantKey:  "Bash:rg Codex",
			wantOK:   true,
		},
		{
			name:     "file change grant root",
			toolName: "FileChange",
			payload:  map[string]interface{}{"grantRoot": "/tmp/project"},
			wantKey:  "FileChange:/tmp/project",
			wantOK:   true,
		},
		{
			name:     "file change without grant root is not cacheable",
			toolName: "FileChange",
			payload:  map[string]interface{}{"itemId": "item-1"},
			wantOK:   false,
		},
		{
			name:     "unknown tool is not cacheable",
			toolName: "AskUserQuestion",
			payload:  map[string]interface{}{"question": "Continue?"},
			wantOK:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotKey, gotOK := codexApprovalCacheKey(tt.toolName, tt.payload)
			if gotOK != tt.wantOK {
				t.Fatalf("ok = %v, want %v", gotOK, tt.wantOK)
			}
			if gotKey != tt.wantKey {
				t.Fatalf("key = %q, want %q", gotKey, tt.wantKey)
			}
		})
	}
}

func TestCodexTerminalTextBytesNormalizesLineFeeds(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain text",
			in:   "hello",
			want: "hello",
		},
		{
			name: "lone line feeds",
			in:   "one\ntwo\nthree",
			want: "one\r\ntwo\r\nthree",
		},
		{
			name: "existing carriage returns",
			in:   "one\r\ntwo\r\n",
			want: "one\r\ntwo\r\n",
		},
		{
			name: "mixed endings",
			in:   "one\r\ntwo\nthree",
			want: "one\r\ntwo\r\nthree",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := string(codexTerminalTextBytes(tt.in))
			if got != tt.want {
				t.Fatalf("normalized = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCodexOutputPreservesVisibleInputLine(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler: func(b []byte) { out.Write(b) },
	}

	r.writePrompt()
	if _, err := r.Write([]byte("faca deploy")); err != nil {
		t.Fatalf("write input: %v", err)
	}
	r.writeContentDelta(json.RawMessage(`{"delta":"pensando alto"}`), "reasoning")

	text := out.String()
	wantSuffix := codexClearInputLine + "\r\n\x1b[90mReasoning:\x1b[0m pensando alto\r\n" + codexPromptANSI + "faca deploy"
	if !strings.HasSuffix(text, wantSuffix) {
		t.Fatalf("output did not redraw input line correctly:\n got: %q\nwant suffix: %q", text, wantSuffix)
	}
}

func TestCodexTypingWhileTurnActiveStartsOwnInputLine(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler: func(b []byte) { out.Write(b) },
		activeTurnID:  "turn-1",
	}

	if _, err := r.Write([]byte("a")); err != nil {
		t.Fatalf("write input: %v", err)
	}

	got := out.String()
	want := "\r\n" + codexPromptANSI + "a"
	if got != want {
		t.Fatalf("active-turn input line = %q, want %q", got, want)
	}
}

func TestCodexTurnStartedDoesNotEmitWorkingMessage(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler: func(b []byte) { out.Write(b) },
	}

	r.handleNotification("turn/started", json.RawMessage(`{"turn":{"id":"turn-1"}}`))

	if r.activeTurnID != "turn-1" {
		t.Fatalf("activeTurnID = %q, want turn-1", r.activeTurnID)
	}
	if r.agentPhase != "thinking" || r.agentDetail != "Starting turn" {
		t.Fatalf("phase/detail = %q/%q, want thinking/Starting turn", r.agentPhase, r.agentDetail)
	}
	if strings.Contains(out.String(), "Codex is working") {
		t.Fatalf("terminal output included working message: %q", out.String())
	}
	for _, event := range r.transcript {
		if event.Title == "Turn started" || strings.Contains(event.Text, "Codex is working") {
			t.Fatalf("transcript included working message: %#v", r.transcript)
		}
	}
}

func TestCodexInputPreservesUTF8Characters(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler: func(b []byte) { out.Write(b) },
	}

	input := "faça ação çãé"
	if _, err := r.Write([]byte(input)); err != nil {
		t.Fatalf("write input: %v", err)
	}

	if got := string(r.inputBuffer); got != input {
		t.Fatalf("input buffer = %q, want %q", got, input)
	}
	if got := out.String(); !strings.HasSuffix(got, codexPromptANSI+input) {
		t.Fatalf("output suffix = %q, want suffix %q", got, codexPromptANSI+input)
	}
}

func TestCodexPermissionsApprovalResponse(t *testing.T) {
	tests := []struct {
		name      string
		hookBody  string
		wantScope string
		wantNet   bool
	}{
		{
			name:      "allow grants requested profile for turn",
			hookBody:  `{"hookSpecificOutput":{"decision":{"behavior":"allow"}}}`,
			wantScope: "turn",
			wantNet:   true,
		},
		{
			name:      "allow always grants requested profile for session",
			hookBody:  `{"hookSpecificOutput":{"decision":{"behavior":"allow","originalBehavior":"allowAlways"}}}`,
			wantScope: "session",
			wantNet:   true,
		},
		{
			name:      "deny returns restrictive profile",
			hookBody:  `{"hookSpecificOutput":{"decision":{"behavior":"deny"}}}`,
			wantScope: "turn",
			wantNet:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/hooks/permission" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, tt.hookBody)
			}))
			t.Cleanup(server.Close)

			r := &CodexRunner{
				cfg: &SessionConfig{
					SessionID:  "session-1",
					ServerAddr: strings.TrimPrefix(server.URL, "http://"),
				},
			}
			got := r.requestOpenPoetPermissionsApproval(context.Background(), json.RawMessage(`{
				"reason":"need network",
				"permissions":{"network":{"enabled":true}}
			}`))

			if got["scope"] != tt.wantScope {
				t.Fatalf("scope = %q, want %q", got["scope"], tt.wantScope)
			}
			permissions, _ := got["permissions"].(map[string]interface{})
			network, _ := permissions["network"].(map[string]interface{})
			if network["enabled"] != tt.wantNet {
				t.Fatalf("network.enabled = %#v, want %v; response=%#v", network["enabled"], tt.wantNet, got)
			}
		})
	}
}

func TestCodexMCPElicitationResponseFromHookResponse(t *testing.T) {
	tests := []struct {
		name       string
		raw        string
		wantAction string
	}{
		{
			name:       "allow maps to accept",
			raw:        `{"hookSpecificOutput":{"decision":{"behavior":"allow"}}}`,
			wantAction: "accept",
		},
		{
			name:       "allow always maps to accept",
			raw:        `{"hookSpecificOutput":{"decision":{"behavior":"allow","originalBehavior":"allowAlways"}}}`,
			wantAction: "accept",
		},
		{
			name:       "deny maps to decline",
			raw:        `{"hookSpecificOutput":{"decision":{"behavior":"deny"}}}`,
			wantAction: "decline",
		},
		{
			name:       "unknown maps to cancel",
			raw:        `{"hookSpecificOutput":{"decision":{"behavior":"passthrough"}}}`,
			wantAction: "cancel",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := codexMCPElicitationResponseFromHookResponse(json.RawMessage(tt.raw))
			if got["action"] != tt.wantAction {
				t.Fatalf("action = %q, want %q", got["action"], tt.wantAction)
			}
		})
	}
}

func TestCodexUserInputAnswersForQuestions(t *testing.T) {
	questions := []interface{}{
		map[string]interface{}{"id": "mode", "question": "Mode?"},
		map[string]interface{}{"id": "confirm", "question": "Continue?"},
		map[string]interface{}{"id": "ignored", "question": "Ignored?"},
	}
	answers := map[string]interface{}{
		"mode":      "default",
		"Continue?": []interface{}{"yes", "always"},
	}

	got := codexUserInputAnswersForQuestions(questions, answers)

	if got["mode"].(map[string]interface{})["answers"].([]string)[0] != "default" {
		t.Fatalf("mode answer = %#v", got["mode"])
	}
	confirmAnswers := got["confirm"].(map[string]interface{})["answers"].([]string)
	if len(confirmAnswers) != 2 || confirmAnswers[0] != "yes" || confirmAnswers[1] != "always" {
		t.Fatalf("confirm answers = %#v", confirmAnswers)
	}
	if _, ok := got["ignored"]; ok {
		t.Fatalf("unexpected ignored answer: %#v", got["ignored"])
	}
}

func TestCodexSlashCommandDetection(t *testing.T) {
	tests := []struct {
		text string
		want bool
	}{
		{text: "/", want: true},
		{text: "/help", want: true},
		{text: "/status", want: true},
		{text: " /clear ", want: true},
		{text: "/new", want: true},
		{text: "/app", want: true},
		{text: "/delete", want: true},
		{text: "/import", want: true},
		{text: "/logout", want: true},
		{text: "/pets", want: true},
		{text: "/rename", want: true},
		{text: "/setup-default-sandbox", want: true},
		{text: "/subagents", want: true},
		{text: "/usage", want: true},
		{text: "/pet", want: true},
		{text: "/review", want: true},
		{text: "/tmp/openpoet", want: false},
		{text: "please run /status", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.text, func(t *testing.T) {
			if got := isCodexSlashCommand(tt.text); got != tt.want {
				t.Fatalf("isCodexSlashCommand(%q) = %v, want %v", tt.text, got, tt.want)
			}
		})
	}
}

func TestCodexCommandHelpWritesSupportedCommands(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{outputHandler: func(b []byte) { out.Write(b) }}

	result, err := r.HandleCodexCommand(context.Background(), json.RawMessage(`{"action":"help/read","params":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	if status, ok := result.(map[string]string); !ok || status["status"] != "written" {
		t.Fatalf("help result = %#v, want written status", result)
	}
	if text := out.String(); !strings.Contains(text, "Supported: /help, /status") {
		t.Fatalf("help output did not include supported commands: %q", text)
	}
}

func TestCodexSlashHelpDoesNotStartTurn(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler: func(b []byte) { out.Write(b) },
	}

	r.handleSlashCommand("/")

	text := out.String()
	if !strings.Contains(text, "Codex slash commands in OpenPoet") {
		t.Fatalf("help output did not include heading: %q", text)
	}
	if !strings.Contains(text, "OpenPoet Codex>") {
		t.Fatalf("help output did not restore prompt: %q", text)
	}
	if r.activeTurnID != "" {
		t.Fatalf("help should not start a turn, activeTurnID=%q", r.activeTurnID)
	}
}

func TestCodexSlashModelOverrideAffectsTurnParams(t *testing.T) {
	r := &CodexRunner{
		cfg: &SessionConfig{
			BackendConfig: `{"model":"gpt-default"}`,
		},
	}

	r.handleSlashCommand("/model gpt-test")
	params := r.turnStartParams("thread-1", "hello")
	if params["model"] != "gpt-test" {
		t.Fatalf("model override = %#v, want gpt-test", params["model"])
	}

	r.handleSlashCommand("/model default")
	params = r.turnStartParams("thread-1", "hello")
	if params["model"] != "gpt-default" {
		t.Fatalf("model after reset = %#v, want gpt-default", params["model"])
	}
}

func TestCodexSlashFastOverrideAffectsTurnParams(t *testing.T) {
	r := &CodexRunner{
		cfg: &SessionConfig{
			BackendConfig: `{"service_tier":"standard"}`,
		},
	}

	r.handleSlashCommand("/fast on")
	params := r.turnStartParams("thread-1", "hello")
	if params["serviceTier"] != "fast" {
		t.Fatalf("serviceTier override = %#v, want fast", params["serviceTier"])
	}

	r.handleSlashCommand("/fast off")
	params = r.turnStartParams("thread-1", "hello")
	if _, ok := params["serviceTier"]; ok {
		t.Fatalf("serviceTier should be omitted when fast is off: %#v", params["serviceTier"])
	}

	r.handleSlashCommand("/fast default")
	params = r.turnStartParams("thread-1", "hello")
	if params["serviceTier"] != "standard" {
		t.Fatalf("serviceTier after reset = %#v, want standard", params["serviceTier"])
	}
}

func TestCodexSlashPermissionsOverrideAffectsTurnParams(t *testing.T) {
	r := &CodexRunner{
		cfg: &SessionConfig{
			BackendConfig: `{"approval_policy":"on-request","sandbox_mode":"workspace-write"}`,
		},
	}

	r.handleSlashCommand("/permissions danger-full-access")
	params := r.turnStartParams("thread-1", "hello")
	if params["approvalPolicy"] != "never" {
		t.Fatalf("approvalPolicy = %#v, want never", params["approvalPolicy"])
	}
	sandbox, ok := params["sandboxPolicy"].(map[string]interface{})
	if !ok || sandbox["type"] != "dangerFullAccess" {
		t.Fatalf("sandboxPolicy = %#v, want dangerFullAccess", params["sandboxPolicy"])
	}

	r.handleSlashCommand("/permissions read-only")
	params = r.turnStartParams("thread-1", "hello")
	if params["approvalPolicy"] != "untrusted" {
		t.Fatalf("approvalPolicy = %#v, want untrusted", params["approvalPolicy"])
	}
	sandbox, ok = params["sandboxPolicy"].(map[string]interface{})
	if !ok || sandbox["type"] != "readOnly" {
		t.Fatalf("sandboxPolicy = %#v, want readOnly", params["sandboxPolicy"])
	}
}

func TestCodexSlashResumeWithoutThreadIDShowsUsage(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler: func(b []byte) { out.Write(b) },
	}

	r.handleSlashCommand("/resume")

	text := out.String()
	if !strings.Contains(text, "Usage: /resume <codex-thread-id>") {
		t.Fatalf("resume output did not include usage: %q", text)
	}
	if strings.Contains(text, "not implemented") {
		t.Fatalf("resume should be implemented, got: %q", text)
	}
}

func TestCodexCommandModelSetUpdatesFutureTurnOverrides(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler: func(b []byte) { out.Write(b) },
	}

	result, err := r.codexCommandModelSet(json.RawMessage(`{
		"model":"gpt-test",
		"reasoningEffort":"high",
		"serviceTier":"fast"
	}`))
	if err != nil {
		t.Fatalf("codexCommandModelSet returned error: %v", err)
	}

	current, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("result = %#v, want map", result)
	}
	if current["model"] != "gpt-test" {
		t.Fatalf("model = %#v, want gpt-test", current["model"])
	}
	if current["reasoningEffort"] != "high" {
		t.Fatalf("reasoningEffort = %#v, want high", current["reasoningEffort"])
	}
	if current["serviceTier"] != "fast" {
		t.Fatalf("serviceTier = %#v, want fast", current["serviceTier"])
	}
	if !strings.Contains(out.String(), "Model override set to gpt-test") {
		t.Fatalf("terminal output did not confirm model update: %q", out.String())
	}
	requireCodexTranscriptStatus(t, r, "Model", "Model override set to gpt-test")

	params := r.turnStartParams("thread-1", "hello")
	if params["model"] != "gpt-test" {
		t.Fatalf("turn model = %#v, want gpt-test", params["model"])
	}
	if params["effort"] != "high" {
		t.Fatalf("turn effort = %#v, want high", params["effort"])
	}
	if params["serviceTier"] != "fast" {
		t.Fatalf("turn serviceTier = %#v, want fast", params["serviceTier"])
	}
}

func TestCodexSessionSettingCommandsPreserveIndependentOverrides(t *testing.T) {
	r := &CodexRunner{
		cfg: &SessionConfig{BackendConfig: `{"model":"gpt-default","reasoning_effort":"medium","service_tier":"standard"}`},
	}

	if _, err := r.codexCommandSessionModelSet(json.RawMessage(`{"model":"gpt-new"}`)); err != nil {
		t.Fatalf("codexCommandSessionModelSet returned error: %v", err)
	}
	params := r.turnStartParams("thread-1", "hello")
	if params["model"] != "gpt-new" || params["effort"] != "medium" || params["serviceTier"] != "standard" {
		t.Fatalf("turn params after model change = %#v", params)
	}

	if _, err := r.codexCommandSessionEffortSet(json.RawMessage(`{"effort":"high"}`)); err != nil {
		t.Fatalf("codexCommandSessionEffortSet returned error: %v", err)
	}
	params = r.turnStartParams("thread-1", "hello")
	if params["model"] != "gpt-new" || params["effort"] != "high" || params["serviceTier"] != "standard" {
		t.Fatalf("turn params after effort change = %#v", params)
	}
}

func TestCodexCommandPermissionsSetUpdatesFutureTurnOverrides(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler: func(b []byte) { out.Write(b) },
	}

	result, err := r.codexCommandPermissionsSet(json.RawMessage(`{"preset":"read-only"}`))
	if err != nil {
		t.Fatalf("codexCommandPermissionsSet returned error: %v", err)
	}

	current, ok := result.(map[string]string)
	if !ok {
		t.Fatalf("result = %#v, want map", result)
	}
	if current["approvalPolicy"] != "untrusted" {
		t.Fatalf("approvalPolicy = %#v, want untrusted", current["approvalPolicy"])
	}
	if current["sandboxMode"] != "read-only" {
		t.Fatalf("sandboxMode = %#v, want read-only", current["sandboxMode"])
	}
	if !strings.Contains(out.String(), "Permissions updated for future turns") {
		t.Fatalf("terminal output did not confirm permission update: %q", out.String())
	}
	requireCodexTranscriptStatus(t, r, "Permissions", "Permissions updated for future turns")

	params := r.turnStartParams("thread-1", "hello")
	if params["approvalPolicy"] != "untrusted" {
		t.Fatalf("turn approvalPolicy = %#v, want untrusted", params["approvalPolicy"])
	}
	sandbox, ok := params["sandboxPolicy"].(map[string]interface{})
	if !ok || sandbox["type"] != "readOnly" {
		t.Fatalf("turn sandboxPolicy = %#v, want readOnly", params["sandboxPolicy"])
	}
}

func TestCodexCommandPermissionsSetRejectsListOnlyProfile(t *testing.T) {
	r := &CodexRunner{}

	_, err := r.codexCommandPermissionsSet(json.RawMessage(`{"profile":"custom-profile"}`))
	if err == nil {
		t.Fatal("expected profile apply to be rejected")
	}
	if !strings.Contains(err.Error(), "list-only") {
		t.Fatalf("error = %q, want list-only explanation", err.Error())
	}
}

func TestCodexCommandStopWithoutActiveTurnWritesPrompt(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler:    func(b []byte) { out.Write(b) },
		providerThreadID: "thread-1",
	}

	result, err := r.codexCommandStop()
	if err != nil {
		t.Fatalf("codexCommandStop returned error: %v", err)
	}
	payload, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("result = %#v, want map", result)
	}
	if payload["stopped"] != false {
		t.Fatalf("stopped = %#v, want false", payload["stopped"])
	}
	if !strings.Contains(out.String(), "No active Codex turn to stop.") {
		t.Fatalf("output = %q, want no-active-turn message", out.String())
	}
	if !strings.Contains(out.String(), "OpenPoet Codex>") {
		t.Fatalf("output = %q, want prompt redraw", out.String())
	}
	requireCodexTranscriptStatus(t, r, "Stop", "No active Codex turn to stop.")
}

func TestCodexAgentMessageDeltasSurviveInterleavedToolBlocks(t *testing.T) {
	r := &CodexRunner{
		outputHandler:    func([]byte) {},
		commandProcesses: make(map[string]map[string]codexCommandProcess),
	}

	r.handleNotification("item/agentMessage/delta", json.RawMessage(`{"turnId":"turn-1","itemId":"item-1","delta":"A bateria consolidada "}`))
	r.handleNotification("item/started", json.RawMessage(`{"turnId":"turn-1","item":{"type":"commandExecution","command":"searchConversationDocuments","processId":"proc-1"}}`))
	r.handleNotification("item/agentMessage/delta", json.RawMessage(`{"turnId":"turn-1","itemId":"item-1","delta":"está saudável nos componentes "}`))
	r.handleNotification("item/started", json.RawMessage(`{"turnId":"turn-1","item":{"type":"commandExecution","command":"searchConversationDocuments","processId":"proc-2"}}`))
	r.handleNotification("item/agentMessage/delta", json.RawMessage(`{"turnId":"turn-1","itemId":"item-1","delta":"principais."}`))

	r.mu.Lock()
	defer r.mu.Unlock()

	assistantIDs := make(map[int]bool)
	var merged strings.Builder
	appends := 0
	for _, event := range r.transcript {
		if event.Kind != "assistant" {
			continue
		}
		assistantIDs[event.ID] = true
		merged.WriteString(event.Text)
		if event.Append {
			appends++
		}
	}
	if len(assistantIDs) != 1 {
		t.Fatalf("assistant deltas spread across %d event IDs, want 1: %#v", len(assistantIDs), r.transcript)
	}
	if appends != 2 {
		t.Fatalf("append count = %d, want 2", appends)
	}
	if got, want := merged.String(), "A bateria consolidada está saudável nos componentes principais."; got != want {
		t.Fatalf("merged assistant text = %q, want %q", got, want)
	}

	commandBlocks := 0
	for _, event := range r.transcript {
		if event.Kind == "command" {
			commandBlocks++
			if assistantIDs[event.ID] {
				t.Fatalf("command block reused assistant event ID %d", event.ID)
			}
		}
	}
	if commandBlocks != 2 {
		t.Fatalf("command blocks = %d, want 2", commandBlocks)
	}
}

func TestCodexTranscriptStreamsResetOnTurnBoundary(t *testing.T) {
	r := &CodexRunner{
		outputHandler:    func([]byte) {},
		commandProcesses: make(map[string]map[string]codexCommandProcess),
	}

	r.addCodexTranscriptDelta("assistant", "", "first turn ")
	r.addCodexTranscriptDelta("assistant", "", "message")
	r.resetCodexTranscriptStream()
	r.addCodexTranscriptDelta("assistant", "", "second turn message")

	r.mu.Lock()
	defer r.mu.Unlock()

	assistantIDs := make(map[int]bool)
	for _, event := range r.transcript {
		if event.Kind == "assistant" {
			assistantIDs[event.ID] = true
		}
	}
	if len(assistantIDs) != 2 {
		t.Fatalf("assistant event IDs = %d, want 2 (one per turn): %#v", len(assistantIDs), r.transcript)
	}
}

func TestCodexInterruptedTurnSuppressesLateOutput(t *testing.T) {
	r := &CodexRunner{
		interruptedTurns: map[string]bool{"turn-1": true},
	}

	if !r.shouldSuppressTurnOutput(json.RawMessage(`{"turnId":"turn-1","delta":"late"}`)) {
		t.Fatal("expected interrupted turn output to be suppressed")
	}
	if r.shouldSuppressTurnOutput(json.RawMessage(`{"turnId":"turn-2","delta":"current"}`)) {
		t.Fatal("did not expect current turn output to be suppressed")
	}
	if r.shouldSuppressTurnOutput(json.RawMessage(`{"delta":"no turn"}`)) {
		t.Fatal("did not expect output without a turn id to be suppressed")
	}
}

func TestCodexCommandProcessTrackingUsesCamelCaseItemType(t *testing.T) {
	r := &CodexRunner{
		commandProcesses: make(map[string]map[string]codexCommandProcess),
	}

	r.writeItemStarted(json.RawMessage(`{
		"turnId":"turn-1",
		"item":{
			"type":"commandExecution",
			"command":"sleep 1",
			"processId":"proc-1"
		}
	}`))

	got := r.commandProcessIDsLocked("turn-1")
	if len(got) != 1 || got[0] != "proc-1" {
		t.Fatalf("tracked process IDs = %#v, want [proc-1]", got)
	}

	r.writeItemCompleted(json.RawMessage(`{
		"turnId":"turn-1",
		"item":{
			"type":"commandExecution",
			"status":"completed",
			"processId":"proc-1"
		}
	}`))
	if got := r.commandProcessIDsLocked("turn-1"); len(got) != 0 {
		t.Fatalf("tracked process IDs after completion = %#v, want empty", got)
	}
}

func TestCodexStateSnapshotIncludesAgentMetadata(t *testing.T) {
	started := time.Unix(100, 0)
	r := &CodexRunner{
		cfg:              &SessionConfig{SessionID: "session-1", BackendConfig: `{"model":"gpt-5","reasoning_effort":"high","approval_policy":"on-request","sandbox_mode":"workspace-write"}`},
		providerThreadID: "thread-1",
		activeTurnID:     "turn-1",
		agentPhase:       "running_command",
		agentDetail:      "go test ./...",
		lastInputTokens:  1200,
		lastOutputTokens: 340,
		commandProcesses: map[string]map[string]codexCommandProcess{
			"turn-1": {
				"proc-1": {ID: "proc-1", Command: "go test ./...", StartedAt: started},
			},
		},
	}

	state := r.codexStateSnapshot()
	if state["phase"] != "running_command" || state["detail"] != "go test ./..." {
		t.Fatalf("unexpected phase/detail: %#v", state)
	}
	if state["model"] != "gpt-5" || state["reasoningEffort"] != "high" {
		t.Fatalf("unexpected model fields: %#v", state)
	}
	if state["activeProcessCount"] != 1 {
		t.Fatalf("activeProcessCount = %#v, want 1", state["activeProcessCount"])
	}
	processes, ok := state["activeCommandProcesses"].([]map[string]interface{})
	if !ok || len(processes) != 1 || processes[0]["command"] != "go test ./..." {
		t.Fatalf("unexpected activeCommandProcesses: %#v", state["activeCommandProcesses"])
	}
}

func TestDisplayCodexConfigResolvesCatalogDefault(t *testing.T) {
	r := &CodexRunner{
		cfg: &SessionConfig{SessionID: "session-1", BackendConfig: `{}`},
		modelDefaults: codexModelDefaults{
			Model:           "gpt-5-codex",
			ReasoningEffort: "medium",
			ServiceTier:     "standard",
		},
		modelDefaultsByID: map[string]codexModelDefaults{
			"gpt-5-codex": {
				Model:           "gpt-5-codex",
				ReasoningEffort: "medium",
				ServiceTier:     "standard",
			},
		},
	}

	cc := r.displayCodexConfig()
	if cc.Model != "gpt-5-codex" {
		t.Fatalf("Model = %q, want resolved default", cc.Model)
	}
	if cc.ReasoningEffort != "medium" {
		t.Fatalf("ReasoningEffort = %q, want catalog default", cc.ReasoningEffort)
	}
	if cc.ServiceTier != "standard" {
		t.Fatalf("ServiceTier = %q, want catalog default", cc.ServiceTier)
	}

	state := r.codexStateSnapshot()
	if state["model"] != "gpt-5-codex" || state["reasoningEffort"] != "medium" || state["serviceTier"] != "standard" {
		t.Fatalf("snapshot did not use resolved defaults: %#v", state)
	}
}

func TestDisplayCodexConfigUsesConfiguredModelDefaults(t *testing.T) {
	r := &CodexRunner{
		cfg: &SessionConfig{SessionID: "session-1", BackendConfig: `{"model":"gpt-5-mini"}`},
		modelDefaults: codexModelDefaults{
			Model:           "gpt-5-codex",
			ReasoningEffort: "medium",
			ServiceTier:     "standard",
		},
		modelDefaultsByID: map[string]codexModelDefaults{
			"gpt-5-mini": {
				Model:           "gpt-5-mini",
				ReasoningEffort: "high",
				ServiceTier:     "flex",
			},
		},
	}

	cc := r.displayCodexConfig()
	if cc.Model != "gpt-5-mini" {
		t.Fatalf("Model = %q, want configured model", cc.Model)
	}
	if cc.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %q, want configured model default", cc.ReasoningEffort)
	}
	if cc.ServiceTier != "flex" {
		t.Fatalf("ServiceTier = %q, want configured model default", cc.ServiceTier)
	}
}

func TestSignalCodexCommandProcessRejectsInvalidProcessID(t *testing.T) {
	if err := signalCodexCommandProcess("not-a-pid"); err == nil {
		t.Fatal("expected invalid process id error")
	}
	if err := signalCodexCommandProcess("0"); err == nil {
		t.Fatal("expected non-positive process id error")
	}
}

func TestMergeCodexTranscriptEventsCollapsesDeltas(t *testing.T) {
	events := []codexTranscriptEvent{
		{ID: 1, Kind: "user", Text: "do the thing"},
		{ID: 2, Kind: "assistant", Text: "part one "},
		{ID: 2, Kind: "assistant", Text: "part two", Append: true},
		{ID: 3, Kind: "command", Command: "ls", Status: "running"},
		{ID: 3, Kind: "command", Text: "file.txt\n", Append: true},
		{ID: 3, Kind: "command", Status: "completed", Append: true},
	}

	merged := mergeCodexTranscriptEvents(events)
	if len(merged) != 3 {
		t.Fatalf("expected 3 merged events, got %d: %#v", len(merged), merged)
	}
	if merged[1].Text != "part one part two" {
		t.Fatalf("expected concatenated assistant text, got %q", merged[1].Text)
	}
	if merged[1].Append {
		t.Fatal("merged events must not carry the append flag")
	}
	if merged[2].Command != "ls" || merged[2].Status != "completed" || merged[2].Text != "file.txt\n" {
		t.Fatalf("command event merged incorrectly: %#v", merged[2])
	}
}

func TestCapCodexTranscriptEventsKeepsNewestWithinBudget(t *testing.T) {
	big := strings.Repeat("x", 1000)
	events := []codexTranscriptEvent{
		{ID: 1, Kind: "assistant", Text: big},
		{ID: 2, Kind: "assistant", Text: big},
		{ID: 3, Kind: "assistant", Text: big},
	}

	capped, truncated := capCodexTranscriptEvents(events, 2100, 10_000)
	if !truncated {
		t.Fatal("expected truncation")
	}
	if len(capped) != 2 || capped[0].ID != 2 || capped[1].ID != 3 {
		t.Fatalf("expected newest two events, got %#v", capped)
	}
}

func TestCapCodexTranscriptEventsTrimsOversizedItemWithoutSplittingRunes(t *testing.T) {
	text := strings.Repeat("é", 600) // 1200 bytes of 2-byte runes
	events := []codexTranscriptEvent{{ID: 1, Kind: "assistant", Text: text}}

	capped, truncated := capCodexTranscriptEvents(events, 10_000, 501)
	if !truncated {
		t.Fatal("expected truncation for oversized item")
	}
	if len(capped) != 1 {
		t.Fatalf("expected the item to survive, got %#v", capped)
	}
	got := capped[0].Text
	if !strings.HasPrefix(got, "… [earlier output trimmed]\n") {
		t.Fatalf("expected trim marker prefix, got %q", got[:40])
	}
	tail := strings.TrimPrefix(got, "… [earlier output trimmed]\n")
	if !utf8.ValidString(tail) {
		t.Fatal("trimmed text split a UTF-8 rune")
	}
	if len(tail) > 501 {
		t.Fatalf("tail exceeds per-item budget: %d bytes", len(tail))
	}
}

func TestCapCodexTranscriptEventsAlwaysKeepsNewestEvent(t *testing.T) {
	events := []codexTranscriptEvent{
		{ID: 1, Kind: "assistant", Text: strings.Repeat("a", 500)},
		{ID: 2, Kind: "assistant", Text: strings.Repeat("b", 500)},
	}

	capped, truncated := capCodexTranscriptEvents(events, 100, 10_000)
	if !truncated {
		t.Fatal("expected truncation")
	}
	if len(capped) != 1 || capped[0].ID != 2 {
		t.Fatalf("expected only the newest event, got %#v", capped)
	}
}

func TestCodexTurnCompletedWithFailedStatusSurfacesError(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler:    func(b []byte) { out.Write(b) },
		activeTurnID:     "turn-1",
		interruptedTurns: map[string]bool{},
		commandProcesses: map[string]map[string]codexCommandProcess{},
	}

	r.handleNotification("turn/completed", json.RawMessage(`{"threadId":"t1","turn":{"id":"turn-1","status":"failed","items":[],"error":{"message":"usage limit reached","additionalDetails":"try again later"}}}`))

	if !strings.Contains(out.String(), "usage limit reached") {
		t.Fatalf("failed turn did not reach the terminal: %q", out.String())
	}
	if r.agentPhase != "error" {
		t.Fatalf("phase = %q, want error", r.agentPhase)
	}
	found := false
	for _, event := range r.transcript {
		if event.Kind == "error" && strings.Contains(event.Text, "try again later") {
			found = true
		}
	}
	if !found {
		t.Fatalf("transcript missing failed-turn error: %#v", r.transcript)
	}
}

func TestCodexErrorNotificationWithRetryIsWarningOnly(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler:    func(b []byte) { out.Write(b) },
		interruptedTurns: map[string]bool{},
	}

	r.handleNotification("error", json.RawMessage(`{"threadId":"t1","turnId":"turn-1","willRetry":true,"error":{"message":"stream disconnected"}}`))

	if r.agentPhase == "error" {
		t.Fatalf("retryable error must not move the session to the error phase")
	}
	if !strings.Contains(out.String(), "stream disconnected") {
		t.Fatalf("retryable error did not reach the terminal: %q", out.String())
	}
	if len(r.transcript) != 1 || r.transcript[0].Kind != "warning" {
		t.Fatalf("transcript = %#v, want a single warning block", r.transcript)
	}
}

func TestCodexConfigWarningUsesSummaryAndDetails(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{outputHandler: func(b []byte) { out.Write(b) }}

	r.handleNotification("configWarning", json.RawMessage(`{"summary":"unknown key model_x","details":"remove it","path":"/home/u/.codex/config.toml"}`))

	got := out.String()
	for _, want := range []string{"unknown key model_x", "remove it", "config.toml"} {
		if !strings.Contains(got, want) {
			t.Fatalf("config warning output %q missing %q", got, want)
		}
	}
}

func TestCodexFileChangeItemStartedUsesChangesPaths(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{outputHandler: func(b []byte) { out.Write(b) }, interruptedTurns: map[string]bool{}}

	r.handleNotification("item/started", json.RawMessage(`{"turnId":"turn-1","item":{"id":"i1","type":"fileChange","status":"inProgress","changes":[{"path":"/proj/a.go","kind":"update"},{"path":"/proj/b.go","kind":"add"}]}}`))

	if r.agentPhase != "editing" {
		t.Fatalf("phase = %q, want editing", r.agentPhase)
	}
	got := out.String()
	if !strings.Contains(got, "/proj/a.go") || !strings.Contains(got, "/proj/b.go") {
		t.Fatalf("file change output %q missing edited paths", got)
	}
	if len(r.transcript) != 1 || r.transcript[0].Kind != "file" {
		t.Fatalf("transcript = %#v, want a single file block", r.transcript)
	}
}

func TestCodexMCPToolCallItemsReachTranscript(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{outputHandler: func(b []byte) { out.Write(b) }, interruptedTurns: map[string]bool{}}

	r.handleNotification("item/started", json.RawMessage(`{"turnId":"turn-1","item":{"id":"i1","type":"mcpToolCall","server":"openpoet","tool":"openpoet_read_document","status":"inProgress"}}`))
	if r.agentPhase != "running_tool" {
		t.Fatalf("phase = %q, want running_tool", r.agentPhase)
	}
	r.handleNotification("item/completed", json.RawMessage(`{"turnId":"turn-1","completedAtMs":1,"threadId":"t1","item":{"id":"i1","type":"mcpToolCall","server":"openpoet","tool":"openpoet_read_document","status":"completed","result":{"content":[{"type":"text","text":"doc"}]}}}`))

	if len(r.transcript) != 2 {
		t.Fatalf("transcript = %#v, want start and completion blocks", r.transcript)
	}
	if !strings.Contains(out.String(), "openpoet_read_document") {
		t.Fatalf("mcp tool call did not reach the terminal: %q", out.String())
	}
}

func TestCodexThreadStatusChangedMapsWaitingFlags(t *testing.T) {
	r := &CodexRunner{outputHandler: func(b []byte) {}}

	r.handleNotification("thread/status/changed", json.RawMessage(`{"threadId":"t1","status":{"type":"active","activeFlags":["waitingOnApproval"]}}`))
	if r.agentPhase != "waiting_approval" {
		t.Fatalf("phase = %q, want waiting_approval", r.agentPhase)
	}

	r.handleNotification("thread/status/changed", json.RawMessage(`{"threadId":"t1","status":{"type":"idle"}}`))
	if r.agentPhase != "waiting_approval" {
		t.Fatalf("idle status must not override turn-owned phases, got %q", r.agentPhase)
	}
}

// codexBadModelError is the payload `codex app-server` 0.154 sends when the
// account cannot use the requested model: the provider envelope arrives
// verbatim in TurnError.message, first as an `error` notification and again in
// the turn/completed payload.
const codexBadModelError = `{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"The 'gpt-does-not-exist' model is not supported when using Codex with a ChatGPT account."}}`

func TestCodexErrorAndFailedTurnReportTheFailureOnce(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{
		outputHandler:    func(b []byte) { out.Write(b) },
		activeTurnID:     "turn-1",
		interruptedTurns: map[string]bool{},
		commandProcesses: map[string]map[string]codexCommandProcess{},
	}
	encoded, err := json.Marshal(codexBadModelError)
	if err != nil {
		t.Fatalf("marshal error message: %v", err)
	}

	r.handleNotification("error", json.RawMessage(`{"threadId":"t1","turnId":"turn-1","willRetry":false,"error":{"message":`+string(encoded)+`,"codexErrorInfo":"other","additionalDetails":null}}`))
	r.handleNotification("turn/completed", json.RawMessage(`{"threadId":"t1","turn":{"id":"turn-1","status":"failed","items":[],"error":{"message":`+string(encoded)+`,"codexErrorInfo":"other"}}}`))

	errorBlocks := 0
	for _, event := range r.transcript {
		if event.Kind == "error" {
			errorBlocks++
			if strings.Contains(event.Text, `"invalid_request_error"`) {
				t.Errorf("error block kept the raw provider envelope: %q", event.Text)
			}
			if !strings.Contains(event.Text, "is not supported when using Codex") {
				t.Errorf("error block lost the provider message: %q", event.Text)
			}
		}
	}
	if errorBlocks != 1 {
		t.Fatalf("transcript has %d error blocks, want 1: %#v", errorBlocks, r.transcript)
	}
	if got := strings.Count(out.String(), "is not supported when using Codex"); got != 1 {
		t.Fatalf("terminal printed the failure %d times, want 1:\n%s", got, out.String())
	}
	if r.agentPhase != "error" {
		t.Fatalf("phase = %q, want error", r.agentPhase)
	}
	if r.activeTurnID != "" {
		t.Fatalf("activeTurnID = %q, want it cleared after turn/completed", r.activeTurnID)
	}
}

func TestCodexHumanizeErrorMessage(t *testing.T) {
	cases := map[string]string{
		codexBadModelError:            "The 'gpt-does-not-exist' model is not supported when using Codex with a ChatGPT account.",
		`{"message":"plain wrapper"}`: "plain wrapper",
		"context window exceeded":     "context window exceeded",
		`{"broken":`:                  `{"broken":`,
	}
	for input, want := range cases {
		if got := codexHumanizeErrorMessage(input); got != want {
			t.Errorf("codexHumanizeErrorMessage(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestCodexModelMetadataWarningReachesTheUser(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{outputHandler: func(b []byte) { out.Write(b) }}

	// Real 0.154 payload for an unknown model id.
	r.handleNotification("warning", json.RawMessage(`{"threadId":"t1","message":"Model metadata for `+"`gpt-does-not-exist`"+` not found. Defaulting to fallback metadata; this can degrade performance and cause issues."}`))

	if !strings.Contains(out.String(), "Model metadata for") {
		t.Fatalf("warning did not reach the terminal: %q", out.String())
	}
	if len(r.transcript) != 1 || r.transcript[0].Kind != "warning" {
		t.Fatalf("transcript = %#v, want a single warning block", r.transcript)
	}
}

func TestCodexThreadStatusSystemErrorSetsErrorPhase(t *testing.T) {
	r := &CodexRunner{outputHandler: func(b []byte) {}}

	r.handleNotification("thread/status/changed", json.RawMessage(`{"threadId":"t1","status":{"type":"systemError"}}`))

	if r.agentPhase != "error" {
		t.Fatalf("phase = %q, want error", r.agentPhase)
	}
}

func TestCodexFunctionCallOutputItemReachesTranscript(t *testing.T) {
	var out strings.Builder
	r := &CodexRunner{outputHandler: func(b []byte) { out.Write(b) }, interruptedTurns: map[string]bool{}}

	r.handleNotification("item/completed", json.RawMessage(`{"threadId":"t1","turnId":"turn-1","completedAtMs":1,"item":{"type":"functionCallOutput","id":"i1","name":"read_file","namespace":"local","output":"file contents"}}`))

	if len(r.transcript) != 1 {
		t.Fatalf("transcript = %#v, want one block", r.transcript)
	}
	event := r.transcript[0]
	if event.Command != "local read_file" || !strings.Contains(event.Text, "file contents") {
		t.Fatalf("functionCallOutput block = %#v", event)
	}
}

// fakeCodexAppServer answers the runner's JSON-RPC requests with handle.
func fakeCodexAppServer(t *testing.T, r *CodexRunner, handle func(method string, params map[string]interface{}) interface{}) {
	t.Helper()
	reader, writer := io.Pipe()
	r.stdin = writer
	t.Cleanup(func() { _ = writer.Close() })
	go func() {
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 1<<20), 1<<20)
		for scanner.Scan() {
			var req struct {
				ID     json.RawMessage        `json:"id"`
				Method string                 `json:"method"`
				Params map[string]interface{} `json:"params"`
			}
			if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
				continue
			}
			result, _ := json.Marshal(handle(req.Method, req.Params))
			r.handleMessage(&codexWireMessage{ID: req.ID, Result: result})
		}
	}()
}

func TestCodexCommandResumeExcludesTurnsAndPagesHistory(t *testing.T) {
	r := &CodexRunner{
		cfg:     &SessionConfig{},
		pending: make(map[int]chan codexRPCResponse),
	}
	var resumeParams map[string]interface{}
	var cursors []interface{}
	fakeCodexAppServer(t, r, func(method string, params map[string]interface{}) interface{} {
		switch method {
		case "thread/resume":
			resumeParams = params
			return map[string]interface{}{"thread": map[string]interface{}{"id": "thread-2"}}
		case "thread/turns/list":
			cursors = append(cursors, params["cursor"])
			if params["itemsView"] != "full" || params["sortDirection"] != "asc" {
				t.Errorf("turns/list params = %#v, want full items ascending", params)
			}
			if params["cursor"] == nil {
				return map[string]interface{}{
					"data": []interface{}{map[string]interface{}{
						"id": "turn-1", "status": "completed",
						"items": []interface{}{map[string]interface{}{
							"id": "i1", "type": "userMessage",
							"content": []interface{}{map[string]interface{}{"type": "text", "text": "primeira"}},
						}},
					}},
					"nextCursor": "page-2",
				}
			}
			return map[string]interface{}{
				"data": []interface{}{map[string]interface{}{
					"id": "turn-2", "status": "completed",
					"items": []interface{}{map[string]interface{}{"id": "i2", "type": "agentMessage", "text": "segunda"}},
				}},
				"nextCursor": nil,
			}
		}
		t.Errorf("unexpected request %s", method)
		return nil
	})

	if _, err := r.codexCommandResumeApply(context.Background(), json.RawMessage(`{"threadId":"thread-2"}`)); err != nil {
		t.Fatalf("resume returned error: %v", err)
	}
	if resumeParams["excludeTurns"] != true {
		t.Fatalf("thread/resume excludeTurns = %#v, want true", resumeParams["excludeTurns"])
	}
	if len(cursors) != 2 || cursors[1] != "page-2" {
		t.Fatalf("turns/list cursors = %#v, want [nil page-2]", cursors)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var got []string
	for _, event := range r.transcript {
		if event.Kind == "user" || event.Kind == "assistant" {
			got = append(got, event.Kind+":"+event.Text)
		}
	}
	if strings.Join(got, ",") != "user:primeira,assistant:segunda" {
		t.Fatalf("transcript = %v, want both pages in order", got)
	}
}
