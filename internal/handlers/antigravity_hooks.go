package handlers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// Antigravity CLI hooks.
//
// The agy TUI runs the hooks of the workspace's .agents/hooks.json. Each one
// calls .agents/hooks/openpoet-bridge.sh <Event>, a minimal shell script
// (the same one locally and over SSH) that posts agy's stdin here and prints
// the response. All translation lives here, in Go:
//
//   - agy's camelCase payload (conversationId, toolCall{id,name,args}, ...)
//     becomes the Claude Code hook shape the rest of OpenPoet consumes, and is
//     applied through applyHookEvent like any other hook event;
//   - the response is what agy expects for that event: PreToolUse needs a
//     decision, SessionStart may inject steps, the rest answer {}.
//
// Field names follow https://antigravity.google/docs/hooks.

const antigravityBackendName = "antigravity"

// antigravityHookResponse is the JSON agy reads from a hook's stdout.
type antigravityHookResponse struct {
	Decision    string                   `json:"decision,omitempty"`
	Reason      string                   `json:"reason,omitempty"`
	InjectSteps []map[string]interface{} `json:"injectSteps,omitempty"`
}

// HandleAntigravityHook handles POST /api/hooks/antigravity?event=<Event>.
// Like the other bridge endpoints it authenticates with X-Session-ID and the
// per-session X-Hook-Token. It never fails a hook: an unreadable payload gets
// the neutral answer, so the bridge can never brick an agy session.
func (h *HookHandler) HandleAntigravityHook(w http.ResponseWriter, r *http.Request) {
	sessionID := r.Header.Get("X-Session-ID")
	if sessionID == "" {
		respondError(w, http.StatusBadRequest, "Missing X-Session-ID header")
		return
	}
	if !h.hookTokenAllowed(r.Context(), sessionID, r.Header.Get("X-Hook-Token")) {
		respondError(w, http.StatusUnauthorized, "invalid or missing hook token")
		return
	}
	rawBody, _ := io.ReadAll(r.Body)
	var payload map[string]interface{}
	_ = json.Unmarshal(normalizeUTF8Body(rawBody), &payload)
	if payload == nil {
		payload = map[string]interface{}{}
	}
	event := strings.TrimSpace(r.URL.Query().Get("event"))
	if event == "" {
		event, _ = payload["hookEventName"].(string)
	}
	// A bridge retry of an event already applied (its response was lost) is
	// answered neutrally without being applied twice. PreToolUse is never
	// retried by the bridge.
	if event != "PreToolUse" && h.duplicateHookDelivery(sessionID, r.Header.Get(hookEventIDHeader)) {
		respondJSON(w, http.StatusOK, antigravityHookResponse{})
		return
	}
	emittedAt := hookEventEmittedAt(r)
	respondJSON(w, http.StatusOK, h.handleAntigravityEvent(r.Context(), sessionID, event, payload, emittedAt))
}

func (h *HookHandler) handleAntigravityEvent(ctx context.Context, sessionID, event string, payload map[string]interface{}, emittedAt int64) antigravityHookResponse {
	switch event {
	case "SessionStart":
		return h.antigravitySessionStart(sessionID, payload, emittedAt)
	case "PreInvocation":
		// The first model call of an execution is the user's prompt arriving.
		if n, ok := payload["invocationNum"].(float64); ok && n == 0 {
			ev := antigravityBaseEvent(payload, "UserPromptSubmit")
			if prompt, _ := payload["lastUserInput"].(string); prompt != "" {
				ev["prompt"] = prompt
			}
			h.applyHookEvent(sessionID, antigravityBackendName, ev, emittedAt)
		}
		return antigravityHookResponse{}
	case "PreToolUse":
		return h.antigravityPreToolUse(ctx, sessionID, payload)
	case "PostToolUse":
		ev := antigravityToolEvent(payload, "PostToolUse")
		if errValue, ok := payload["error"]; ok && errValue != nil && errValue != "" {
			ev["hook_event_name"] = "PostToolUseFailure"
			ev["error"] = errValue
		}
		h.applyHookEvent(sessionID, antigravityBackendName, ev, emittedAt)
		return antigravityHookResponse{}
	case "Stop":
		ev := antigravityBaseEvent(payload, "Stop")
		if reason, _ := payload["terminationReason"].(string); reason != "" {
			ev["stop_reason"] = reason
		}
		if errValue, ok := payload["error"]; ok && errValue != nil && errValue != "" {
			ev["error"] = errValue
		}
		// fullyIdle=false means agy keeps background work running (a
		// backgrounded command can wake the agent later, t3code #38864); the
		// turn still ends here and a later execution opens a new one.
		if idle, ok := payload["fullyIdle"].(bool); ok {
			ev["fully_idle"] = idle
		}
		h.applyHookEvent(sessionID, antigravityBackendName, ev, emittedAt)
		return antigravityHookResponse{}
	default:
		// PostInvocation and future events: nothing to record.
		return antigravityHookResponse{}
	}
}

func (h *HookHandler) antigravitySessionStart(sessionID string, payload map[string]interface{}, emittedAt int64) antigravityHookResponse {
	ev := antigravityBaseEvent(payload, "SessionStart")
	if model, _ := payload["modelName"].(string); strings.TrimSpace(model) != "" {
		ev["model"] = strings.TrimSpace(model)
	}
	h.applyHookEvent(sessionID, antigravityBackendName, ev, emittedAt)

	if h.sessionMgr == nil {
		return antigravityHookResponse{}
	}
	if conversationID, _ := payload["conversationId"].(string); strings.TrimSpace(conversationID) != "" {
		h.sessionMgr.PersistProviderSessionID(context.Background(), sessionID, strings.TrimSpace(conversationID), "Antigravity")
	}
	prompt := h.sessionMgr.TakeAntigravitySystemPrompt(sessionID)
	if strings.TrimSpace(prompt) == "" {
		return antigravityHookResponse{}
	}
	return antigravityHookResponse{InjectSteps: []map[string]interface{}{
		{"systemMessage": map[string]interface{}{"systemMessage": prompt}},
	}}
}

// antigravityPreToolUse feeds the conflict radar and answers agy's decision.
// "allow" defers to agy's own policy (rules, mode, TUI prompt): OpenPoet only
// ever narrows it, with a deny from the opt-in conflict gate.
func (h *HookHandler) antigravityPreToolUse(ctx context.Context, sessionID string, payload map[string]interface{}) antigravityHookResponse {
	ev := antigravityToolEvent(payload, "PreToolUse")
	deny, reason := h.preToolUseVerdict(ctx, sessionID, ev)
	if deny {
		return antigravityHookResponse{Decision: "deny", Reason: reason}
	}
	return antigravityHookResponse{Decision: "allow"}
}

// antigravityBaseEvent builds the Claude-shaped event common fields.
func antigravityBaseEvent(payload map[string]interface{}, eventName string) map[string]interface{} {
	ev := map[string]interface{}{"hook_event_name": eventName}
	if id, _ := payload["conversationId"].(string); id != "" {
		ev["provider_session_id"] = id
	}
	if p, _ := payload["transcriptPath"].(string); p != "" {
		ev["transcript_path"] = p
	}
	if cwd, _ := payload["cwd"].(string); cwd != "" {
		ev["cwd"] = cwd
	}
	return ev
}

// antigravityToolEvent maps an agy toolCall to a Claude-shaped tool event.
func antigravityToolEvent(payload map[string]interface{}, eventName string) map[string]interface{} {
	ev := antigravityBaseEvent(payload, eventName)
	call, _ := payload["toolCall"].(map[string]interface{})
	name, _ := call["name"].(string)
	args, _ := call["args"].(map[string]interface{})
	if args == nil {
		if raw, ok := call["args"].(string); ok && raw != "" {
			_ = json.Unmarshal([]byte(raw), &args)
		}
	}
	toolName, toolInput := antigravityToolToClaude(name, args)
	ev["tool_name"] = toolName
	ev["tool_input"] = toolInput
	if id, _ := call["id"].(string); id != "" {
		ev["tool_use_id"] = id
	}
	return ev
}

// antigravityPathKeys are the argument keys agy tools use for a file path,
// most specific first. agy's tool schemas are not documented; these come from
// its published tool calls (TargetFile, AbsolutePath, ...) plus the generic
// names other harnesses use.
var antigravityPathKeys = []string{"TargetFile", "AbsolutePath", "FilePath", "file_path", "filePath", "path", "Path", "File", "file"}

var antigravitySearchKeys = []string{"SearchPath", "SearchDirectory", "DirectoryPath", "Directory", "path", "Path"}

// antigravityToolToClaude maps an agy tool call onto the Claude Code tool the
// rest of OpenPoet understands (the conflict radar keys writes on Edit/Write,
// reads on Read, scopes on Grep, opaque activity on Bash). Unknown tools keep
// their name; the original name always rides along as agy_tool.
func antigravityToolToClaude(name string, args map[string]interface{}) (string, map[string]interface{}) {
	input := make(map[string]interface{}, len(args)+2)
	for k, v := range args {
		input[k] = v
	}
	input["agy_tool"] = name
	lower := strings.ToLower(name)
	path := firstArgString(args, antigravityPathKeys...)
	switch {
	case lower == "run_command" || lower == "command" || lower == "execute" || lower == "shell":
		if cmd := firstArgString(args, "CommandLine", "command_line", "command", "Command"); cmd != "" {
			input["command"] = cmd
		}
		return "Bash", input
	case strings.Contains(lower, "write_to_file") || lower == "write_file" || lower == "create_file":
		if path != "" {
			input["file_path"] = path
		}
		return "Write", input
	case strings.Contains(lower, "replace") || strings.Contains(lower, "edit"):
		if path != "" {
			input["file_path"] = path
		}
		return "Edit", input
	case lower == "view_file" || lower == "read_file" || lower == "view_file_outline" || lower == "view_code_item":
		if path != "" {
			input["file_path"] = path
		}
		return "Read", input
	case lower == "grep_search" || lower == "find_by_name" || lower == "list_dir" || lower == "codebase_search":
		if p := firstArgString(args, antigravitySearchKeys...); p != "" {
			input["path"] = p
		}
		return "Grep", input
	}
	if path != "" {
		input["file_path"] = path
	}
	return name, input
}

func firstArgString(args map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		if s, ok := args[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}
