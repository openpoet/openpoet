package session

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The fake agent: this test binary re-executed with AGY_FAKE_AGENT=1 plays
// `agy acp` on stdio. It logs every message it receives to AGY_FAKE_LOG.

const agyFakeAgentEnv = "AGY_FAKE_AGENT"

func TestAgyFakeAgentProcess(t *testing.T) {
	if os.Getenv(agyFakeAgentEnv) != "1" {
		t.Skip("helper process")
	}
	runAgyFakeAgent()
	os.Exit(0)
}

type agyFake struct {
	out       *bufio.Writer
	outMu     sync.Mutex
	log       *os.File
	mu        sync.Mutex
	nextID    int
	waiting   map[string]chan json.RawMessage
	cancelled chan struct{}
	busyOnce  bool
	options   []map[string]interface{}
}

func runAgyFakeAgent() {
	f := &agyFake{
		out:       bufio.NewWriter(os.Stdout),
		waiting:   map[string]chan json.RawMessage{},
		cancelled: make(chan struct{}, 4),
	}
	if path := os.Getenv("AGY_FAKE_LOG"); path != "" {
		f.log, _ = os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	}
	f.options = []map[string]interface{}{
		{"id": "model", "name": "Model", "type": "select", "currentValue": "gemini-3-pro", "options": []map[string]interface{}{
			{"name": "Gemini", "options": []map[string]string{{"value": "gemini-3-pro", "name": "Gemini 3 Pro"}, {"value": "gemini-3-flash", "name": "Gemini 3 Flash"}}},
		}},
		{"id": "thinking", "category": "thought_level", "type": "select", "currentValue": "High", "options": []map[string]string{{"value": "Low"}, {"value": "High"}}},
		{"id": "mode", "category": "mode", "type": "select", "currentValue": "default", "options": []map[string]string{{"value": "default"}, {"value": "accept-edits"}, {"value": "plan"}}},
	}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 1<<20), 1<<22)
	for scanner.Scan() {
		line := scanner.Bytes()
		if f.log != nil {
			f.log.Write(append(append([]byte(nil), line...), '\n'))
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		if msg.Method == "" { // an answer to one of our requests
			f.mu.Lock()
			ch := f.waiting[string(msg.ID)]
			delete(f.waiting, string(msg.ID))
			f.mu.Unlock()
			if ch != nil {
				ch <- msg.Result
			}
			continue
		}
		if len(msg.ID) == 0 {
			if msg.Method == "session/cancel" {
				f.cancelled <- struct{}{}
			}
			continue
		}
		go f.handle(msg.ID, msg.Method, msg.Params)
	}
}

func (f *agyFake) send(v interface{}) {
	data, _ := json.Marshal(v)
	f.outMu.Lock()
	defer f.outMu.Unlock()
	f.out.Write(append(data, '\n'))
	f.out.Flush()
}

func (f *agyFake) reply(id json.RawMessage, result interface{}) {
	f.send(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": result})
}

func (f *agyFake) fail(id json.RawMessage, code int, message string) {
	f.send(map[string]interface{}{"jsonrpc": "2.0", "id": id, "error": map[string]interface{}{"code": code, "message": message}})
}

func (f *agyFake) update(u map[string]interface{}) {
	f.send(map[string]interface{}{"jsonrpc": "2.0", "method": "session/update", "params": map[string]interface{}{"sessionId": "conv-1", "update": u}})
}

func (f *agyFake) say(text string) {
	f.update(map[string]interface{}{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": text}})
}

// request sends a request to the client and waits for its answer.
func (f *agyFake) request(method string, params interface{}) json.RawMessage {
	f.mu.Lock()
	f.nextID++
	id := fmt.Sprintf(`"a%d"`, f.nextID)
	ch := make(chan json.RawMessage, 1)
	f.waiting[id] = ch
	f.mu.Unlock()
	f.send(map[string]interface{}{"jsonrpc": "2.0", "id": json.RawMessage(id), "method": method, "params": params})
	return <-ch
}

func (f *agyFake) handle(id json.RawMessage, method string, params json.RawMessage) {
	switch method {
	case "initialize":
		f.reply(id, map[string]interface{}{
			"protocolVersion": 1,
			"agentInfo":       map[string]string{"name": "Antigravity ACP Server", "version": os.Getenv("AGY_FAKE_VERSION")},
			"agentCapabilities": map[string]interface{}{
				"loadSession":         true,
				"sessionCapabilities": map[string]interface{}{"resume": map[string]interface{}{}},
				"_meta":               map[string]interface{}{"antigravity": map[string]interface{}{"systemPrompt": map[string]bool{"append": true}}},
			},
		})
	case "authenticate":
		if os.Getenv("AGY_FAKE_SIGNED_OUT") == "1" {
			f.fail(id, -32603, "No browser is available here to sign in")
			return
		}
		f.reply(id, map[string]interface{}{})
	case "session/new":
		f.reply(id, map[string]interface{}{"sessionId": "conv-1", "configOptions": f.options})
		f.update(map[string]interface{}{"sessionUpdate": "available_commands_update", "availableCommands": []map[string]string{{"name": "review", "description": "Review the diff"}}})
	case "session/resume":
		if os.Getenv("AGY_FAKE_NO_CONVERSATION") == "1" {
			f.fail(id, -32602, "conversation not found")
			return
		}
		f.reply(id, map[string]interface{}{"configOptions": f.options})
	case "session/set_config_option":
		var p struct {
			ConfigID string `json:"configId"`
			Value    string `json:"value"`
		}
		_ = json.Unmarshal(params, &p)
		for _, o := range f.options {
			if o["id"] == p.ConfigID {
				o["currentValue"] = p.Value
			}
		}
		f.reply(id, map[string]interface{}{"configOptions": f.options})
	case "session/prompt":
		var p struct {
			Prompt []struct {
				Text string `json:"text"`
			} `json:"prompt"`
		}
		_ = json.Unmarshal(params, &p)
		text := ""
		if len(p.Prompt) > 0 {
			text = p.Prompt[0].Text
		}
		f.prompt(id, text)
	default:
		f.fail(id, -32601, "unknown "+method)
	}
}

func (f *agyFake) prompt(id json.RawMessage, text string) {
	end := func() {
		f.reply(id, map[string]interface{}{"stopReason": "end_turn", "usage": map[string]int{"inputTokens": 10, "outputTokens": 5}})
	}
	switch {
	case text == "hello":
		f.update(map[string]interface{}{"sessionUpdate": "agent_thought_chunk", "content": map[string]string{"type": "text", "text": "pondering"}})
		f.say("Hi ")
		f.say("there")
		f.update(map[string]interface{}{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Run ls", "kind": "execute", "status": "pending", "rawInput": map[string]string{"CommandLine": "ls -la"}})
		f.update(map[string]interface{}{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "completed", "content": []map[string]interface{}{{"type": "content", "content": map[string]string{"type": "text", "text": "file.txt"}}}})
		f.update(map[string]interface{}{"sessionUpdate": "tool_call", "toolCallId": "t2", "title": "Edit main.go", "kind": "edit", "status": "in_progress", "locations": []map[string]string{{"path": "/home/dev/app/main.go"}}})
		f.update(map[string]interface{}{"sessionUpdate": "plan", "entries": []map[string]string{{"content": "Read code", "status": "completed"}, {"content": "Fix bug", "status": "in_progress"}}})
		f.say("Done.")
		end()
	case text == "ask":
		res := f.request("session/request_permission", map[string]interface{}{
			"sessionId": "conv-1",
			"toolCall":  map[string]interface{}{"toolCallId": "interaction_7", "title": "Which color?"},
			"options":   []map[string]string{{"optionId": "o-red", "name": "Red", "kind": "allow_once"}, {"optionId": "o-blue", "name": "Blue", "kind": "allow_once"}},
		})
		f.say("answer=" + string(res))
		end()
	case text == "approve":
		res := f.request("session/request_permission", map[string]interface{}{
			"sessionId": "conv-1",
			"toolCall":  map[string]interface{}{"toolCallId": "t9", "title": "Run rm -rf build", "kind": "execute", "rawInput": map[string]string{"CommandLine": "rm -rf build"}},
			"options":   []map[string]string{{"optionId": "once", "name": "Allow", "kind": "allow_once"}, {"optionId": "always ", "name": "Always", "kind": "allow_always"}, {"optionId": "no", "name": "Deny", "kind": "reject_once"}},
		})
		f.say("answer=" + string(res))
		end()
	case text == "form":
		res := f.request("elicitation/create", map[string]interface{}{
			"sessionId": "conv-1", "mode": "form", "message": "2 questions",
			"requestedSchema": map[string]interface{}{"type": "object", "properties": map[string]interface{}{
				"q2":       map[string]interface{}{"type": "string", "title": "Second?", "enum": []string{"x", "y"}},
				"q1":       map[string]interface{}{"type": "string", "title": "First?", "oneOf": []map[string]string{{"const": "a", "title": "Option A"}, {"const": "b", "title": "Option B"}}},
				"q1_other": map[string]interface{}{"type": "string", "title": "Other"},
				"q2_other": map[string]interface{}{"type": "string", "title": "Other"},
			}},
		})
		f.say("form=" + string(res))
		end()
	case strings.HasPrefix(text, "read:"):
		res := f.request("fs/read_text_file", map[string]interface{}{"sessionId": "conv-1", "path": strings.TrimPrefix(text, "read:"), "line": 2, "limit": 1})
		f.say("read=" + string(res))
		end()
	case text == "hang", text == "hang-hard":
		f.say("working...")
		<-f.cancelled
		if text == "hang" {
			f.reply(id, map[string]interface{}{"stopReason": "cancelled"})
		}
	case text == "suspended":
		// agy 1.5.25 on a suspended account: the notice is assistant text
		// and the prompt still ends with end_turn.
		f.say("\n⚠ This service has been disabled in this account for violation ")
		f.say("of Terms of Service. Please submit an appeal to continue using this product.\n\nSubmit Appeal: https://antigravity.google.com/appeal\n")
		f.reply(id, map[string]interface{}{"stopReason": "end_turn"})
	case text == "suspended-error":
		f.fail(id, -32603, "transport error (PermissionDenied, HTTP 403): This service has been disabled in this account for violation of Terms of Service.")
	case text == "busy":
		f.mu.Lock()
		first := !f.busyOnce
		f.busyOnce = true
		f.mu.Unlock()
		if first {
			f.fail(id, -32603, "Agent is already processing a prompt")
			return
		}
		f.say("second try")
		end()
	case text == "wake":
		end()
		time.Sleep(200 * time.Millisecond)
		// agy works on after the prompt ended (a scheduled wake) and
		// closes that work with a usage report.
		f.say("woke up")
		f.update(map[string]interface{}{"sessionUpdate": "usage_update", "used": 1200, "size": 100000})
	default:
		f.say("echo:" + text)
		end()
	}
}
