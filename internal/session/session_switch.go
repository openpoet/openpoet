package session

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"openpoet/internal/database"
	"openpoet/internal/sessionmeta"
	"openpoet/internal/sessiontoken"
	"openpoet/internal/websocket"
)

// ErrSessionBusy is returned when SwitchSessionHarness is called while the
// active runner has an in-flight turn or pending approval and Force is false.
var ErrSessionBusy = errors.New("session is currently busy with an active turn")

// ErrSessionSwitching is returned when user or automation input arrives while
// a harness switch is actively staging and committing for the session.
var ErrSessionSwitching = errors.New("session is currently switching harnesses")

// ErrSessionChanged is returned when the session's active runner exited or was
// replaced while a replacement harness was staging.
var ErrSessionChanged = errors.New("session runner state changed during harness switch")

// ErrSwitchStoppedPrevious wraps an error from a live switch that
// had to stop the previous runner before booting the replacement, so callers
// know the session is now stopped (history preserved) rather than still live.
var ErrSwitchStoppedPrevious = errors.New("previous runner was stopped before replacement failed")

// ErrAgentDidNotExit is returned when the outgoing agent ignored both the stop
// and the kill. It may still write in its worktree, so the session stays its:
// registered, with its lane and files, until it does exit.
var ErrAgentDidNotExit = errors.New("the running agent did not exit")

// BusyReporter is implemented by structured runners (Codex, Antigravity ACP)
// that know accurately whether a turn or approval is currently active.
type BusyReporter interface {
	IsTurnActive() bool
}

// ProviderIDReporter is implemented by runners that receive a native thread or
// session ID from their backend during Start().
type ProviderIDReporter interface {
	ProviderSessionID() string
}

// TranscriptRetirer is implemented by runners that write transcript rows
// themselves. After RetireTranscript the runner writes no more of them: the
// rows would be read as part of the segment that replaced it.
type TranscriptRetirer interface {
	RetireTranscript()
	// ResumeTranscript undoes it when the runner was not replaced after all.
	ResumeTranscript()
}

// StagingRunner is implemented by runners that suppress DB/WS side effects
// during two-phase harness switching until CommitStaging() is called.
type StagingRunner interface {
	CommitStaging()
}

// SwitchHarnessManagerRequest carries all preflight-prepared inputs needed by
// Manager.SwitchSessionHarness to stage, commit, and swap a session's harness.
type SwitchHarnessManagerRequest struct {
	Session              *database.Session
	Project              *database.Project // shallow copy whose Path is already workDir (or project.Path)
	TargetBackend        string
	TargetModel          string
	TargetEffort         string
	SkipPermissions      *bool
	HandoffPrompt        string
	HandoffChars         int
	HandoffMessages      int
	HandoffTruncated     bool
	Reason               string
	SwitchedBy           string
	LifecycleLockHeld    bool // set true when caller already holds BeginSessionSwitch(sessionID)
	ExpectedSegmentSeq   *int // optional CAS guard on latest session_segments.seq
	OutgoingSnapshotJSON string
	CodexRowIDWatermark  int64
	// FenceCodexRows makes the commit fail when the outgoing agent recorded
	// transcript rows after CodexRowIDWatermark: they would be in neither the
	// handoff nor the frozen snapshot.
	FenceCodexRows bool
	EnvVars        map[string]string
	DecryptFunc    func(string, string) (string, error)
}

// SwitchHarnessManagerResult reports the committed transition.
type SwitchHarnessManagerResult struct {
	Session       *database.Session
	ClosedSegment *database.SessionSegment
	OpenedSegment *database.SessionSegment
}

// IsSessionBusy reports whether the session currently has an active turn or
// pending approval/question.
func (m *Manager) IsSessionBusy(sessionID string) bool {
	m.mu.RLock()
	rs, ok := m.sessions[sessionID]
	isTurnActiveFn := m.IsTurnActiveFunc
	m.mu.RUnlock()
	if !ok || rs == nil {
		return false
	}
	if reporter, ok := rs.runner.(BusyReporter); ok {
		return reporter.IsTurnActive()
	}
	if isTurnActiveFn != nil {
		return isTurnActiveFn(sessionID)
	}
	return false
}

func (m *Manager) sessionLifecycleLock(sessionID string) *sync.Mutex {
	m.switchLocksMu.Lock()
	defer m.switchLocksMu.Unlock()
	if m.switchLocks == nil {
		m.switchLocks = make(map[string]*sync.Mutex)
	}
	mu, ok := m.switchLocks[sessionID]
	if !ok {
		mu = &sync.Mutex{}
		m.switchLocks[sessionID] = mu
	}
	return mu
}

// IsSessionSwitching reports whether a harness switch holds the session.
func (m *Manager) IsSessionSwitching(sessionID string) bool {
	return m.isSessionSwitching(sessionID)
}

func switchingMessage(sessionID string, active bool) *websocket.Message {
	return &websocket.Message{
		Type: websocket.MsgTypeSessionSwitching,
		Data: map[string]interface{}{"session_id": sessionID, "active": active},
	}
}

func (m *Manager) broadcastSwitching(sessionID string, active bool) {
	if m.hub != nil {
		m.hub.BroadcastToChannel("session:"+sessionID, switchingMessage(sessionID, active))
	}
}

// SendSwitchingState tells a client that has just subscribed to the session
// about a switch already in progress.
func (m *Manager) SendSwitchingState(sessionID, clientID string) {
	if m.hub == nil || !m.isSessionSwitching(sessionID) {
		return
	}
	m.hub.SendToClient(clientID, switchingMessage(sessionID, true))
	if !m.isSessionSwitching(sessionID) {
		// It ended in between: the client may have got the end first.
		m.hub.SendToClient(clientID, switchingMessage(sessionID, false))
	}
}

func (m *Manager) isSessionSwitching(sessionID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.switchingSessions[sessionID]
}

// BeginSessionSwitch acquires the session's lifecycle lock (shared with
// StopSession and ReopenSession) and blocks incoming terminal/prompt writes
// until the returned release function is called.
func (m *Manager) BeginSessionSwitch(sessionID string) func() {
	lock := m.sessionLifecycleLock(sessionID)
	lock.Lock()
	m.mu.Lock()
	if m.switchingSessions == nil {
		m.switchingSessions = make(map[string]bool)
	}
	m.switchingSessions[sessionID] = true
	m.mu.Unlock()
	m.broadcastSwitching(sessionID, true)
	released := false
	return func() {
		if released {
			return
		}
		released = true
		m.mu.Lock()
		delete(m.switchingSessions, sessionID)
		m.mu.Unlock()
		// Before the unlock: a second switch waiting for it announces itself next.
		m.broadcastSwitching(sessionID, false)
		lock.Unlock()
	}
}

// TargetProjectForSwitch constructs a shallow project copy configured for
// targetBackend without leaking foreign BackendConfig from project.
func TargetProjectForSwitch(project *database.Project, targetBackend string) *database.Project {
	cp := *project
	origBackend := string(GetBackend(project.Backend).Type())
	normTarget := string(GetBackend(targetBackend).Type())
	cp.Backend = normTarget
	if normTarget != origBackend {
		if normTarget == string(BackendCodex) {
			cp.BackendConfig = `{"runtime":"app-server"}`
		} else {
			cp.BackendConfig = ""
		}
	} else if normTarget == string(BackendCodex) {
		// D2: switching to Codex always uses app-server runtime.
		cp.BackendConfig = forceCodexAppServerConfig(cp.BackendConfig)
	}
	return &cp
}

func forceCodexAppServerConfig(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return `{"runtime":"app-server"}`
	}
	cc := parseCodexConfig(trimmed)
	if cc.Runtime == "app-server" {
		return trimmed
	}
	return sessionmeta.ApplyRuntimeValues(`{"runtime":"app-server"}`, cc.Model, cc.ReasoningEffort)
}

// SwitchTargetSettings is the model and effort a switch target resolves to.
type SwitchTargetSettings = sessionmeta.RuntimeSettings

// ErrLaunchRefused wraps a refusal of the launch policy.
var ErrLaunchRefused = errors.New("launch refused by the project's policy")

// LaunchPolicyCheck decides whether an agent may be launched. It must not
// change anything.
type LaunchPolicyCheck func(ctx context.Context, launch SwitchTargetCheck) error

// SetLaunchPolicyCheck installs the policy a switch consults before it stops
// the outgoing agent.
func (m *Manager) SetLaunchPolicyCheck(check LaunchPolicyCheck) {
	m.launchPolicyCheck = check
}

// SwitchTargetCheck describes the agent a switch wants to launch. Project comes
// from TargetProjectForSwitch, with Path set to the session's directory.
type SwitchTargetCheck struct {
	Project     *database.Project
	Model       string
	Effort      string
	EnvVars     map[string]string
	DecryptFunc func(string, string) (string, error)
}

// CheckSwitchTarget validates the target harness, model and effort of a switch,
// and the launch policy, without touching the session. Every switch passes here
// before its outgoing agent is stopped, so a refusal leaves it running.
func (m *Manager) CheckSwitchTarget(ctx context.Context, check SwitchTargetCheck) (SwitchTargetSettings, error) {
	targetProject := check.Project
	targetType := GetBackend(targetProject.Backend).Type()
	switch targetType {
	case BackendOpenCode, BackendCopilot, BackendACP:
		return SwitchTargetSettings{}, fmt.Errorf("switching to %s is disabled in this version (supported targets: claude_code, antigravity, codex)", targetType)
	}
	if targetProject.Type == "remote" && targetProject.TargetsWindows() {
		if targetType == BackendAntigravity {
			return SwitchTargetSettings{}, errors.New("antigravity ACP does not support remote Windows hosts")
		}
		if targetType == BackendClaudeCode {
			return SwitchTargetSettings{}, errors.New("switching to claude_code on remote Windows hosts is not supported in this version")
		}
	}

	settings, err := m.resolveRuntimeSettings(ctx, string(targetType), targetProject.BackendConfig, check.Model, check.Effort)
	if err != nil {
		return SwitchTargetSettings{}, err
	}
	// The same policy the launch itself applies, asked while a refusal can still
	// leave the outgoing agent running. Only Claude Code has a runner that
	// supports protected sources; nil stands for the others.
	var probe Runner
	var remote *RemoteRunner
	if targetType == BackendClaudeCode {
		if targetProject.Type == "local" {
			probe = &LocalRunner{workDir: targetProject.Path, envVars: check.EnvVars}
		} else {
			remote = &RemoteRunner{project: targetProject, envVars: check.EnvVars, decryptFunc: check.DecryptFunc}
			probe = remote
		}
	}
	err = m.applyLaunchPolicy(ctx, targetProject, probe)
	if err == nil && remote != nil && remote.privateLaunch {
		err = remote.preflightSources()
	}
	if err != nil {
		return SwitchTargetSettings{}, fmt.Errorf("%w: %w", ErrLaunchRefused, err)
	}
	if m.launchPolicyCheck != nil {
		if err := m.launchPolicyCheck(ctx, check); err != nil {
			return SwitchTargetSettings{}, fmt.Errorf("%w: %w", ErrLaunchRefused, err)
		}
	}
	return settings, nil
}

// interruptStopWait bounds how long a switch waits for the outgoing agent to
// exit after the polite stop, and again after killing it.
var interruptStopWait = 10 * time.Second

// InterruptForSwitch stops the live runner of a session whose switch was
// forced in the middle of a turn, and returns once it can write nothing more.
// The caller holds the lifecycle lock (BeginSessionSwitch), reads the history
// only after this returns, and from then on owns a session without a runner:
// it either completes the switch or calls AbandonSwitch. After
// ErrAgentDidNotExit it does neither: the session still has its agent.
func (m *Manager) InterruptForSwitch(ctx context.Context, sessionID string) error {
	m.mu.RLock()
	rs := m.sessions[sessionID]
	m.mu.RUnlock()
	if rs == nil {
		return nil
	}
	return m.detachForSwitch(ctx, sessionID, rs)
}

// detachForSwitch stops the agent rs and takes it out of the session, but only
// once it has exited. An agent that does not exit stays registered, with its
// row, lane and files, and the error is ErrAgentDidNotExit; when it exits later
// its monitor ends the session as for any other stop. With
// ErrAgentExitUnconfirmed the session has ended and only its lane is held.
func (m *Manager) detachForSwitch(ctx context.Context, sessionID string, rs *runningSession) error {
	m.mu.Lock()
	rs.switching = true // its monitor leaves the session's end to the switch
	m.mu.Unlock()

	exited := stopWithin(sessionID, rs.runner, rs.cancel, interruptStopWait)

	m.mu.Lock()
	if !exited && m.sessions[sessionID] == rs {
		rs.switching = false
		rs.userStopped = true
		m.mu.Unlock()
		log.Printf("[Session] %s: the agent did not exit, harness switch refused", sessionID)
		return ErrAgentDidNotExit
	}
	// Exited; the monitor may have taken it out of the map already.
	if m.sessions[sessionID] == rs {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()
	cleanupAntigravityTempDir(rs.session, sessionID)
	if !exitConfirmed(rs.runner) {
		m.holdLaneOfLostAgent(sessionID)
		log.Printf("[Session] %s: %v", sessionID, m.AbandonSwitch(ctx, sessionID, ErrAgentExitUnconfirmed))
		return ErrAgentExitUnconfirmed
	}
	return nil
}

// detachOutgoing takes the session's agent out of it before the replacement
// takes over its worktree. Everything that can still refuse the switch is
// checked first, with the input already blocked. detached reports that the
// agent is gone, so that a later failure leaves the session without one.
func (m *Manager) detachOutgoing(ctx context.Context, req SwitchHarnessManagerRequest, rs *runningSession) (detached bool, err error) {
	sessionID := req.Session.ID
	m.mu.Lock()
	if m.sessions[sessionID] != rs {
		m.mu.Unlock()
		return false, ErrSessionChanged
	}
	if rs != nil {
		rs.switching = true
	}
	m.mu.Unlock()

	if rs != nil && m.IsSessionBusy(sessionID) {
		err = ErrSessionBusy
	} else {
		var expectedRowID *int64
		if req.FenceCodexRows {
			expectedRowID = &req.CodexRowIDWatermark
		}
		err = m.db.CheckHarnessSwitchFence(ctx, sessionID, req.ExpectedSegmentSeq, expectedRowID)
	}
	if rs == nil {
		return false, err
	}
	if err != nil {
		m.mu.Lock()
		rs.switching = false
		stillRuns := m.sessions[sessionID] == rs
		m.mu.Unlock()
		// Gone: it exited by itself meanwhile and its monitor left the end to us.
		if !stillRuns && !exitConfirmed(rs.runner) {
			m.holdLaneOfLostAgent(sessionID)
			return true, ErrAgentExitUnconfirmed
		}
		return !stillRuns, err
	}

	retirer, _ := rs.runner.(TranscriptRetirer)
	if retirer != nil {
		retirer.RetireTranscript()
	}
	if err := m.detachForSwitch(ctx, sessionID, rs); err != nil {
		if retirer != nil {
			retirer.ResumeTranscript()
		}
		return false, err
	}
	return true, nil
}

// AbandonSwitch ends a session whose runner was already stopped for a switch
// that then failed. The history stays and the session can be reopened. The
// returned error wraps ErrSwitchStoppedPrevious and the cause.
func (m *Manager) AbandonSwitch(ctx context.Context, sessionID string, cause error) error {
	claudeEffortLastScan.Delete(sessionID)
	if m.attention != nil {
		m.attention.Forget(sessionID)
	}
	m.forgetInteraction(sessionID)
	// The caller's context may be what failed; the row must not stay "running"
	// without a runner.
	endErr := m.db.EndSession(context.WithoutCancel(ctx), sessionID, "stopped")
	if endErr != nil {
		log.Printf("[Session] %s: end session after failed harness switch: %v", sessionID, endErr)
	}
	if m.OnSessionFlush != nil {
		m.OnSessionFlush(sessionID)
	}
	if m.hub != nil {
		m.hub.BroadcastSessionStatus(sessionID, "stopped")
	}
	if endErr != nil {
		return fmt.Errorf("%w: %w (and its row could not be updated: %v)", ErrSwitchStoppedPrevious, cause, endErr)
	}
	return fmt.Errorf("%w: %w", ErrSwitchStoppedPrevious, cause)
}

// SwitchSessionHarness performs a two-phase, fail-safe harness switch on an
// existing live or ended session, preserving session identity and history. It
// refuses a busy session: a forced switch calls InterruptForSwitch first, so
// the history it hands over includes the interrupted turn.
func (m *Manager) SwitchSessionHarness(ctx context.Context, req SwitchHarnessManagerRequest) (*SwitchHarnessManagerResult, error) {
	if req.Session == nil || req.Project == nil {
		return nil, errors.New("session and project are required")
	}
	sessionID := req.Session.ID
	if !req.LifecycleLockHeld {
		release := m.BeginSessionSwitch(sessionID)
		defer release()
	}

	m.mu.RLock()
	oldRS := m.sessions[sessionID]
	m.mu.RUnlock()
	if m.IsSessionBusy(sessionID) {
		return nil, ErrSessionBusy
	}
	if err := m.refuseWithOrphans(sessionID); err != nil {
		return nil, err
	}

	targetProject := TargetProjectForSwitch(req.Project, req.TargetBackend)
	targetBackend := GetBackend(targetProject.Backend)
	targetType := targetBackend.Type()

	// Validate the target and the launch policy BEFORE touching any live state.
	settings, err := m.CheckSwitchTarget(ctx, SwitchTargetCheck{
		Project: targetProject, Model: req.TargetModel, Effort: req.TargetEffort,
		EnvVars: req.EnvVars, DecryptFunc: req.DecryptFunc,
	})
	if err != nil {
		return nil, err
	}

	// Copy env vars so caller map is never mutated.
	envVars := make(map[string]string, len(req.EnvVars)+16)
	for k, v := range req.EnvVars {
		envVars[k] = v
	}
	delete(envVars, "OPENPOET_MODEL")
	delete(envVars, "OPENPOET_EFFORT")
	delete(envVars, "OPENPOET_APPEND_SYSTEM_PROMPT")
	delete(envVars, "OPENPOET_DANGEROUSLY_SKIP_PERMISSIONS")
	delete(envVars, "OPENPOET_WORKDIR")
	delete(envVars, "OPENPOET_WORKSPACE_ID")

	// Capture live runner state to enforce skip-permissions inheritance safely:
	// never inherit skip-permissions if the project disabled it or if the
	// session is already ended (ended sessions require explicit re-approval).
	skipPermissions := false
	if req.SkipPermissions != nil {
		skipPermissions = *req.SkipPermissions && targetProject.DangerouslySkipPermissions
	} else if oldRS != nil && req.Session.SkipPermissions && targetProject.DangerouslySkipPermissions {
		skipPermissions = true
	}

	// Mint new per-session credentials in memory only; hashes are committed
	// atomically with the switch so a failed start never invalidates the old runner.
	mcpToken, mcpHash, err := sessiontoken.NewMCPToken(sessionID)
	if err != nil {
		return nil, fmt.Errorf("mint MCP token: %w", err)
	}
	hookToken, hookHash, err := sessiontoken.NewHookToken()
	if err != nil {
		return nil, fmt.Errorf("mint hook token: %w", err)
	}

	freshProviderID := ""
	if targetType == BackendClaudeCode {
		// Always mint a brand-new UUID for Claude Code segments so round-trips
		// (A -> B -> A) never collide with an earlier segment's JSONL file.
		freshProviderID = uuid.New().String()
	}

	appliedBackendConfig := sessionmeta.ApplyRuntimeValues(targetProject.BackendConfig, settings.Model, settings.Effort)
	targetMeta := sessionmeta.FromProjectConfig(string(targetType), appliedBackendConfig)
	targetHarness := targetMeta.Harness
	if targetType == BackendCodex {
		targetHarness = "codex/app-server"
	}

	cfg := &SessionConfig{
		SessionID:                    sessionID,
		ProviderSessionID:            freshProviderID,
		ServerAddr:                   m.serverAddr,
		ExecPath:                     m.execPath,
		IsReopen:                     false,
		MCPToken:                     mcpToken,
		HookToken:                    hookToken,
		AppendSystemPrompt:           req.HandoffPrompt,
		PreferAppendSystemPromptFile: true,
		HandoffPending:               strings.TrimSpace(req.HandoffPrompt) != "",
		DangerouslySkipPermissions:   skipPermissions,
		BackendConfig:                appliedBackendConfig,
		TranscriptAfterRowID:         req.CodexRowIDWatermark,
		Staging:                      true,
		OnEffectiveSettings:          m.effectiveSettingsRecorder(sessionID),
	}

	mcpConfig, err := m.buildMCPConfigJSON(ctx, targetProject, sessionID, cfg.MCPToken)
	if err != nil {
		return nil, fmt.Errorf("build MCP configuration: %w", err)
	}
	cfg.MCPConfigJSON = mcpConfig

	for k, v := range targetBackend.BuildEnvVars(cfg) {
		envVars[k] = v
	}
	cliArgs := targetBackend.BuildCLIArgs(cfg)

	// Buffer output while staging so the live terminal is not polluted if Start fails.
	outputBuffer := NewOutputBuffer(1024 * 1024)
	var (
		stageMu      sync.Mutex
		stagingLive  bool
		stagedChunks [][]byte
	)
	dumperKind := "local"
	if targetProject.Type != "local" {
		dumperKind = "remote"
	}
	dumper := newPTYDumper(sessionID, dumperKind)
	outputHandler := func(data []byte) {
		stageMu.Lock()
		live := stagingLive
		if !live {
			cp := append([]byte(nil), data...)
			stagedChunks = append(stagedChunks, cp)
			stageMu.Unlock()
			return
		}
		stageMu.Unlock()
		dumper.write(data)
		outputBuffer.Write(data)
		m.hub.BroadcastSessionOutput(sessionID, data)
		m.checkForNotificationTriggers(sessionID, data)
	}

	// Even a staged process can write to the worktree. Only start preparing
	// the runner after the previous owner has verifiably exited.
	detached, err := m.detachOutgoing(ctx, req, oldRS)
	fail := func(cause error) error {
		if detached {
			return m.AbandonSwitch(ctx, sessionID, cause)
		}
		return cause
	}

	if err != nil {
		return nil, fail(err)
	}

	runner, err := m.createSwitchRunner(targetProject, targetBackend, envVars, outputHandler, cliArgs, cfg, req.DecryptFunc)
	if err != nil {
		return nil, fail(fmt.Errorf("failed to create target runner: %w", err))
	}
	sessionCtx, cancel := context.WithCancel(context.Background())
	discard := func(cause error) error {
		m.discardRunner(sessionID, runner, cancel, cause) // first: fail releases the lane
		return fail(cause)
	}
	if err := m.startManagedRunner(sessionCtx, targetProject, req.Session, runner, oldRS == nil); err != nil {
		return nil, discard(fmt.Errorf("failed to start %s runner: %w", targetType, err))
	}

	// For PTY runners (Claude/OpenCode/Copilot/ACP), probe briefly to catch
	// immediate crash on invalid CLI flag, missing auth, or bad binary before commit.
	_, isStructured := runner.(StagingRunner)
	if !isStructured {
		probeWait := m.switchEarlyHealthWait
		if probeWait == 0 {
			probeWait = 250 * time.Millisecond
		}
		if probeWait > 0 {
			select {
			case <-runner.Done():
				waitErr := runner.Wait()
				if waitErr == nil {
					waitErr = errors.New("runner exited immediately after start")
				}
				return nil, discard(fmt.Errorf("%s exited immediately during switch: %w", targetType, waitErr))
			case <-time.After(probeWait):
			}
		}
	}

	select {
	case <-runner.Done():
		return nil, discard(fmt.Errorf("%s exited before the switch committed", targetType))
	default:
	}

	// Resolve observed native provider ID (Codex threadId, Antigravity sessionId,
	// or minted Claude UUID).
	newProviderID := freshProviderID
	if reporter, ok := runner.(ProviderIDReporter); ok {
		if pid := strings.TrimSpace(reporter.ProviderSessionID()); pid != "" {
			newProviderID = pid
		}
	}

	// Compute updated session snapshot for CommitHarnessSwitch.
	updatedSess := *req.Session
	updatedSess.Backend = string(targetType)
	updatedSess.Harness = targetHarness
	updatedSess.ProviderSessionID = newProviderID
	updatedSess.SkipPermissions = skipPermissions
	updatedSess.Status = "running"
	updatedSess.EndTime = sql.NullTime{}
	updatedSess.ErrorReason = ""
	updatedSess.LastOutput = ""
	applyResolvedSettings(&updatedSess, targetType, settings)

	var pidVal sql.NullInt64
	if pid := runner.PID(); pid > 0 {
		pidVal = sql.NullInt64{Int64: int64(pid), Valid: true}
		updatedSess.PID = pidVal
	}

	var expectedRowID *int64
	if req.FenceCodexRows {
		expectedRowID = &req.CodexRowIDWatermark
	}
	now := time.Now()
	closedSeg, openedSeg, err := m.db.CommitHarnessSwitch(ctx, database.HarnessSwitchCommitParams{
		SessionID:          sessionID,
		ExpectedSegmentSeq: req.ExpectedSegmentSeq,
		ExpectedCodexRowID: expectedRowID,
		SwitchedAt:         now,
		ClosingSegment: database.SessionSegment{
			Backend:                req.Session.Backend,
			Harness:                req.Session.Harness,
			ProviderSessionID:      req.Session.ProviderSessionID,
			Model:                  req.Session.Model,
			RequestedModel:         req.Session.RequestedModel,
			Effort:                 req.Session.Effort,
			EffectiveEffort:        req.Session.EffectiveEffort,
			StartedAt:              req.Session.StartTime,
			CodexRowIDEnd:          req.CodexRowIDWatermark,
			TranscriptSnapshotJSON: req.OutgoingSnapshotJSON,
		},
		OpeningSegment: database.SessionSegment{
			Backend:           string(targetType),
			Harness:           targetHarness,
			ProviderSessionID: newProviderID,
			Model:             updatedSess.Model,
			RequestedModel:    updatedSess.RequestedModel,
			Effort:            updatedSess.Effort,
			EffectiveEffort:   updatedSess.EffectiveEffort,
			StartedAt:         now,
			SwitchReason:      strings.TrimSpace(req.Reason),
			SwitchedBy:        strings.TrimSpace(req.SwitchedBy),
			HandoffChars:      req.HandoffChars,
			HandoffMessages:   req.HandoffMessages,
			HandoffTruncated:  req.HandoffTruncated,
			HandoffPrompt:     req.HandoffPrompt,
			HandoffStatus:     handoffStatusForPrompt(req.HandoffPrompt),
			CodexRowIDStart:   req.CodexRowIDWatermark,
		},
		SessionUpdate: database.SessionHarnessSwitchUpdate{
			Backend:           string(targetType),
			Harness:           targetHarness,
			ProviderSessionID: newProviderID,
			Model:             updatedSess.Model,
			RequestedModel:    updatedSess.RequestedModel,
			Effort:            updatedSess.Effort,
			EffectiveEffort:   updatedSess.EffectiveEffort,
			ModelSource:       updatedSess.ModelSource,
			EffortSource:      updatedSess.EffortSource,
			SkipPermissions:   skipPermissions,
			Status:            "running",
			PID:               pidVal,
			McpTokenHash:      mcpHash,
			HookTokenHash:     hookHash,
		},
	})
	if err != nil {
		return nil, discard(fmt.Errorf("commit harness switch: %w", err))
	}
	m.confirmLaneAfterStart(sessionID, runner)

	// Atomically swap runningSession pointer in Manager and preserve active
	// terminal geometry (Item 11: avoid resetting a wide terminal back to 80x24).
	newRS := &runningSession{
		session:       &updatedSess,
		runner:        runner,
		cancel:        cancel,
		output:        make(chan []byte, 100),
		outputBuffer:  outputBuffer,
		monitoredDone: make(chan struct{}),
		remote:        targetProject.Type != "local",
		startedFresh:  true,
	}

	var targetRows, targetCols uint16 = 24, 80
	if targetProject.Type != "local" {
		targetRows, targetCols = 48, 164
	}
	hasKnownSize := false

	m.forgetInteraction(sessionID)

	m.mu.Lock()
	if len(m.clientSizes[sessionID]) > 0 {
		targetRows, targetCols = m.computeMinSize(sessionID)
		hasKnownSize = targetRows > 0 && targetCols > 0
	} else if sz, ok := m.ptySizes[sessionID]; ok && sz.Rows > 0 && sz.Cols > 0 {
		targetRows, targetCols = sz.Rows, sz.Cols
		hasKnownSize = true
	}
	if hasKnownSize {
		m.ptySizes[sessionID] = TermSize{Rows: targetRows, Cols: targetCols}
	}
	m.sessions[sessionID] = newRS
	m.mu.Unlock()

	m.resetScreen(sessionID, int(targetRows), int(targetCols))
	if hasKnownSize {
		if resizeErr := runner.Resize(targetRows, targetCols); resizeErr != nil {
			log.Printf("[Session] %s: resize replacement runner to %dx%d: %v", sessionID, targetCols, targetRows, resizeErr)
		}
	}

	if m.attention != nil {
		m.attention.Forget(sessionID)
	}
	claudeEffortLastScan.Delete(sessionID)
	// Item 12: run switch-specific cleanup for the outgoing runner (OTEL flush,
	// hook turn/mode/alwaysAllow reset, conflict radar claims, stale alerts)
	// WITHOUT releasing the workspace lease still owned by the new runner.
	if m.OnSessionHarnessSwitchCleanup != nil {
		m.OnSessionHarnessSwitchCleanup(sessionID)
	}

	// Transition runner out of staging and flush buffered startup output.
	stageMu.Lock()
	stagingLive = true
	pending := stagedChunks
	stagedChunks = nil
	stageMu.Unlock()
	for _, chunk := range pending {
		dumper.write(chunk)
		outputBuffer.Write(chunk)
		m.hub.BroadcastSessionOutput(sessionID, chunk)
	}
	if sr, ok := runner.(StagingRunner); ok {
		sr.CommitStaging()
	}

	// Monitor the replacement runner.
	go m.monitorStarted(sessionID)
	go m.monitorSession(sessionID, newRS)

	// Broadcast live harness switch notification to open UI tabs.
	if m.hub != nil {
		m.hub.BroadcastToChannel("session:"+sessionID, &websocket.Message{
			Type: websocket.MsgTypeSessionHarnessSwitched,
			Data: map[string]interface{}{
				"session_id": sessionID,
				"from": map[string]interface{}{
					"seq":     closedSeg.Seq,
					"backend": closedSeg.Backend,
					"harness": closedSeg.Harness,
					"model":   closedSeg.Model,
					"effort":  closedSeg.Effort,
				},
				"to": map[string]interface{}{
					"seq":                 openedSeg.Seq,
					"backend":             openedSeg.Backend,
					"harness":             openedSeg.Harness,
					"model":               openedSeg.Model,
					"requested_model":     openedSeg.RequestedModel,
					"effort":              openedSeg.Effort,
					"provider_session_id": openedSeg.ProviderSessionID,
				},
				"handoff": map[string]interface{}{
					"chars":     openedSeg.HandoffChars,
					"messages":  openedSeg.HandoffMessages,
					"truncated": openedSeg.HandoffTruncated,
				},
				"reason":      openedSeg.SwitchReason,
				"switched_by": openedSeg.SwitchedBy,
				"switched_at": now,
			},
		})
		m.hub.BroadcastSessionStatus(sessionID, "running")
		m.hub.BroadcastStateUpdate("sessions", map[string]interface{}{
			"action":     "harness_switched",
			"session_id": sessionID,
			"backend":    updatedSess.Backend,
			"harness":    updatedSess.Harness,
			"model":      updatedSess.Model,
		})
	}

	return &SwitchHarnessManagerResult{
		Session:       &updatedSess,
		ClosedSegment: closedSeg,
		OpenedSegment: openedSeg,
	}, nil
}

// SwitchRunnerFactoryFunc overrides runner creation during SwitchSessionHarness
// for deterministic testing without spawning real agent CLIs.
type SwitchRunnerFactoryFunc func(
	project *database.Project,
	backend BackendStrategy,
	envVars map[string]string,
	outputHandler func([]byte),
	cliArgs []string,
	cfg *SessionConfig,
	decryptFunc func(string, string) (string, error),
) (Runner, error)

// SetSwitchRunnerFactory injects a custom runner factory and early-health wait
// for testing SwitchSessionHarness with a real Manager and simulated runners.
func (m *Manager) SetSwitchRunnerFactory(factory SwitchRunnerFactoryFunc, earlyHealthWait time.Duration) {
	m.switchRunnerFactory = factory
	m.switchEarlyHealthWait = earlyHealthWait
}

// RegisterRunningRunnerForTest registers an existing live runner in Manager
// for cross-package tests exercising real Manager locking and switch flows.
func (m *Manager) RegisterRunningRunnerForTest(sess *database.Session, runner Runner) {
	_, cancel := context.WithCancel(context.Background())
	rs := &runningSession{
		session:       sess,
		runner:        runner,
		cancel:        cancel,
		outputBuffer:  NewOutputBuffer(4096),
		monitoredDone: make(chan struct{}),
	}
	m.mu.Lock()
	m.sessions[sess.ID] = rs
	m.mu.Unlock()
	go m.monitorSession(sess.ID, rs)
}

// SetSwitchStopWaitForTest shortens the wait for an outgoing agent that does
// not exit; the returned function restores it.
func SetSwitchStopWaitForTest(wait time.Duration) func() {
	previous := interruptStopWait
	interruptStopWait = wait
	return func() { interruptStopWait = previous }
}

func handoffStatusForPrompt(prompt string) string {
	if strings.TrimSpace(prompt) == "" {
		return ""
	}
	return "pending"
}

func (m *Manager) createSwitchRunner(
	project *database.Project,
	backend BackendStrategy,
	envVars map[string]string,
	outputHandler func([]byte),
	cliArgs []string,
	cfg *SessionConfig,
	decryptFunc func(string, string) (string, error),
) (Runner, error) {
	if m.switchRunnerFactory != nil {
		return m.switchRunnerFactory(project, backend, envVars, outputHandler, cliArgs, cfg, decryptFunc)
	}
	if project.Type == "local" {
		prepareAntigravityTempDir(backend, cfg.SessionID, envVars)
		if useCodexAppServer(project.Backend, project.BackendConfig) {
			return NewCodexRunner(project.Path, envVars, outputHandler, cfg, m.db, m.hub)
		}
		if useAntigravityACP(project.Backend, project.BackendConfig) {
			return NewAntigravityACPRunner(project.Path, envVars, outputHandler, cliArgs, cfg, m.db, m.hub)
		}
		return NewLocalRunner(project.Path, envVars, outputHandler, cliArgs, backend)
	}
	if backend.Type() == BackendCodex && useCodexAppServer(project.Backend, project.BackendConfig) {
		return NewRemoteCodexRunner(project, envVars, outputHandler, cfg, m.db, m.hub, decryptFunc)
	}
	if useAntigravityACP(project.Backend, project.BackendConfig) {
		return NewRemoteAntigravityACPRunner(project, envVars, outputHandler, cliArgs, cfg, m.db, m.hub, decryptFunc)
	}
	if remoteRunnerFactory == nil {
		return nil, errors.New("remote runner factory not set")
	}
	return remoteRunnerFactory(project, envVars, outputHandler, decryptFunc, cliArgs)
}

var agyInlineSlashPattern = regexp.MustCompile(`(^|[\s("'\x60\[])/([A-Za-z][A-Za-z0-9_-]*(?:/[A-Za-z][A-Za-z0-9_-]*)?)($|[\s.,;:!?)}\]"'\x60])`)

var agyKnownSlashCommands = map[string]bool{
	"agent": true, "agents": true, "approve": true, "archive": true, "artifact": true,
	"boost": true, "browser": true, "btw": true,
	"cancel": true, "clear": true, "commit": true, "compact": true, "config": true,
	"context": true, "copy": true, "cost": true,
	"deploy": true, "diff": true, "doctor": true,
	"effort": true, "exit": true,
	"fast": true, "feedback": true, "fork": true,
	"gcloud-reauth": true, "goal": true, "grill-me": true,
	"help": true, "hooks": true, "html-artifact": true,
	"ide": true, "init": true,
	"learn": true, "login": true, "logout": true,
	"mcp": true, "memory": true, "mode": true, "model": true,
	"new":         true,
	"permissions": true, "plan": true, "plugins": true, "push": true,
	"quit":   true,
	"rename": true, "resume": true, "review": true,
	"schedule": true, "skills": true, "status": true, "stop": true, "swarm": true,
	"teamwork": true, "testing": true, "theme": true, "title": true,
	"usage": true, "vim": true,
}

var agyKnownSlashNamespaces = map[string]bool{
	"git":      true,
	"mcp":      true,
	"openpoet": true,
}

func isKnownAgySlashCommandToken(token string) bool {
	lower := strings.ToLower(token)
	if agyKnownSlashCommands[lower] {
		return true
	}
	if ns, sub, ok := strings.Cut(lower, "/"); ok && sub != "" {
		return agyKnownSlashNamespaces[ns]
	}
	return false
}

// neutralizeAgySlashCommands inserts a Unicode word joiner after '/' ONLY on
// known slash commands embedded in inline preamble text so agy does not
// execute quoted commands from prior turns while keeping UNIX paths intact.
func neutralizeAgySlashCommands(text string) string {
	out := text
	for range 2 {
		out = agyInlineSlashPattern.ReplaceAllStringFunc(out, func(match string) string {
			sub := agyInlineSlashPattern.FindStringSubmatch(match)
			if len(sub) != 4 || !isKnownAgySlashCommandToken(sub[2]) {
				return match
			}
			return sub[1] + "/\u2060" + sub[2] + sub[3]
		})
	}
	return out
}

// isBareAgySlashCommand reports whether text is a standalone slash command
// (e.g. /status, /compact, /help, /model) that should not consume a pending
// handoff preamble before a real user prompt arrives.
func isBareAgySlashCommand(text string) bool {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") || strings.ContainsAny(trimmed, "\r\n") {
		return false
	}
	fields := strings.Fields(trimmed)
	if len(fields) != 1 {
		return false
	}
	cmd := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	switch cmd {
	case "status", "compact", "help", "model", "clear", "logout", "cost", "usage", "context":
		return true
	}
	return false
}
