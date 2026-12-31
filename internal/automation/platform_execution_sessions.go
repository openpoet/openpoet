package automation

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/sessioninput"
	"openpoet/internal/sessionmeta"
	"openpoet/internal/sessionprompt"
)

type SessionOperationalReadPort interface {
	ListSessions(context.Context) ([]database.Session, error)
	GetSession(context.Context, string) (*database.Session, error)
}

// SessionSegmentCountReadPort is optionally implemented by SessionOperationalReadPort
// to expose how many harness segments a session has spanned.
type SessionSegmentCountReadPort interface {
	CountSessionSegments(context.Context, string) (int, error)
}

type SessionRuntimeReadPort interface {
	IsSessionRunning(string) bool
	GetSessionOutput(string) ([]byte, error)
}

type SessionEventStatusView struct {
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
	Reason    string `json:"reason,omitempty"`
}

type SessionEventStatusReadPort interface {
	SessionEventStatus(context.Context, string) (SessionEventStatusView, error)
}

// SessionStartupReadPort is optionally implemented by the session runtime: it
// reports the initial prompt's delivery progress.
type SessionStartupReadPort interface {
	SessionStartupState(sessionID string) (state, detail string)
}

// SessionPermissionModeReadPort is optionally implemented by the session
// runtime: it reports a running Claude Code session's permission mode.
type SessionPermissionModeReadPort interface {
	SessionPermissionMode(sessionID string) (sessionprompt.PermissionModeState, bool)
}

// SessionScreenReadPort is optionally implemented by the session runtime: it
// renders the terminal as a human currently sees it.
type SessionScreenReadPort interface {
	ScreenText(sessionID string) string
}

// Interaction states reported in SessionAutomationView.InteractionState.
const (
	interactionAwaitingInput = "awaiting_input" // blocked on a question: see awaiting_input
	interactionStarting      = "starting"       // initial prompt not delivered yet
	interactionIdle          = "running"        // running, nothing pending
	interactionEnded         = "ended"          // no live runtime
)

type SessionAutomationView struct {
	ID string `json:"id"`
	// Link is the in-app path of the session's page; URL is that path on the
	// configured public base URL (omitted when none is configured).
	Link           string     `json:"link,omitempty"`
	URL            string     `json:"url,omitempty"`
	ProjectID      int64      `json:"project_id"`
	Status         string     `json:"status"`
	Name           string     `json:"name"`
	TaskID         *int64     `json:"task_id,omitempty"`
	StartTime      time.Time  `json:"start_time"`
	EndTime        *time.Time `json:"end_time,omitempty"`
	LastActivityAt *time.Time `json:"last_activity_at,omitempty"`
	Backend        string     `json:"backend,omitempty"`
	// Model and Effort are what the session runs: the runtime's own report
	// when there is one (model_verified/effort_verified true), else the
	// explicit value it was started or switched with.
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Harness string `json:"harness,omitempty"`
	// RuntimeSettings details configured vs. effective model and effort.
	RuntimeSettings *SessionRuntimeSettingsView `json:"runtime_settings,omitempty"`
	RuntimeActive   bool                        `json:"runtime_active"`
	SkipPermissions bool                        `json:"skip_permissions"`
	// InteractionState is awaiting_input | starting | running | ended.
	InteractionState string `json:"interaction_state,omitempty"`
	// StartupState tracks the initial prompt: starting | awaiting_input |
	// ready | failed (omitted when the session had no initial prompt or the
	// server restarted since it was created).
	StartupState  string `json:"startup_state,omitempty"`
	StartupDetail string `json:"startup_detail,omitempty"`
	// AwaitingInput is the question the session is blocked on; answer it with
	// sessions.answer_prompt using its question_id.
	AwaitingInput *sessionprompt.Question `json:"awaiting_input,omitempty"`
	// ErrorReason and LastOutput explain a session whose status is error.
	ErrorReason string `json:"error_reason,omitempty"`
	LastOutput  string `json:"last_output,omitempty"`
	// Turn says whether the agent is inside a turn (prompt accepted, reply
	// not finished). Omitted while no turn signal has been seen.
	Turn *SessionTurnView `json:"turn,omitempty"`
	// PermissionMode is a running Claude Code session's permission mode as
	// last observed (screen indicator, else hook report). Omitted when unknown.
	PermissionMode *sessionprompt.PermissionModeState `json:"permission_mode,omitempty"`
	// LastInput says who wrote the last prompt the agent accepted (human,
	// automation or unknown). Omitted when none was seen since the server
	// started.
	LastInput *sessioninput.LastInput `json:"last_input,omitempty"`
	// SegmentCount reports how many harness segments this session has spanned
	// once it has switched harnesses at least once.
	SegmentCount int `json:"segment_count,omitempty"`
}

// SessionTurnView is the automation shape of application.SessionTurnState,
// with the hook detail an operator needs to tell a stuck turn from a busy one.
type SessionTurnView struct {
	Open   bool      `json:"open"`
	Since  time.Time `json:"since"`
	Reason string    `json:"reason,omitempty"`
	// LastEvent and LastEventAt are the session's last hook event of any kind;
	// LastPromptAt is its last accepted prompt (Since keeps the turn's start).
	LastEvent         string                                `json:"last_event,omitempty"`
	LastEventAt       *time.Time                            `json:"last_event_at,omitempty"`
	LastPromptAt      *time.Time                            `json:"last_prompt_at,omitempty"`
	PendingTools      []application.SessionPendingTool      `json:"pending_tools,omitempty"`
	PendingPermission bool                                  `json:"pending_permission,omitempty"`
	PermissionTimeout *application.SessionPermissionTimeout `json:"last_permission_timeout,omitempty"`
}

func sessionTurnView(turn application.SessionTurnState) *SessionTurnView {
	return &SessionTurnView{Open: turn.Open, Since: turn.Since.UTC(), Reason: turn.Reason}
}

func sessionTurnActivityView(activity application.SessionTurnActivity) *SessionTurnView {
	view := sessionTurnView(activity.Turn)
	detail := application.TurnActivityView(activity)
	view.LastEvent, view.LastEventAt, view.LastPromptAt = detail.LastEvent, detail.LastEventAt, detail.LastPromptAt
	view.PendingTools, view.PendingPermission, view.PermissionTimeout = detail.PendingTools, detail.PendingPermission, detail.PermissionTimeout
	return view
}

// SessionRuntimeSettingsView is a session's configured model and effort
// (with where each came from: request, session, project, global) and what
// the runtime reported. Warnings flag a runtime running something else.
type SessionRuntimeSettingsView struct {
	ConfiguredModel  string   `json:"configured_model,omitempty"`
	ConfiguredEffort string   `json:"configured_effort,omitempty"`
	ModelSource      string   `json:"model_source,omitempty"`
	EffortSource     string   `json:"effort_source,omitempty"`
	EffectiveModel   string   `json:"effective_model,omitempty"`
	EffectiveEffort  string   `json:"effective_effort,omitempty"`
	ModelVerified    bool     `json:"model_verified"`
	EffortVerified   bool     `json:"effort_verified"`
	Warnings         []string `json:"warnings,omitempty"`
}

func sessionRuntimeSettingsView(session database.Session) (*SessionRuntimeSettingsView, string, string) {
	view := &SessionRuntimeSettingsView{
		ConfiguredModel: strings.TrimSpace(session.RequestedModel), ConfiguredEffort: strings.TrimSpace(session.Effort),
		ModelSource: session.ModelSource, EffortSource: session.EffortSource,
		EffectiveEffort: strings.TrimSpace(session.EffectiveEffort),
	}
	if model := strings.TrimSpace(session.Model); model != "" && !strings.EqualFold(model, "unknown") {
		view.EffectiveModel = model
	}
	// Rows from before requested_model kept the configured model in model.
	if view.ConfiguredModel == "" && session.Backend != "claude_code" {
		view.ConfiguredModel = view.EffectiveModel
	}
	view.ModelVerified = view.EffectiveModel != "" && session.Backend != "opencode"
	view.EffortVerified = view.EffectiveEffort != ""
	if view.ConfiguredModel == "" && view.ConfiguredEffort == "" && view.EffectiveModel == "" && view.EffectiveEffort == "" {
		return nil, "", ""
	}
	if view.ModelVerified && view.ConfiguredModel != "" && !sessionmeta.Explicit(view.ConfiguredModel) {
		view.Warnings = append(view.Warnings, "configured model is \""+view.ConfiguredModel+"\" (started before explicit settings): the runtime runs "+view.EffectiveModel)
	} else if view.ModelVerified && view.ConfiguredModel != "" && !sameModel(view.ConfiguredModel, view.EffectiveModel) {
		view.Warnings = append(view.Warnings, "runtime runs model "+view.EffectiveModel+", configured "+view.ConfiguredModel)
	}
	if view.EffortVerified && view.ConfiguredEffort != "" && !strings.EqualFold(view.ConfiguredEffort, view.EffectiveEffort) {
		view.Warnings = append(view.Warnings, "runtime runs effort "+view.EffectiveEffort+", configured "+view.ConfiguredEffort)
	}
	if !view.EffortVerified && view.ConfiguredEffort != "" && !sessionmeta.Explicit(view.ConfiguredEffort) {
		view.Warnings = append(view.Warnings, "configured effort is \""+view.ConfiguredEffort+"\" (started before explicit settings) and the runtime has not reported it; reopen the session or set an effort with sessions.set_effort")
	}
	// Never "default": an unreported, non-explicit value is unknown.
	model, effort := view.EffectiveModel, view.EffectiveEffort
	if model == "" {
		model = explicitOrUnknown(view.ConfiguredModel)
	}
	if effort == "" {
		effort = explicitOrUnknown(view.ConfiguredEffort)
	}
	return view, model, effort
}

func explicitOrUnknown(value string) string {
	if value == "" || sessionmeta.Explicit(value) {
		return value
	}
	return "unknown"
}

// sameModel compares a configured model with the one the runtime reports,
// accepting Claude Code aliases ("opus" runs claude-opus-…) and the [1m]
// context suffix.
func sameModel(configured, effective string) bool {
	norm := func(v string) string {
		v = strings.ToLower(strings.TrimSpace(v))
		return strings.TrimSuffix(v, "[1m]")
	}
	c, e := norm(configured), norm(effective)
	if c == e {
		return true
	}
	switch c {
	case "opus", "sonnet", "haiku", "fable":
		return strings.HasPrefix(e, "claude-"+c+"-")
	case "best", "opusplan":
		return strings.HasPrefix(e, "claude-")
	}
	return false
}

func sessionAutomationView(session database.Session, runtime SessionRuntimeReadPort) SessionAutomationView {
	view := SessionAutomationView{
		ID: session.ID, ProjectID: session.ProjectID, Status: session.Status, Name: session.Name,
		StartTime: session.StartTime, Backend: session.Backend, Harness: session.Harness, SkipPermissions: session.SkipPermissions,
	}
	view.RuntimeSettings, view.Model, view.Effort = sessionRuntimeSettingsView(session)
	if session.TaskID.Valid {
		id := session.TaskID.Int64
		view.TaskID = &id
	}
	if session.EndTime.Valid {
		value := session.EndTime.Time
		view.EndTime = &value
	}
	if session.LastActivityAt.Valid {
		value := session.LastActivityAt.Time
		view.LastActivityAt = &value
	}
	if runtime != nil {
		view.RuntimeActive = runtime.IsSessionRunning(session.ID)
	}
	view.ErrorReason = session.ErrorReason
	if session.Status == "error" && session.LastOutput != "" {
		view.LastOutput, _ = boundedExecutionText(session.LastOutput, maxErrorLastOutputBytes)
	}
	return view
}

const maxErrorLastOutputBytes = 4 << 10

// view is sessionAutomationView plus the live interaction state.
func (e *sessionPlatformExecutor) view(ctx context.Context, session database.Session) SessionAutomationView {
	view := sessionAutomationView(session, e.runtime)
	view.Link = application.SessionLinkPath(session.ID)
	view.URL = publicURL(ctx, e.links, view.Link)
	if counter, ok := e.queries.(SessionSegmentCountReadPort); ok {
		if n, err := counter.CountSessionSegments(ctx, session.ID); err == nil && n > 1 {
			view.SegmentCount = n
		}
	}
	if e.service != nil {
		if last, known := e.service.LastInput(session.ID); known {
			view.LastInput = &last
		}
	}
	if !view.RuntimeActive {
		view.InteractionState = interactionEnded
		return view
	}
	if startup, ok := e.runtime.(SessionStartupReadPort); ok {
		view.StartupState, view.StartupDetail = startup.SessionStartupState(session.ID)
	}
	if modes, ok := e.runtime.(SessionPermissionModeReadPort); ok {
		if state, known := modes.SessionPermissionMode(session.ID); known {
			view.PermissionMode = &state
		}
	}
	if e.service != nil {
		if activity, ok := e.service.TurnActivity(session.ID); ok {
			if activity.Known {
				view.Turn = sessionTurnActivityView(activity)
			}
		} else if turn, known := e.service.TurnState(session.ID); known {
			view.Turn = sessionTurnView(turn)
		}
	}
	view.InteractionState = interactionIdle
	if view.StartupState == "starting" {
		view.InteractionState = interactionStarting
	}
	if e.questions != nil {
		if question, err := e.questions.Pending(ctx, session.ID); err == nil && question != nil {
			bounded := *question
			bounded.Text, _ = boundedExecutionText(bounded.Text, 8<<10)
			bounded.ToolInput, _ = boundedExecutionText(bounded.ToolInput, 4<<10)
			view.AwaitingInput = &bounded
			view.InteractionState = interactionAwaitingInput
		}
	}
	return view
}

func sessionPlatformDefinitions() []PlatformCapabilityDefinition {
	session := sessionTargetDescription
	return []PlatformCapabilityDefinition{
		withPayloadSchema(executionReadCapability("sessions.list", "sessions", "sessions:read"), "{}", sessionListPayload{}, "", ""),
		withPayloadSchema(executionReadCapability("sessions.get", "sessions", "sessions:read"), session, nil, "", sessionStateNotes),
		withPayloadSchema(executionReadCapability("sessions.history", "sessions", "sessions:read"), session, sessionHistoryPayload{}, "",
			"A terminal capture, not the conversation: for an interactive agent session content and screen are what the terminal shows (TUI frames, status lines, cut-off text). "+
				"To read what was said, use sessions.messages. Live sessions return the terminal buffer in content and the currently displayed screen in screen (source=runtime). "+
				"Ended sessions return the last screen recorded at exit plus error_reason (source=persisted) instead of failing."),
		withPayloadSchema(executionPayloadLimit(executionReadCapability("sessions.messages", "sessions", "sessions:read"), 4<<10), session, sessionMessagesPayload{},
			`{"last_n":5,"max_chars":400}`, sessionMessagesNotes),
		withPayloadSchema(executionReadCapability("sessions.active", "sessions", "sessions:read"), "{}", nil, "", sessionStateNotes),
		withPayloadSchema(executionPayloadLimit(executionWriteCapability("sessions.create", "sessions", "sessions:write"), 128<<10), projectTargetDescription, sessionCreatePayload{}, "", sessionCreateNotes),
		withPayloadSchema(executionPayloadLimit(executionWriteCapability("sessions.answer_prompt", "sessions", "sessions:write"), 64<<10), session, sessionAnswerPromptPayload{},
			`{"question_id":"t_3f2a9c0d1e4b5a67","option":2}`, sessionAnswerPromptNotes),
		withPayloadSchema(executionWriteCapability("sessions.escalate_prompt", "sessions", "sessions:write"), session, sessionEscalatePromptPayload{},
			`{"question_id":"t_3f2a9c0d1e4b5a67","urgency":"today"}`, sessionEscalatePromptNotes),
		withPayloadSchema(executionDestructiveCapability("sessions.stop", "sessions", "sessions:write"), session, nil, "", sessionStopNotes),
		withPayloadSchema(executionWriteCapability("sessions.close_completed", "sessions", "sessions:write"), session, nil, "", sessionCloseCompletedNotes),
		// Destructive: isolating restarts a live session, which discards its
		// conversation (a runner cannot change working directory in place).
		withPayloadSchema(executionDestructiveCapability("sessions.isolate", "sessions", "sessions:write"), session, sessionIsolatePayload{}, "", ""),
		withPayloadSchema(executionWriteCapability("sessions.reopen", "sessions", "sessions:write"), session, sessionReopenPayload{}, "", sessionReopenNotes),
		withPayloadSchema(executionPayloadLimit(executionWriteCapability("sessions.switch_harness", "sessions", "sessions:write"), 24<<10), session, sessionSwitchHarnessPayload{},
			`{"backend":"antigravity","model":"gemini-4-neon","effort":"high"}`, sessionSwitchHarnessNotes),
		withPayloadSchema(executionPayloadLimit(executionWriteCapability("sessions.send_input", "sessions", "sessions:write"), 20<<10), session, sessionInputPayload{}, "", sessionSendInputNotes),
		withPayloadSchema(executionReadCapability("sessions.turn_preflight", "sessions", "sessions:read"), session, nil, "", sessionTurnPreflightNotes),
		withPayloadSchema(executionWriteCapability("sessions.reconcile_turn", "sessions", "sessions:write"), session, sessionReconcileTurnPayload{},
			`{"turn_token":"<turn_token from sessions.turn_preflight>"}`, sessionReconcileTurnNotes),
		withPayloadSchema(executionWriteCapability("sessions.set_model", "sessions", "sessions:write"), session, sessionModelPayload{}, `{"model":"opus"}`, sessionSetModelNotes),
		withPayloadSchema(executionWriteCapability("sessions.set_effort", "sessions", "sessions:write"), session, sessionEffortPayload{}, `{"effort":"high"}`, sessionSetEffortNotes),
		withPayloadSchema(executionWriteCapability("sessions.set_permission_mode", "sessions", "sessions:write"), session, sessionPermissionModePayload{},
			`{"mode":"acceptEdits"}`, sessionSetPermissionModeNotes),
		withPayloadSchema(executionWriteCapability("sessions.evaluate", "sessions", "sessions:write", "tasks:write"), session, nil, "", ""),
		withPayloadSchema(executionPayloadLimit(platformMutation(executionReadCapability("sessions.image_prompt_hint", "sessions", "sessions:write")), 20<<10), session, sessionImageHintPayload{},
			`{"image_count":1,"user_prompt":"Describe this photo"}`,
			"Requires a running session. Stores the prompt that accompanies images pasted with files.paste_session_image; it does not transfer image data."),
	}
}

type sessionPlatformExecutor struct {
	service   *application.SessionService
	questions *application.SessionQuestionService
	queries   SessionOperationalReadPort
	runtime   SessionRuntimeReadPort
	// messages backs sessions.messages (optional).
	messages *application.SessionMessageService
	// links builds the "url" of each session view (optional).
	links PublicLinks
}

type sessionListPayload struct {
	ProjectID int64  `json:"project_id,omitempty"`
	Status    string `json:"status,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

type sessionCreatePayload struct {
	ProjectID                  int64             `json:"project_id,omitempty" doc:"project to start the session in, when the target does not carry it"`
	TaskID                     *int64            `json:"task_id,omitempty" doc:"task of that project to link (from tasks.create); the agent is told to work on it and reads its brief"`
	Environment                map[string]string `json:"environment,omitempty" doc:"extra environment variables for the agent (at most 64, 64 KiB in all)"`
	DangerouslySkipPermissions bool              `json:"dangerously_skip_permissions,omitempty" doc:"start in bypass-permissions mode"`
	AutoStartTaskPrompt        *bool             `json:"auto_start_task_prompt,omitempty" doc:"legacy, ignored: automation sessions always start their prompt"`
	PlanningMode               bool              `json:"planning_mode,omitempty" doc:"ask the agent to plan the linked task before changing anything (not with custom_prompt)"`
	CustomPrompt               string            `json:"custom_prompt,omitempty" doc:"initial prompt instead of the task prompt (at most 16 KiB)"`
	WorkspaceID                string            `json:"workspace_id,omitempty" doc:"run in this workspace lane instead of the project's main path"`
	// Backend, when set, must name a known backend; the session runs with it
	// even when it differs from the project's backend (Phase 7.3 heterogeneous
	// fan-out).
	Backend string `json:"backend,omitempty" doc:"claude_code, copilot, acp, codex, opencode or antigravity (default: the project's backend)"`
	// Isolation:"auto" leases an idle pooled workspace when the project's main
	// path is busy (Phase 6 pooling), instead of requiring an explicit workspace_id.
	Isolation string `json:"isolation,omitempty" doc:"auto: lease an idle pooled workspace when the project's main path is busy"`
	Model     string `json:"model,omitempty" doc:"model for this session (default: the project's, else the global default; see models.list)"`
	Effort    string `json:"effort,omitempty" doc:"reasoning effort for this session (default: the project's, else the global default; see models.list)"`
}

// knownSessionBackends mirrors internal/session BackendType constants (kept local
// to avoid an import cycle from the automation package into session).
var knownSessionBackends = map[string]struct{}{
	"claude_code": {}, "copilot": {}, "acp": {}, "codex": {}, "opencode": {}, "antigravity": {},
}

type sessionReopenPayload struct {
	DangerouslySkipPermissions bool   `json:"dangerously_skip_permissions,omitempty"`
	Model                      string `json:"model,omitempty" doc:"model to resume with (default: the one the session ran with)"`
	Effort                     string `json:"effort,omitempty" doc:"reasoning effort to resume with (default: the one the session ran with)"`
}

type sessionSwitchHarnessPayload struct {
	Backend                    string `json:"backend" doc:"target harness backend: claude_code, antigravity, or codex (opencode, copilot, and acp are disabled as switch targets in this version)"`
	Model                      string `json:"model,omitempty" doc:"target model (default: target backend's project/global default)"`
	Effort                     string `json:"effort,omitempty" doc:"target reasoning effort (default: target backend's project/global default)"`
	Prompt                     string `json:"prompt,omitempty" doc:"optional first prompt to send after switching; when omitted the new harness starts idle with the handoff context"`
	Reason                     string `json:"reason,omitempty" doc:"audit reason for switching harnesses (e.g. quota exhausted)"`
	Force                      bool   `json:"force,omitempty" doc:"stop the agent and switch even when a turn or approval is active (default false: refuses with session_busy / 409). If the switch then fails the session stays stopped, with its history kept"`
	AllowMissingHistory        bool   `json:"allow_missing_history,omitempty" doc:"switch although the conversation of the current agent was not found (default false: refuses with history_not_found / 409)"`
	DangerouslySkipPermissions *bool  `json:"dangerously_skip_permissions,omitempty" doc:"override bypass-permissions mode when allowed by project policy"`
}

const sessionSwitchHarnessNotes = "Switches an existing live or ended session to another harness backend (claude_code, antigravity, or codex) while keeping the same session ID, title, project, linked task, worktree lane, plan, and continuous transcript history. " +
	"Carries prior conversation deterministically without calling any LLM or depending on the outgoing harness (works when quota is exhausted). " +
	"Targets opencode, copilot, and acp are disabled in this version because they either expose handoff context on the command line or do not accept an injected handoff system prompt. " +
	"Refuses with session_busy (409) if a turn or approval is active unless force=true. Starts the new harness ready and idle unless an explicit prompt is supplied."

// sessionIsolatePayload carries the two things the moved session cannot know on
// its own: why it was moved, and what it was doing (its transcript does not
// survive the restart).
type sessionIsolatePayload struct {
	Reason   string `json:"reason,omitempty"`
	Briefing string `json:"briefing,omitempty"`
}

type sessionInputPayload struct {
	Text string `json:"text"`
	// AwaitAck blocks for the agent's UserPromptSubmit ack (default true for
	// coordinator send-with-ack); Force bypasses the mid-turn busy guard.
	AwaitAck *bool `json:"await_ack,omitempty"`
	Force    bool  `json:"force,omitempty"`
}

type sessionReconcileTurnPayload struct {
	TurnToken string `json:"turn_token" doc:"turn_token from the sessions.turn_preflight that found the turn reconcilable"`
}

type sessionModelPayload struct {
	Model string `json:"model" doc:"claude_code: best, opus, sonnet, haiku, opusplan, fable or a claude-* model id, optionally with [1m]; codex: a model from its catalog (models.list); default/reset are refused"`
}

type sessionEffortPayload struct {
	Effort string `json:"effort" doc:"minimal, low, medium, high, xhigh, max or ultra, as the model offers (models.list); default/reset are refused"`
}

type sessionPermissionModePayload struct {
	Mode string `json:"mode" doc:"auto, acceptEdits, default (shown as manual) or plan; bypassPermissions and dontAsk are refused"`
}

type sessionImageHintPayload struct {
	UserPrompt string `json:"user_prompt,omitempty" doc:"prompt the pasted images accompany (at most 4000 characters)"`
	ImageCount int    `json:"image_count" doc:"number of images pasted for this prompt (1-20)"`
}

const sessionStateNotes = "Session views carry link (the in-app path, /app/session/<id>) and url (link on the public base URL this OpenPoet is configured with; omitted when none is configured). " +
	"Session views carry interaction_state: awaiting_input (blocked on a question), starting (initial prompt not delivered yet), running, or ended. " +
	"When awaiting_input, the awaiting_input object describes the question: question_id, source (hook|terminal), kind (workspace_trust, bypass_permissions, tool_permission, ask_user_question, plan_approval, confirm, selection; treat unknown kinds as selection), " +
	"text, options[{index,label,description,grants_permission,ends_session}], selected_index, accepts_text, questions (ask_user_question), tool_name, tool_input, detected_at. Answer it with sessions.answer_prompt. " +
	"startup_state (starting|awaiting_input|ready|failed) tracks the initial prompt; error_reason and last_output explain a session with status error. " +
	"turn {open, since, reason, last_event, last_event_at, last_prompt_at, pending_tools, pending_permission, last_permission_timeout} says whether the agent is inside a turn: it opens when the agent accepts a prompt and closes on Stop (or the agent's idle notification); a long tool run is still an open turn. since is when it opened (later prompts in the same turn move last_prompt_at, not since); last_event is the session's last hook event of any kind; pending_tools are tools that started without finishing; last_permission_timeout is a permission request nobody answered within 590 s (the agent was told deny). An interrupt (Esc) sends no Stop and may leave the turn open: diagnose it with sessions.turn_preflight. It is omitted until a turn signal has been seen. " +
	"last_input {source, actor, command_id, via, basis, at, sent_at} says who wrote the last prompt the agent accepted: source human (typed in the terminal or sent from the UI), automation (sessions.send_input, a text sessions.answer_prompt, the sessions.create initial prompt, OpenPoet's own agents; actor and command_id name the sender) or unknown; omitted until a prompt is seen since the server started. " +
	"Events platform.session.awaiting_input and platform.session.input_resolved (aggregate id = session id) signal changes; re-read sessions.get for details. " +
	"Typed events (filter session.): session.needs_input {question_id, kind question|approval, prompt_kind}, session.input_resolved {question_id, resolution answered|outside|dismissed|timeout|session_ended|server_restart, resolved_by} " +
	"and session.run_settled {outcome completed|failed|interrupted|cancelled, basis, started_at}; run_settled also reports a turn interrupted with Esc, which sends no session.turn_completed."

const sessionCreateNotes = "Returns as soon as the agent process is running (status running, interaction_state starting); it never waits for the agent to be ready. " +
	"The session always runs an explicit model and effort, each taken from the payload, else the project's backend_config, else the global default (settings default_model_<backend>, default_effort_<backend>); " +
	"with none it is refused with session_settings_unresolved, and a model or effort the backend's CLI does not offer fails with runtime_setting_invalid (models.list shows what is accepted). " +
	"The view's model/effort are what the runtime runs and runtime_settings says where they came from and whether the runtime confirmed them. " +
	"The initial prompt (task, planning or custom_prompt) is delivered in the background and is held back while a question is open, so it can never answer a dialog by accident. " +
	"A client timeout or disconnect never stops the session; after one, resend the identical envelope (same idempotency_key and command_id) or check automation.commands.get, never a new key (that creates a second session). " +
	"To run a task, create it with tasks.create and pass its id as task_id; the agent is told to start on it and reads its title and description. " +
	"Verify the start by polling sessions.get every few seconds for about 75 s: " +
	"interaction_state running (startup_state ready, or absent without an initial prompt) is the only state that confirms the session is up; " +
	"interaction_state awaiting_input means it is blocked on a question: awaiting_input carries kind, text, options (numbered from 1) and question_id, answer it with sessions.answer_prompt and keep polling; " +
	"status error means it failed (error_reason and last_output say why); interaction_state ended means the process exited; startup_state failed means the prompt was not delivered (startup_detail). " +
	"Still starting when the window closes is unknown: re-read sessions.get before acting and never create a replacement blindly."

const sessionSendInputNotes = "Types text into the session's agent and, by default (await_ack true), waits up to 8 s for the agent to accept it: acknowledged true means the agent took the prompt; false means it did not confirm in time (the text may still be in its input) or took a different prompt. " +
	"delivery compares the prompt the agent reported with the text sent: verified (it holds the whole text), mismatch (the agent took a prompt without the whole text; acknowledged is false and received_chars says how much arrived; check the session before resending) or unverified (no ack, or the backend does not report its prompt). " +
	"Refused with session_busy while the session's turn is open (from the accepted prompt until the turn completes, however long its tools run) or while another guarded send to it is still being delivered; retry after turn.open is false. " +
	"Refused with session_awaiting_input, force or not, while a question or permission request is open (answer it with sessions.answer_prompt): text typed into a dialog would answer it. " +
	"force true skips only the busy guard and types into a turn that may still be running; for a turn left open by an interrupt use sessions.turn_preflight and sessions.reconcile_turn instead. " +
	"A call takes about 2-10 s, so use a client timeout of at least 15 s. The command finishes and records its real result even if the client times out or disconnects. " +
	"After a timeout NEVER resend with a new idempotency_key (that delivers the text twice): resend the identical envelope (same idempotency_key and command_id), which returns the recorded result or waits for it, or read it with automation.commands.get."

const sessionTurnPreflightNotes = "Diagnoses the session's turn without changing anything: verdict reconcilable (the turn is open and the agent's transcript shows it ended), blocked (see blockers) or not_needed (the turn is already closed). " +
	"checks lists every condition with passed, code and detail: session_running, backend_supported (claude_code), turn_open, startup_complete, no_open_question (session_awaiting_input), no_pending_permission (permission_pending), " +
	"no_input_in_flight (session_input_in_flight), hooks_quiet (hooks_recent: 30 s without any hook event, a settling time and never evidence), transcript_turn_ended and tools_resolved. " +
	"transcript_turn_ended reads the agent's own transcript after the last prompt it accepted: interrupted (the user's interruption marker) or completed (end_turn with no Stop hook) pass; " +
	"tool_running/tool_pending (a tool call without a result), generating/agent_working (the agent owes a reply) and inconclusive (no transcript, prompt not found, any other ending) block. " +
	"Silence and the age of the turn never count as idleness. turn carries the hook detail (last_event_at, last_prompt_at, pending_tools, pending_permission, last_permission_timeout, dropped duplicate and stale deliveries). " +
	"turn_token identifies the exact hook state checked; pass it to sessions.reconcile_turn."

const sessionReconcileTurnNotes = "Closes a session's open turn when sessions.turn_preflight finds it reconcilable; it changes only the turn state OpenPoet tracks: it never types, presses a key, interrupts or restarts the session. " +
	"Send the turn_token of the preflight you acted on, a reason and correlation_id set to the owner's authorization reference (e.g. ain:example-1); session agents cannot call it. " +
	"It re-runs every preflight check while holding the session's input gate (no guarded send can start meanwhile) and closes the turn only if no hook event arrived since the token was issued. " +
	"outcome reconciled (changed true, previous_turn and turn show the transition, evidence says why) or already_closed (changed false, nothing to do; repeating a call is safe). " +
	"Refused, with nothing changed, with turn_reconcile_refused (the message lists the blocker codes; run sessions.turn_preflight for details), turn_changed (hook events or a restart since the token: re-run the preflight), " +
	"session_input_in_flight, turn_token_required, reason_required or authorization_ref_required. Every attempt past authorization, refused ones included, is kept in the event outbox (platform.session.turn_reconcile_recorded) and the linked task's history (session_turn_reconciled). " +
	"After reconciled, guarded sessions.send_input is accepted again; if the agent was in fact still in its turn, its next hook reopens it."

const sessionSetPermissionModeNotes = "Switches a running Claude Code session's permission mode (auto, acceptEdits, default, plan) with the session's own Shift+Tab cycle, reading the mode indicator on its screen after every press; " +
	"the result's to is that read-back, never assumed. bypassPermissions and dontAsk are never set this way. " +
	"Policy approval, no approval_token, but the command needs a reason and correlation_id set to the owner's authorization reference (e.g. ain:example-1); both are kept with who changed it, from and to, " +
	"in the event outbox (platform.session.permission_mode_recorded, also written for no-ops and for failed attempts that pressed keys; platform.session.permission_mode_changed signals an actual change) and in the linked task's history (session_permission_mode_changed). " +
	"Refused with session_awaiting_input while a question is open (answer it first); session_setting_unsupported when the target is not offered by the session's cycle (e.g. auto mode unavailable; the error names the mode it ended in) or the backend is not claude_code; " +
	"permission_mode_unconfirmed when no indicator repainted (re-read sessions.get permission_mode). Already in the mode returns changed false with no key pressed. The current mode is permission_mode in sessions.get."

const sessionSetModelNotes = "Switches a running session's model to an explicit one. claude_code accepts best, opus, sonnet, haiku, opusplan, fable, or a claude-* model id (e.g. claude-opus-5-5), each optionally suffixed [1m]; " +
	"Claude Code with OpenAI OAuth needs an OpenAI model id; codex accepts only models from its own catalog; other backends cannot change model in a live session (session_setting_unsupported). " +
	"default and reset are refused (session_setting_invalid): a session never hands its model back to the CLI's account default. The session's runtime_settings.model_source becomes request."

const sessionSetEffortNotes = "Switches a running session's reasoning effort to an explicit level: minimal, low, medium, high, xhigh, max or ultra, as the model offers. " +
	"Only claude_code and the codex app-server runtime support it (session_setting_unsupported otherwise); codex also refuses an effort its current model does not offer (session_setting_invalid). " +
	"default and reset are refused. The session's runtime_settings.effort_source becomes request."

const sessionStopNotes = "Stops any starting or running session; needs an explicit approval_token. " +
	"For an idle session whose linked task is already done, use sessions.close_completed instead (no per-session approval)."

const sessionReopenNotes = "Restarts an ended session and resumes the same conversation from its transcript (--resume), as the post-deploy restore does. " +
	"It resumes with the model and effort it ran with unless model/effort are sent; a session started before explicit settings resolves like a new one (project, then global default) and is refused with session_settings_unresolved when neither has a value. " +
	"Accepts sessions in stopped, completed or error — error covers a runner that could not come back, e.g. an SSH timeout during restore; " +
	"starting and running sessions are refused with session_not_reopenable (session_already_running if the runner is live). " +
	"If the transcript no longer exists the reopen ends in error again with the reason in sessions.get. " +
	"A workspace session reopens in its lane (workspace_gone if the lane directory was removed)."

const sessionCloseCompletedNotes = "Closes a session whose work is finished, with policy approval (no approval_token). " +
	"Requires a command reason and correlation_id. Refuses unless ALL hold: the session has a linked task whose status is done (session_task_missing, session_task_not_done); " +
	"it is not waiting on a question (session_awaiting_input); and it is not mid-turn — idle after its last turn, or, when the turn state is unknown, " +
	"silent for 10 minutes (session_busy). A refused session can still be stopped with sessions.stop. An already stopped session is returned unchanged. " +
	"Who closed it and the reason are recorded in the task history (session_closed_completed) and the event outbox (platform.session.closure_recorded)."

const sessionAnswerPromptNotes = "Answers the question in the session's awaiting_input. question_id must be the current one: read it from sessions.get (awaiting_input.question_id, with interaction_state awaiting_input) right before answering; " +
	"questions change as the agent moves on, and an old id fails with session_question_changed (re-read sessions.get and answer the new question). " +
	"Send option (1-based index from awaiting_input.options); text only where accepts_text is true (deny reason, plan feedback, free-text answer, y/n text; text alone on a tool_permission denies with that reason); " +
	"options for a single multi-select ask_user_question; answers {question text: label or free text} for ask_user_question with several questions. " +
	"Risk: options with grants_permission (allow a tool, accept bypass-permissions mode) or ends_session require a command reason; accepting bypass-permissions mode also requires a session created with dangerously_skip_permissions."

const sessionEscalatePromptNotes = "Sends the question in the session's awaiting_input to the person's decision queue now, as a card (D-N) whose answer answers the question. " +
	"Only the person's own decisions can be escalated: kind ask_user_question or plan_approval (those also become a card by themselves at once). " +
	"Tool and command permissions, workspace trust, bypass_permissions, confirm, selection and any other kind never become a card and are refused with session_question_not_a_card: the operator answers them with sessions.answer_prompt. " +
	"urgency is now, today (default), week or whenever. question_id must be the current one."

type sessionEscalatePromptPayload struct {
	QuestionID string `json:"question_id" doc:"awaiting_input.question_id from sessions.get or sessions.active"`
	Urgency    string `json:"urgency,omitempty" doc:"now, today (default), week or whenever"`
}

type sessionAnswerPromptPayload struct {
	QuestionID string            `json:"question_id" doc:"awaiting_input.question_id from sessions.get or sessions.active"`
	Option     int               `json:"option,omitempty" doc:"1-based index from awaiting_input.options"`
	Options    []int             `json:"options,omitempty" doc:"option indexes for a single multi-select ask_user_question"`
	Text       string            `json:"text,omitempty" doc:"free text where accepts_text is true (at most 4000 characters)"`
	Answers    map[string]string `json:"answers,omitempty" doc:"ask_user_question with several questions: {question text: option label or free text}"`
}

type sessionHistoryPayload struct {
	MaxBytes int `json:"max_bytes,omitempty"`
}

type sessionHistoryAutomationView struct {
	SessionID string `json:"session_id"`
	Content   string `json:"content"`
	Bytes     int    `json:"bytes"`
	Truncated bool   `json:"truncated"`
	Redacted  bool   `json:"redacted"`
	Source    string `json:"source"` // runtime | persisted
	// Screen is the terminal as currently displayed (live sessions), which is
	// far easier to read than the raw repaint stream in content.
	Screen      string `json:"screen,omitempty"`
	Status      string `json:"status,omitempty"`
	ErrorReason string `json:"error_reason,omitempty"`
}

func (e *sessionPlatformExecutor) Validate(_ context.Context, input PlatformExecutionInput) (PlatformValidatedCommand, error) {
	target, err := decodeExecutionTarget(input.Target)
	if err != nil {
		return nil, err
	}
	switch input.Handler {
	case "sessions.list":
		var payload sessionListPayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		if payload.ProjectID < 0 || payload.Limit < 0 || payload.Limit > 500 || utf8.RuneCountInString(payload.Status) > 50 {
			return nil, platformFailure("platform_payload_invalid", "session list filters are invalid", false)
		}
		if payload.Limit == 0 {
			payload.Limit = 100
		}
		scope := input.ProjectScope // client project_filter: never leak other groups' sessions
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{"limit": payload.Limit}), execute: func(ctx context.Context, _ application.ActionAuthorization) (any, error) {
			items, err := e.queries.ListSessions(ctx)
			if err != nil {
				return nil, err
			}
			views := make([]SessionAutomationView, 0, min(payload.Limit, len(items)))
			for _, item := range items {
				if payload.ProjectID > 0 && item.ProjectID != payload.ProjectID || payload.Status != "" && item.Status != payload.Status {
					continue
				}
				if !scope.Allows(item.ProjectID) {
					continue // outside the client's project_filter
				}
				views = append(views, e.view(ctx, item))
				if len(views) == payload.Limit {
					break
				}
			}
			return views, nil
		}}, nil
	case "sessions.get":
		if err := requireEmptyExecutionPayload(input.Payload); err != nil {
			return nil, err
		}
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID}), execute: func(ctx context.Context, _ application.ActionAuthorization) (any, error) {
			item, err := e.queries.GetSession(ctx, sessionID)
			if err != nil {
				return nil, err
			}
			if item == nil {
				return nil, platformFailure("session_not_found", "session not found", false)
			}
			return e.view(ctx, *item), nil
		}}, nil
	case "sessions.history":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionHistoryPayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		if payload.MaxBytes < 0 || payload.MaxBytes > maxExecutionHistoryBytes {
			return nil, platformFailure("platform_payload_invalid", "history max_bytes exceeds 64 KiB", false)
		}
		if payload.MaxBytes == 0 {
			payload.MaxBytes = 16 << 10
		}
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID, "max_bytes": payload.MaxBytes}), execute: func(ctx context.Context, _ application.ActionAuthorization) (any, error) {
			raw, err := e.runtime.GetSessionOutput(sessionID)
			if err != nil {
				return e.persistedHistory(ctx, sessionID, payload.MaxBytes, err)
			}
			// Redact the complete bounded runtime buffer before sampling so a
			// head/tail boundary cannot split a credential pattern.
			redacted, _ := boundedExecutionText(string(raw), len(raw))
			raw = []byte(redacted)
			wasSampled := false
			if len(raw) > payload.MaxBytes {
				raw = append([]byte(nil), raw[len(raw)-payload.MaxBytes:]...)
				wasSampled = true
			}
			content, sanitizedTruncated := boundedExecutionText(string(raw), payload.MaxBytes)
			view := sessionHistoryAutomationView{
				SessionID: sessionID, Content: content, Bytes: len([]byte(content)),
				Truncated: wasSampled || sanitizedTruncated, Redacted: true, Source: "runtime",
			}
			if screen, ok := e.runtime.(SessionScreenReadPort); ok {
				view.Screen, _ = boundedExecutionText(screen.ScreenText(sessionID), maxExecutionHistoryBytes)
			}
			return view, nil
		}}, nil
	case "sessions.messages":
		return e.validateMessages(input, target)
	case "sessions.active":
		if err := requireEmptyExecutionPayload(input.Payload); err != nil {
			return nil, err
		}
		scope := input.ProjectScope
		return &executionValidatedCommand{preview: executionPreview(input.Handler, nil), execute: func(ctx context.Context, _ application.ActionAuthorization) (any, error) {
			items, err := e.queries.ListSessions(ctx)
			if err != nil {
				return nil, err
			}
			views := make([]SessionAutomationView, 0)
			for _, item := range items {
				if !e.runtime.IsSessionRunning(item.ID) {
					continue
				}
				if !scope.Allows(item.ProjectID) {
					continue // outside the client's project_filter
				}
				views = append(views, e.view(ctx, item))
				if len(views) == 500 {
					break
				}
			}
			return views, nil
		}}, nil
	case "sessions.create":
		var payload sessionCreatePayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		projectID, err := executionProjectID(target, payload.ProjectID)
		if err != nil {
			return nil, err
		}
		if payload.TaskID != nil && *payload.TaskID <= 0 || len(payload.Environment) > 64 {
			return nil, platformFailure("platform_payload_invalid", "session task or environment is invalid", false)
		}
		payload.CustomPrompt = strings.TrimSpace(payload.CustomPrompt)
		if payload.PlanningMode && payload.CustomPrompt != "" {
			return nil, platformFailure("platform_payload_invalid", "planning_mode and custom_prompt cannot be used together", false)
		}
		if len([]byte(payload.CustomPrompt)) > 16<<10 || strings.IndexByte(payload.CustomPrompt, 0) >= 0 {
			return nil, platformFailure("platform_payload_invalid", "custom_prompt must not exceed 16 KiB or contain NUL", false)
		}
		environmentBytes := 0
		for key, value := range payload.Environment {
			environmentBytes += len(key) + len(value)
		}
		if environmentBytes > 64<<10 {
			return nil, platformFailure("platform_payload_invalid", "session environment exceeds 64 KiB", false)
		}
		payload.WorkspaceID = strings.TrimSpace(payload.WorkspaceID)
		if len(payload.WorkspaceID) > 128 {
			return nil, platformFailure("platform_payload_invalid", "workspace_id is too large", false)
		}
		payload.Model, payload.Effort = strings.TrimSpace(payload.Model), strings.TrimSpace(payload.Effort)
		if utf8.RuneCountInString(payload.Model) > 200 || utf8.RuneCountInString(payload.Effort) > 50 {
			return nil, platformFailure("platform_payload_invalid", "session model must not exceed 200 characters and effort 50", false)
		}
		payload.Backend = strings.TrimSpace(payload.Backend)
		if payload.Backend != "" {
			if _, ok := knownSessionBackends[payload.Backend]; !ok {
				return nil, platformFailure("platform_payload_invalid", "backend must be one of claude_code, copilot, acp, codex, opencode, antigravity", false)
			}
		}
		startMode := "default"
		if payload.PlanningMode {
			startMode = "planning"
		} else if payload.CustomPrompt != "" {
			startMode = "custom"
		}
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{
			"project_id": projectID, "has_task": payload.TaskID != nil, "environment_count": len(payload.Environment),
			"unsafe_permissions": payload.DangerouslySkipPermissions, "start_mode": startMode,
			"workspace_id": payload.WorkspaceID, "backend": payload.Backend, "model": payload.Model, "effort": payload.Effort,
		}), execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			authorization.AllowEnvironment = len(payload.Environment) > 0
			authorization.AllowUnsafePermissions = payload.DangerouslySkipPermissions
			item, err := e.service.Create(ctx, application.CreateSessionCommand{
				ProjectID: projectID, TaskID: payload.TaskID, Environment: payload.Environment,
				DangerouslySkipPermissions: payload.DangerouslySkipPermissions,
				// Programmatic creates always start immediately. Keep accepting the
				// legacy field for compatibility, but never turn an Automation call
				// into a UI notification that waits for manual confirmation.
				AutoStartTaskPrompt: true,
				PlanningMode:        payload.PlanningMode,
				CustomPrompt:        payload.CustomPrompt,
				WorkspaceID:         payload.WorkspaceID,
				Isolation:           payload.Isolation,
				Backend:             payload.Backend,
				Model:               payload.Model,
				Effort:              payload.Effort,
				Authorization:       authorization,
			})
			if err != nil {
				return nil, err
			}
			return e.view(ctx, *item), nil
		}}, nil
	case "sessions.answer_prompt":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionAnswerPromptPayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		payload.QuestionID = strings.TrimSpace(payload.QuestionID)
		if payload.QuestionID == "" {
			return nil, missingPayloadField("question_id", "the awaiting_input.question_id read from sessions.get")
		}
		if payload.Option == 0 && len(payload.Options) == 0 && strings.TrimSpace(payload.Text) == "" && len(payload.Answers) == 0 {
			return nil, platformFailure("platform_payload_invalid", "send option, options, text or answers", false)
		}
		scope := input.ProjectScope
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{
			"session_id": sessionID, "question_id": payload.QuestionID, "option": payload.Option,
			"option_count": len(payload.Options), "has_text": payload.Text != "", "answer_count": len(payload.Answers),
		}), execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			if e.questions == nil {
				return nil, platformFailure("platform_service_unavailable", "session question answering is unavailable", true)
			}
			item, err := e.queries.GetSession(ctx, sessionID)
			if err != nil {
				return nil, err
			}
			if item == nil || !scope.Allows(item.ProjectID) {
				return nil, platformFailure("session_not_found", "session not found", false)
			}
			result, err := e.questions.Answer(ctx, application.AnswerSessionQuestionCommand{
				SessionID: item.ID, QuestionID: payload.QuestionID, Authorization: authorization,
				Answer: sessionprompt.Answer{Option: payload.Option, Options: payload.Options, Text: payload.Text, Answers: payload.Answers},
			})
			if err != nil {
				return nil, err
			}
			return result, nil
		}}, nil
	case "sessions.escalate_prompt":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionEscalatePromptPayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		payload.QuestionID = strings.TrimSpace(payload.QuestionID)
		payload.Urgency = strings.TrimSpace(payload.Urgency)
		if payload.QuestionID == "" {
			return nil, missingPayloadField("question_id", "the awaiting_input.question_id read from sessions.get")
		}
		scope := input.ProjectScope
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{
			"session_id": sessionID, "question_id": payload.QuestionID, "urgency": payload.Urgency,
		}), execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			if e.questions == nil {
				return nil, platformFailure("platform_service_unavailable", "session question escalation is unavailable", true)
			}
			item, err := e.queries.GetSession(ctx, sessionID)
			if err != nil {
				return nil, err
			}
			if item == nil || !scope.Allows(item.ProjectID) {
				return nil, platformFailure("session_not_found", "session not found", false)
			}
			card, err := e.questions.Escalate(ctx, application.EscalateSessionQuestionCommand{
				SessionID: item.ID, QuestionID: payload.QuestionID, Urgency: payload.Urgency, Authorization: authorization,
			})
			if err != nil {
				return nil, err
			}
			return map[string]any{"session_id": item.ID, "question_id": payload.QuestionID, "card": card}, nil
		}}, nil
	case "sessions.stop":
		return e.sessionWithoutPayload(input, target, func(ctx context.Context, sessionID string, authorization application.ActionAuthorization) (any, error) {
			item, err := e.service.Stop(ctx, application.StopSessionCommand{SessionID: sessionID, Authorization: authorization})
			if err != nil {
				return nil, err
			}
			return e.view(ctx, *item), nil
		})
	case "sessions.close_completed":
		return e.sessionWithoutPayload(input, target, func(ctx context.Context, sessionID string, authorization application.ActionAuthorization) (any, error) {
			item, err := e.queries.GetSession(ctx, sessionID)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, err
			}
			if err != nil || item == nil || !input.ProjectScope.Allows(item.ProjectID) {
				return nil, platformFailure("session_not_found", "session not found", false)
			}
			awaiting := false
			if e.questions != nil && e.runtime != nil && e.runtime.IsSessionRunning(item.ID) {
				question, err := e.questions.Pending(ctx, item.ID)
				awaiting = err == nil && question != nil
			}
			stopped, err := e.service.CloseCompleted(ctx, application.CloseCompletedSessionCommand{
				SessionID: item.ID, AwaitingInput: awaiting, Authorization: authorization,
			})
			if err != nil {
				return nil, err
			}
			return e.view(ctx, *stopped), nil
		})
	case "sessions.isolate":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionIsolatePayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		return &executionValidatedCommand{
			preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID, "reason": payload.Reason}),
			execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
				result, err := e.service.Isolate(ctx, application.IsolateSessionCommand{
					SessionID: sessionID, Reason: payload.Reason, Briefing: payload.Briefing,
					Authorization: authorization,
				})
				if err != nil {
					return nil, err
				}
				return map[string]any{
					"session":      e.view(ctx, *result.Session),
					"workspace_id": result.Workspace.ID,
					"work_dir":     result.Workspace.Path,
					"branch":       result.Workspace.Branch,
				}, nil
			}}, nil
	case "sessions.reopen":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionReopenPayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		payload.Model, payload.Effort = strings.TrimSpace(payload.Model), strings.TrimSpace(payload.Effort)
		if utf8.RuneCountInString(payload.Model) > 200 || utf8.RuneCountInString(payload.Effort) > 50 {
			return nil, platformFailure("platform_payload_invalid", "session model must not exceed 200 characters and effort 50", false)
		}
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID, "unsafe_permissions": payload.DangerouslySkipPermissions, "model": payload.Model, "effort": payload.Effort}), execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			authorization.AllowUnsafePermissions = payload.DangerouslySkipPermissions
			item, err := e.service.Reopen(ctx, application.ReopenSessionCommand{
				SessionID: sessionID, DangerouslySkipPermissions: payload.DangerouslySkipPermissions,
				Model: payload.Model, Effort: payload.Effort, Authorization: authorization,
			})
			if err != nil {
				return nil, err
			}
			return e.view(ctx, *item), nil
		}}, nil
	case "sessions.switch_harness":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionSwitchHarnessPayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		payload.Backend = strings.ToLower(strings.TrimSpace(payload.Backend))
		switch payload.Backend {
		case "claude_code", "antigravity", "codex":
		case "opencode":
			return nil, platformFailure("unsupported_switch_target", "switching to opencode is disabled in this version: it only accepts handoff context as a command-line prompt argument (visible in process listings and auto-executed instead of waiting idle). Supported targets: claude_code, antigravity, codex", false)
		case "acp":
			return nil, platformFailure("unsupported_switch_target", "switching to acp is disabled in this version: it only accepts handoff context on the command line (visible in process listings). Supported targets: claude_code, antigravity, codex", false)
		case "copilot":
			return nil, platformFailure("unsupported_switch_target", "switching to copilot is disabled in this version: Copilot CLI does not support injecting a handoff system prompt. Supported targets: claude_code, antigravity, codex", false)
		default:
			return nil, missingPayloadField("backend", "one of claude_code, antigravity, or codex")
		}
		payload.Model = strings.TrimSpace(payload.Model)
		payload.Effort = strings.TrimSpace(payload.Effort)
		payload.Prompt = strings.TrimSpace(payload.Prompt)
		payload.Reason = strings.TrimSpace(payload.Reason)
		if utf8.RuneCountInString(payload.Model) > 200 || utf8.RuneCountInString(payload.Effort) > 50 {
			return nil, platformFailure("platform_payload_invalid", "session model must not exceed 200 characters and effort 50", false)
		}
		if len([]byte(payload.Prompt)) > 16<<10 {
			return nil, platformFailure("platform_payload_invalid", "optional prompt must not exceed 16 KiB", false)
		}
		if utf8.RuneCountInString(payload.Reason) > 500 {
			return nil, platformFailure("platform_payload_invalid", "reason must not exceed 500 characters", false)
		}
		return &executionValidatedCommand{
			preview: executionPreview(input.Handler, map[string]any{
				"session_id": sessionID, "backend": payload.Backend, "model": payload.Model,
				"effort": payload.Effort, "force": payload.Force, "allow_missing_history": payload.AllowMissingHistory,
			}),
			execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
				if _, err := e.scopedSession(ctx, input, sessionID); err != nil {
					return nil, err
				}
				if payload.DangerouslySkipPermissions != nil && *payload.DangerouslySkipPermissions {
					authorization.AllowUnsafePermissions = true
				}
				res, err := e.service.SwitchHarness(ctx, application.SwitchHarnessCommand{
					SessionID:                  sessionID,
					Backend:                    payload.Backend,
					Model:                      payload.Model,
					Effort:                     payload.Effort,
					Prompt:                     payload.Prompt,
					Reason:                     payload.Reason,
					Force:                      payload.Force,
					AllowMissingHistory:        payload.AllowMissingHistory,
					DangerouslySkipPermissions: payload.DangerouslySkipPermissions,
					Authorization:              authorization,
				})
				if err != nil {
					return nil, err
				}
				out := map[string]any{
					"session": e.view(ctx, *res.Session),
					"from":    res.From,
					"to":      res.To,
					"handoff": res.Handoff,
				}
				if len(res.Warnings) > 0 {
					out["warnings"] = res.Warnings
				}
				return out, nil
			}}, nil
	case "sessions.send_input":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionInputPayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		text := strings.TrimSpace(payload.Text)
		if text == "" || len([]byte(text)) > 16<<10 {
			return nil, platformFailure("platform_payload_invalid", "session input must contain between 1 byte and 16 KiB", false)
		}
		awaitAck := true
		if payload.AwaitAck != nil {
			awaitAck = *payload.AwaitAck
		}
		rejectIfBusy := !payload.Force
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID, "input_bytes": len([]byte(text))}), execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			result, err := e.service.SendInputWithAck(ctx, application.SendSessionInputCommand{
				SessionID: sessionID, Text: text, Authorization: authorization,
				RejectIfBusy: rejectIfBusy, AwaitAck: awaitAck, RejectIfAwaitingInput: true,
			})
			if err != nil {
				return nil, err
			}
			view := map[string]any{"sent": result.Submitted, "acknowledged": result.Acknowledged, "await_ack": awaitAck, "session_id": sessionID,
				"delivery": result.Delivery, "sent_chars": result.SentChars}
			if result.Delivery != application.SessionDeliveryUnverified {
				view["received_chars"] = result.ReceivedChars
			}
			return view, nil
		}}, nil
	case "sessions.turn_preflight":
		return e.sessionWithoutPayload(input, target, func(ctx context.Context, sessionID string, _ application.ActionAuthorization) (any, error) {
			if _, err := e.scopedSession(ctx, input, sessionID); err != nil {
				return nil, err
			}
			return e.service.TurnPreflight(ctx, sessionID, e.turnProbe())
		})
	case "sessions.reconcile_turn":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionReconcileTurnPayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		payload.TurnToken = strings.TrimSpace(payload.TurnToken)
		if payload.TurnToken == "" || len(payload.TurnToken) > 200 {
			return nil, missingPayloadField("turn_token", "the turn_token sessions.turn_preflight returned")
		}
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID, "turn_token": payload.TurnToken}), execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			if _, err := e.scopedSession(ctx, input, sessionID); err != nil {
				return nil, err
			}
			return e.service.ReconcileTurn(ctx, application.ReconcileSessionTurnCommand{
				SessionID: sessionID, TurnToken: payload.TurnToken, Probe: e.turnProbe(), Authorization: authorization,
				AuthorizationRef: application.EventMetadataFromContext(ctx).CorrelationID,
			})
		}}, nil
	case "sessions.set_model":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionModelPayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		payload.Model = strings.TrimSpace(payload.Model)
		if payload.Model == "" || utf8.RuneCountInString(payload.Model) > 200 {
			return nil, platformFailure("platform_payload_invalid", "session model is required and must not exceed 200 characters", false)
		}
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID, "model": payload.Model}), execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			item, err := e.service.SetModel(ctx, application.SetSessionModelCommand{SessionID: sessionID, Model: payload.Model, Authorization: authorization})
			if err != nil {
				return nil, err
			}
			return e.view(ctx, *item), nil
		}}, nil
	case "sessions.set_effort":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionEffortPayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		payload.Effort = strings.TrimSpace(payload.Effort)
		if payload.Effort == "" || utf8.RuneCountInString(payload.Effort) > 50 {
			return nil, platformFailure("platform_payload_invalid", "session effort is required and must not exceed 50 characters", false)
		}
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID, "effort": payload.Effort}), execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			item, err := e.service.SetEffort(ctx, application.SetSessionEffortCommand{SessionID: sessionID, Effort: payload.Effort, Authorization: authorization})
			if err != nil {
				return nil, err
			}
			return e.view(ctx, *item), nil
		}}, nil
	case "sessions.set_permission_mode":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionPermissionModePayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		payload.Mode = strings.TrimSpace(payload.Mode)
		if payload.Mode == "" || utf8.RuneCountInString(payload.Mode) > 50 {
			return nil, missingPayloadField("mode", "one of auto, acceptEdits, default, plan")
		}
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID, "mode": payload.Mode}), execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			if e.queries != nil {
				item, err := e.queries.GetSession(ctx, sessionID)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return nil, err
				}
				if err != nil || item == nil || !input.ProjectScope.Allows(item.ProjectID) {
					return nil, platformFailure("session_not_found", "session not found", false)
				}
			}
			result, err := e.service.SetPermissionMode(ctx, application.SetSessionPermissionModeCommand{
				SessionID: sessionID, Mode: payload.Mode, Authorization: authorization,
				AuthorizationRef: application.EventMetadataFromContext(ctx).CorrelationID,
			})
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"session_id": sessionID, "from": result.From, "to": result.To, "changed": result.Changed,
				"presses": result.Presses, "session": e.view(ctx, *result.Session),
			}, nil
		}}, nil
	case "sessions.evaluate":
		return e.sessionWithoutPayload(input, target, func(ctx context.Context, sessionID string, authorization application.ActionAuthorization) (any, error) {
			generated, err := e.service.Evaluate(ctx, application.EvaluateSessionCommand{SessionID: sessionID, Authorization: authorization})
			return map[string]any{"evaluated": err == nil, "task_generated": generated, "session_id": sessionID}, err
		})
	case "sessions.image_prompt_hint":
		sessionID, err := executionStringID(target, "session id")
		if err != nil {
			return nil, err
		}
		var payload sessionImageHintPayload
		if err := decodeExecutionPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		if payload.ImageCount <= 0 || payload.ImageCount > 20 {
			return nil, missingPayloadField("image_count", "an integer from 1 to 20 (the number of images pasted)")
		}
		if utf8.RuneCountInString(strings.TrimSpace(payload.UserPrompt)) > 4000 {
			return nil, platformFailure("platform_payload_invalid", `payload field "user_prompt" exceeds 4000 characters`, false)
		}
		return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID, "image_count": payload.ImageCount, "prompt_bytes": len([]byte(payload.UserPrompt))}), execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			if err := e.service.StoreImagePromptHint(ctx, application.StoreImagePromptHintCommand{SessionID: sessionID, UserPrompt: payload.UserPrompt, ImageCount: payload.ImageCount, Authorization: authorization}); err != nil {
				return nil, err
			}
			return map[string]any{"stored": true, "session_id": sessionID, "image_count": payload.ImageCount}, nil
		}}, nil
	default:
		return nil, platformFailure("platform_handler_unsupported", "the session capability handler is unsupported", false)
	}
}

// persistedHistory answers sessions.history for a session whose runtime is
// gone: the last screen recorded at exit and why it ended.
func (e *sessionPlatformExecutor) persistedHistory(ctx context.Context, sessionID string, maxBytes int, runtimeErr error) (any, error) {
	if e.queries == nil {
		return nil, runtimeErr
	}
	item, err := e.queries.GetSession(ctx, sessionID)
	if err != nil || item == nil {
		return nil, runtimeErr
	}
	content, truncated := boundedExecutionText(item.LastOutput, maxBytes)
	return sessionHistoryAutomationView{
		SessionID: item.ID, Content: content, Bytes: len([]byte(content)), Truncated: truncated,
		Redacted: true, Source: "persisted", Status: item.Status, ErrorReason: item.ErrorReason,
	}, nil
}

// scopedSession loads a session the caller's project scope allows.
func (e *sessionPlatformExecutor) scopedSession(ctx context.Context, input PlatformExecutionInput, sessionID string) (*database.Session, error) {
	if e.queries == nil {
		return nil, platformFailure("session_not_found", "session not found", false)
	}
	item, err := e.queries.GetSession(ctx, sessionID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err != nil || item == nil || !input.ProjectScope.Allows(item.ProjectID) {
		return nil, platformFailure("session_not_found", "session not found", false)
	}
	return item, nil
}

// turnProbe reports the session runtime's startup state to the turn preflight.
func (e *sessionPlatformExecutor) turnProbe() application.SessionTurnProbe {
	startup, ok := e.runtime.(SessionStartupReadPort)
	if !ok {
		return application.SessionTurnProbe{}
	}
	return application.SessionTurnProbe{StartupState: func(sessionID string) string {
		state, _ := startup.SessionStartupState(sessionID)
		return state
	}}
}

func (e *sessionPlatformExecutor) sessionWithoutPayload(
	input PlatformExecutionInput,
	target executionCommandTarget,
	execute func(context.Context, string, application.ActionAuthorization) (any, error),
) (PlatformValidatedCommand, error) {
	if err := requireEmptyExecutionPayload(input.Payload); err != nil {
		return nil, err
	}
	sessionID, err := executionStringID(target, "session id")
	if err != nil {
		return nil, err
	}
	return &executionValidatedCommand{
		preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID}),
		execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return execute(ctx, sessionID, authorization)
		},
	}, nil
}

func sessionWatcherPlatformDefinitions() []PlatformCapabilityDefinition {
	return []PlatformCapabilityDefinition{
		withPayloadSchema(executionReadCapability("sessions.events_status", "session_event_watcher", "sessions:read"), sessionTargetDescription, nil, "", ""),
		withPayloadSchema(platformMutation(executionReadCapability("sessions.events_watch_start", "session_event_watcher", "sessions:read")), sessionTargetDescription, nil, "", ""),
		withPayloadSchema(executionDestructiveCapability("sessions.events_watch_stop", "session_event_watcher", "sessions:read"), sessionTargetDescription, nil, "", ""),
	}
}

type sessionWatcherPlatformExecutor struct {
	service  *application.SessionEventWatcherService
	statuses SessionEventStatusReadPort
}

func (e *sessionWatcherPlatformExecutor) Validate(_ context.Context, input PlatformExecutionInput) (PlatformValidatedCommand, error) {
	target, err := decodeExecutionTarget(input.Target)
	if err != nil {
		return nil, err
	}
	if err := requireEmptyExecutionPayload(input.Payload); err != nil {
		return nil, err
	}
	sessionID, err := executionStringID(target, "session id")
	if err != nil {
		return nil, err
	}
	preview := executionPreview(input.Handler, map[string]any{"session_id": sessionID})
	switch input.Handler {
	case "sessions.events_status":
		return &executionValidatedCommand{preview: preview, execute: func(ctx context.Context, _ application.ActionAuthorization) (any, error) {
			return e.statuses.SessionEventStatus(ctx, sessionID)
		}}, nil
	case "sessions.events_watch_start":
		return &executionValidatedCommand{preview: preview, execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return e.service.Start(ctx, application.StartSessionWatcherCommand{SessionID: sessionID, Authorization: authorization})
		}}, nil
	case "sessions.events_watch_stop":
		return &executionValidatedCommand{preview: preview, execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return e.service.Stop(ctx, application.StopSessionWatcherCommand{SessionID: sessionID, Authorization: authorization})
		}}, nil
	default:
		return nil, platformFailure("platform_handler_unsupported", "the session watcher capability handler is unsupported", false)
	}
}

func sessionSuggestionPlatformDefinitions() []PlatformCapabilityDefinition {
	return []PlatformCapabilityDefinition{
		withPayloadSchema(platformMutation(executionReadCapability("sessions.suggest_task_data", "session_task_suggestions", "sessions:read", "ai:use")), sessionTargetDescription, nil, "", ""),
	}
}

type sessionSuggestionPlatformExecutor struct {
	service *application.SessionTaskSuggestionService
}

func (e *sessionSuggestionPlatformExecutor) Validate(_ context.Context, input PlatformExecutionInput) (PlatformValidatedCommand, error) {
	if input.Handler != "sessions.suggest_task_data" {
		return nil, platformFailure("platform_handler_unsupported", "the session suggestion capability handler is unsupported", false)
	}
	target, err := decodeExecutionTarget(input.Target)
	if err != nil {
		return nil, err
	}
	if err := requireEmptyExecutionPayload(input.Payload); err != nil {
		return nil, err
	}
	sessionID, err := executionStringID(target, "session id")
	if err != nil {
		return nil, err
	}
	return &executionValidatedCommand{preview: executionPreview(input.Handler, map[string]any{"session_id": sessionID}), execute: func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
		return e.service.SuggestTaskData(ctx, application.SuggestSessionTaskDataCommand{SessionID: sessionID, Authorization: authorization})
	}}, nil
}
