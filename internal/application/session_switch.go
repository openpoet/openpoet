package application

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"openpoet/internal/database"
	"openpoet/internal/jsonlview"
	runtime "openpoet/internal/session"
)

// SessionHarnessSwitcher is implemented by *session.Manager to stage, commit,
// and swap a session's harness runner safely.
type SessionHarnessSwitcher interface {
	SwitchSessionHarness(context.Context, runtime.SwitchHarnessManagerRequest) (*runtime.SwitchHarnessManagerResult, error)
	IsSessionBusy(string) bool
	// CheckSwitchTarget validates harness, model, effort and launch policy
	// without touching the session.
	CheckSwitchTarget(ctx context.Context, check runtime.SwitchTargetCheck) (runtime.SwitchTargetSettings, error)
	// InterruptForSwitch stops the live agent of a forced switch before its
	// history is read; AbandonSwitch closes the session when that switch then
	// fails.
	InterruptForSwitch(ctx context.Context, sessionID string) error
	AbandonSwitch(ctx context.Context, sessionID string, cause error) error
}

// sessionFreshStarter is optionally implemented by the session manager.
type sessionFreshStarter interface {
	SessionStartedFresh(sessionID string) bool
}

// SessionSwitchCoordinator is optionally implemented by *session.Manager to
// hold the per-session lifecycle lock (shared with StopSession and
// ReopenSession) and block incoming writes across the entire history read,
// handoff build, staging, and commit critical section.
type SessionSwitchCoordinator interface {
	BeginSessionSwitch(sessionID string) func()
}

// SessionSegmentStore provides read access to per-segment records and
// codex_transcript_events row watermarks.
type SessionSegmentStore interface {
	ListSessionSegments(context.Context, string) ([]database.SessionSegment, error)
	GetActiveSessionSegment(context.Context, string) (*database.SessionSegment, error)
	GetMaxCodexTranscriptRowID(context.Context, string) (int64, error)
}

// SessionSegmentTranscriptReader reads both the full stitched session
// transcript (for building handoff context) and only the active segment's
// events (for freezing the outgoing segment snapshot without duplicating
// earlier segments).
type SessionSegmentTranscriptReader interface {
	SessionTranscript(ctx context.Context, sessionID string) (events []*jsonlview.SessionEvent, reason string, err error)
	CurrentSegmentTranscript(ctx context.Context, sessionID string) (events []*jsonlview.SessionEvent, reason string, err error)
}

// SessionHarnessSwitchRecord is recorded to the event outbox and linked task
// history whenever a session switches harnesses.
type SessionHarnessSwitchRecord struct {
	SessionID        string
	ProjectID        int64
	TaskID           int64
	FromSeq          int
	FromBackend      string
	FromHarness      string
	FromModel        string
	FromEffort       string
	ToSeq            int
	ToBackend        string
	ToHarness        string
	ToModel          string
	ToEffort         string
	Reason           string
	HandoffChars     int
	HandoffMessages  int
	HandoffTruncated bool
	Actor            Actor
	ApprovedBy       string
}

// SessionHarnessSwitchRecorder is optionally implemented by SessionEffects.
type SessionHarnessSwitchRecorder interface {
	RecordSessionHarnessSwitch(context.Context, SessionHarnessSwitchRecord)
}

// SetHarnessSwitchSupport wires the optional harness-switching collaborators.
func (s *SessionService) SetHarnessSwitchSupport(
	switcher SessionHarnessSwitcher,
	segments SessionSegmentStore,
	transcripts SessionSegmentTranscriptReader,
) {
	if s == nil {
		return
	}
	s.harnessSwitcher = switcher
	s.segmentStore = segments
	s.segmentTranscripts = transcripts
}

// SwitchHarnessCommand requests switching an existing live or ended session to
// another harness while preserving session identity and carrying history.
type SwitchHarnessCommand struct {
	SessionID                  string
	Backend                    string
	Model                      string
	Effort                     string
	Prompt                     string // optional prompt delivered after switch (D1: never auto-sent when empty)
	Reason                     string
	Force                      bool // stop the agent mid-turn (or with an approval pending) and switch
	AllowMissingHistory        bool // switch although the current agent's conversation was not found
	DangerouslySkipPermissions *bool
	Authorization              ActionAuthorization
}

// SwitchHarnessEndpointSummary summarizes one side of a harness switch.
type SwitchHarnessEndpointSummary struct {
	Seq               int    `json:"seq"`
	Backend           string `json:"backend"`
	Harness           string `json:"harness,omitempty"`
	Model             string `json:"model,omitempty"`
	RequestedModel    string `json:"requested_model,omitempty"`
	Effort            string `json:"effort,omitempty"`
	ProviderSessionID string `json:"provider_session_id,omitempty"`
}

// SwitchHarnessHandoffSummary summarizes what was carried across the switch.
type SwitchHarnessHandoffSummary struct {
	Chars                int      `json:"chars"`
	TotalMessages        int      `json:"total_messages"`
	IncludedMessages     int      `json:"included_messages"`
	Truncated            bool     `json:"truncated"`
	OmittedMessageIDs    []string `json:"omitted_message_ids,omitempty"`
	FilesTouched         []string `json:"files_touched,omitempty"`
	UnansweredUserPrompt string   `json:"unanswered_user_prompt,omitempty"`
}

// SwitchHarnessResult is returned by SessionService.SwitchHarness and shared
// across REST, Automation API, and MCP.
type SwitchHarnessResult struct {
	Session  *database.Session            `json:"session"`
	From     SwitchHarnessEndpointSummary `json:"from"`
	To       SwitchHarnessEndpointSummary `json:"to"`
	Handoff  SwitchHarnessHandoffSummary  `json:"handoff"`
	Warnings []string                     `json:"warnings,omitempty"`
}

var validSwitchBackends = map[string]bool{
	"claude_code": true,
	"antigravity": true,
	"codex":       true,
}

func disabledSwitchTargetReason(backend string) string {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "opencode":
		return "Switching to opencode is disabled in this version: OpenCode only accepts handoff context as a command-line prompt argument (exposed in process listings and auto-executed instead of waiting idle). Supported targets: claude_code, antigravity, codex."
	case "acp":
		return "Switching to acp is disabled in this version: the generic ACP CLI only accepts handoff context on the command line (exposed in process listings). Supported targets: claude_code, antigravity, codex."
	case "copilot":
		return "Switching to copilot is disabled in this version: GitHub Copilot CLI does not support injecting a handoff system prompt. Supported targets: claude_code, antigravity, codex."
	default:
		return ""
	}
}

func isTier1StructuredBackend(backend, harness string) bool {
	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "claude_code", "antigravity":
		return true
	case "codex":
		return !strings.EqualFold(strings.TrimSpace(harness), "codex/tui")
	default:
		return false
	}
}

// SwitchHarness switches an existing live or ended session to another harness
// (or fresh segment on the same harness) while preserving session identity,
// linked task, worktree lane, plan, and continuous transcript history.
func (s *SessionService) SwitchHarness(ctx context.Context, command SwitchHarnessCommand) (result *SwitchHarnessResult, err error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	if s.harnessSwitcher == nil || s.manager == nil {
		return nil, validationError("harness_switch_unavailable", "Harness switching is unavailable")
	}

	targetBackend := strings.ToLower(strings.TrimSpace(command.Backend))
	if disabledReason := disabledSwitchTargetReason(targetBackend); disabledReason != "" {
		return nil, validationError("unsupported_switch_target", disabledReason)
	}
	if !validSwitchBackends[targetBackend] {
		return nil, validationError("invalid_backend", "backend must be one of claude_code, antigravity, or codex")
	}
	model := strings.TrimSpace(command.Model)
	effort := strings.TrimSpace(command.Effort)
	prompt := strings.TrimSpace(command.Prompt)
	reason := strings.TrimSpace(command.Reason)
	if utf8.RuneCountInString(model) > 200 {
		return nil, validationError("invalid_model", "model must not exceed 200 characters")
	}
	if utf8.RuneCountInString(effort) > 50 {
		return nil, validationError("invalid_effort", "effort must not exceed 50 characters")
	}
	if len([]byte(prompt)) > maxSessionInputBytes {
		return nil, validationError("prompt_too_large", "optional prompt must not exceed 16 KiB")
	}
	if utf8.RuneCountInString(reason) > 500 {
		return nil, validationError("reason_too_long", "reason must not exceed 500 characters")
	}

	// Acquire the per-session lifecycle lock (shared with StopSession and
	// ReopenSession) and block concurrent terminal/prompt input BEFORE reading
	// session state, segments, or transcript history (Items 3 & 4).
	lifecycleLockHeld := false
	deliverPrompt := func() {}
	if coord, ok := s.harnessSwitcher.(SessionSwitchCoordinator); ok {
		releaseSwitch := coord.BeginSessionSwitch(command.SessionID)
		defer func() {
			releaseSwitch()
			deliverPrompt() // input is refused until the switch is released
		}()
		lifecycleLockHeld = true
	} else {
		defer func() { deliverPrompt() }()
	}

	// Also serialize against in-flight SendInputWithAck delivery so no prompt
	// slips into the outgoing runner while history is being frozen.
	if !s.inputs.acquire(command.SessionID) {
		if !command.Force {
			return nil, conflictError("session_busy", "Another input is currently being delivered to this session; wait until it finishes or pass force=true")
		}
	} else {
		defer s.inputs.release(command.SessionID)
	}

	sess, err := s.getSession(ctx, command.SessionID)
	if err != nil {
		return nil, err
	}
	project, err := s.store.GetProject(ctx, sess.ProjectID)
	if err != nil || project == nil {
		return nil, notFoundError("project_not_found", "Project not found", err)
	}

	// Busy guard: default refuses mid-turn switches with 409 Conflict unless
	// force=true is passed explicitly.
	if !command.Force && s.harnessSwitcher.IsSessionBusy(sess.ID) {
		return nil, conflictError("session_busy", "The session currently has an active turn or pending approval; wait until it is idle, stop it, or pass force=true to interrupt and switch")
	}

	// Resolve whether the session is currently live before evaluating
	// skip-permissions inheritance (Item 6: ended sessions follow Reopen rules).
	isLive := s.manager.IsSessionRunning(sess.ID)

	// Validate unsafe permissions override and inheritance:
	// - Explicit true always requires project permission + AllowUnsafePermissions
	//   + explicit approval (same gate as Create / Reopen).
	// - Explicit false disables skip-permissions.
	// - Omitted (nil): inherit ONLY when the session is currently live AND the
	//   project still allows dangerously_skip_permissions. Ended sessions NEVER
	//   silently re-enable skip-permissions without explicit re-approval.
	var warnings []string
	effectiveSkipPermissions := false
	if command.DangerouslySkipPermissions != nil {
		if *command.DangerouslySkipPermissions {
			if !project.DangerouslySkipPermissions || !command.Authorization.AllowUnsafePermissions {
				return nil, validationError("unsafe_permissions_forbidden", "Unsafe permissions are not allowed for this project and authorization")
			}
			if err := requireExplicitActionApproval(command.Authorization); err != nil {
				return nil, err
			}
			effectiveSkipPermissions = true
		}
	} else if sess.SkipPermissions {
		if isLive && project.DangerouslySkipPermissions {
			effectiveSkipPermissions = true
		} else if isLive {
			warnings = append(warnings, "Project no longer allows dangerously_skip_permissions; switched harness with normal permissions.")
		} else {
			warnings = append(warnings, "Ended session previously ran with skip-permissions; switched with normal permissions unless explicitly re-approved.")
		}
	}

	// Remote Windows targets are refused before touching the active runner:
	// - Antigravity ACP does not support remote Windows hosts.
	// - Claude Code on remote Windows launches via a .cmd script where multi-line
	//   handoff prompt lines would be parsed as separate cmd.exe commands.
	if project.Type == "remote" && project.TargetsWindows() {
		if targetBackend == "antigravity" {
			return nil, validationError("unsupported_target", "Antigravity ACP does not support remote Windows hosts")
		}
		if targetBackend == "claude_code" {
			return nil, validationError("unsupported_target", "Switching to Claude Code on remote Windows hosts is not supported in this version because multi-line handoff prompts cannot be passed safely through Windows .cmd launchers")
		}
	}
	if project.Type == "remote" && s.decrypt == nil {
		return nil, validationError("session_decryptor_unavailable", "Remote session decryptor is unavailable")
	}

	// Resolve workspace lane (re-leasing if the session was ended).
	laneSwitch := false
	reLeasedLane := false
	workProject := *project
	if sess.WorkDir != "" && sess.WorkDir != project.Path {
		if project.Type == "local" {
			if _, statErr := os.Stat(sess.WorkDir); statErr != nil {
				return nil, conflictError("workspace_gone", "Session workspace directory no longer exists on disk")
			}
		}
		if !isLive && sess.WorkspaceID.Valid && sess.WorkspaceID.String != "" && s.creation.Workspaces != nil {
			if err := s.creation.Workspaces.ReLease(ctx, sess.WorkspaceID.String, sess.ID); err != nil {
				return nil, err
			}
			reLeasedLane = true
		}
		workProject.Path = sess.WorkDir
		laneSwitch = true
	}
	releaseLaneOnError := func() {
		if reLeasedLane && s.creation.Workspaces != nil {
			// A cancelled request must not leave the lane taken by a stopped session.
			if err := s.creation.Workspaces.ReleaseForSession(context.WithoutCancel(ctx), sess.ID); err != nil {
				log.Printf("[Session] %s: release lane after refused harness switch: %v", sess.ID, err)
			}
		}
	}

	// Pre-validate model & effort against the catalog before doing I/O or config sync.
	targetProject := runtime.TargetProjectForSwitch(&workProject, targetBackend)
	if s.creation.RuntimeSettings != nil {
		if valErr := s.creation.RuntimeSettings.Validate(ctx, RuntimeSettingsCheck{
			Backend: targetProject.Backend,
			Harness: targetHarnessName(targetBackend),
			Model:   model,
			Effort:  effort,
			Remote:  project.Type == "remote",
		}); valErr != nil {
			releaseLaneOnError()
			return nil, valErr
		}
	}

	// Collect transparent warnings when migrating OUT of a legacy backend
	// without a structured transcript (e.g. opencode, copilot, acp, codex/tui).
	var tier2GapWarning string
	if !isTier1StructuredBackend(sess.Backend, sess.Harness) {
		tier2GapWarning = fmt.Sprintf(
			"Previous segment ran on %s, which has no structured transcript; earlier structured segments were preserved, but turns inside %s could not be captured.",
			sess.Backend, sess.Backend,
		)
		warnings = append(warnings, tier2GapWarning)
	}

	linkedTask, err := s.store.GetTaskForSession(ctx, sess.ID)
	if err != nil {
		releaseLaneOnError()
		return nil, fmt.Errorf("failed to read the session's task before harness switch: %w", err)
	}

	// Everything that can refuse the switch or take long comes before a forced
	// stop, so the running agent is only interrupted when the rest is ready.
	environment := map[string]string{}
	if linkedTask != nil {
		environment["OPENPOET_TASK_ID"] = fmt.Sprintf("%d", linkedTask.ID)
		environment["OPENPOET_TASK_TITLE"] = linkedTask.Title
	}
	if targetBackend == "claude_code" && s.creation.Environment != nil {
		providerEnv, envErr := s.creation.Environment.SessionEnvironment(ctx, targetProject)
		if envErr != nil {
			releaseLaneOnError()
			return nil, validationError("provider_environment_error", envErr.Error())
		}
		for k, v := range providerEnv {
			environment[k] = v
		}
	}
	if _, err := s.harnessSwitcher.CheckSwitchTarget(ctx, runtime.SwitchTargetCheck{
		Project: targetProject, Model: model, Effort: effort, EnvVars: environment, DecryptFunc: s.decrypt,
	}); err != nil {
		releaseLaneOnError()
		return nil, switchTargetError(err)
	}
	history, err := s.readSwitchHistory(ctx, sess, command.AllowMissingHistory)
	if err != nil {
		releaseLaneOnError()
		return nil, err
	}

	// Sync target backend configuration (materialize-only in workspace lanes).
	syncConfiguration := s.syncProjectConfiguration
	if laneSwitch {
		syncConfiguration = s.syncWorkspaceConfiguration
	}
	if err := syncConfiguration(ctx, targetProject); err != nil {
		// Not worth refusing, but this harness may never have been set up here.
		warnings = append(warnings, fmt.Sprintf("Skills, MCP servers or project instructions may be missing in %s: %v", targetHarnessName(targetBackend), err))
	}

	// A forced switch stops the agent first and only then reads the history:
	// read while it still runs, the end of the interrupted turn would be in
	// neither the handoff nor the frozen segment.
	interrupted := false
	if command.Force && s.harnessSwitcher.IsSessionBusy(sess.ID) {
		interrupted = true
		defer func() {
			if err == nil || ErrorCode(err) == "agent_did_not_exit" {
				return
			}
			if !errors.Is(err, runtime.ErrSwitchStoppedPrevious) {
				err = s.harnessSwitcher.AbandonSwitch(ctx, sess.ID, err)
			}
			err = s.stoppedSwitchError(ctx, sess, err)
		}()
		if err := s.harnessSwitcher.InterruptForSwitch(ctx, sess.ID); err != nil {
			if errors.Is(err, runtime.ErrAgentDidNotExit) {
				return nil, agentDidNotExitError(err)
			}
			return nil, err
		}
		if history, err = s.readSwitchHistory(ctx, sess, command.AllowMissingHistory); err != nil {
			return nil, err
		}
	}
	if history.gap && tier2GapWarning == "" {
		tier2GapWarning = fmt.Sprintf(
			"Previous segment ran on %s, which has no structured transcript; earlier structured segments were preserved, but turns inside %s could not be captured.",
			sess.Backend, sess.Backend,
		)
		warnings = append(warnings, tier2GapWarning)
	}
	if history.missing {
		warnings = append(warnings, "The conversation of the previous agent was not found, so the new one starts without it.")
	}

	footprint, err := s.store.SessionWriteFootprint(ctx, sess.ID)
	if err != nil {
		releaseLaneOnError()
		return nil, fmt.Errorf("failed to read the files the session changed before harness switch: %w", err)
	}

	// Build deterministic, secret-redacted handoff context.
	handoff := BuildSessionHandoff(HandoffBuildInput{
		Session:            sess,
		Project:            project,
		Task:               linkedTask,
		Segments:           history.segments,
		Events:             history.full,
		WriteFootprint:     footprint,
		FromBackend:        sess.Backend,
		FromHarness:        sess.Harness,
		FromModel:          sess.Model,
		TargetBackend:      targetBackend,
		TargetHarness:      targetHarnessName(targetBackend),
		TargetModel:        model,
		TargetEffort:       effort,
		Reason:             reason,
		Tier2GapWarning:    tier2GapWarning,
		TargetInlinePrompt: targetBackend == "antigravity",
	})
	outgoingSnapshotJSON, err := BuildSegmentSnapshotJSON(history.outgoing)
	if err != nil {
		releaseLaneOnError()
		return nil, fmt.Errorf("failed to freeze the current history before harness switch: %w", err)
	}

	switchedBy := strings.TrimSpace(command.Authorization.Actor.ID)
	if switchedBy == "" {
		switchedBy = strings.TrimSpace(command.Authorization.Actor.Type)
	}
	if switchedBy == "" {
		switchedBy = "user"
	}

	expectedSegmentSeq := 0
	if n := len(history.segments); n > 0 {
		expectedSegmentSeq = history.segments[n-1].Seq
	}

	mgrRes, err := s.harnessSwitcher.SwitchSessionHarness(ctx, runtime.SwitchHarnessManagerRequest{
		Session:              sess,
		Project:              targetProject,
		TargetBackend:        targetBackend,
		TargetModel:          model,
		TargetEffort:         effort,
		SkipPermissions:      &effectiveSkipPermissions,
		HandoffPrompt:        handoff.Prompt,
		HandoffChars:         handoff.Chars,
		HandoffMessages:      handoff.IncludedMessages,
		HandoffTruncated:     handoff.Truncated,
		Reason:               reason,
		SwitchedBy:           switchedBy,
		LifecycleLockHeld:    lifecycleLockHeld,
		ExpectedSegmentSeq:   &expectedSegmentSeq,
		OutgoingSnapshotJSON: outgoingSnapshotJSON,
		CodexRowIDWatermark:  history.watermark,
		FenceCodexRows:       history.hasWatermark,
		EnvVars:              environment,
		DecryptFunc:          s.decrypt,
	})
	if err != nil {
		if interrupted {
			return nil, err // the messages below are for an agent that still runs
		}
		if errors.Is(err, runtime.ErrAgentDidNotExit) {
			return nil, agentDidNotExitError(err)
		}
		releaseLaneOnError()
		if errors.Is(err, runtime.ErrSwitchStoppedPrevious) {
			return nil, s.stoppedSwitchError(ctx, sess, err)
		}
		if errors.Is(err, runtime.ErrSessionBusy) && !command.Force {
			return nil, conflictError("session_busy", "The session currently has an active turn or pending approval; wait until it is idle, stop it, or pass force=true to interrupt and switch")
		}
		// With force, busy means a turn started after the check above.
		if errors.Is(err, runtime.ErrSessionBusy) || errors.Is(err, runtime.ErrSessionChanged) ||
			errors.Is(err, database.ErrSegmentChanged) || errors.Is(err, database.ErrTranscriptAdvanced) {
			return nil, conflictError("session_changed", "The session moved on while switching harnesses; nothing was switched. Refresh and retry")
		}
		return nil, fmt.Errorf("failed to switch harness (previous session and history left intact): %w", err)
	}

	// Publish outbox event and task history record.
	if s.effects != nil {
		s.effects.PublishSessionChange(ctx, SessionChange{
			Action:  "harness_switched",
			Session: mgrRes.Session,
			ID:      mgrRes.Session.ID,
			Actor:   command.Authorization.Actor,
		})
		if rec, ok := s.effects.(SessionHarnessSwitchRecorder); ok {
			var taskID int64
			if linkedTask != nil {
				taskID = linkedTask.ID
			}
			rec.RecordSessionHarnessSwitch(ctx, SessionHarnessSwitchRecord{
				SessionID:        mgrRes.Session.ID,
				ProjectID:        mgrRes.Session.ProjectID,
				TaskID:           taskID,
				FromSeq:          mgrRes.ClosedSegment.Seq,
				FromBackend:      mgrRes.ClosedSegment.Backend,
				FromHarness:      mgrRes.ClosedSegment.Harness,
				FromModel:        mgrRes.ClosedSegment.Model,
				FromEffort:       mgrRes.ClosedSegment.Effort,
				ToSeq:            mgrRes.OpenedSegment.Seq,
				ToBackend:        mgrRes.OpenedSegment.Backend,
				ToHarness:        mgrRes.OpenedSegment.Harness,
				ToModel:          mgrRes.OpenedSegment.Model,
				ToEffort:         mgrRes.OpenedSegment.Effort,
				Reason:           reason,
				HandoffChars:     handoff.Chars,
				HandoffMessages:  handoff.IncludedMessages,
				HandoffTruncated: handoff.Truncated,
				Actor:            command.Authorization.Actor,
				ApprovedBy:       command.Authorization.ApprovedBy,
			})
		}
	}

	// D1 (idle_with_optional_prompt): start idle and wait for user input;
	// deliver an initial prompt ONLY if the caller explicitly passed one.
	if prompt != "" {
		deliverPrompt = func() {
			s.deliverInitialPrompt(context.WithoutCancel(ctx), mgrRes.Session.ID, prompt)
		}
	}

	return &SwitchHarnessResult{
		Session: mgrRes.Session,
		From: SwitchHarnessEndpointSummary{
			Seq:               mgrRes.ClosedSegment.Seq,
			Backend:           mgrRes.ClosedSegment.Backend,
			Harness:           mgrRes.ClosedSegment.Harness,
			Model:             mgrRes.ClosedSegment.Model,
			RequestedModel:    mgrRes.ClosedSegment.RequestedModel,
			Effort:            mgrRes.ClosedSegment.Effort,
			ProviderSessionID: mgrRes.ClosedSegment.ProviderSessionID,
		},
		To: SwitchHarnessEndpointSummary{
			Seq:               mgrRes.OpenedSegment.Seq,
			Backend:           mgrRes.OpenedSegment.Backend,
			Harness:           mgrRes.OpenedSegment.Harness,
			Model:             mgrRes.OpenedSegment.Model,
			RequestedModel:    mgrRes.OpenedSegment.RequestedModel,
			Effort:            mgrRes.OpenedSegment.Effort,
			ProviderSessionID: mgrRes.OpenedSegment.ProviderSessionID,
		},
		Handoff: SwitchHarnessHandoffSummary{
			Chars:                handoff.Chars,
			TotalMessages:        handoff.TotalMessages,
			IncludedMessages:     handoff.IncludedMessages,
			Truncated:            handoff.Truncated,
			OmittedMessageIDs:    handoff.OmittedMessageIDs,
			FilesTouched:         handoff.FilesTouched,
			UnansweredUserPrompt: handoff.UnansweredUserPrompt,
		},
		Warnings: warnings,
	}, nil
}

func switchTargetError(err error) error {
	switch {
	case errors.Is(err, runtime.ErrSessionSettingsUnresolved):
		return validationError("runtime_settings_unconfigured", err.Error())
	case errors.Is(err, runtime.ErrInvalidSessionSetting):
		return validationError("runtime_setting_invalid", err.Error())
	case errors.Is(err, runtime.ErrLaunchRefused):
		return validationError("launch_refused", "Cannot switch harness: "+err.Error()+". Nothing was switched")
	}
	return validationError("unsupported_target", err.Error())
}

// agentDidNotExitError reports a switch refused because the current agent
// ignored the stop. The session, its lane and its files are still that agent's.
func agentDidNotExitError(cause error) error {
	if errors.Is(cause, runtime.ErrAgentExitUnconfirmed) {
		return &Error{
			Kind: ErrorConflict,
			Code: "agent_did_not_exit",
			Message: "The connection to the current agent ended before its exit was confirmed, so nothing was switched. " +
				"The session was stopped and its worktree stays held for it; reopen or switch the session to stop what is left on the host and free the worktree",
			Cause: cause,
		}
	}
	return &Error{
		Kind: ErrorConflict,
		Code: "agent_did_not_exit",
		Message: "The current agent was told to stop but is still running, so nothing was switched. " +
			"The session keeps its agent and its worktree; when the agent exits, the session ends as stopped and can be reopened or switched",
		Cause: cause,
	}
}

// stoppedSwitchError reports a switch that failed after its session's agent had
// been stopped: the session no longer runs, so it gives its lane back.
func (s *SessionService) stoppedSwitchError(ctx context.Context, sess *database.Session, cause error) error {
	if ErrorCode(cause) == "switch_stopped_session" {
		return cause
	}
	if s.creation.Workspaces != nil {
		if err := s.creation.Workspaces.ReleaseForSession(context.WithoutCancel(ctx), sess.ID); err != nil {
			log.Printf("[Session] %s: release lane after failed harness switch: %v", sess.ID, err)
		}
	}
	return &Error{
		Kind: ErrorConflict,
		Code: "switch_stopped_session",
		Message: fmt.Sprintf("failed to switch harness: the previous agent had already been stopped and the switch did not finish; "+
			"the session is now stopped (history preserved — you can reopen or retry switching): %v", cause),
		Cause: cause,
	}
}

// switchHistory is what the outgoing agent leaves for the handoff (full) and
// for the frozen snapshot of its own segment (outgoing).
type switchHistory struct {
	segments     []database.SessionSegment
	watermark    int64
	hasWatermark bool
	full         []*jsonlview.SessionEvent
	outgoing     []*jsonlview.SessionEvent
	gap          bool // the outgoing backend keeps no structured transcript
	missing      bool // the session was used, but its conversation was not found
}

// readSwitchHistory reads everything a switch carries over. Any read error
// refuses the switch instead of freezing an empty segment and telling the next
// agent there is no history. Going on without history is allowed only when the
// outgoing backend keeps no structured transcript, when nothing was ever said,
// or when the caller accepted the loss (allowMissing).
func (s *SessionService) readSwitchHistory(ctx context.Context, sess *database.Session, allowMissing bool) (*switchHistory, error) {
	history := &switchHistory{}
	if s.segmentStore != nil {
		segments, err := s.segmentStore.ListSessionSegments(ctx, sess.ID)
		if err != nil {
			return nil, fmt.Errorf("failed to read session segments before harness switch: %w", err)
		}
		history.segments = segments
		// Read before the events: a row recorded in between is then above the
		// watermark and fails the commit, instead of being lost.
		history.watermark, err = s.segmentStore.GetMaxCodexTranscriptRowID(ctx, sess.ID)
		if err != nil {
			return nil, fmt.Errorf("failed to read transcript watermark before harness switch: %w", err)
		}
		history.hasWatermark = true
	}

	structured := isTier1StructuredBackend(sess.Backend, sess.Harness)
	read := func(what string, events []*jsonlview.SessionEvent, reason string, err error) ([]*jsonlview.SessionEvent, error) {
		if err != nil {
			return nil, validationError("transcript_read_failed", fmt.Sprintf("Cannot switch harness: failed to read %s (%v). Fix the read error and try again so history is not lost.", what, err))
		}
		if reason == "unsupported_backend" {
			history.gap = true
		} else if reason != "" {
			return nil, validationError("transcript_read_failed", fmt.Sprintf("Cannot switch harness: %s is unavailable (%s)", what, reason))
		}
		return events, nil
	}
	var err error
	switch {
	case s.segmentTranscripts != nil:
		events, reason, readErr := s.segmentTranscripts.SessionTranscript(ctx, sess.ID)
		if history.full, err = read("session history", events, reason, readErr); err != nil {
			return nil, err
		}
		history.gap = false // only the current segment decides
		events, reason, readErr = s.segmentTranscripts.CurrentSegmentTranscript(ctx, sess.ID)
		if history.outgoing, err = read("current segment history", events, reason, readErr); err != nil {
			return nil, err
		}
	case s.turnTranscripts != nil:
		events, reason, readErr := s.turnTranscripts.SessionTranscript(ctx, sess.ID)
		if history.full, err = read("session history", events, reason, readErr); err != nil {
			return nil, err
		}
		history.outgoing = history.full
	case structured:
		return nil, validationError("transcript_read_failed", "Cannot switch harness: session history reader is unavailable")
	}

	if structured && !history.gap && len(history.outgoing) == 0 && s.sessionWasUsed(sess, history.segments) {
		if !allowMissing {
			return nil, conflictError("history_not_found", "Cannot switch harness: this session was used, but the conversation of its current agent was not found, so the new agent would start without it. Check that the transcript still exists, or pass allow_missing_history=true to switch anyway")
		}
		history.missing = true
	}
	return history, nil
}

// sessionWasUsed reports whether the current agent is known to have received a
// prompt, so an empty conversation means a lost one.
func (s *SessionService) sessionWasUsed(sess *database.Session, segments []database.SessionSegment) bool {
	if n := len(segments); n > 0 && segments[n-1].HandoffStatus != "" {
		return segments[n-1].HandoffStatus == "delivered"
	}
	// Codex and Antigravity record the prompt itself in the database.
	if sess.Backend != "claude_code" || !sess.LastActivityAt.Valid {
		return false
	}
	if n := len(segments); n > 0 && !sess.LastActivityAt.Time.After(segments[n-1].StartedAt.Add(time.Second)) {
		return false // only the switch itself
	}
	// Starting the agent is activity too. The hooks know better, as long as
	// they followed this conversation from its beginning.
	fresh, ok := s.manager.(sessionFreshStarter)
	if control, hasControl := s.turnControl(); ok && hasControl && fresh.SessionStartedFresh(sess.ID) {
		activity := control.SessionTurnActivity(sess.ID)
		if activity.LastEvent != "" && activity.LastPromptAt.IsZero() {
			return false
		}
	}
	return true
}

func targetHarnessName(backend string) string {
	if backend == "codex" {
		return "codex/app-server"
	}
	return backend
}
