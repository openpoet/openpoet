package session

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type codexStdin struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *codexStdin) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}
func (s *codexStdin) Close() error { return nil }
func (s *codexStdin) lines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Fields(s.buf.String())
}

// parkedHook is one permission request OpenPoet holds.
type parkedHook struct {
	command   string
	answer    chan string
	withdrawn chan struct{}
}

func newServerRequestRunner(t *testing.T) (*CodexRunner, *codexStdin, chan *parkedHook, func() string) {
	t.Helper()
	hooks := make(chan *parkedHook, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event struct {
			ToolInput struct {
				Command string `json:"command"`
			} `json:"tool_input"`
		}
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &event)
		hook := &parkedHook{command: event.ToolInput.Command, answer: make(chan string, 1), withdrawn: make(chan struct{})}
		hooks <- hook
		select {
		case behavior := <-hook.answer:
			_, _ = io.WriteString(w, `{"hookSpecificOutput":{"decision":{"behavior":"`+behavior+`"}}}`)
		case <-r.Context().Done():
			close(hook.withdrawn)
		}
	}))
	t.Cleanup(server.Close)
	var mu sync.Mutex
	var terminal strings.Builder
	stdin := &codexStdin{}
	r := &CodexRunner{
		outputHandler: func(b []byte) { mu.Lock(); terminal.Write(b); mu.Unlock() },
		stdin:         stdin,
		cfg:           &SessionConfig{SessionID: "session-1", ServerAddr: strings.TrimPrefix(server.URL, "http://")},
	}
	return r, stdin, hooks, func() string { mu.Lock(); defer mu.Unlock(); return terminal.String() }
}

func codexSays(t *testing.T, r *CodexRunner, raw string) {
	t.Helper()
	var msg codexWireMessage
	if err := json.Unmarshal([]byte(raw), &msg); err != nil {
		t.Fatal(err)
	}
	r.handleMessage(&msg)
}

func nextParked(t *testing.T, hooks chan *parkedHook) *parkedHook {
	t.Helper()
	select {
	case hook := <-hooks:
		return hook
	case <-time.After(5 * time.Second):
		t.Fatal("no permission request reached OpenPoet")
		return nil
	}
}

func waitWithdrawn(t *testing.T, hook *parkedHook) {
	t.Helper()
	select {
	case <-hook.withdrawn:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s is still held by OpenPoet", hook.command)
	}
}

// waitForgotten waits until n server requests are left open.
func waitForgotten(t *testing.T, r *CodexRunner, n int) {
	t.Helper()
	open := -1
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(2 * time.Millisecond) {
		r.mu.Lock()
		open = len(r.serverRequests)
		r.mu.Unlock()
		if open == n {
			return
		}
	}
	t.Fatalf("%d server requests open, want %d", open, n)
}

// Codex ends only the request it names; every other one keeps waiting for
// its answer. No answer goes back for a request that is over.
func TestCodexEndsOnlyTheRequestItNames(t *testing.T) {
	r, stdin, hooks, terminal := newServerRequestRunner(t)
	codexSays(t, r, `{"id":1,"method":"item/commandExecution/requestApproval","params":{"command":"first"}}`)
	first := nextParked(t, hooks)
	codexSays(t, r, `{"id":"1","method":"item/commandExecution/requestApproval","params":{"command":"second"}}`)
	second := nextParked(t, hooks)

	codexSays(t, r, `{"method":"serverRequest/resolved","params":{"threadId":"t","requestId":1}}`)
	waitWithdrawn(t, first)
	waitForgotten(t, r, 1)
	select {
	case <-second.withdrawn:
		t.Fatal("the other permission was closed too")
	case <-time.After(100 * time.Millisecond):
	}
	if sent := stdin.lines(); len(sent) != 0 {
		t.Fatalf("answered a request that is over: %v", sent)
	}

	second.answer <- "allow"
	waitForgotten(t, r, 0)
	if sent := stdin.lines(); len(sent) != 1 || sent[0] != `{"id":"1","result":{"decision":"accept"}}` {
		t.Fatalf("sent to Codex = %v", sent)
	}
	if out := terminal(); strings.Contains(out, "failed") {
		t.Fatalf("a withdrawn request was shown as a failure: %q", out)
	}
}

// A notice for an unknown request, or one that comes again or after the
// answer, changes nothing.
func TestCodexIgnoresANoticeThatEndsNothing(t *testing.T) {
	r, stdin, hooks, _ := newServerRequestRunner(t)
	resolved := func(id string) {
		codexSays(t, r, `{"method":"serverRequest/resolved","params":{"threadId":"t","requestId":`+id+`}}`)
	}
	resolved("7") // before any request
	codexSays(t, r, `{"id":7,"method":"item/commandExecution/requestApproval","params":{"command":"one"}}`)
	one := nextParked(t, hooks)
	resolved("99")
	resolved("null")
	codexSays(t, r, `{"method":"serverRequest/resolved","params":{}}`)
	select {
	case <-one.withdrawn:
		t.Fatal("a notice for another request closed this one")
	case <-time.After(100 * time.Millisecond):
	}
	one.answer <- "deny"
	waitForgotten(t, r, 0)
	resolved("7")
	resolved("7")

	// A later request is not hit by the late notices.
	codexSays(t, r, `{"id":8,"method":"item/commandExecution/requestApproval","params":{"command":"two"}}`)
	two := nextParked(t, hooks)
	resolved("7")
	select {
	case <-two.withdrawn:
		t.Fatal("a late notice closed a newer request")
	case <-time.After(100 * time.Millisecond):
	}
	resolved("8")
	resolved("8")
	waitWithdrawn(t, two)
	waitForgotten(t, r, 0)
	if sent := stdin.lines(); len(sent) != 1 || sent[0] != `{"id":7,"result":{"decision":"decline"}}` {
		t.Fatalf("sent to Codex = %v", sent)
	}
	if len(hooks) != 0 {
		t.Fatal("a notice made a new permission request")
	}
}

// Every kind of request OpenPoet holds for Codex ends the same way.
func TestCodexEndsEveryKindOfRequest(t *testing.T) {
	for method, params := range map[string]string{
		"item/commandExecution/requestApproval": `{"command":"x"}`,
		"execCommandApproval":                   `{"command":["x"]}`,
		"item/fileChange/requestApproval":       `{}`,
		"applyPatchApproval":                    `{}`,
		"item/permissions/requestApproval":      `{"permissions":{}}`,
		"item/tool/requestUserInput":            `{"questions":[{"id":"q","question":"A or B?"}]}`,
		"mcpServer/elicitation/request":         `{"serverName":"s","message":"ok?"}`,
	} {
		t.Run(method, func(t *testing.T) {
			r, stdin, hooks, terminal := newServerRequestRunner(t)
			codexSays(t, r, `{"id":3,"method":"`+method+`","params":`+params+`}`)
			hook := nextParked(t, hooks)
			codexSays(t, r, `{"method":"serverRequest/resolved","params":{"requestId":3}}`)
			waitWithdrawn(t, hook)
			waitForgotten(t, r, 0)
			if sent := stdin.lines(); len(sent) != 0 || strings.Contains(terminal(), "failed") {
				t.Fatalf("sent = %v, terminal = %q", sent, terminal())
			}
		})
	}
}
