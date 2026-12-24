package session

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"openpoet/internal/acp"
)

// agyToolState is what the runner knows of one agy tool call.
type agyToolState struct {
	ID        string
	Title     string
	Kind      string
	Status    string
	Command   string
	Paths     []string
	RawInput  json.RawMessage
	announced bool
	radar     map[string]bool
}

const agyMaxReadFileBytes = 8 << 20

// ---------------------------------------------------------------------------
// Agent requests

func (r *AntigravityACPRunner) handleRequest(id json.RawMessage, method string, params json.RawMessage) {
	r.touch()
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	if conn == nil {
		return
	}
	switch method {
	case "session/request_permission":
		r.handlePermission(conn, id, params)
	case "elicitation/create", "session/elicitation":
		r.handleElicitation(conn, id, params)
	case "fs/read_text_file":
		if r.remote {
			_ = conn.RespondError(id, -32601, "file reads are not offered over SSH")
			return
		}
		result, err := agyReadTextFile(params)
		if err != nil {
			_ = conn.RespondError(id, -32002, err.Error())
			return
		}
		_ = conn.Respond(id, result)
	default:
		_ = conn.RespondError(id, -32601, "method not supported by OpenPoet: "+method)
	}
}

func (r *AntigravityACPRunner) handlePermission(conn *acp.Conn, id json.RawMessage, params json.RawMessage) {
	var req acp.RequestPermissionParams
	if err := json.Unmarshal(params, &req); err != nil {
		_ = conn.RespondError(id, -32602, "invalid permission request")
		return
	}
	ask := &agyPendingAsk{respond: func(result interface{}) { _ = conn.Respond(id, result) }}
	ask.cancel = func() { ask.answer(acp.PermissionCancelled()) }
	untrack := r.trackAsk("perm:"+string(id), ask)
	defer untrack()

	// agy asks its native questions through the permission method; their
	// options are answers, not approvals (t3code isAntigravityUserInputRequest).
	if strings.HasPrefix(req.ToolCall.ToolCallID, "interaction_") {
		ask.answer(r.askInteraction(req))
		return
	}

	tool, input := r.permissionTool(req.ToolCall)
	title := strings.TrimSpace(req.ToolCall.Title)
	if title == "" {
		title = tool
	}
	// Full access: agy may still ask despite the skip flag (T3 Code's docs
	// say so too); OpenPoet answers with the widest option agy offers.
	if r.fullAccess() {
		for _, kind := range []string{acp.AllowAlways, acp.AllowOnce} {
			if optionID, ok := acp.SelectPermissionOption(req.Options, kind); ok {
				r.write([]byte(fmt.Sprintf("\r\n\x1b[90mAuto-approved: %s\x1b[0m\r\n", title)))
				ask.answer(acp.PermissionSelected(optionID))
				return
			}
		}
	}
	r.setPhase("waiting_approval", title)
	r.write([]byte(fmt.Sprintf("\r\n\x1b[33mApproval requested: %s\x1b[0m\r\n", title)))
	event := map[string]interface{}{
		"hook_event_name": "PermissionRequest",
		"tool_name":       tool,
		"tool_input":      input,
		"tool_use_id":     req.ToolCall.ToolCallID,
		"message":         title,
	}
	resp, err := r.postHook("permission", event)
	if err != nil {
		r.writeWarning("OpenPoet approval request failed", err.Error())
		ask.answer(acp.PermissionCancelled())
		return
	}
	kind := ""
	switch codexApprovalDecisionFromHookResponse(resp) {
	case "accept":
		kind = acp.AllowOnce
	case "acceptForSession":
		kind = acp.AllowAlways
	case "decline":
		kind = acp.RejectOnce
	}
	if kind == "" {
		ask.answer(acp.PermissionCancelled())
		return
	}
	optionID, ok := acp.SelectPermissionOption(req.Options, kind)
	if !ok {
		ask.answer(acp.PermissionCancelled())
		return
	}
	r.setPhase("working", "Approval answered")
	ask.answer(acp.PermissionSelected(optionID))
}

// fullAccess reports whether the project or session gives agy full access.
func (r *AntigravityACPRunner) fullAccess() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.agy.AutoApprove || (r.cfg != nil && r.cfg.DangerouslySkipPermissions)
}

// permissionTool names an approval the way Claude Code hooks do, so the
// approval UI and rules treat agy like the other agents.
func (r *AntigravityACPRunner) permissionTool(tc acp.ToolCall) (string, map[string]interface{}) {
	state := r.mergeToolCall(tc)
	input := map[string]interface{}{}
	if len(state.RawInput) > 0 {
		_ = json.Unmarshal(state.RawInput, &input)
	}
	if input == nil {
		input = map[string]interface{}{}
	}
	input["agy_kind"] = state.Kind
	// agy 1.5.30 asks for an MCP tool as kind "execute" with an empty command
	// and rawInput {ServerName, ToolName, Arguments}: name it as Claude Code
	// does (mcp__server__tool) so a Bash rule never decides it.
	server, _ := input["ServerName"].(string)
	toolName, _ := input["ToolName"].(string)
	if server, toolName = strings.TrimSpace(server), strings.TrimSpace(toolName); server != "" && toolName != "" {
		return "mcp__" + r.configuredMCPName(server) + "__" + toolName, input
	}
	switch state.Kind {
	case "execute":
		input["command"] = state.Command
		return "Bash", input
	case "edit", "delete", "move":
		if len(state.Paths) > 0 {
			input["file_path"] = state.Paths[0]
		}
		return "Edit", input
	case "read":
		if len(state.Paths) > 0 {
			input["file_path"] = state.Paths[0]
		}
		return "Read", input
	case "fetch":
		return "WebFetch", input
	}
	if state.Title != "" {
		return state.Title, input
	}
	return "Antigravity tool", input
}

// agyMCPSuffix is what agy 1.5.30 appends to the name of an MCP server passed
// in session/new ("openpoet" runs as "openpoet_1a2b3c4d").
var agyMCPSuffix = regexp.MustCompile(`^(.+)_[0-9a-f]{8}$`)

// configuredMCPName maps agy's name for a session MCP server back to the name
// OpenPoet passed, so approvals and rules see mcp__openpoet__..., as with the
// other agents. A name OpenPoet did not pass is kept as agy reports it.
func (r *AntigravityACPRunner) configuredMCPName(server string) string {
	m := agyMCPSuffix.FindStringSubmatch(server)
	if m == nil || r.cfg == nil {
		return server
	}
	var parsed struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal([]byte(r.cfg.MCPConfigJSON), &parsed) != nil {
		return server
	}
	if _, ok := parsed.MCPServers[server]; ok {
		return server
	}
	if _, ok := parsed.MCPServers[m[1]]; ok {
		return m[1]
	}
	return server
}

// askInteraction asks one of agy's native single-choice questions.
func (r *AntigravityACPRunner) askInteraction(req acp.RequestPermissionParams) interface{} {
	question := strings.TrimSpace(req.ToolCall.Title)
	if question == "" {
		question = "Choose an option."
	}
	options := make([]map[string]interface{}, 0, len(req.Options))
	labels := make(map[string]string, len(req.Options))
	for _, o := range req.Options {
		label := strings.TrimSpace(o.Name)
		if label == "" {
			label = o.OptionID
		}
		labels[label] = o.OptionID
		options = append(options, map[string]interface{}{"label": label, "description": ""})
	}
	if len(options) == 0 {
		return acp.PermissionCancelled()
	}
	qid := req.ToolCall.ToolCallID
	answers := r.askUser([]map[string]interface{}{{
		"id": qid, "header": "Question", "question": question, "options": options, "multiSelect": false,
	}})
	for _, v := range agyAnswerValues(answers, qid, question) {
		if optionID, ok := labels[v]; ok {
			return acp.PermissionSelected(optionID)
		}
		for _, o := range req.Options {
			if o.OptionID == v {
				return acp.PermissionSelected(o.OptionID)
			}
		}
	}
	return acp.PermissionCancelled()
}

// askUser posts AskUserQuestion to the permission hook and returns the
// answers map (nil when the user dismissed it or the hook failed).
func (r *AntigravityACPRunner) askUser(questions []map[string]interface{}) map[string]interface{} {
	r.setPhase("waiting_input", "Question for the user")
	for _, q := range questions {
		r.write([]byte(fmt.Sprintf("\r\n\x1b[33mQuestion: %v\x1b[0m\r\n", q["question"])))
	}
	resp, err := r.postHook("permission", map[string]interface{}{
		"hook_event_name": "PermissionRequest",
		"tool_name":       "AskUserQuestion",
		"tool_input":      map[string]interface{}{"questions": questions},
	})
	r.setPhase("working", "Question answered")
	if err != nil {
		r.writeWarning("OpenPoet question failed", err.Error())
		return nil
	}
	return extractMap(resp, "hookSpecificOutput.decision.updatedInput.answers")
}

// agyAnswerValues reads an answer keyed by question id or text.
func agyAnswerValues(answers map[string]interface{}, id, question string) []string {
	value, ok := answers[id]
	if !ok {
		value = answers[question]
	}
	switch v := value.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return nil
		}
		return []string{v}
	case []interface{}:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// agyFormField is one property of an elicitation form.
type agyFormField struct {
	Key      string
	Question string
	Kind     string // choice, multi, text, boolean, number
	Values   []string
	Labels   []string
	Other    string // the qN_other text field that takes a typed answer
}

type agyElicitation struct {
	Mode            string `json:"mode"`
	Message         string `json:"message"`
	URL             string `json:"url"`
	RequestedSchema struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	} `json:"requestedSchema"`
}

func (r *AntigravityACPRunner) handleElicitation(conn *acp.Conn, id json.RawMessage, params json.RawMessage) {
	ask := &agyPendingAsk{respond: func(result interface{}) { _ = conn.Respond(id, result) }}
	ask.cancel = func() { ask.answer(map[string]interface{}{"action": "cancel"}) }
	untrack := r.trackAsk("elicit:"+string(id), ask)
	defer untrack()

	var req agyElicitation
	if err := json.Unmarshal(params, &req); err != nil {
		ask.answer(map[string]interface{}{"action": "decline"})
		return
	}
	if req.Mode == "url" || req.URL != "" {
		// OpenPoet cannot open a browser for the agent; show the link.
		r.writeWarning("Antigravity asks to open a page", strings.TrimSpace(req.Message+" "+req.URL))
		ask.answer(map[string]interface{}{"action": "decline"})
		return
	}
	fields := agyFormFields(req)
	if len(fields) == 0 {
		ask.answer(map[string]interface{}{"action": "decline"})
		return
	}
	questions := make([]map[string]interface{}, 0, len(fields))
	for i, f := range fields {
		options := make([]map[string]interface{}, 0, len(f.Labels))
		for _, l := range f.Labels {
			options = append(options, map[string]interface{}{"label": l, "description": ""})
		}
		header := "Question"
		if len(fields) > 1 {
			header = "Question " + strconv.Itoa(i+1)
		}
		questions = append(questions, map[string]interface{}{
			"id": f.Key, "header": header, "question": f.Question,
			"options": options, "multiSelect": f.Kind == "multi",
		})
	}
	answers := r.askUser(questions)
	content := agyFormContent(fields, answers)
	if len(content) == 0 {
		ask.answer(map[string]interface{}{"action": "cancel"})
		return
	}
	ask.answer(map[string]interface{}{"action": "accept", "content": content})
}

// agyFormFields reads agy's ask_question form: one choice per qN, an
// "Other" text field qN_other, keys put in numeric order (t3code
// 744ff6c8cb: agy sends q1, q10, q2).
func agyFormFields(req agyElicitation) []agyFormField {
	props := req.RequestedSchema.Properties
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	keys = acp.SortedFormKeys(keys)
	var fields []agyFormField
	for _, key := range keys {
		if strings.HasSuffix(key, "_other") {
			if _, ok := props[strings.TrimSuffix(key, "_other")]; ok {
				continue // folded into its question
			}
		}
		var p struct {
			Type        string            `json:"type"`
			Title       string            `json:"title"`
			Description string            `json:"description"`
			Enum        []string          `json:"enum"`
			OneOf       []json.RawMessage `json:"oneOf"`
			Items       struct {
				Type  string            `json:"type"`
				Enum  []string          `json:"enum"`
				AnyOf []json.RawMessage `json:"anyOf"`
			} `json:"items"`
		}
		if json.Unmarshal(props[key], &p) != nil {
			continue
		}
		f := agyFormField{Key: key, Question: strings.TrimSpace(p.Title)}
		if f.Question == "" || strings.EqualFold(f.Question, "other") {
			f.Question = strings.TrimSpace(p.Description)
		}
		if f.Question == "" {
			f.Question = strings.TrimSpace(req.Message)
		}
		if f.Question == "" {
			f.Question = key
		}
		if _, ok := props[key+"_other"]; ok {
			f.Other = key + "_other"
		}
		switch p.Type {
		case "string":
			f.Kind = "text"
			if len(p.Enum) > 0 || len(p.OneOf) > 0 {
				f.Kind = "choice"
				f.Values, f.Labels = agyChoiceValues(p.Enum, p.OneOf)
			}
		case "array":
			f.Kind = "multi"
			f.Values, f.Labels = agyChoiceValues(p.Items.Enum, p.Items.AnyOf)
		case "boolean":
			f.Kind = "boolean"
			f.Values, f.Labels = []string{"true", "false"}, []string{"Yes", "No"}
		case "number", "integer":
			f.Kind = "number"
		default:
			continue
		}
		fields = append(fields, f)
	}
	return fields
}

func agyChoiceValues(enum []string, titled []json.RawMessage) (values, labels []string) {
	for _, v := range enum {
		values = append(values, v)
		labels = append(labels, v)
	}
	for _, raw := range titled {
		var o struct {
			Const string `json:"const"`
			Title string `json:"title"`
		}
		if json.Unmarshal(raw, &o) != nil || o.Const == "" {
			continue
		}
		label := strings.TrimSpace(o.Title)
		if label == "" {
			label = o.Const
		}
		values = append(values, o.Const)
		labels = append(labels, label)
	}
	return values, labels
}

// agyFormContent types the user's answers as the form declares them. An
// answer that is not an option goes to the question's "Other" field.
func agyFormContent(fields []agyFormField, answers map[string]interface{}) map[string]interface{} {
	content := map[string]interface{}{}
	if answers == nil {
		return content
	}
	for _, f := range fields {
		given := agyAnswerValues(answers, f.Key, f.Question)
		if len(given) == 0 {
			continue
		}
		var picked, typed []string
		for _, g := range given {
			if v, ok := agyOptionValue(f, g); ok {
				picked = append(picked, v)
			} else {
				typed = append(typed, g)
			}
		}
		switch f.Kind {
		case "text":
			content[f.Key] = strings.Join(given, "\n")
			continue
		case "number":
			if n, err := strconv.ParseFloat(strings.TrimSpace(given[0]), 64); err == nil {
				content[f.Key] = n
			}
			continue
		case "boolean":
			if len(picked) > 0 {
				content[f.Key] = picked[0] == "true"
			}
			continue
		case "multi":
			if len(picked) > 0 {
				content[f.Key] = picked
			}
		case "choice":
			if len(picked) > 0 {
				content[f.Key] = picked[0]
			}
		}
		if len(typed) > 0 && f.Other != "" {
			content[f.Other] = strings.Join(typed, "\n")
		}
	}
	return content
}

func agyOptionValue(f agyFormField, answer string) (string, bool) {
	for i, l := range f.Labels {
		if l == answer || f.Values[i] == answer {
			return f.Values[i], true
		}
	}
	return "", false
}

// agyReadTextFile answers fs/read_text_file (line is 1-based).
func agyReadTextFile(params json.RawMessage) (map[string]string, error) {
	var p struct {
		Path  string `json:"path"`
		Line  int    `json:"line"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(params, &p); err != nil || !filepath.IsAbs(p.Path) {
		return nil, fmt.Errorf("fs/read_text_file needs an absolute path")
	}
	info, err := os.Stat(p.Path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() || info.Size() > agyMaxReadFileBytes {
		return nil, fmt.Errorf("%s is a directory or larger than %d bytes", p.Path, agyMaxReadFileBytes)
	}
	data, err := os.ReadFile(p.Path)
	if err != nil {
		return nil, err
	}
	text := string(data)
	if p.Line > 1 || p.Limit > 0 {
		lines := strings.SplitAfter(text, "\n")
		start := p.Line - 1
		if start < 0 {
			start = 0
		}
		if start > len(lines) {
			start = len(lines)
		}
		end := len(lines)
		if p.Limit > 0 && start+p.Limit < end {
			end = start + p.Limit
		}
		text = strings.Join(lines[start:end], "")
	}
	return map[string]string{"content": text}, nil
}

// ---------------------------------------------------------------------------
// Session updates

func (r *AntigravityACPRunner) handleNotification(method string, params json.RawMessage) {
	if method != "session/update" {
		log.Printf("[antigravity] %s notification %s: %.300s", r.sessionLabel(), method, string(params))
		return
	}
	var n acp.SessionNotification
	if err := json.Unmarshal(params, &n); err != nil {
		return
	}
	r.mu.Lock()
	r.lastActivity = time.Now()
	replaying := r.replaying
	r.mu.Unlock()
	if replaying {
		return
	}
	u := n.Update
	switch kind := acp.UpdateKind(u); kind {
	case "agent_message_chunk":
		if text := agyChunkText(u); text != "" {
			r.ensureTurn()
			r.setPhase("responding", "Writing response")
			r.streamText("assistant", text)
			r.noteAgentText(text)
		}
	case "agent_thought_chunk":
		if text := agyChunkText(u); text != "" {
			r.ensureTurn()
			r.setPhase("thinking", "Reasoning")
			r.streamText("reasoning", text)
		}
	case "user_message_chunk":
		// Our own input, echoed when it was sent.
	case "tool_call", "tool_call_update":
		var tc acp.ToolCall
		if json.Unmarshal(u, &tc) != nil || tc.ToolCallID == "" || strings.HasPrefix(tc.ToolCallID, "interaction_") {
			return
		}
		r.ensureTurn()
		r.renderToolCall(tc)
	case "plan":
		r.renderPlan(u)
	case "available_commands_update":
		var p struct {
			AvailableCommands []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				Input       *struct {
					Hint string `json:"hint"`
				} `json:"input"`
			} `json:"availableCommands"`
		}
		if json.Unmarshal(u, &p) == nil {
			cmds := make([]agyCommand, 0, len(p.AvailableCommands))
			for _, c := range p.AvailableCommands {
				cmd := agyCommand{Name: strings.TrimPrefix(c.Name, "/"), Description: c.Description}
				if c.Input != nil {
					cmd.Hint = c.Input.Hint
				}
				cmds = append(cmds, cmd)
			}
			r.mu.Lock()
			r.commands = cmds
			r.mu.Unlock()
			r.publishState()
		}
	case "current_mode_update":
		var p struct {
			CurrentModeID string `json:"currentModeId"`
		}
		if json.Unmarshal(u, &p) == nil && p.CurrentModeID != "" {
			r.mu.Lock()
			changed := r.currentMode != p.CurrentModeID
			r.currentMode = p.CurrentModeID
			r.mu.Unlock()
			if changed {
				r.addTranscriptBlock("status", "Mode: "+p.CurrentModeID, "Antigravity", "", "complete")
				r.writeNote("Mode: " + p.CurrentModeID)
			}
			r.publishState()
		}
	case "config_option_update":
		var p struct {
			ConfigOptions []acp.ConfigOption `json:"configOptions"`
		}
		if json.Unmarshal(u, &p) == nil && len(p.ConfigOptions) > 0 {
			r.mu.Lock()
			r.configOptions = p.ConfigOptions
			if mode, ok := acp.FindConfigOption(p.ConfigOptions, "", "mode"); ok && mode.Current() != "" {
				r.currentMode = mode.Current()
			}
			r.mu.Unlock()
			r.reportEffectiveSettings()
		}
	case "usage_update":
		r.renderUsage(u)
	case "session_info_update":
		var p struct {
			Title string `json:"title"`
		}
		if json.Unmarshal(u, &p) == nil && strings.TrimSpace(p.Title) != "" {
			r.mu.Lock()
			r.sessionTitle = strings.TrimSpace(p.Title)
			r.mu.Unlock()
			r.publishState()
		}
	default:
		r.mu.Lock()
		if len(r.unknownUpdates) < 20 && !containsString(r.unknownUpdates, kind) {
			r.unknownUpdates = append(r.unknownUpdates, kind)
		}
		r.mu.Unlock()
		log.Printf("[antigravity] %s update %s: %.300s", r.sessionLabel(), kind, string(u))
	}
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func agyChunkText(update json.RawMessage) string {
	var p struct {
		Content acp.ContentBlock `json:"content"`
	}
	if json.Unmarshal(update, &p) != nil {
		return ""
	}
	switch p.Content.Type {
	case "text", "":
		return p.Content.Text
	case "image":
		return "[image]"
	case "resource_link", "resource":
		return "[" + p.Content.Type + " " + p.Content.URI + "]"
	}
	return ""
}

// streamText writes a streamed chunk to the terminal and the transcript.
func (r *AntigravityACPRunner) streamText(kind, text string) {
	r.mu.Lock()
	prev := r.lastStreamKind
	r.lastStreamKind = kind
	turnID := r.activeTurnID
	r.mu.Unlock()
	var out []byte
	if prev != kind {
		out = append(out, "\r\n"...)
		if kind == "reasoning" {
			out = append(out, "\x1b[90mThinking:\x1b[0m "...)
		}
	}
	body := codexTerminalTextBytes(text)
	if kind == "reasoning" {
		body = append(append([]byte("\x1b[90m"), body...), "\x1b[0m"...)
	}
	r.write(append(out, body...))
	r.addTranscriptDelta(kind, turnID, text)
}

// mergeToolCall folds a tool_call/tool_call_update into the known state.
func (r *AntigravityACPRunner) mergeToolCall(tc acp.ToolCall) agyToolState {
	r.mu.Lock()
	defer r.mu.Unlock()
	st, ok := r.tools[tc.ToolCallID]
	if !ok {
		st = &agyToolState{ID: tc.ToolCallID, radar: map[string]bool{}}
		r.tools[tc.ToolCallID] = st
	}
	if tc.Title != "" {
		st.Title = tc.Title
	}
	if tc.Kind != "" {
		st.Kind = tc.Kind
	}
	if tc.Status != "" {
		st.Status = tc.Status
	}
	if len(tc.RawInput) > 0 && string(tc.RawInput) != "null" {
		st.RawInput = tc.RawInput
		if cmd := agyRawString(tc.RawInput, "CommandLine", "commandLine", "command_line", "command"); cmd != "" {
			st.Command = cmd
		}
	}
	paths := st.Paths
	for _, loc := range tc.Locations {
		if loc.Path != "" && !containsString(paths, loc.Path) {
			paths = append(paths, loc.Path)
		}
	}
	if len(paths) == 0 && len(st.RawInput) > 0 {
		if p := agyRawString(st.RawInput, "TargetFile", "AbsolutePath", "file_path", "path", "filePath"); p != "" {
			paths = append(paths, p)
		}
	}
	st.Paths = paths
	return *st
}

func agyRawString(raw json.RawMessage, keys ...string) string {
	var m map[string]interface{}
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func (r *AntigravityACPRunner) renderToolCall(tc acp.ToolCall) {
	st := r.mergeToolCall(tc)
	r.mu.Lock()
	live := r.tools[st.ID]
	firstSight := !live.announced
	live.announced = true
	var radar []string
	if st.Kind == "edit" || st.Kind == "delete" || st.Kind == "move" {
		for _, p := range st.Paths {
			if !live.radar[p] {
				live.radar[p] = true
				radar = append(radar, p)
			}
		}
	}
	r.lastStreamKind = ""
	r.transcriptStreams = nil
	r.mu.Unlock()

	// Feed the conflict radar the way CodexRunner does: a PreToolUse for
	// each edited path, posted off the read loop.
	for _, p := range radar {
		event := map[string]interface{}{
			"hook_event_name": "PreToolUse",
			"tool_name":       "Edit",
			"tool_input":      map[string]interface{}{"file_path": p},
			"tool_use_id":     st.ID,
		}
		go func() { _, _ = r.postHook("event", event) }()
	}

	label := st.Title
	if label == "" {
		label = st.Kind
	}
	if firstSight {
		switch st.Kind {
		case "execute":
			cmd := st.Command
			if cmd == "" {
				cmd = label
			}
			r.setPhase("running_command", acp.TruncateHead(cmd, 200))
			r.addTranscriptBlock("command", "", "Running command", acp.TruncateHead(cmd, 4000), "running")
			r.write([]byte(fmt.Sprintf("\r\n\x1b[90m$ %s\x1b[0m\r\n", acp.TruncateHead(cmd, 500))))
		case "edit", "delete", "move":
			target := strings.Join(st.Paths, ", ")
			if target == "" {
				target = label
			}
			r.setPhase("editing", target)
			r.addTranscriptBlock("file", strings.Join(st.Paths, "\n"), label, "", "editing")
			r.write([]byte(fmt.Sprintf("\r\n\x1b[90m%s\x1b[0m\r\n", label)))
		default:
			r.setPhase("running_tool", label)
			r.addTranscriptBlock("command", "", "Tool", label, "running")
			r.write([]byte(fmt.Sprintf("\r\n\x1b[90m» %s\x1b[0m\r\n", label)))
		}
	}
	if st.Status != "completed" && st.Status != "failed" {
		return
	}
	output := agyToolOutput(tc)
	switch {
	case st.Status == "failed":
		msg := output
		if msg == "" {
			msg = label + " failed"
		}
		r.addTranscriptBlock("error", acp.TruncateTail(msg, 8000), label, st.Command, "failed")
		r.write([]byte(fmt.Sprintf("\x1b[31m%s\x1b[0m\r\n", codexTerminalTextBytes(acp.TruncateTail(msg, 2000)))))
	case output != "" && st.Kind == "execute":
		r.addTranscriptBlock("command", acp.TruncateTail(output, 8000), "Command output", acp.TruncateHead(st.Command, 4000), "completed")
		r.write(append(append([]byte("\x1b[90m"), codexTerminalTextBytes(acp.TruncateTail(output, 2000))...), "\x1b[0m\r\n"...))
	}
	r.mu.Lock()
	delete(r.tools, st.ID)
	r.mu.Unlock()
}

// agyToolOutput collects the text a finished tool call reported.
func agyToolOutput(tc acp.ToolCall) string {
	var parts []string
	for _, raw := range tc.Content {
		var c struct {
			Type    string           `json:"type"`
			Content acp.ContentBlock `json:"content"`
			Path    string           `json:"path"`
		}
		if json.Unmarshal(raw, &c) != nil {
			continue
		}
		switch c.Type {
		case "content":
			if c.Content.Text != "" {
				parts = append(parts, c.Content.Text)
			}
		case "diff":
			if c.Path != "" {
				parts = append(parts, "Edited "+c.Path)
			}
		}
	}
	if len(parts) == 0 && len(tc.RawOutput) > 0 {
		if s := agyRawString(tc.RawOutput, "combinedOutput", "combined_output", "output", "stdout", "error"); s != "" {
			parts = append(parts, s)
		} else {
			var s string
			if json.Unmarshal(tc.RawOutput, &s) == nil && strings.TrimSpace(s) != "" {
				parts = append(parts, s)
			}
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func (r *AntigravityACPRunner) renderPlan(update json.RawMessage) {
	var p struct {
		Entries []struct {
			Content string `json:"content"`
			Status  string `json:"status"`
		} `json:"entries"`
	}
	if json.Unmarshal(update, &p) != nil || len(p.Entries) == 0 {
		return
	}
	var b strings.Builder
	for _, e := range p.Entries {
		mark := "[ ]"
		suffix := ""
		switch e.Status {
		case "completed":
			mark = "[x]"
		case "in_progress":
			suffix = " _(in progress)_"
		}
		fmt.Fprintf(&b, "- %s %s%s\n", mark, strings.TrimSpace(e.Content), suffix)
	}
	plan := strings.TrimSpace(b.String())
	r.addTranscriptBlock("plan", plan, "Plan", "", "complete")
	r.persistPlan(plan)
}

func (r *AntigravityACPRunner) renderUsage(update json.RawMessage) {
	var p struct {
		Used float64 `json:"used"`
		Size float64 `json:"size"`
	}
	_ = json.Unmarshal(update, &p)
	r.mu.Lock()
	if p.Used > 0 {
		r.contextUsed = p.Used
	}
	if p.Size > 0 {
		r.contextSize = p.Size
	}
	// A turn agy ran on its own ends with its usage report.
	endBackground := r.background && r.inflight == 0 && r.activeTurnID != ""
	turnID := r.activeTurnID
	r.mu.Unlock()
	r.publishState()
	if endBackground {
		r.closeTurn(turnID, "completed")
	}
}

func (r *AntigravityACPRunner) recordPromptUsage(u acp.Usage) {
	in, out := u.Normalized()
	if in == 0 && out == 0 {
		return
	}
	r.mu.Lock()
	r.lastInputTokens, r.lastOutputTokens = float64(in), float64(out)
	r.mu.Unlock()
	r.addTranscriptBlock("tokens", fmt.Sprintf("Input %d, output %d", in, out), "Token usage", "", "complete")
	r.publishState()
}

// ---------------------------------------------------------------------------
// Hooks

func (r *AntigravityACPRunner) postHook(kind string, event map[string]interface{}) (json.RawMessage, error) {
	return postSessionHook(context.Background(), r.cfg, "antigravity", kind, event)
}

func (r *AntigravityACPRunner) postTurnStarted(turnID string) {
	event := map[string]interface{}{"hook_event_name": "mode_changed", "mode": "executing", "turn_id": turnID}
	r.mu.Lock()
	if r.turnPrompt != "" {
		event["prompt"] = r.turnPrompt
		r.turnPrompt = ""
	}
	r.mu.Unlock()
	r.queueTurnHook(event)
}

func (r *AntigravityACPRunner) noteTurnPrompt(text string) {
	r.mu.Lock()
	r.turnPrompt = text
	r.mu.Unlock()
}

func (r *AntigravityACPRunner) postTurnStopped(turnID, status string) {
	event := map[string]interface{}{"hook_event_name": "Stop", "turn_id": turnID, "turn_status": status}
	if text := r.lastTurnAssistantText(); text != "" {
		event["last_assistant_message"] = text
	}
	r.queueTurnHook(event)
}

func (r *AntigravityACPRunner) lastTurnAssistantText() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	lastID := 0
	for _, e := range r.transcript {
		if e.Kind == "assistant" && e.ID > r.turnTranscriptSeq && e.ID > lastID {
			lastID = e.ID
		}
	}
	if lastID == 0 {
		return ""
	}
	var b strings.Builder
	for _, e := range r.transcript {
		if e.ID != lastID {
			continue
		}
		if !e.Append {
			b.Reset()
		}
		b.WriteString(e.Text)
	}
	return strings.TrimSpace(b.String())
}

// queueTurnHook posts lifecycle hooks in order on one goroutine.
func (r *AntigravityACPRunner) queueTurnHook(event map[string]interface{}) {
	if r.cfg == nil || r.cfg.ServerAddr == "" || r.cfg.SessionID == "" {
		return
	}
	r.turnHooksOnce.Do(func() {
		r.turnHooks = make(chan map[string]interface{}, codexTurnHookQueueSize)
		go func() {
			post := func(e map[string]interface{}) {
				if _, err := r.postHook("event", e); err != nil {
					log.Printf("[antigravity] turn hook %v for session %s failed: %v", e["hook_event_name"], r.cfg.SessionID, err)
				}
			}
			for {
				select {
				case e := <-r.turnHooks:
					post(e)
				case <-r.done:
					for {
						select {
						case e := <-r.turnHooks:
							post(e)
						default:
							return
						}
					}
				}
			}
		}()
	})
	select {
	case r.turnHooks <- event:
	default:
		log.Printf("[antigravity] turn hook queue full for session %s; dropped %v", r.cfg.SessionID, event["hook_event_name"])
	}
}

// ---------------------------------------------------------------------------
// Structured view commands (the codex_command websocket protocol)

func (r *AntigravityACPRunner) HandleCodexCommand(ctx context.Context, data json.RawMessage) (interface{}, error) {
	var req codexCommandRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return nil, fmt.Errorf("invalid command request: %w", err)
	}
	var p struct {
		Text            string `json:"text"`
		Model           string `json:"model"`
		Effort          string `json:"effort"`
		ReasoningEffort string `json:"reasoningEffort"`
		Mode            string `json:"mode"`
	}
	if len(req.Params) > 0 {
		_ = json.Unmarshal(req.Params, &p)
	}
	switch strings.TrimSpace(req.Action) {
	case "ui/status", "status/read":
		return r.stateSnapshot(), nil
	case "ui/transcript":
		return r.transcriptSnapshot(), nil
	case "help/read":
		r.writeHelp()
		return map[string]string{"status": "written"}, nil
	case "input/send":
		r.echoInput(p.Text)
		if err := r.submit(p.Text); err != nil {
			return nil, err
		}
		return map[string]interface{}{"method": "session/prompt", "turnId": r.activeTurn(), "state": r.stateSnapshot()}, nil
	case "turn/stop":
		go r.interruptTurn()
		return map[string]interface{}{"status": "cancelling", "state": r.stateSnapshot()}, nil
	case "model/list":
		return r.modelList(), nil
	case "model/set", "session/model/set":
		model, effort := strings.TrimSpace(p.Model), strings.TrimSpace(p.ReasoningEffort)
		if model == "" || model == "default" {
			// Back to the session's configured model (and effort).
			model, effort = r.agy.Model, r.agy.ReasoningEffort
			if model == "" {
				return nil, fmt.Errorf("%w: this session was started without a model setting", ErrInvalidSessionSetting)
			}
		}
		if err := r.SetModel(ctx, model); err != nil {
			return nil, err
		}
		if effort != "" {
			if err := r.SetEffort(ctx, effort); err != nil {
				return nil, err
			}
		}
		current, currentEffort, _ := r.currentSettings()
		return map[string]interface{}{"model": current, "reasoningEffort": currentEffort, "state": r.stateSnapshot()}, nil
	case "session/effort/set":
		if err := r.SetEffort(ctx, p.Effort); err != nil {
			return nil, err
		}
		return r.stateSnapshot(), nil
	case "mode/set":
		if err := r.SetMode(ctx, p.Mode); err != nil {
			return nil, err
		}
		return r.stateSnapshot(), nil
	case "commands/list":
		r.mu.Lock()
		cmds := append([]agyCommand(nil), r.commands...)
		r.mu.Unlock()
		return map[string]interface{}{"commands": cmds}, nil
	default:
		return nil, fmt.Errorf("unsupported Antigravity command action: %s", req.Action)
	}
}

func (r *AntigravityACPRunner) activeTurn() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeTurnID
}

// modelList answers in the shape of Codex's model/list.
func (r *AntigravityACPRunner) modelList() map[string]interface{} {
	r.mu.Lock()
	model, okModel := acp.FindConfigOption(r.configOptions, "model", "")
	effort, okEffort := acp.FindConfigOption(r.configOptions, "", "thought_level")
	r.mu.Unlock()
	data := []map[string]interface{}{}
	if !okModel {
		return map[string]interface{}{"data": data}
	}
	var efforts []map[string]string
	if okEffort {
		for _, v := range effort.Values() {
			efforts = append(efforts, map[string]string{"reasoningEffort": strings.ToLower(v.Value)})
		}
	}
	for _, v := range model.Values() {
		name := v.Name
		if name == "" {
			name = v.Value
		}
		data = append(data, map[string]interface{}{
			"id": v.Value, "model": v.Value, "displayName": name, "group": v.Group,
			"isDefault": v.Value == model.Current(), "supportedReasoningEfforts": efforts,
		})
	}
	return map[string]interface{}{"data": data}
}

func (r *AntigravityACPRunner) stateSnapshot() map[string]interface{} {
	model, effort, mode := r.currentSettings()
	r.mu.Lock()
	defer r.mu.Unlock()
	sessionID := ""
	skip := r.agy.AutoApprove
	if r.cfg != nil {
		sessionID = r.cfg.SessionID
		skip = skip || r.cfg.DangerouslySkipPermissions
	}
	phase, detail := r.phase, r.detail
	if phase == "" {
		switch {
		case r.activeTurnID != "":
			phase = "working"
		case r.initialized:
			phase = "idle"
		default:
			phase = "starting"
		}
	}
	approval := "on-request"
	sandbox := "workspace"
	if skip {
		approval, sandbox = "never", "danger-full-access"
	} else if r.agy.Sandbox {
		sandbox = "sandbox"
	}
	return map[string]interface{}{
		"backend":                "antigravity",
		"runtime":                AntigravityRuntimeACP,
		"sessionId":              sessionID,
		"threadId":               r.providerSessionID,
		"title":                  r.sessionTitle,
		"agentVersion":           r.agentVersion,
		"activeTurnId":           r.activeTurnID,
		"activeTurn":             r.activeTurnID != "",
		"phase":                  phase,
		"detail":                 detail,
		"model":                  model,
		"reasoningEffort":        effort,
		"mode":                   mode,
		"approvalPolicy":         approval,
		"sandboxMode":            sandbox,
		"skipPermissions":        skip,
		"pendingQuestions":       len(r.asks),
		"lastInputTokens":        r.lastInputTokens,
		"lastOutputTokens":       r.lastOutputTokens,
		"contextUsed":            r.contextUsed,
		"contextSize":            r.contextSize,
		"availableCommands":      append([]agyCommand(nil), r.commands...),
		"availableModes":         r.availableModesLocked(),
		"activeProcessCount":     0,
		"activeCommandProcesses": []interface{}{},
	}
}

// availableModesLocked lists agy's modes from the mode config option, else
// from the session's modes; r.mu is held.
func (r *AntigravityACPRunner) availableModesLocked() []map[string]string {
	out := []map[string]string{}
	if opt, ok := acp.FindConfigOption(r.configOptions, "", "mode"); ok {
		for _, v := range opt.Values() {
			out = append(out, map[string]string{"id": v.Value, "name": v.Name, "description": v.Description})
		}
		return out
	}
	if r.modes != nil {
		for _, m := range r.modes.AvailableModes {
			out = append(out, map[string]string{"id": m.ID, "name": m.Name})
		}
	}
	return out
}
