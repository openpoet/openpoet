package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAgent is the agent side of a Conn: it reads the client's requests and
// writes raw lines back.
type fakeAgent struct {
	toClient   *io.PipeWriter
	fromClient *bufio.Reader
}

func newPair(t *testing.T, handler Handler) (*Conn, *fakeAgent) {
	t.Helper()
	agentOut, clientIn := io.Pipe() // agent stdout → client
	clientOut, agentIn := io.Pipe() // client → agent stdin
	conn := NewConn(agentOut, agentIn, handler)
	t.Cleanup(func() { clientIn.Close(); agentIn.Close(); clientOut.Close() })
	return conn, &fakeAgent{toClient: clientIn, fromClient: bufio.NewReader(clientOut)}
}

func (a *fakeAgent) read(t *testing.T) map[string]interface{} {
	t.Helper()
	line, err := a.fromClient.ReadBytes('\n')
	if err != nil {
		t.Fatalf("agent read: %v", err)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(line, &m); err != nil {
		t.Fatalf("client sent invalid JSON %q: %v", line, err)
	}
	return m
}

func (a *fakeAgent) send(t *testing.T, line string) {
	t.Helper()
	if _, err := io.WriteString(a.toClient, line); err != nil {
		t.Fatalf("agent write: %v", err)
	}
}

func TestCallRoundTripWithSmallIDsAndTolerantFraming(t *testing.T) {
	var mu sync.Mutex
	var notes []string
	conn, agent := newPair(t, Handler{Notification: func(method string, _ json.RawMessage) {
		mu.Lock()
		notes = append(notes, method)
		mu.Unlock()
	}})
	done := make(chan error, 1)
	var result struct {
		SessionID string `json:"sessionId"`
	}
	go func() {
		done <- conn.Call(context.Background(), "session/new", map[string]string{"cwd": "/home/dev"}, &result)
	}()
	req := agent.read(t)
	if req["id"].(float64) != 1 || req["method"] != "session/new" || req["jsonrpc"] != "2.0" {
		t.Fatalf("request = %v", req)
	}
	// Blank lines, a garbage line and a notification come first.
	agent.send(t, "\n\n{not json}\n{\"jsonrpc\":\"2.0\",\"method\":\"session/update\",\"params\":{}}\n")
	agent.send(t, `{"jsonrpc":"2.0","id":1,"result":{"sessionId":"s-1"}}`+"\n")
	if err := <-done; err != nil || result.SessionID != "s-1" {
		t.Fatalf("call = %v, %+v", err, result)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(notes) != 1 || notes[0] != "session/update" {
		t.Fatalf("notifications = %v", notes)
	}
}

func TestCallReturnsRPCErrorAndClassifies(t *testing.T) {
	conn, agent := newPair(t, Handler{})
	done := make(chan error, 1)
	go func() { done <- conn.Call(context.Background(), "session/new", nil, nil) }()
	agent.read(t)
	agent.send(t, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"Authentication required"}}`+"\n")
	err := <-done
	var rpc *RPCError
	if !errors.As(err, &rpc) || rpc.Code != -32000 || ClassifyError(err) != ErrorAuthRequired {
		t.Fatalf("err = %v", err)
	}
}

func TestLastLineWithoutNewlineAndEOFFailsPending(t *testing.T) {
	conn, agent := newPair(t, Handler{})
	first := make(chan error, 1)
	go func() { first <- conn.Call(context.Background(), "a", nil, nil) }()
	agent.read(t)
	second := make(chan error, 1)
	go func() { second <- conn.Call(context.Background(), "b", nil, nil) }()
	agent.read(t)
	// The answer to "a" ends the stream without a newline; "b" never comes.
	agent.send(t, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	agent.toClient.Close()
	if err := <-first; err != nil {
		t.Fatalf("first = %v", err)
	}
	select {
	case err := <-second:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("second = %v, want ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending call not failed on EOF")
	}
	<-conn.Done()
	if err := conn.Call(context.Background(), "c", nil, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("call after close = %v", err)
	}
}

func TestCallHonoursDeadline(t *testing.T) {
	conn, agent := newPair(t, Handler{})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	go func() { _, _ = agent.fromClient.ReadBytes('\n') }()
	if err := conn.Call(ctx, "initialize", nil, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
}

func TestIncomingRequestIsAnsweredWithSameID(t *testing.T) {
	var conn *Conn
	conn, agent := newPair(t, Handler{Request: func(id json.RawMessage, method string, _ json.RawMessage) {
		if method == "session/request_permission" {
			_ = conn.Respond(id, PermissionSelected("allow-once-1 "))
		}
	}})
	agent.send(t, `{"jsonrpc":"2.0","id":"perm-7","method":"session/request_permission","params":{}}`+"\n")
	resp := agent.read(t)
	if resp["id"] != "perm-7" {
		t.Fatalf("response id = %v", resp["id"])
	}
	outcome := resp["result"].(map[string]interface{})["outcome"].(map[string]interface{})
	if outcome["optionId"] != "allow-once-1 " {
		t.Fatalf("option id must be sent byte for byte, got %q", outcome["optionId"])
	}
}

func TestUnhandledRequestGetsMethodNotFound(t *testing.T) {
	_, agent := newPair(t, Handler{})
	agent.send(t, `{"jsonrpc":"2.0","id":3,"method":"terminal/create","params":{}}`+"\n")
	resp := agent.read(t)
	if resp["error"].(map[string]interface{})["code"].(float64) != -32601 {
		t.Fatalf("resp = %v", resp)
	}
}

func TestInitializeResultAcceptsBothShapes(t *testing.T) {
	var v1, v2 InitializeResult
	_ = json.Unmarshal([]byte(`{"protocolVersion":1,"agentInfo":{"name":"Antigravity ACP Server","version":"v1.5.22"},"agentCapabilities":{"loadSession":true,"promptCapabilities":{"image":true},"sessionCapabilities":{"resume":{}}}}`), &v1)
	_ = json.Unmarshal([]byte(`{"protocolVersion":2,"info":{"name":"x","version":"2.0.0"},"capabilities":{"mcpCapabilities":{"http":true}}}`), &v2)
	if v1.Agent().Version != "v1.5.22" || !v1.Caps().PromptCapabilities.Image || !v1.Caps().SessionCapabilities.SupportsResume() {
		t.Fatalf("v1 = %+v", v1)
	}
	if v2.Agent().Name != "x" || !v2.Caps().MCPCapabilities.HTTP || v2.Caps().SessionCapabilities.SupportsResume() {
		t.Fatalf("v2 = %+v", v2)
	}
}

func TestConfigOptionValuesFlatAndGrouped(t *testing.T) {
	var opts []ConfigOption
	_ = json.Unmarshal([]byte(`[
	 {"id":"model","name":"Model","type":"select","currentValue":"gemini-3-pro","options":[{"name":"Gemini","options":[{"value":"gemini-3-pro","name":"Gemini 3 Pro"}]},{"name":"Anthropic","options":[{"value":"claude-opus-5-5","name":"Claude Opus"}]}]},
	 {"id":"thinking","category":"thought_level","currentValue":"High","options":[{"value":"Low","name":"Low"},{"value":"High","name":"High"}]},
	 {"id":"mode","category":"mode","currentValue":"default","options":[{"value":"default"},{"value":"accept-edits"},{"value":"plan"}]}
	]`), &opts)
	model, ok := FindConfigOption(opts, "model", "")
	if !ok || model.Current() != "gemini-3-pro" || len(model.Values()) != 2 || model.Values()[1].Group != "Anthropic" {
		t.Fatalf("model = %+v values=%+v", model, model.Values())
	}
	thinking, ok := FindConfigOption(opts, "", "thought_level")
	if !ok {
		t.Fatal("thought_level not found")
	}
	if v, ok := thinking.HasValue("high"); !ok || v != "High" {
		t.Fatalf("HasValue(high) = %q %v; the agent's spelling must be kept", v, ok)
	}
	mode, _ := FindConfigOption(opts, "", "mode")
	if _, ok := mode.HasValue("yolo"); ok {
		t.Fatal("yolo is not an agy CLI mode")
	}
}

func TestSelectPermissionOption(t *testing.T) {
	onlyOnce := []PermissionOption{{OptionID: " once", Kind: AllowOnce}, {OptionID: "no", Kind: RejectOnce}}
	if id, ok := SelectPermissionOption(onlyOnce, AllowAlways); !ok || id != " once" {
		t.Fatalf("always → %q %v, want fallback to allow_once", id, ok)
	}
	if id, ok := SelectPermissionOption(onlyOnce, RejectAlways); !ok || id != "no" {
		t.Fatalf("reject_always → %q %v", id, ok)
	}
	if _, ok := SelectPermissionOption([]PermissionOption{{OptionID: "x", Kind: RejectOnce}}, AllowOnce); ok {
		t.Fatal("no allow option must not be invented")
	}
}

func TestClassifyError(t *testing.T) {
	cases := map[ErrorClass]error{
		ErrorAuthRequired:  &RPCError{Code: -32603, Message: "No browser is available here to sign in"},
		ErrorBusy:          &RPCError{Code: -32603, Message: "Agent is already processing a prompt"},
		ErrorInvalidParams: &RPCError{Code: -32602, Message: `Invalid value "yolo"`},
		ErrorOther:         errors.New("boom"),
	}
	for want, err := range cases {
		if got := ClassifyError(err); got != want {
			t.Errorf("ClassifyError(%v) = %v, want %v", err, got, want)
		}
	}
}

func TestVersionAtLeast(t *testing.T) {
	min := [3]int{1, 5, 1}
	for v, want := range map[string]bool{"1.5.22": true, "v1.5.1": true, "agy_acp_server_1.5.0": false, "1.4.9": false, "2.0": true, "": false} {
		if got := VersionAtLeast(v, min); got != want {
			t.Errorf("VersionAtLeast(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestSortedFormKeys(t *testing.T) {
	got := SortedFormKeys([]string{"q10", "q1_other", "q2", "q1", "note"})
	if strings.Join(got, ",") != "q1,q1_other,q2,q10,note" {
		t.Fatalf("order = %v", got)
	}
}

func TestUsageNormalizedDoesNotDoubleThinking(t *testing.T) {
	in, out := Usage{InputTokens: 100, CachedReadTokens: 50, OutputTokens: 30, ThoughtTokens: 20}.Normalized()
	if in != 150 || out != 30 {
		t.Fatalf("normalized = %d/%d", in, out)
	}
}

func TestTruncateKeepsRunesWhole(t *testing.T) {
	s := strings.Repeat("ã", 10) // 2 bytes each
	head := TruncateHead(s, 5)
	tail := TruncateTail(s, 5)
	if !strings.HasSuffix(head, "…") || strings.Count(head, "ã") != 2 {
		t.Fatalf("head = %q", head)
	}
	if !strings.HasPrefix(tail, "…") || strings.Count(tail, "ã") != 2 {
		t.Fatalf("tail = %q", tail)
	}
	if TruncateHead("short", 10) != "short" {
		t.Fatal("short strings stay")
	}
}
