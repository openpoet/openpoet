package acp

import (
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ProtocolVersion is the ACP version this client speaks.
const ProtocolVersion = 1

// ClientInfo names this client in initialize.
type ClientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title,omitempty"`
	Version string `json:"version"`
}

// ClientCapabilities are what the client offers the agent. Advertising
// fs.writeTextFile makes some agents (agy) switch to whole-file writes
// instead of diff edits (t3code 4432fbef71), so clients usually offer reads
// only.
type ClientCapabilities struct {
	FS       FSCapabilities `json:"fs"`
	Terminal bool           `json:"terminal"`
	// Elicitation advertises elicitation/create support ({"form":{}}); agy
	// asks its ask_question forms through it.
	Elicitation map[string]interface{} `json:"elicitation,omitempty"`
}

type FSCapabilities struct {
	ReadTextFile  bool `json:"readTextFile"`
	WriteTextFile bool `json:"writeTextFile"`
}

type InitializeParams struct {
	ProtocolVersion    int                `json:"protocolVersion"`
	ClientCapabilities ClientCapabilities `json:"clientCapabilities"`
	ClientInfo         ClientInfo         `json:"clientInfo"`
}

// InitializeResult accepts both answer shapes in the wild: protocol v1
// (agentInfo / agentCapabilities) and v2 (info / capabilities). agy answers a
// v2 request in the v1 shape (t3code effect-acp client.ts).
type InitializeResult struct {
	ProtocolVersion   int               `json:"protocolVersion"`
	AgentInfo         AgentInfo         `json:"agentInfo"`
	Info              AgentInfo         `json:"info"`
	AgentCapabilities AgentCapabilities `json:"agentCapabilities"`
	Capabilities      AgentCapabilities `json:"capabilities"`
	AuthMethods       []AuthMethod      `json:"authMethods"`
}

// Agent returns the agent's identity from whichever shape it answered.
func (r *InitializeResult) Agent() AgentInfo {
	if r.AgentInfo.Name != "" || r.AgentInfo.Version != "" {
		return r.AgentInfo
	}
	return r.Info
}

// Caps returns the agent's capabilities from whichever shape it answered.
func (r *InitializeResult) Caps() AgentCapabilities {
	if len(r.AgentCapabilities.Raw) > 0 {
		return r.AgentCapabilities
	}
	return r.Capabilities
}

type AgentInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version"`
}

type AuthMethod struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// AgentCapabilities keeps the raw object for agent-specific extensions
// (_meta) next to the standard fields.
type AgentCapabilities struct {
	LoadSession         bool                `json:"loadSession"`
	PromptCapabilities  PromptCapabilities  `json:"promptCapabilities"`
	MCPCapabilities     MCPCapabilities     `json:"mcpCapabilities"`
	SessionCapabilities SessionCapabilities `json:"sessionCapabilities"`
	Meta                json.RawMessage     `json:"_meta,omitempty"`
	Raw                 json.RawMessage     `json:"-"`
}

func (a *AgentCapabilities) UnmarshalJSON(data []byte) error {
	type plain AgentCapabilities
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	*a = AgentCapabilities(p)
	a.Raw = append(json.RawMessage(nil), data...)
	return nil
}

type PromptCapabilities struct {
	Image           bool `json:"image"`
	Audio           bool `json:"audio"`
	EmbeddedContext bool `json:"embeddedContext"`
}

type MCPCapabilities struct {
	HTTP bool `json:"http"`
	SSE  bool `json:"sse"`
}

// SessionCapabilities lists optional session methods (resume, list, close,
// fork); each is an object when supported.
type SessionCapabilities struct {
	Resume json.RawMessage `json:"resume,omitempty"`
	List   json.RawMessage `json:"list,omitempty"`
	Close  json.RawMessage `json:"close,omitempty"`
}

// SupportsResume reports session/resume (reopen without replaying history).
func (s SessionCapabilities) SupportsResume() bool {
	raw := strings.TrimSpace(string(s.Resume))
	return raw != "" && raw != "null" && raw != "false"
}

// MCPServerStdio is a stdio MCP server passed in session/new.
type MCPServerStdio struct {
	Name    string        `json:"name"`
	Command string        `json:"command"`
	Args    []string      `json:"args"`
	Env     []EnvVariable `json:"env"`
}

type EnvVariable struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type NewSessionParams struct {
	CWD        string           `json:"cwd"`
	MCPServers []MCPServerStdio `json:"mcpServers"`
	Meta       json.RawMessage  `json:"_meta,omitempty"`
}

type ResumeSessionParams struct {
	SessionID  string           `json:"sessionId"`
	CWD        string           `json:"cwd"`
	MCPServers []MCPServerStdio `json:"mcpServers"`
	Meta       json.RawMessage  `json:"_meta,omitempty"`
}

// SessionResult is the answer of session/new, session/load and
// session/resume.
type SessionResult struct {
	SessionID     string          `json:"sessionId"`
	ConfigOptions []ConfigOption  `json:"configOptions"`
	Modes         *SessionModes   `json:"modes,omitempty"`
	Models        json.RawMessage `json:"models,omitempty"`
}

type SessionModes struct {
	CurrentModeID  string        `json:"currentModeId"`
	AvailableModes []SessionMode `json:"availableModes"`
}

type SessionMode struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ConfigOption is a session setting the agent exposes as a picker (model,
// thinking level, mode). Options may be flat or grouped.
type ConfigOption struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Category     string          `json:"category"`
	Type         string          `json:"type"`
	CurrentValue json.RawMessage `json:"currentValue"`
	Options      json.RawMessage `json:"options"`
}

// ConfigValue is one selectable value of a ConfigOption.
type ConfigValue struct {
	Value       string `json:"value"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Group       string `json:"group,omitempty"`
}

// Current returns the option's current value as a string.
func (o ConfigOption) Current() string {
	var s string
	if json.Unmarshal(o.CurrentValue, &s) == nil {
		return s
	}
	return strings.Trim(string(o.CurrentValue), `"`)
}

// Values flattens the option's values, flat or grouped
// ([{value,name}] or [{group,name,options:[{value,name}]}]).
func (o ConfigOption) Values() []ConfigValue {
	var items []struct {
		Value       json.RawMessage `json:"value"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Group       string          `json:"group"`
		Options     []ConfigValue   `json:"options"`
	}
	if json.Unmarshal(o.Options, &items) != nil {
		return nil
	}
	var out []ConfigValue
	for _, it := range items {
		if len(it.Options) > 0 {
			group := it.Name
			if group == "" {
				group = it.Group
			}
			for _, v := range it.Options {
				if v.Group == "" {
					v.Group = group
				}
				out = append(out, v)
			}
			continue
		}
		var value string
		if json.Unmarshal(it.Value, &value) != nil {
			value = strings.Trim(string(it.Value), `"`)
		}
		if value == "" {
			continue
		}
		out = append(out, ConfigValue{Value: value, Name: it.Name, Description: it.Description, Group: it.Group})
	}
	return out
}

// HasValue reports whether value is one of the option's values (an exact
// match first, then case-insensitive). The matched value is returned as the
// agent spelled it.
func (o ConfigOption) HasValue(value string) (string, bool) {
	values := o.Values()
	for _, v := range values {
		if v.Value == value {
			return v.Value, true
		}
	}
	for _, v := range values {
		if strings.EqualFold(v.Value, value) || strings.EqualFold(v.Name, value) {
			return v.Value, true
		}
	}
	return "", false
}

// FindConfigOption returns the option with this id, or else the first one
// in this category.
func FindConfigOption(options []ConfigOption, id, category string) (ConfigOption, bool) {
	for _, o := range options {
		if id != "" && o.ID == id {
			return o, true
		}
	}
	for _, o := range options {
		if category != "" && o.Category == category {
			return o, true
		}
	}
	return ConfigOption{}, false
}

type SetConfigOptionParams struct {
	SessionID string `json:"sessionId"`
	ConfigID  string `json:"configId"`
	Value     string `json:"value"`
}

type SetConfigOptionResult struct {
	ConfigOptions []ConfigOption `json:"configOptions"`
}

// ContentBlock is a prompt or message content block.
type ContentBlock struct {
	Type     string          `json:"type"`
	Text     string          `json:"text,omitempty"`
	Data     string          `json:"data,omitempty"`
	MimeType string          `json:"mimeType,omitempty"`
	URI      string          `json:"uri,omitempty"`
	Name     string          `json:"name,omitempty"`
	Resource json.RawMessage `json:"resource,omitempty"`
}

type PromptParams struct {
	SessionID string         `json:"sessionId"`
	Prompt    []ContentBlock `json:"prompt"`
}

// PromptResult is the answer of session/prompt.
type PromptResult struct {
	StopReason string `json:"stopReason"`
	Usage      *Usage `json:"usage,omitempty"`
}

// Usage is a turn's token usage.
type Usage struct {
	InputTokens      int64 `json:"inputTokens"`
	OutputTokens     int64 `json:"outputTokens"`
	ThoughtTokens    int64 `json:"thoughtTokens"`
	CachedReadTokens int64 `json:"cachedReadTokens"`
	TotalTokens      int64 `json:"totalTokens"`
}

// Normalized returns input and output tokens. Output already includes the
// thinking tokens (agy ≥1.5; adding them again doubled it, t3code
// 602e5b32f5); cached reads are part of the input.
func (u Usage) Normalized() (input, output int64) {
	return u.InputTokens + u.CachedReadTokens, u.OutputTokens
}

// SessionNotification is the params of session/update.
type SessionNotification struct {
	SessionID string          `json:"sessionId"`
	Update    json.RawMessage `json:"update"`
}

// UpdateKind returns update.sessionUpdate.
func UpdateKind(update json.RawMessage) string {
	var head struct {
		Kind string `json:"sessionUpdate"`
	}
	_ = json.Unmarshal(update, &head)
	return head.Kind
}

// ToolCall is a tool_call / tool_call_update payload (fields are optional on
// updates).
type ToolCall struct {
	ToolCallID string             `json:"toolCallId"`
	Title      string             `json:"title"`
	Kind       string             `json:"kind"`
	Status     string             `json:"status"`
	RawInput   json.RawMessage    `json:"rawInput,omitempty"`
	RawOutput  json.RawMessage    `json:"rawOutput,omitempty"`
	Content    []json.RawMessage  `json:"content,omitempty"`
	Locations  []ToolCallLocation `json:"locations,omitempty"`
	Meta       json.RawMessage    `json:"_meta,omitempty"`
}

type ToolCallLocation struct {
	Path string `json:"path"`
	Line int    `json:"line,omitempty"`
}

// PermissionOption is one answer the agent offers for a permission request.
type PermissionOption struct {
	OptionID string          `json:"optionId"`
	Name     string          `json:"name"`
	Kind     string          `json:"kind"`
	Meta     json.RawMessage `json:"_meta,omitempty"`
}

type RequestPermissionParams struct {
	SessionID string             `json:"sessionId"`
	ToolCall  ToolCall           `json:"toolCall"`
	Options   []PermissionOption `json:"options"`
}

// Permission option kinds.
const (
	AllowOnce    = "allow_once"
	AllowAlways  = "allow_always"
	RejectOnce   = "reject_once"
	RejectAlways = "reject_always"
)

// SelectPermissionOption picks the agent's option of the wanted kind and
// returns its id exactly as the agent sent it (a trimmed id is not the same
// id, t3code ea4e7c1a60). Wanting allow_always where only allow_once exists
// falls back to allow_once (21e4f980ca); reject kinds fall back to each
// other. ok is false when no option fits.
func SelectPermissionOption(options []PermissionOption, kind string) (string, bool) {
	order := []string{kind}
	switch kind {
	case AllowAlways:
		order = append(order, AllowOnce)
	case RejectOnce:
		order = append(order, RejectAlways)
	case RejectAlways:
		order = append(order, RejectOnce)
	}
	for _, k := range order {
		for _, o := range options {
			if o.Kind == k {
				return o.OptionID, true
			}
		}
	}
	return "", false
}

// PermissionSelected and PermissionCancelled build session/request_permission
// answers.
func PermissionSelected(optionID string) map[string]interface{} {
	return map[string]interface{}{"outcome": map[string]interface{}{"outcome": "selected", "optionId": optionID}}
}

func PermissionCancelled() map[string]interface{} {
	return map[string]interface{}{"outcome": map[string]interface{}{"outcome": "cancelled"}}
}

// ErrorClass sorts agent errors into what the caller must do.
type ErrorClass int

const (
	ErrorOther ErrorClass = iota
	// ErrorAuthRequired: the user must sign in; never retried (retrying while
	// signed out stormed the provider with 429s, t3code 99ff58abe8).
	ErrorAuthRequired
	// ErrorBusy: the agent is still on the previous prompt; retry once.
	ErrorBusy
	// ErrorInvalidParams: the agent refused a value (e.g. a config option).
	ErrorInvalidParams
)

// ClassifyError maps an agent error to an ErrorClass. -32000 is ACP's
// "authentication required"; agy on a host without a display answers sign-in
// with -32603 "No browser is available here" (t3code 2ba4fde9a5).
func ClassifyError(err error) ErrorClass {
	var rpc *RPCError
	if !errors.As(err, &rpc) {
		return ErrorOther
	}
	msg := strings.ToLower(rpc.Message + " " + string(rpc.Data))
	switch {
	case rpc.Code == -32000, strings.Contains(msg, "authentication required"), strings.Contains(msg, "no browser is available"):
		return ErrorAuthRequired
	case strings.Contains(msg, "already processing"):
		return ErrorBusy
	case rpc.Code == -32602:
		return ErrorInvalidParams
	}
	return ErrorOther
}

// ParseVersion reads an agent version such as "1.5.22", "v1.5.22" or
// "agy_acp_server_1.5.3" into numbers (missing parts are 0).
func ParseVersion(v string) [3]int {
	v = strings.TrimSpace(v)
	if i := strings.IndexAny(v, "0123456789"); i >= 0 {
		v = v[i:]
	}
	var out [3]int
	for i, part := range strings.SplitN(v, ".", 3) {
		digits := part
		for j, r := range part {
			if r < '0' || r > '9' {
				digits = part[:j]
				break
			}
		}
		out[i], _ = strconv.Atoi(digits)
	}
	return out
}

// VersionAtLeast reports whether v ≥ min.
func VersionAtLeast(v string, min [3]int) bool {
	got := ParseVersion(v)
	for i := 0; i < 3; i++ {
		if got[i] != min[i] {
			return got[i] > min[i]
		}
	}
	return true
}

// SortedFormKeys orders elicitation form fields numerically (q1, q2, q10),
// each qN followed by its qN_other; agy sends them in lexical order (t3code
// 744ff6c8cb).
func SortedFormKeys(keys []string) []string {
	out := append([]string(nil), keys...)
	num := func(k string) (int, bool, bool) {
		other := strings.HasSuffix(k, "_other")
		base := strings.TrimSuffix(k, "_other")
		if len(base) < 2 || base[0] != 'q' {
			return 0, other, false
		}
		n, err := strconv.Atoi(base[1:])
		return n, other, err == nil
	}
	sort.SliceStable(out, func(i, j int) bool {
		ni, oi, okI := num(out[i])
		nj, oj, okJ := num(out[j])
		switch {
		case okI && okJ:
			if ni != nj {
				return ni < nj
			}
			return !oi && oj
		case okI != okJ:
			return okI
		}
		return out[i] < out[j]
	})
	return out
}

// TruncateHead keeps the first max bytes of s (commands: the head says what
// ran); TruncateTail keeps the last max bytes (output: the tail says how it
// ended). Both cut on rune boundaries and mark the cut.
func TruncateHead(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

func TruncateTail(s string, max int) string {
	if len(s) <= max {
		return s
	}
	start := len(s) - max
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return "…" + s[start:]
}
