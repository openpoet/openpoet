package application

import (
	"context"
	"errors"
	"fmt"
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
	Force                      bool // override 409 busy guard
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
func (s *SessionService) SwitchHarness(ctx context.Context, command SwitchHarnessCommand) (*SwitchHarnessResult, error) {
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
	if coord, ok := s.harnessSwitcher.(SessionSwitchCoordinator); ok {
		releaseSwitch := coord.BeginSessionSwitch(command.SessionID)
		defer releaseSwitch()
		lifecycleLockHeld = true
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
			_ = s.creation.Workspaces.ReleaseForSession(ctx, sess.ID)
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

	// Read prior segments, full stitched transcript (for handoff), outgoing
	// segment transcript (for frozen snapshot), watermark, task, and write footprint.
	// Any read error refuses the switch instead of freezing an empty segment []
	// and telling the target harness there is no history. Proceeding without
	// history is allowed ONLY when the outgoing backend genuinely has no
	// structured transcript (reason == "unsupported_backend").
	var priorSegments []database.SessionSegment
	var watermark int64
	if s.segmentStore != nil {
		segs, segErr := s.segmentStore.ListSessionSegments(ctx, sess.ID)
		if segErr != nil {
			releaseLaneOnError()
			return nil, fmt.Errorf("failed to read session segments before harness switch: %w", segErr)
		}
		priorSegments = segs
		wm, wmErr := s.segmentStore.GetMaxCodexTranscriptRowID(ctx, sess.ID)
		if wmErr != nil {
			releaseLaneOnError()
			return nil, fmt.Errorf("failed to read transcript watermark before harness switch: %w", wmErr)
		}
		watermark = wm
	}

	var fullEvents []*jsonlview.SessionEvent
	var outgoingEvents []*jsonlview.SessionEvent
	outgoingHasTranscript := isTier1StructuredBackend(sess.Backend, sess.Harness)
	if s.segmentTranscripts != nil {
		evs, fullReason, tErr := s.segmentTranscripts.SessionTranscript(ctx, sess.ID)
		if tErr != nil {
			releaseLaneOnError()
			return nil, validationError("transcript_read_failed", fmt.Sprintf("Cannot switch harness: failed to read session history (%v). Fix the read error and try again so history is not lost.", tErr))
		}
		if fullReason != "" && fullReason != "unsupported_backend" {
			releaseLaneOnError()
			return nil, validationError("transcript_read_failed", fmt.Sprintf("Cannot switch harness: session history is unavailable (%s)", fullReason))
		}
		fullEvents = evs

		curEvs, curReason, cErr := s.segmentTranscripts.CurrentSegmentTranscript(ctx, sess.ID)
		if cErr != nil {
			releaseLaneOnError()
			return nil, validationError("transcript_read_failed", fmt.Sprintf("Cannot switch harness: failed to read current segment history (%v). Fix the read error and try again so history is not lost.", cErr))
		}
		if curReason != "" && curReason != "unsupported_backend" {
			releaseLaneOnError()
			return nil, validationError("transcript_read_failed", fmt.Sprintf("Cannot switch harness: current segment history is unavailable (%s)", curReason))
		}
		if curReason == "unsupported_backend" && tier2GapWarning == "" {
			tier2GapWarning = fmt.Sprintf(
				"Previous segment ran on %s, which has no structured transcript; earlier structured segments were preserved, but turns inside %s could not be captured.",
				sess.Backend, sess.Backend,
			)
			warnings = append(warnings, tier2GapWarning)
		}
		outgoingEvents = curEvs
	} else if s.turnTranscripts != nil {
		evs, fullReason, tErr := s.turnTranscripts.SessionTranscript(ctx, sess.ID)
		if tErr != nil {
			releaseLaneOnError()
			return nil, validationError("transcript_read_failed", fmt.Sprintf("Cannot switch harness: failed to read session history (%v). Fix the read error and try again so history is not lost.", tErr))
		}
		if fullReason != "" && fullReason != "unsupported_backend" {
			releaseLaneOnError()
			return nil, validationError("transcript_read_failed", fmt.Sprintf("Cannot switch harness: session history is unavailable (%s)", fullReason))
		}
		fullEvents = evs
		outgoingEvents = evs
	} else if outgoingHasTranscript {
		releaseLaneOnError()
		return nil, validationError("transcript_read_failed", "Cannot switch harness: session history reader is unavailable")
	}

	linkedTask, _ := s.store.GetTaskForSession(ctx, sess.ID)
	footprint, _ := s.store.SessionWriteFootprint(ctx, sess.ID)

	// Build deterministic, secret-redacted handoff context.
	handoff := BuildSessionHandoff(HandoffBuildInput{
		Session:            sess,
		Project:            project,
		Task:               linkedTask,
		Segments:           priorSegments,
		Events:             fullEvents,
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
	outgoingSnapshotJSON := BuildSegmentSnapshotJSON(outgoingEvents)

	// Sync target backend configuration (materialize-only in workspace lanes).
	if laneSwitch {
		s.syncWorkspaceConfiguration(ctx, targetProject)
	} else {
		s.syncProjectConfiguration(ctx, targetProject)
	}

	// Build runtime environment for target backend.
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

	switchedBy := strings.TrimSpace(command.Authorization.Actor.ID)
	if switchedBy == "" {
		switchedBy = strings.TrimSpace(command.Authorization.Actor.Type)
	}
	if switchedBy == "" {
		switchedBy = "user"
	}

	expectedSegmentSeq := 0
	if len(priorSegments) > 0 {
		expectedSegmentSeq = priorSegments[len(priorSegments)-1].Seq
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
		Force:                command.Force,
		LifecycleLockHeld:    lifecycleLockHeld,
		ExpectedSegmentSeq:   &expectedSegmentSeq,
		OutgoingSnapshotJSON: outgoingSnapshotJSON,
		CodexRowIDWatermark:  watermark,
		EnvVars:              environment,
		DecryptFunc:          s.decrypt,
	})
	if err != nil {
		releaseLaneOnError()
		if errors.Is(err, runtime.ErrSwitchStoppedPrevious) {
			if s.creation.Workspaces != nil {
				_ = s.creation.Workspaces.ReleaseForSession(ctx, sess.ID)
			}
			return nil, fmt.Errorf("failed to switch harness: the previous runner had to be stopped first and the replacement failed to start; the session is now stopped (history preserved — you can reopen or retry switching): %w", err)
		}
		if errors.Is(err, runtime.ErrSessionBusy) {
			return nil, conflictError("session_busy", "The session currently has an active turn or pending approval; wait until it is idle, stop it, or pass force=true to interrupt and switch")
		}
		if errors.Is(err, runtime.ErrSessionChanged) || errors.Is(err, database.ErrSegmentChanged) {
			return nil, conflictError("session_changed", "The session state or active segment changed while switching harnesses; refresh and retry")
		}
		if errors.Is(err, runtime.ErrSessionSettingsUnresolved) {
			return nil, validationError("runtime_settings_unconfigured", err.Error())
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
	if prompt != "" && s.creation.InitialInput != nil {
		go func(sid, p string) {
			deliverCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			_ = s.creation.InitialInput.SubmitInitialSessionPrompt(deliverCtx, sid, p)
		}(mgrRes.Session.ID, prompt)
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

func targetHarnessName(backend string) string {
	if backend == "codex" {
		return "codex/app-server"
	}
	return backend
}
