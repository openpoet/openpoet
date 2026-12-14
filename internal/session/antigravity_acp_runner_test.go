package session

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"openpoet/internal/acp"
	"openpoet/internal/agyterms"
	"openpoet/internal/database"
)

// agyHarness runs an AntigravityACPRunner against the fake agent and a fake
// OpenPoet hook server.
type agyHarness struct {
	t      *testing.T
	runner *AntigravityACPRunner
	log    string

	mu        sync.Mutex
	out       bytes.Buffer
	hooks     []map[string]interface{}
	permReply func(event map[string]interface{}) string
	settings  [][2]string
}

func newAgyHarness(t *testing.T, backendConfig map[string]interface{}, mutate func(*SessionConfig, map[string]string)) *agyHarness {
	t.Helper()
	h := &agyHarness{t: t, log: filepath.Join(t.TempDir(), "agent.log")}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		var event map[string]interface{}
		_ = json.Unmarshal(body, &event)
		event["_kind"] = strings.TrimPrefix(req.URL.Path, "/api/hooks/")
		event["_backend"] = req.Header.Get("X-Backend")
		h.mu.Lock()
		h.hooks = append(h.hooks, event)
		reply := h.permReply
		h.mu.Unlock()
		if event["_kind"] == "permission" && reply != nil {
			_, _ = io.WriteString(w, reply(event))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)

	if backendConfig == nil {
		backendConfig = map[string]interface{}{}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	backendConfig["runtime"] = "acp"
	backendConfig["binary_path"] = exe
	raw, _ := json.Marshal(backendConfig)
	cfg := &SessionConfig{
		SessionID:          "s-agy",
		ServerAddr:         strings.TrimPrefix(srv.URL, "http://"),
		BackendConfig:      string(raw),
		AppendSystemPrompt: "Task: fix the bug",
		OnEffectiveSettings: func(model, effort string) {
			h.mu.Lock()
			h.settings = append(h.settings, [2]string{model, effort})
			h.mu.Unlock()
		},
	}
	env := map[string]string{
		agyFakeAgentEnv:    "1",
		"AGY_FAKE_LOG":     h.log,
		"AGY_FAKE_VERSION": "1.5.22",
	}
	if mutate != nil {
		mutate(cfg, env)
	}
	args := []string{"-test.run=^TestAgyFakeAgentProcess$"}
	r, err := NewAntigravityACPRunner(t.TempDir(), env, func(b []byte) {
		h.mu.Lock()
		h.out.Write(b)
		h.mu.Unlock()
	}, args, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.initTimeout = 20 * time.Second
	r.callTimeout = 5 * time.Second
	r.busyRetry = 50 * time.Millisecond
	h.runner = r
	t.Cleanup(func() { _ = r.Stop() })
	return h
}

func (h *agyHarness) start() {
	h.t.Helper()
	if err := h.runner.Start(context.Background()); err != nil {
		h.t.Fatalf("Start: %v\noutput: %s", err, h.output())
	}
}

func (h *agyHarness) output() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.out.String()
}

func (h *agyHarness) events(kind, name string) []map[string]interface{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []map[string]interface{}
	for _, e := range h.hooks {
		if e["_kind"] == kind && (name == "" || e["hook_event_name"] == name || e["tool_name"] == name) {
			out = append(out, e)
		}
	}
	return out
}

func (h *agyHarness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for %s\noutput: %q\nhooks: %v", what, h.output(), h.events("", ""))
}

func (h *agyHarness) waitStops(n int) []map[string]interface{} {
	h.t.Helper()
	h.waitFor("Stop hooks", func() bool { return len(h.events("event", "Stop")) >= n })
	return h.events("event", "Stop")
}

func (h *agyHarness) agentLog() []map[string]interface{} {
	data, _ := os.ReadFile(h.log)
	var out []map[string]interface{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var m map[string]interface{}
		if json.Unmarshal([]byte(line), &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func (h *agyHarness) sent(method string) []map[string]interface{} {
	var out []map[string]interface{}
	for _, m := range h.agentLog() {
		if m["method"] == method {
			params, _ := m["params"].(map[string]interface{})
			out = append(out, params)
		}
	}
	return out
}

func (h *agyHarness) send(text string) {
	h.t.Helper()
	if _, err := h.runner.Write([]byte(text + "\r")); err != nil {
		h.t.Fatal(err)
	}
}

func TestAgyACPStartNegotiatesAndAppliesSettings(t *testing.T) {
	h := newAgyHarness(t, map[string]interface{}{"model": "gemini-3-flash", "reasoning_effort": "low", "mode": "plan"}, func(cfg *SessionConfig, _ map[string]string) {
		cfg.MCPConfigJSON = `{"mcpServers":{"openpoet":{"command":"/opt/openpoet","args":["mcp-serve"],"env":{"B":"2","A":"1"}},"web":{"url":"https://example.com/mcp"}}}`
	})
	h.start()

	init := h.sent("initialize")
	if len(init) != 1 {
		t.Fatalf("initialize sent %d times", len(init))
	}
	caps := init[0]["clientCapabilities"].(map[string]interface{})
	fs := caps["fs"].(map[string]interface{})
	if fs["readTextFile"] != true || fs["writeTextFile"] != false || caps["terminal"] != false || caps["elicitation"] == nil {
		t.Fatalf("client capabilities = %v", caps)
	}
	if auth := h.sent("authenticate"); len(auth) != 1 || auth[0]["methodId"] != "oauth-personal" {
		t.Fatalf("authenticate = %v", auth)
	}
	newSession := h.sent("session/new")
	if len(newSession) != 1 {
		t.Fatalf("session/new = %v", newSession)
	}
	meta := newSession[0]["_meta"].(map[string]interface{})["antigravity"].(map[string]interface{})["systemPrompt"].(map[string]interface{})
	if meta["append"] != "Task: fix the bug" {
		t.Fatalf("system prompt meta = %v", meta)
	}
	servers := newSession[0]["mcpServers"].([]interface{})
	if len(servers) != 1 {
		t.Fatalf("only stdio servers are passed, got %v", servers)
	}
	env := servers[0].(map[string]interface{})["env"].([]interface{})
	if env[0].(map[string]interface{})["name"] != "A" {
		t.Fatalf("env must be sorted: %v", env)
	}
	if !strings.Contains(h.output(), "were not passed") {
		t.Fatalf("skipped URL server not reported: %q", h.output())
	}

	set := map[string]string{}
	for _, p := range h.sent("session/set_config_option") {
		set[p["configId"].(string)] = p["value"].(string)
	}
	// Values go out in agy's spelling ("Low"), found by id or category.
	if set["model"] != "gemini-3-flash" || set["thinking"] != "Low" || set["mode"] != "plan" {
		t.Fatalf("config options set = %v", set)
	}
	if got := h.runner.ProviderSessionID(); got != "conv-1" {
		t.Fatalf("provider session = %q", got)
	}
	h.mu.Lock()
	last := h.settings[len(h.settings)-1]
	h.mu.Unlock()
	if last != [2]string{"gemini-3-flash", "low"} {
		t.Fatalf("effective settings = %v", last)
	}
	state := h.runner.stateSnapshot()
	if state["mode"] != "plan" || state["threadId"] != "conv-1" || state["agentVersion"] != "1.5.22" {
		t.Fatalf("state = %v", state)
	}
	h.waitFor("available commands", func() bool { return len(h.runner.stateSnapshot()["availableCommands"].([]agyCommand)) == 1 })
}

func TestAgyACPTurnRendersTranscriptAndHooks(t *testing.T) {
	h := newAgyHarness(t, nil, nil)
	h.start()
	h.send("hello")
	stops := h.waitStops(1)

	started := h.events("event", "mode_changed")
	if len(started) != 1 || started[0]["prompt"] != "hello" || started[0]["_backend"] != "antigravity" {
		t.Fatalf("turn start hooks = %v", started)
	}
	if stops[0]["turn_status"] != "completed" || stops[0]["last_assistant_message"] != "Done." {
		t.Fatalf("stop = %v", stops[0])
	}
	radar := h.events("event", "PreToolUse")
	h.waitFor("radar hook", func() bool { radar = h.events("event", "PreToolUse"); return len(radar) == 1 })
	if radar[0]["tool_input"].(map[string]interface{})["file_path"] != "/home/dev/app/main.go" {
		t.Fatalf("radar = %v", radar)
	}

	snap := h.runner.transcriptSnapshot()["events"].([]codexTranscriptEvent)
	var kinds []string
	var assistant []string
	for _, e := range snap {
		kinds = append(kinds, e.Kind)
		if e.Kind == "assistant" {
			assistant = append(assistant, e.Text)
		}
	}
	joined := strings.Join(kinds, ",")
	for _, want := range []string{"user", "reasoning", "assistant", "command", "file", "plan", "tokens"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("transcript kinds %v lack %s", kinds, want)
		}
	}
	// The text before and after the tool calls are separate messages.
	if len(assistant) != 2 || assistant[0] != "Hi there" || assistant[1] != "Done." {
		t.Fatalf("assistant messages = %q", assistant)
	}
	out := h.output()
	for _, want := range []string{"$ ls -la", "file.txt", "Plan updated", "- [x] Read code", "Hi there"} {
		if !strings.Contains(out, want) {
			t.Fatalf("terminal lacks %q: %q", want, out)
		}
	}
	state := h.runner.stateSnapshot()
	if state["lastInputTokens"] != float64(10) || state["activeTurn"] != false {
		t.Fatalf("state = %v", state)
	}
}

func TestAgyACPInteractionQuestion(t *testing.T) {
	h := newAgyHarness(t, nil, nil)
	h.permReply = func(event map[string]interface{}) string {
		return `{"hookSpecificOutput":{"decision":{"behavior":"allow","updatedInput":{"answers":{"Which color?":"Blue"}}}}}`
	}
	h.start()
	h.send("ask")
	stops := h.waitStops(1)
	asks := h.events("permission", "AskUserQuestion")
	if len(asks) != 1 {
		t.Fatalf("questions = %v", asks)
	}
	q := asks[0]["tool_input"].(map[string]interface{})["questions"].([]interface{})[0].(map[string]interface{})
	if q["question"] != "Which color?" || len(q["options"].([]interface{})) != 2 {
		t.Fatalf("question = %v", q)
	}
	if !strings.Contains(stops[0]["last_assistant_message"].(string), `"optionId":"o-blue"`) {
		t.Fatalf("answer = %v", stops[0]["last_assistant_message"])
	}
}

func TestAgyACPApprovalSendsOptionIDByteForByte(t *testing.T) {
	h := newAgyHarness(t, nil, nil)
	h.permReply = func(event map[string]interface{}) string {
		if event["tool_name"] != "Bash" || event["tool_input"].(map[string]interface{})["command"] != "rm -rf build" {
			return `{}`
		}
		return `{"hookSpecificOutput":{"decision":{"behavior":"allowAlways"}}}`
	}
	h.start()
	h.send("approve")
	stops := h.waitStops(1)
	if !strings.Contains(stops[0]["last_assistant_message"].(string), `"optionId":"always "`) {
		t.Fatalf("answer = %v", stops[0]["last_assistant_message"])
	}
}

// In full access a permission request agy still sends is answered by the
// runner with the widest option, without OpenPoet's approval hook.
func TestAgyACPFullAccessAnswersPermissionItself(t *testing.T) {
	h := newAgyHarness(t, map[string]interface{}{"auto_approve": true}, nil)
	h.permReply = func(map[string]interface{}) string {
		t.Error("approval hook called in full access")
		return `{}`
	}
	h.start()
	h.send("approve")
	stops := h.waitStops(1)
	if !strings.Contains(stops[0]["last_assistant_message"].(string), `"optionId":"always "`) {
		t.Fatalf("answer = %v", stops[0]["last_assistant_message"])
	}
}

func TestAgyACPApprovalHookFailureCancels(t *testing.T) {
	h := newAgyHarness(t, nil, nil)
	h.permReply = func(map[string]interface{}) string { return `{}` }
	h.start()
	h.send("approve")
	stops := h.waitStops(1)
	if !strings.Contains(stops[0]["last_assistant_message"].(string), `"outcome":"cancelled"`) {
		t.Fatalf("answer = %v", stops[0]["last_assistant_message"])
	}
}

func TestAgyACPElicitationForm(t *testing.T) {
	h := newAgyHarness(t, nil, nil)
	h.permReply = func(event map[string]interface{}) string {
		return `{"hookSpecificOutput":{"decision":{"behavior":"allow","updatedInput":{"answers":{"First?":"Option B","q2":"something else"}}}}}`
	}
	h.start()
	h.send("form")
	stops := h.waitStops(1)
	asks := h.events("permission", "AskUserQuestion")
	qs := asks[0]["tool_input"].(map[string]interface{})["questions"].([]interface{})
	if len(qs) != 2 || qs[0].(map[string]interface{})["id"] != "q1" || qs[1].(map[string]interface{})["id"] != "q2" {
		t.Fatalf("questions = %v", qs)
	}
	msg := stops[0]["last_assistant_message"].(string)
	var answer struct {
		Action  string                 `json:"action"`
		Content map[string]interface{} `json:"content"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(msg, "form=")), &answer); err != nil {
		t.Fatalf("answer %q: %v", msg, err)
	}
	if answer.Action != "accept" || answer.Content["q1"] != "b" || answer.Content["q2_other"] != "something else" || answer.Content["q2"] != nil {
		t.Fatalf("answer = %+v", answer)
	}
}

func TestAgyACPReadTextFile(t *testing.T) {
	h := newAgyHarness(t, nil, nil)
	path := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(path, []byte("one\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.send("read:" + path)
	stops := h.waitStops(1)
	if got := stops[0]["last_assistant_message"]; got != `read={"content":"two\n"}` {
		t.Fatalf("read = %v", got)
	}
}

func TestAgyACPCancelEndsTurnInterrupted(t *testing.T) {
	h := newAgyHarness(t, nil, nil)
	h.start()
	h.send("hang")
	h.waitFor("turn output", func() bool { return strings.Contains(h.output(), "working...") })
	h.runner.Write([]byte{0x1b})
	stops := h.waitStops(1)
	if stops[0]["turn_status"] != "interrupted" {
		t.Fatalf("stop = %v", stops[0])
	}
	if len(h.sent("session/cancel")) != 1 {
		t.Fatal("session/cancel not sent")
	}
	// The session goes on.
	h.send("again")
	if stops = h.waitStops(2); stops[1]["last_assistant_message"] != "echo:again" {
		t.Fatalf("next turn = %v", stops[1])
	}
}

func TestAgyACPCancelIgnoredKillsAfterGrace(t *testing.T) {
	h := newAgyHarness(t, nil, nil)
	h.runner.cancelGrace = 300 * time.Millisecond
	h.start()
	h.send("hang-hard")
	h.waitFor("turn output", func() bool { return strings.Contains(h.output(), "working...") })
	h.runner.Write([]byte{0x03})
	select {
	case <-h.runner.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("agy not stopped after the cancel grace")
	}
	if err := h.runner.Wait(); err == nil || !strings.Contains(err.Error(), "did not end the turn") {
		t.Fatalf("Wait = %v", err)
	}
	// The user cancelled: the turn ends interrupted, the session with the reason.
	if stops := h.waitStops(1); stops[0]["turn_status"] != "interrupted" {
		t.Fatalf("stop = %v", stops[0])
	}
}

func TestAgyACPBusyPromptRetriedOnce(t *testing.T) {
	h := newAgyHarness(t, nil, nil)
	h.start()
	h.send("busy")
	stops := h.waitStops(1)
	if stops[0]["turn_status"] != "completed" || stops[0]["last_assistant_message"] != "second try" {
		t.Fatalf("stop = %v", stops[0])
	}
	if n := len(h.sent("session/prompt")); n != 2 {
		t.Fatalf("prompts sent = %d", n)
	}
}

func TestAgyACPBackgroundWorkIsItsOwnTurn(t *testing.T) {
	h := newAgyHarness(t, nil, nil)
	h.start()
	h.send("wake")
	stops := h.waitStops(2)
	if stops[1]["last_assistant_message"] != "woke up" {
		t.Fatalf("background stop = %v", stops[1])
	}
	started := h.events("event", "mode_changed")
	if len(started) != 2 || started[1]["prompt"] != nil {
		t.Fatalf("background start = %v", started)
	}
	if h.runner.stateSnapshot()["contextUsed"] != float64(1200) {
		t.Fatalf("usage not recorded: %v", h.runner.stateSnapshot())
	}
}

func TestAgyACPResumeUsesProviderSession(t *testing.T) {
	h := newAgyHarness(t, nil, func(cfg *SessionConfig, _ map[string]string) {
		cfg.IsReopen = true
		cfg.ProviderSessionID = "conv-old"
	})
	h.start()
	resumed := h.sent("session/resume")
	if len(resumed) != 1 || resumed[0]["sessionId"] != "conv-old" {
		t.Fatalf("resume = %v", resumed)
	}
	if len(h.sent("session/new")) != 0 {
		t.Fatal("a resumed session must not create a new one")
	}
	if got := h.runner.ProviderSessionID(); got != "conv-old" {
		t.Fatalf("provider session = %q", got)
	}
}

func TestAgyACPSignInRequiredIsFinal(t *testing.T) {
	h := newAgyHarness(t, nil, func(_ *SessionConfig, env map[string]string) { env["AGY_FAKE_SIGNED_OUT"] = "1" })
	err := h.runner.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Fatalf("Start = %v", err)
	}
	if len(h.sent("session/new")) != 0 {
		t.Fatal("no session may be opened while signed out")
	}
}

func TestAgyACPOldVersionRefused(t *testing.T) {
	h := newAgyHarness(t, nil, func(_ *SessionConfig, env map[string]string) { env["AGY_FAKE_VERSION"] = "1.4.9" })
	if err := h.runner.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "too old") {
		t.Fatalf("Start = %v", err)
	}
}

func TestAgyACPLiveSettingsAndCommands(t *testing.T) {
	h := newAgyHarness(t, nil, nil)
	h.start()
	ctx := context.Background()
	if err := h.runner.SetModel(ctx, "GEMINI-3-FLASH"); err != nil {
		t.Fatal(err)
	}
	if err := h.runner.SetEffort(ctx, "max"); err == nil || !strings.Contains(err.Error(), "not offered") {
		t.Fatalf("unknown effort = %v", err)
	}
	res, err := h.runner.HandleCodexCommand(ctx, json.RawMessage(`{"action":"model/list"}`))
	if err != nil {
		t.Fatal(err)
	}
	data := res.(map[string]interface{})["data"].([]map[string]interface{})
	if len(data) != 2 || data[1]["isDefault"] != true {
		t.Fatalf("model/list = %v", data)
	}
	if _, err := h.runner.HandleCodexCommand(ctx, json.RawMessage(`{"action":"input/send","params":{"text":"via ui"}}`)); err != nil {
		t.Fatal(err)
	}
	if stops := h.waitStops(1); stops[0]["last_assistant_message"] != "echo:via ui" {
		t.Fatalf("stop = %v", stops[0])
	}
	// OpenPoet's /mode is local; agy's own commands go out as prompts.
	h.send("/mode accept-edits")
	h.waitFor("mode change", func() bool { return h.runner.stateSnapshot()["mode"] == "accept-edits" })
	h.send("/review")
	if stops := h.waitStops(2); stops[1]["last_assistant_message"] != "echo:/review" {
		t.Fatalf("slash prompt = %v", stops[1])
	}
}

func TestAgyFormFieldsOrderAndTyping(t *testing.T) {
	var req agyElicitation
	_ = json.Unmarshal([]byte(`{"mode":"form","requestedSchema":{"properties":{
		"q10":{"type":"array","title":"Many?","items":{"anyOf":[{"const":"m1","title":"M1"},{"const":"m2","title":"M2"}]}},
		"q2":{"type":"boolean","title":"Sure?"},
		"q1":{"type":"string","title":"Name?"},
		"q3":{"type":"integer","title":"How many?"}
	}}}`), &req)
	fields := agyFormFields(req)
	var keys []string
	for _, f := range fields {
		keys = append(keys, f.Key)
	}
	if strings.Join(keys, ",") != "q1,q2,q3,q10" {
		t.Fatalf("order = %v", keys)
	}
	content := agyFormContent(fields, map[string]interface{}{
		"q1": "Ada", "Sure?": "Yes", "q3": "4", "q10": []interface{}{"M2", "m1"},
	})
	if content["q1"] != "Ada" || content["q2"] != true || content["q3"] != float64(4) {
		t.Fatalf("content = %v", content)
	}
	if many := content["q10"].([]string); len(many) != 2 || many[0] != "m2" {
		t.Fatalf("multi = %v", content["q10"])
	}
}

func TestAgyReadTextFileRefusesRelativeAndHuge(t *testing.T) {
	if _, err := agyReadTextFile(json.RawMessage(`{"path":"relative.txt"}`)); err == nil {
		t.Fatal("relative path accepted")
	}
	dir := t.TempDir()
	if _, err := agyReadTextFile(json.RawMessage(`{"path":"` + dir + `"}`)); err == nil {
		t.Fatal("directory accepted")
	}
}

func TestAgyACPRemoteRunnerKeepsLocalThingsLocal(t *testing.T) {
	project := &database.Project{Path: "/home/dev/app"}
	r, err := NewRemoteAntigravityACPRunner(project, map[string]string{
		antigravityMCPConfigEnv: `{"mcpServers":{}}`,
		"OPENPOET_SESSION_ID":   "s1",
	}, nil, []string{"acp"}, &SessionConfig{SessionID: "s1"}, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !r.remote || r.launch == nil {
		t.Fatal("remote runner must launch over SSH")
	}
	if _, ok := r.envVars[antigravityMCPConfigEnv]; ok {
		t.Fatal("the MCP config (with secrets) must not reach the remote command line")
	}
	if r.envVars["OPENPOET_SESSION_ID"] != "s1" {
		t.Fatalf("env = %v", r.envVars)
	}
}

func TestAgyACPRemoteOffersNoFileReadsNorLocalMCP(t *testing.T) {
	h := newAgyHarness(t, nil, func(cfg *SessionConfig, _ map[string]string) {
		cfg.ExecPath = "/opt/openpoet"
		cfg.MCPConfigJSON = `{"mcpServers":{"openpoet":{"command":"/opt/openpoet","args":["mcp-serve"]},"db":{"command":"db-mcp"}}}`
	})
	// Same fake agent, launched locally, but treated as remote.
	h.runner.remote = true
	h.runner.launch = launchLocalAgy
	h.start()
	init := h.sent("initialize")[0]["clientCapabilities"].(map[string]interface{})
	if init["fs"].(map[string]interface{})["readTextFile"] != false {
		t.Fatalf("remote sessions must not offer file reads: %v", init)
	}
	servers := h.sent("session/new")[0]["mcpServers"].([]interface{})
	if len(servers) != 1 || servers[0].(map[string]interface{})["name"] != "db" {
		t.Fatalf("servers = %v", servers)
	}
}

func TestBuildRemotePOSIXExecCommandForAgy(t *testing.T) {
	cmd := buildRemotePOSIXExecCommand(map[string]string{"OPENPOET_SESSION_ID": "s1"}, "/home/dev/app", "", "agy", "Antigravity", []string{"acp", "--agent", "my agent"})
	for _, want := range []string{"OPENPOET_AGY_BIN=", "agy not found", "Configure Antigravity Binary", "exec \"$OPENPOET_AGY_BIN\" acp --agent", "my agent", "export OPENPOET_SESSION_ID="} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("command lacks %q:\n%s", want, cmd)
		}
	}
}

// A suspended account answers with assistant text and end_turn. The turn must
// fail with the appeal link, and the session must refuse every later prompt:
// each one would count against the account.
func TestAgyACPSuspendedAccountBlocksLaterPrompts(t *testing.T) {
	for _, trigger := range []string{"suspended", "suspended-error"} {
		t.Run(trigger, func(t *testing.T) {
			h := newAgyHarness(t, nil, nil)
			h.start()
			h.send(trigger)
			stops := h.waitStops(1)
			if stops[0]["turn_status"] != "failed" {
				t.Fatalf("stop = %v", stops[0])
			}
			var found bool
			for _, e := range h.runner.transcriptSnapshot()["events"].([]codexTranscriptEvent) {
				if e.Kind == "error" && e.Title == "Antigravity account suspended" && strings.Contains(e.Text, agyterms.AppealURL) {
					found = true
				}
			}
			if !found {
				t.Fatal("no suspension block with the appeal link in the transcript")
			}
			_, _ = h.runner.Write([]byte("hello\r"))
			time.Sleep(200 * time.Millisecond)
			if n := len(h.sent("session/prompt")); n != 1 {
				t.Fatalf("prompts sent after the suspension = %d, want only the first", n)
			}
			if !strings.Contains(h.output(), agyterms.AppealURL) {
				t.Fatalf("terminal lacks the appeal link: %q", h.output())
			}
		})
	}
}

// TestAgyACPModelSlugWithEffortSuffix: `agy models` (the picker) lists one
// slug per effort (gemini-4-hydrogen-low) while ACP offers the base model and
// a separate thought_level, as agy 1.5.25 does. The slug is applied as base
// model + effort instead of being dropped.
func TestAgyACPModelSlugWithEffortSuffix(t *testing.T) {
	h := newAgyHarness(t, map[string]interface{}{"model": "gemini-3-flash-low"}, nil)
	h.start()
	set := map[string]string{}
	for _, p := range h.sent("session/set_config_option") {
		set[p["configId"].(string)] = p["value"].(string)
	}
	if set["model"] != "gemini-3-flash" || set["thinking"] != "Low" {
		t.Fatalf("config options set = %v, want base model and the slug's effort", set)
	}
	if strings.Contains(h.output(), "not applied") {
		t.Fatalf("slug reported as not applied: %q", h.output())
	}

	ctx := context.Background()
	if err := h.runner.SetModel(ctx, "gemini-3-pro-high"); err != nil {
		t.Fatal(err)
	}
	model, effort, _ := h.runner.currentSettings()
	if model != "gemini-3-pro" || !strings.EqualFold(effort, "high") {
		t.Fatalf("after SetModel: model=%q effort=%q", model, effort)
	}
	if err := h.runner.SetModel(ctx, "gemini-9-unknown-low"); err == nil || !strings.Contains(err.Error(), "gemini-9-unknown-low") {
		t.Fatalf("unknown slug = %v, want the original slug in the error", err)
	}
}

func TestSplitAgyModelEffort(t *testing.T) {
	for _, c := range []struct{ in, base, effort string }{
		{"gemini-4-hydrogen-low", "gemini-4-hydrogen", "low"},
		{"gemini-4-hydrogen-XHigh", "gemini-4-hydrogen", "xhigh"},
		{"gemini-3.8-flash-medium", "gemini-3.8-flash", "medium"},
		{"gemini-3.8-flash", "", ""},
		{"claude-opus-5-5", "", ""},
		{"-low", "", ""},
	} {
		base, effort, _ := splitAgyModelEffort(c.in)
		if base != c.base || effort != c.effort {
			t.Errorf("split(%q) = %q %q, want %q %q", c.in, base, effort, c.base, c.effort)
		}
	}
}

// TestAgyPermissionToolNamesMCPTools: agy 1.5.30 asks approval for an MCP
// tool as kind "execute" with rawInput {ServerName, ToolName, Arguments} (seen
// live on 2026-12-14). It is named mcp__server__tool, never "Bash"; a real
// command keeps the Bash name.
func TestAgyPermissionToolNamesMCPTools(t *testing.T) {
	h := newAgyHarness(t, nil, func(cfg *SessionConfig, _ map[string]string) {
		cfg.MCPConfigJSON = `{"mcpServers":{"openpoet":{"command":"/opt/openpoet","args":["mcp-exec"]}}}`
	})
	h.start()
	// agy names a session server "<name>_<8 hex>"; the configured name is used.
	tool, input := h.runner.permissionTool(acp.ToolCall{
		ToolCallID: "call_mcp", Title: "MCP Tool openpoet_list_decisions", Kind: "execute",
		RawInput: json.RawMessage(`{"Arguments":{},"ServerName":"openpoet_1a2b3c4d","ToolName":"openpoet_list_decisions"}`),
	})
	if tool != "mcp__openpoet__openpoet_list_decisions" || input["ToolName"] != "openpoet_list_decisions" {
		t.Fatalf("mcp approval = %q %v", tool, input)
	}
	// A server OpenPoet did not pass keeps agy's name.
	if tool, _ := h.runner.permissionTool(acp.ToolCall{
		ToolCallID: "call_other", Kind: "execute",
		RawInput: json.RawMessage(`{"ServerName":"github_0123abcd","ToolName":"search"}`),
	}); tool != "mcp__github_0123abcd__search" {
		t.Fatalf("unknown server approval = %q", tool)
	}
	tool, input = h.runner.permissionTool(acp.ToolCall{
		ToolCallID: "call_cmd", Title: "date", Kind: "execute",
		RawInput: json.RawMessage(`{"CommandLine":"date","WaitMsBeforeAsync":5000}`),
	})
	if tool != "Bash" || input["agy_kind"] != "execute" {
		t.Fatalf("command approval = %q %v", tool, input)
	}
}
