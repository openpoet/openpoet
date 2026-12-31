package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"openpoet/internal/database"
	"openpoet/internal/mcp"
	"openpoet/internal/secretvalue"
	"openpoet/internal/sessionmeta"
	"openpoet/internal/sessiontoken"
	"openpoet/internal/websocket"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

var ErrSessionNotRunning = errors.New("session not running")

// ErrSessionAlreadyRunning is returned when a reopen finds a live runner. The
// session is fine: callers must not undo anything it holds (row, credentials,
// workspace lease).
var ErrSessionAlreadyRunning = errors.New("session is already running")

var (
	ErrInvalidSessionSetting     = errors.New("invalid session setting")
	ErrSessionSettingUnsupported = errors.New("session setting unsupported")
)

type Runner interface {
	Start(ctx context.Context) error
	Stop() error
	Write(data []byte) (int, error)
	Resize(rows, cols uint16) error
	Wait() error
	PID() int
	Done() <-chan struct{} // closed when the process exits
}

// antigravitySettingsRunner is a runner that changes model and effort over
// a protocol (the Antigravity ACP runner) instead of typed slash commands.
type antigravitySettingsRunner interface {
	SetModel(ctx context.Context, model string) error
	SetEffort(ctx context.Context, effort string) error
}

type CodexCommandHandler interface {
	HandleCodexCommand(ctx context.Context, data json.RawMessage) (interface{}, error)
}

type CodexProviderSessionIDDiscoverer interface {
	DiscoverCodexProviderSessionID(workDir string, since time.Time) (string, error)
}

type OpenCodeProviderSessionIDDiscoverer interface {
	DiscoverOpenCodeProviderSessionID(workDir string, since time.Time) (string, error)
}

type TermSize struct {
	Rows uint16
	Cols uint16
}

type Manager struct {
	db            *database.DB
	hub           *websocket.Hub
	serverAddr    string // OpenPoet server address (e.g. "localhost:8080")
	execPath      string // Resolved path to this binary (for MCP subprocess)
	secretDecrypt secretvalue.DecryptFunc

	mu                sync.RWMutex
	settingsMu        sync.Mutex
	switchLocksMu     sync.Mutex
	switchLocks       map[string]*sync.Mutex
	switchingSessions map[string]bool
	orphans           map[string]*orphanedAgents // agents given up on that still run
	sessions          map[string]*runningSession
	clientSizes       map[string]map[string]TermSize // sessionID -> clientID -> size
	ptySizes          map[string]TermSize            // sessionID -> last size applied to PTY
	shuttingDown      bool                           // true during graceful shutdown for restart

	// IsTurnActiveFunc optionally reports whether a session (e.g. Claude Code
	// tracked via TurnTracker) currently has a turn in progress.
	IsTurnActiveFunc func(sessionID string) bool

	// launchPolicyCheck is consulted before a switch stops the outgoing agent.
	launchPolicyCheck LaunchPolicyCheck
	// switchRunnerFactory overrides runner creation in SwitchSessionHarness for
	// deterministic tests without spawning real CLIs. Nil uses production runners.
	switchRunnerFactory func(project *database.Project, backend BackendStrategy, envVars map[string]string, outputHandler func([]byte), cliArgs []string, cfg *SessionConfig, decryptFunc func(string, string) (string, error)) (Runner, error)
	// reopenRunnerFactory overrides runner creation in ReopenSession for
	// deterministic tests without spawning real CLIs. Nil uses production runners.
	reopenRunnerFactory func(project *database.Project, backend BackendStrategy, envVars map[string]string, outputHandler func([]byte), cliArgs []string, cfg *SessionConfig, decryptFunc func(string, string) (string, error)) (Runner, error)
	// switchEarlyHealthWait bounds the post-Start health probe for PTY runners
	// during harness switching (0 uses the default 250ms; negative disables).
	switchEarlyHealthWait time.Duration

	// Callbacks for AI session evaluation
	OnSessionStart                func(sessionID string)
	OnSessionEnd                  func(sessionID string, output []byte)
	OnUserPromptSubmitted         func(sessionID string)
	OnSessionFlush                func(sessionID string) // Always called on session end (even user-stopped) for OTEL flush
	OnSessionHarnessSwitchCleanup func(sessionID string) // Called on harness switch commit to flush OTEL/hooks/claims without releasing workspace lease
	// OnRemoteSessionDropped (Phase 7.4): called when a REMOTE session's runner
	// exits with an error that was not a user stop — usually a transport (SSH)
	// drop, not a real process exit. Returning true means the handler took over
	// (it will re-open the session); the manager then preserves the row as
	// "running" instead of marking a terminal error.
	OnRemoteSessionDropped func(sessionID string) bool
	// OnProviderSessionIDChange is called when a native backend switches to a
	// different transcript/thread, for example after Claude Code's /resume.
	OnProviderSessionIDChange func(sessionID, providerSessionID string)

	// OnSessionAttention surfaces PTY sentinel detections (a session waiting on
	// a real question) without this package knowing who consumes them.
	OnSessionAttention func(sessionID, kind, excerpt string)
	attention          *AttentionSentinel

	// interaction tracks each session's emulated screen (for interactive
	// question detection) and initial-prompt startup state.
	interaction interactionRegistry
}

// OutputBuffer is a ring buffer for storing recent terminal output
type OutputBuffer struct {
	mu       sync.Mutex
	buffer   []byte
	maxSize  int
	writePos int
	wrapped  bool
}

func NewOutputBuffer(maxSize int) *OutputBuffer {
	return &OutputBuffer{
		buffer:  make([]byte, maxSize),
		maxSize: maxSize,
	}
}

func (b *OutputBuffer) Write(data []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()

	for _, byte := range data {
		b.buffer[b.writePos] = byte
		b.writePos++
		if b.writePos >= b.maxSize {
			b.writePos = 0
			b.wrapped = true
		}
	}
}

func (b *OutputBuffer) GetAll() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()

	if !b.wrapped {
		// Not wrapped yet, return from start to writePos
		result := make([]byte, b.writePos)
		copy(result, b.buffer[:b.writePos])
		return result
	}

	// Wrapped - return from writePos to end, then start to writePos
	result := make([]byte, b.maxSize)
	copy(result, b.buffer[b.writePos:])
	copy(result[b.maxSize-b.writePos:], b.buffer[:b.writePos])
	return result
}

type runningSession struct {
	session       *database.Session
	runner        Runner
	cancel        context.CancelFunc
	output        chan []byte
	outputBuffer  *OutputBuffer
	monitoredDone chan struct{} // closed when monitorSession finishes teardown
	userStopped   bool          // set when user explicitly stops the session
	switching     bool          // set when replaced by a newer harness runner during SwitchSessionHarness
	remote        bool          // remote (SSH) runner — transport drops get a reconnect shot
	startedFresh  bool          // the agent began a new conversation (created or switched, not reopened)
	// inputMu serializes writes into this session's PTY so concurrent writers
	// (WS client, hook automation, platform send_input) never interleave bytes
	// mid-line. Only the input path takes it; runner internals are untouched.
	inputMu sync.Mutex
	// staleLine (under inputMu): characters of a line that was cut before its
	// Enter. The next write clears them from the agent's prompt first.
	staleLine int
}

func NewManager(db *database.DB, hub *websocket.Hub, serverAddr string) *Manager {
	// Normalize 0.0.0.0 to localhost for client connections (OTLP, hooks)
	// 0.0.0.0 is valid for server bind but not for client connections
	clientAddr := serverAddr
	if strings.HasPrefix(clientAddr, "0.0.0.0:") {
		clientAddr = "localhost:" + strings.TrimPrefix(clientAddr, "0.0.0.0:")
	}

	// Resolve executable path once at startup while the binary is guaranteed to exist.
	// os.Executable() may return a stale path if the binary was started from a temp
	// directory that is later cleaned up (e.g. during deployment).
	execPath, err := os.Executable()
	if err == nil {
		if resolved, err := filepath.EvalSymlinks(execPath); err == nil {
			execPath = resolved
		}
	}
	if execPath != "" {
		log.Printf("[Session] Resolved executable path: %s", execPath)
	}

	return &Manager{
		db:                db,
		hub:               hub,
		serverAddr:        clientAddr,
		execPath:          execPath,
		switchLocks:       make(map[string]*sync.Mutex),
		switchingSessions: make(map[string]bool),
		sessions:          make(map[string]*runningSession),
		clientSizes:       make(map[string]map[string]TermSize),
		ptySizes:          make(map[string]TermSize),
		attention:         NewAttentionSentinel(),
	}
}

// SetSecretDecryptor injects the process-owned decryptor used only while
// materializing runtime MCP configuration. Plaintext is never retained.
func (m *Manager) SetSecretDecryptor(decrypt func(string, string) (string, error)) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.secretDecrypt = secretvalue.DecryptFunc(decrypt)
	m.mu.Unlock()
}

func (m *Manager) StartSession(ctx context.Context, project *database.Project, envVars map[string]string) (*database.Session, error) {
	backend := GetBackend(project.Backend)
	sessionID := uuid.New().String()
	meta := sessionmeta.FromProjectConfig(project.Backend, project.BackendConfig)
	requestModel, requestEffort := takeRuntimeRequest(envVars)
	settings, err := m.resolveRuntimeSettings(ctx, project.Backend, project.BackendConfig, requestModel, requestEffort)
	if err != nil {
		return nil, err
	}
	session := &database.Session{
		ID:        sessionID,
		ProjectID: project.ID,
		Status:    "starting",
		StartTime: time.Now(),
		Backend:   project.Backend,
		Harness:   meta.Harness,
	}
	applyResolvedSettings(session, backend.Type(), settings)

	if err := m.db.CreateSession(ctx, session); err != nil {
		return nil, fmt.Errorf("failed to create session: %w", err)
	}

	// Create output buffer (1MB max)
	outputBuffer := NewOutputBuffer(1024 * 1024)

	if envVars == nil {
		envVars = make(map[string]string)
	}

	// Build backend-agnostic session config. The backend config carries the
	// resolved model and effort, so every CLI gets them explicitly.
	cfg := &SessionConfig{
		SessionID:           sessionID,
		ServerAddr:          m.serverAddr,
		ExecPath:            m.execPath,
		BackendConfig:       sessionmeta.ApplyRuntimeValues(project.BackendConfig, settings.Model, settings.Effort),
		OnEffectiveSettings: m.effectiveSettingsRecorder(sessionID),
	}

	// Extract special env vars set by API handler before passing to backend
	if prompt, ok := envVars["OPENPOET_APPEND_SYSTEM_PROMPT"]; ok && prompt != "" {
		cfg.AppendSystemPrompt = prompt
		delete(envVars, "OPENPOET_APPEND_SYSTEM_PROMPT")
	}
	if v, ok := envVars["OPENPOET_DANGEROUSLY_SKIP_PERMISSIONS"]; ok && v == "true" {
		cfg.DangerouslySkipPermissions = true
		m.db.UpdateSessionSkipPermissions(ctx, sessionID, true)
		delete(envVars, "OPENPOET_DANGEROUSLY_SKIP_PERMISSIONS")
	}
	// Workspace lane markers: the runner cwd already comes from the (copied)
	// project.Path; persisting work_dir/workspace_id is what lets reopen and
	// auto-restore land back in the same lane after a restart (V36 precedent).
	if workDir, ok := envVars["OPENPOET_WORKDIR"]; ok && workDir != "" {
		if err := m.db.UpdateSessionWorkspace(ctx, sessionID, envVars["OPENPOET_WORKSPACE_ID"], workDir); err != nil {
			log.Printf("[Session] failed to persist workspace for %s: %v", sessionID, err)
		}
		delete(envVars, "OPENPOET_WORKDIR")
		delete(envVars, "OPENPOET_WORKSPACE_ID")
	}

	// Mint per-session credentials (opst1_ bearer + opht1_ hook token) and
	// persist their digests before wiring them into the MCP config and env.
	m.mintSessionCredentials(ctx, sessionID, cfg)

	// Build MCP config
	mcpConfig, configErr := m.buildMCPConfigJSON(ctx, project, sessionID, cfg.MCPToken)
	if configErr != nil {
		return nil, m.failSession(ctx, sessionID, fmt.Errorf("build MCP configuration: %w", configErr))
	}
	cfg.MCPConfigJSON = mcpConfig

	// Let the backend build its CLI args and env vars
	for k, v := range backend.BuildEnvVars(cfg) {
		envVars[k] = v
	}
	cliArgs := backend.BuildCLIArgs(cfg)

	// Create runner based on project type
	var runner Runner
	var runnerErr error

	if project.Type == "local" {
		m.resetScreen(sessionID, 24, 80)
		dumper := newPTYDumper(sessionID, "local")
		outputHandler := func(data []byte) {
			dumper.write(data)
			outputBuffer.Write(data)
			m.hub.BroadcastSessionOutput(sessionID, data)
			m.checkForNotificationTriggers(sessionID, data)
		}
		prepareAntigravityTempDir(backend, sessionID, envVars)
		if useCodexAppServer(project.Backend, project.BackendConfig) {
			runner, runnerErr = NewCodexRunner(project.Path, envVars, outputHandler, cfg, m.db, m.hub)
		} else if useAntigravityACP(project.Backend, project.BackendConfig) {
			runner, runnerErr = NewAntigravityACPRunner(project.Path, envVars, outputHandler, cliArgs, cfg, m.db, m.hub)
		} else {
			runner, runnerErr = NewLocalRunner(project.Path, envVars, outputHandler, cliArgs, backend)
		}
	} else {
		return nil, fmt.Errorf("remote sessions not yet implemented")
	}

	if runnerErr != nil {
		return nil, m.failSession(ctx, sessionID, fmt.Errorf("failed to create runner: %w", runnerErr))
	}

	// Start the session
	sessionCtx, cancel := context.WithCancel(context.Background())
	rs := &runningSession{
		session:       session,
		runner:        runner,
		cancel:        cancel,
		output:        make(chan []byte, 100),
		outputBuffer:  outputBuffer,
		monitoredDone: make(chan struct{}),
		startedFresh:  true,
	}

	m.mu.Lock()
	m.sessions[sessionID] = rs
	m.mu.Unlock()

	if err := m.startWithLaunchPolicy(sessionCtx, project, runner); err != nil {
		m.mu.Lock()
		delete(m.sessions, sessionID)
		m.mu.Unlock()
		m.discardRunner(sessionID, runner, cancel, err)
		return nil, m.failSession(ctx, sessionID, fmt.Errorf("failed to start runner: %w", err))
	}
	if project.Type == "local" && backend.Type() == BackendCodex && !useCodexAppServer(project.Backend, project.BackendConfig) {
		go m.captureCodexProviderSessionID(sessionCtx, sessionID, project.Path, envVars, session.StartTime)
	}
	if project.Type == "local" && backend.Type() == BackendOpenCode {
		go m.captureOpenCodeProviderSessionID(sessionCtx, sessionID, project.Path, envVars, session.StartTime)
	}

	// Update session status and PID
	session.Status = "running"
	m.db.UpdateSessionStatus(ctx, sessionID, "running")
	if pid := runner.PID(); pid > 0 {
		m.db.UpdateSessionPID(ctx, sessionID, pid)
	}

	m.hub.BroadcastSessionStatus(sessionID, "running")
	go m.monitorStarted(sessionID)

	// Monitor session completion
	go m.monitorSession(sessionID, rs)

	// Trigger AI evaluation for session start
	if m.OnSessionStart != nil {
		go m.OnSessionStart(sessionID)
	}

	return session, nil
}

func (m *Manager) ReopenSession(ctx context.Context, session *database.Session, project *database.Project, envVars map[string]string, decryptFunc func(string, string) (string, error)) error {
	lock := m.sessionLifecycleLock(session.ID)
	lock.Lock()
	defer lock.Unlock()
	if err := m.checkReopenLocked(ctx, session); err != nil {
		return err
	}
	releaseLane, err := m.claimLaneLocked(ctx, session)
	if err != nil {
		return err
	}
	if err := m.reopenSessionLocked(ctx, session, project, envVars, decryptFunc); err != nil {
		releaseLane()
		return err
	}
	return nil
}

// RestoreSession reopens a session whose row still says it is live although
// its runner is gone (service restart, dropped remote connection). Ending the
// stale row and reopening it happen under one lifecycle lock, so a session
// switched or reopened in the meantime is never ended by mistake.
func (m *Manager) RestoreSession(ctx context.Context, session *database.Session, project *database.Project, envVars map[string]string, decryptFunc func(string, string) (string, error)) error {
	lock := m.sessionLifecycleLock(session.ID)
	lock.Lock()
	defer lock.Unlock()
	if err := m.checkReopenLocked(ctx, session); err != nil {
		return err
	}
	releaseLane, err := m.claimLaneLocked(ctx, session)
	if err != nil {
		return err
	}
	if err := m.db.EndSession(ctx, session.ID, "stopped"); err != nil {
		return fmt.Errorf("end stale session row: %w", err)
	}
	if err := m.reopenSessionLocked(ctx, session, project, envVars, decryptFunc); err != nil {
		releaseLane()
		return err
	}
	return nil
}

// EndSessionIfNotRunning ends the row of a session without a live runner, frees
// its lane, and reports whether it did. A session that is running, or being
// switched, is left alone.
func (m *Manager) EndSessionIfNotRunning(ctx context.Context, sessionID, status string) (bool, error) {
	lock := m.sessionLifecycleLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	if m.IsSessionRunning(sessionID) {
		return false, nil
	}
	if err := m.db.EndSession(ctx, sessionID, status); err != nil {
		return false, err
	}
	if err := m.db.ReleaseWorkspaceLeaseBySession(ctx, sessionID); err != nil {
		log.Printf("[Session] %s: release lane of ended session: %v", sessionID, err)
	}
	return true, nil
}

// ReleaseLaneIfEnded frees the lane of a session that has ended, for a caller
// that took it to bring the session back and could not. The lane of a session
// that somebody else brought up in the meantime stays with it.
func (m *Manager) ReleaseLaneIfEnded(ctx context.Context, sessionID string) error {
	lock := m.sessionLifecycleLock(sessionID)
	lock.Lock()
	defer lock.Unlock()
	return m.releaseLaneIfEndedLocked(ctx, sessionID)
}

func (m *Manager) releaseLaneIfEndedLocked(ctx context.Context, sessionID string) error {
	if m.IsSessionRunning(sessionID) {
		return nil
	}
	row, err := m.db.GetSession(ctx, sessionID)
	if err != nil {
		return err
	}
	if row.Status == "running" || row.Status == "starting" {
		return nil
	}
	return m.db.ReleaseWorkspaceLeaseBySession(ctx, sessionID)
}

// checkReopenLocked refuses a reopen before anything is written: the session
// may have been reopened or switched to another harness since the caller read
// its row, and resuming the old agent would drop what happened after that.
func (m *Manager) checkReopenLocked(ctx context.Context, session *database.Session) error {
	if m.IsSessionRunning(session.ID) {
		return fmt.Errorf("%w: %s", ErrSessionAlreadyRunning, session.ID)
	}
	if err := m.refuseWithOrphans(session.ID); err != nil {
		return err
	}
	current, err := m.db.GetSession(ctx, session.ID)
	if err != nil {
		return fmt.Errorf("read session before reopening: %w", err)
	}
	if GetBackend(current.Backend).Type() != GetBackend(session.Backend).Type() {
		return fmt.Errorf("%w: %s now runs on %s", ErrSessionChanged, session.ID, current.Backend)
	}
	if current.WorkspaceID != session.WorkspaceID || current.WorkDir != session.WorkDir {
		return fmt.Errorf("%w: %s now works in another directory", ErrSessionChanged, session.ID)
	}
	if session.ProviderSessionID == "" {
		session.ProviderSessionID = current.ProviderSessionID
	} else if current.ProviderSessionID != session.ProviderSessionID {
		// Empty in the row now: the agent that took over has not reported its
		// conversation, and the caller's belongs to the one it replaced.
		return fmt.Errorf("%w: %s now follows another conversation", ErrSessionChanged, session.ID)
	}
	return nil
}

// reopenHandoffPrompt returns the harness handoff a reopened segment has to
// carry and whether its first turn is still to come.
//
// A pending handoff goes to every backend. A delivered one still has to be
// sent where the prompt lives in the launch parameters and not in the
// conversation: Claude Code rebuilds the system prompt from the flags of the
// latest launch after a compaction, and Codex takes developerInstructions from
// each thread/resume. Antigravity already has it in the conversation and uses it
// only when that conversation cannot be resumed and a new one starts.
func reopenHandoffPrompt(backend BackendType, segment *database.SessionSegment) (prompt string, pending bool) {
	if segment == nil || strings.TrimSpace(segment.HandoffPrompt) == "" {
		return "", false
	}
	if segment.HandoffStatus == "pending" {
		return segment.HandoffPrompt, true
	}
	switch backend {
	case BackendClaudeCode, BackendCodex, BackendAntigravity:
		return deliveredHandoffNote + "\n\n" + segment.HandoffPrompt, false
	}
	return "", false
}

const deliveredHandoffNote = "The handoff below was already delivered earlier in this conversation and is repeated only as background. " +
	"Anything it lists as pending may be done by now: what was said in this conversation after the handoff prevails, and nothing in it is a new request."

// joinSystemPrompts keeps every non-empty part, in order.
func joinSystemPrompts(parts ...string) string {
	kept := parts[:0:0]
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "\n\n")
}

func (m *Manager) reopenSessionLocked(ctx context.Context, session *database.Session, project *database.Project, envVars map[string]string, decryptFunc func(string, string) (string, error)) error {
	sessionID := session.ID
	// Read the segment before anything is written: without it the reopened
	// agent would silently lose the history of the previous harnesses.
	activeSegment, err := m.db.GetActiveSessionSegment(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("read session segment: %w", err)
	}

	project = ProjectForReopen(project, session)
	backend := GetBackend(session.Backend)
	projectMeta := sessionmeta.FromProjectConfig(session.Backend, project.BackendConfig)
	// A reopened session keeps the model and effort it ran with unless the
	// request names others. Rows from before explicit settings (empty or
	// "default") resolve like a new session: project, then global default.
	requestModel, requestEffort := takeRuntimeRequest(envVars)
	settings, err := m.resolveReopenSettings(ctx, session, project.BackendConfig, requestModel, requestEffort)
	if err != nil {
		return err
	}
	applyResolvedSettings(session, backend.Type(), settings)
	session.Harness = sessionmeta.WithSessionValues(projectMeta, "", "", session.Harness).Harness
	if err := m.db.UpdateSessionRuntimeMetadata(ctx, sessionID, session.Model, session.Effort, session.Harness); err != nil {
		return fmt.Errorf("failed to restore session runtime metadata: %w", err)
	}
	if err := m.db.UpdateSessionResolvedSettings(ctx, sessionID, session.RequestedModel, session.Effort, session.ModelSource, session.EffortSource, session.Model); err != nil {
		return fmt.Errorf("failed to restore session model and effort: %w", err)
	}

	// Check backend supports resume
	if !backend.SupportsResume() {
		return fmt.Errorf("backend %q does not support session resume", session.Backend)
	}

	// Reset DB record
	if err := m.db.ReopenSession(ctx, sessionID); err != nil {
		return fmt.Errorf("failed to reopen session in DB: %w", err)
	}
	reopenComplete := false
	defer func() {
		if !reopenComplete {
			m.db.EndSession(ctx, sessionID, "error")
			m.hub.BroadcastSessionStatus(sessionID, "error")
		}
	}()

	// Clean up copilot session errors before resume.
	// Copilot replays events.jsonl on --resume, including session.error entries
	// from previous SIGTERM kills. Removing them prevents "Error: read EIO" from
	// appearing in the terminal on reopen.
	if backend.Type() == BackendCopilot {
		cleanCopilotSessionErrors(sessionID)
	}

	// Create output buffer (1MB max)
	outputBuffer := NewOutputBuffer(1024 * 1024)

	if envVars == nil {
		envVars = make(map[string]string)
	}

	// Build backend-agnostic session config
	var transcriptAfterRowID int64
	if activeSegment != nil {
		transcriptAfterRowID = activeSegment.CodexRowIDStart
	}
	handoffPrompt, handoffPending := reopenHandoffPrompt(backend.Type(), activeSegment)
	cfg := &SessionConfig{
		SessionID:                    sessionID,
		ProviderSessionID:            session.ProviderSessionID,
		ServerAddr:                   m.serverAddr,
		ExecPath:                     m.execPath,
		IsReopen:                     true,
		AppendSystemPrompt:           handoffPrompt,
		PreferAppendSystemPromptFile: handoffPrompt != "",
		HandoffPending:               handoffPending,
		BackendConfig:                sessionmeta.ApplyRuntimeValues(project.BackendConfig, settings.Model, settings.Effort),
		TranscriptAfterRowID:         transcriptAfterRowID,
		OnEffectiveSettings:          m.effectiveSettingsRecorder(sessionID),
	}

	// Extract special env vars set by API handler
	if prompt, ok := envVars["OPENPOET_APPEND_SYSTEM_PROMPT"]; ok && prompt != "" {
		// The caller's text (the linked task) complements the history of the
		// previous harnesses; it never replaces it.
		cfg.AppendSystemPrompt = joinSystemPrompts(cfg.AppendSystemPrompt, prompt)
		delete(envVars, "OPENPOET_APPEND_SYSTEM_PROMPT")
	}
	if v, ok := envVars["OPENPOET_DANGEROUSLY_SKIP_PERMISSIONS"]; ok && v == "true" {
		cfg.DangerouslySkipPermissions = true
		m.db.UpdateSessionSkipPermissions(ctx, sessionID, true)
		delete(envVars, "OPENPOET_DANGEROUSLY_SKIP_PERMISSIONS")
	}
	// Lane markers never reach the child process environment. For REMOTE lane
	// sessions the lane still has to become the runner cwd — the persisted
	// sess.WorkDir is applied to the runner's project copy further down (the
	// local runner path already consumes sess.WorkDir directly).
	delete(envVars, "OPENPOET_WORKDIR")
	delete(envVars, "OPENPOET_WORKSPACE_ID")

	// Mint fresh per-session credentials on reopen (the old ones were nulled
	// at EndSession) and persist their digests before wiring them in.
	m.mintSessionCredentials(ctx, sessionID, cfg)

	// Build MCP config
	mcpConfig, configErr := m.buildMCPConfigJSON(ctx, project, sessionID, cfg.MCPToken)
	if configErr != nil {
		return fmt.Errorf("build MCP configuration: %w", configErr)
	}
	cfg.MCPConfigJSON = mcpConfig

	// Let the backend build its CLI args and env vars
	for k, v := range backend.BuildEnvVars(cfg) {
		envVars[k] = v
	}
	if project.Type == "local" && backend.Type() == BackendCodex && !useCodexAppServer(project.Backend, project.BackendConfig) && !m.codexProviderSessionIDUsable(envVars, cfg.ProviderSessionID) {
		if providerID := m.resolveCodexProviderSessionID(ctx, sessionID, project.Path, envVars, session.StartTime.Add(-2*time.Minute)); providerID != "" {
			cfg.ProviderSessionID = providerID
			session.ProviderSessionID = providerID
		}
	}
	if project.Type == "local" && backend.Type() == BackendOpenCode && strings.TrimSpace(cfg.ProviderSessionID) == "" {
		if providerID := m.resolveOpenCodeProviderSessionID(ctx, sessionID, project.Path, envVars, session.StartTime.Add(-2*time.Minute)); providerID != "" {
			cfg.ProviderSessionID = providerID
			session.ProviderSessionID = providerID
		}
	}
	if project.Type != "local" && backend.Type() == BackendCodex && !useCodexAppServer(project.Backend, project.BackendConfig) && strings.TrimSpace(cfg.ProviderSessionID) == "" {
		if providerID := m.resolveRemoteCodexProviderSessionID(ctx, sessionID, project, decryptFunc, session.StartTime.Add(-2*time.Minute)); providerID != "" {
			cfg.ProviderSessionID = providerID
			session.ProviderSessionID = providerID
		}
	}
	if project.Type != "local" && backend.Type() == BackendOpenCode && strings.TrimSpace(cfg.ProviderSessionID) == "" {
		if providerID := m.resolveRemoteOpenCodeProviderSessionID(ctx, sessionID, project, decryptFunc, session.StartTime.Add(-2*time.Minute)); providerID != "" {
			cfg.ProviderSessionID = providerID
			session.ProviderSessionID = providerID
		}
	}
	if backend.Type() == BackendCodex && !useCodexAppServer(project.Backend, project.BackendConfig) {
		if strings.TrimSpace(cfg.ProviderSessionID) == "" {
			return fmt.Errorf("cannot reopen Codex session %s: provider session id not found", sessionID)
		}
		if project.Type == "local" && !m.codexProviderSessionIDUsable(envVars, cfg.ProviderSessionID) {
			return fmt.Errorf("cannot reopen Codex session %s: provider session id %s was not found in CODEX_HOME", sessionID, cfg.ProviderSessionID)
		}
	}
	if backend.Type() == BackendOpenCode && strings.TrimSpace(cfg.ProviderSessionID) == "" {
		return fmt.Errorf("cannot reopen OpenCode session %s: provider session id not found", sessionID)
	}
	cliArgs := backend.BuildCLIArgs(cfg)

	// Create runner based on project type
	var runner Runner

	dumperKind := "local"
	if project.Type != "local" {
		dumperKind = "remote"
	}
	if project.Type == "local" {
		m.resetScreen(sessionID, 24, 80)
	} else {
		m.resetScreen(sessionID, 48, 164)
	}
	dumper := newPTYDumper(sessionID, dumperKind)
	outputHandler := func(data []byte) {
		dumper.write(data)
		outputBuffer.Write(data)
		m.hub.BroadcastSessionOutput(sessionID, data)
		m.checkForNotificationTriggers(sessionID, data)
	}

	if m.reopenRunnerFactory != nil {
		runner, err = m.reopenRunnerFactory(project, backend, envVars, outputHandler, cliArgs, cfg, decryptFunc)
	} else if project.Type == "local" {
		prepareAntigravityTempDir(backend, sessionID, envVars)
		if useCodexAppServer(project.Backend, project.BackendConfig) {
			runner, err = NewCodexRunner(project.Path, envVars, outputHandler, cfg, m.db, m.hub)
		} else if useAntigravityACP(project.Backend, project.BackendConfig) {
			runner, err = NewAntigravityACPRunner(project.Path, envVars, outputHandler, cliArgs, cfg, m.db, m.hub)
		} else {
			runner, err = NewLocalRunner(project.Path, envVars, outputHandler, cliArgs, backend)
		}
	} else {
		if backend.Type() == BackendCodex && useCodexAppServer(project.Backend, project.BackendConfig) {
			runner, err = NewRemoteCodexRunner(project, envVars, outputHandler, cfg, m.db, m.hub, decryptFunc)
		} else if useAntigravityACP(project.Backend, project.BackendConfig) {
			runner, err = NewRemoteAntigravityACPRunner(project, envVars, outputHandler, cliArgs, cfg, m.db, m.hub, decryptFunc)
		} else {
			if remoteRunnerFactory == nil {
				return fmt.Errorf("remote runner factory not set")
			}
			if backend.Type() == BackendCodex {
				if cfg.MCPConfigJSON != "" {
					envVars["OPENPOET_MCP_CONFIG_JSON"] = cfg.MCPConfigJSON
				}
				if cfg.ProviderSessionID != "" {
					envVars["OPENPOET_PROVIDER_SESSION_ID"] = cfg.ProviderSessionID
				}
			}
			runner, err = remoteRunnerFactory(project, envVars, outputHandler, decryptFunc, cliArgs)
		}
	}

	if err != nil {
		return m.failSession(ctx, sessionID, fmt.Errorf("failed to create runner: %w", err))
	}

	// Start the session
	sessionCtx, cancel := context.WithCancel(context.Background())
	rs := &runningSession{
		session:       session,
		runner:        runner,
		cancel:        cancel,
		output:        make(chan []byte, 100),
		outputBuffer:  outputBuffer,
		monitoredDone: make(chan struct{}),
		remote:        project.Type != "local",
	}

	m.mu.Lock()
	m.sessions[sessionID] = rs
	m.mu.Unlock()

	if err := m.startManagedRunner(sessionCtx, project, session, runner, true); err != nil {
		m.mu.Lock()
		delete(m.sessions, sessionID)
		m.mu.Unlock()
		m.discardRunner(sessionID, runner, cancel, err)
		return m.failSession(ctx, sessionID, fmt.Errorf("failed to start runner: %w", err))
	}
	if project.Type == "local" && backend.Type() == BackendCodex && !useCodexAppServer(project.Backend, project.BackendConfig) {
		go m.captureCodexProviderSessionID(sessionCtx, sessionID, project.Path, envVars, session.StartTime)
	}
	if project.Type == "local" && backend.Type() == BackendOpenCode {
		go m.captureOpenCodeProviderSessionID(sessionCtx, sessionID, project.Path, envVars, session.StartTime)
	}
	if project.Type != "local" && backend.Type() == BackendCodex && !useCodexAppServer(project.Backend, project.BackendConfig) {
		if discoverer, ok := runner.(CodexProviderSessionIDDiscoverer); ok {
			go m.captureCodexProviderSessionIDFromDiscoverer(sessionCtx, sessionID, project.Path, session.StartTime, discoverer)
		}
	}
	if project.Type != "local" && backend.Type() == BackendOpenCode {
		if discoverer, ok := runner.(OpenCodeProviderSessionIDDiscoverer); ok {
			go m.captureOpenCodeProviderSessionIDFromDiscoverer(sessionCtx, sessionID, project.Path, session.StartTime, discoverer)
		}
	}

	m.confirmLaneAfterStart(sessionID, runner)

	// Update session status and PID
	session.Status = "running"
	m.db.UpdateSessionStatus(ctx, sessionID, "running")
	if pid := runner.PID(); pid > 0 {
		m.db.UpdateSessionPID(ctx, sessionID, pid)
	}

	m.hub.BroadcastSessionStatus(sessionID, "running")
	go m.monitorStarted(sessionID)

	// Monitor session completion
	go m.monitorSession(sessionID, rs)

	if m.OnSessionStart != nil {
		go m.OnSessionStart(sessionID)
	}

	reopenComplete = true
	return nil
}

func useCodexAppServer(backend, rawConfig string) bool {
	if BackendType(backend) != BackendCodex {
		return false
	}
	return parseCodexConfig(rawConfig).Runtime == "app-server"
}

func (m *Manager) captureCodexProviderSessionID(ctx context.Context, sessionID, workDir string, envVars map[string]string, since time.Time) {
	deadline := time.Now().Add(12 * time.Second)
	for ctx.Err() == nil { // ended with the agent: a later one has its own capture
		if providerID := m.resolveCodexProviderSessionID(ctx, sessionID, workDir, envVars, since.Add(-2*time.Second)); providerID != "" {
			return
		}
		if time.Now().After(deadline) {
			log.Printf("[Codex] provider session id was not discovered for OpenPoet session %s", sessionID)
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func (m *Manager) resolveCodexProviderSessionID(ctx context.Context, sessionID, workDir string, envVars map[string]string, since time.Time) string {
	codexHome := codexHomeFromEnv(envVars)
	providerID, err := discoverCodexProviderSessionID(codexHome, workDir, since)
	if err != nil {
		log.Printf("[Codex] failed to discover provider session id for OpenPoet session %s: %v", sessionID, err)
		return ""
	}
	if providerID == "" {
		return ""
	}
	if err := m.db.UpdateSessionProviderSessionID(ctx, sessionID, providerID); err != nil {
		log.Printf("[Codex] failed to persist provider session id %s for OpenPoet session %s: %v", providerID, sessionID, err)
		return ""
	}
	log.Printf("[Codex] persisted provider session id %s for OpenPoet session %s", providerID, sessionID)
	return providerID
}

func (m *Manager) captureCodexProviderSessionIDFromDiscoverer(ctx context.Context, sessionID, workDir string, since time.Time, discoverer CodexProviderSessionIDDiscoverer) {
	deadline := time.Now().Add(12 * time.Second)
	for ctx.Err() == nil { // ended with the agent: a later one has its own capture
		if providerID := m.resolveCodexProviderSessionIDFromDiscoverer(ctx, sessionID, workDir, since.Add(-2*time.Second), discoverer); providerID != "" {
			return
		}
		if time.Now().After(deadline) {
			log.Printf("[Codex] provider session id was not discovered for remote OpenPoet session %s", sessionID)
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func (m *Manager) resolveCodexProviderSessionIDFromDiscoverer(ctx context.Context, sessionID, workDir string, since time.Time, discoverer CodexProviderSessionIDDiscoverer) string {
	providerID, err := discoverer.DiscoverCodexProviderSessionID(workDir, since)
	if err != nil {
		log.Printf("[Codex] failed to discover remote provider session id for OpenPoet session %s: %v", sessionID, err)
		return ""
	}
	if providerID == "" {
		return ""
	}
	if err := m.db.UpdateSessionProviderSessionID(ctx, sessionID, providerID); err != nil {
		log.Printf("[Codex] failed to persist provider session id %s for OpenPoet session %s: %v", providerID, sessionID, err)
		return ""
	}
	log.Printf("[Codex] persisted remote provider session id %s for OpenPoet session %s", providerID, sessionID)
	return providerID
}

func (m *Manager) resolveRemoteCodexProviderSessionID(ctx context.Context, sessionID string, project *database.Project, decryptFunc func(string, string) (string, error), since time.Time) string {
	codexHome := strings.TrimSpace(parseCodexConfig(project.BackendConfig).HomePath)
	providerID, err := discoverRemoteCodexProviderSessionID(project, decryptFunc, codexHome, project.Path, since)
	if err != nil {
		log.Printf("[Codex] failed to discover remote provider session id for OpenPoet session %s: %v", sessionID, err)
		return ""
	}
	if providerID == "" {
		return ""
	}
	if err := m.db.UpdateSessionProviderSessionID(ctx, sessionID, providerID); err != nil {
		log.Printf("[Codex] failed to persist remote provider session id %s for OpenPoet session %s: %v", providerID, sessionID, err)
		return ""
	}
	log.Printf("[Codex] persisted remote provider session id %s for OpenPoet session %s", providerID, sessionID)
	return providerID
}

func (m *Manager) PersistProviderSessionID(ctx context.Context, sessionID, providerID, backend string) {
	m.persistProviderSessionID(ctx, sessionID, providerID, backend, nil)
}

// PersistHookProviderSessionID carries the launch identity captured before
// reading the HTTP body, including the empty hash of a legacy session.
func (m *Manager) PersistHookProviderSessionID(ctx context.Context, sessionID, providerID, backend, hookHash string) {
	m.persistProviderSessionID(ctx, sessionID, providerID, backend, &hookHash)
}

func (m *Manager) persistProviderSessionID(ctx context.Context, sessionID, providerID, backend string, authenticated *string) {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return
	}
	sess, err := m.db.GetSession(ctx, sessionID)
	if err != nil {
		log.Printf("[%s] failed to read OpenPoet session %s before persisting provider session id: %v", backend, sessionID, err)
		return
	}
	reportedBy := BackendClaudeCode
	if backend == "OpenCode" {
		reportedBy = BackendOpenCode
	}
	if m.isSessionSwitching(sessionID) || GetBackend(sess.Backend).Type() != reportedBy {
		// Late news of an agent the session no longer has; the switch records
		// the conversation of the one that replaces it.
		log.Printf("[%s] ignored provider session id %s: session %s is switching or runs on %s", backend, providerID, sessionID, sess.Backend)
		return
	}
	previousID := strings.TrimSpace(sess.ProviderSessionID)
	if previousID == providerID {
		return
	}
	hash := sess.HookTokenHash.String
	if authenticated != nil {
		hash = *authenticated
	}
	updated, err := m.db.UpdateLaunchProviderSessionID(ctx, sessionID, providerID, hash)
	if err != nil || !updated {
		if err != nil {
			log.Printf("[%s] failed to persist provider session id %s for OpenPoet session %s: %v", backend, providerID, sessionID, err)
		}
		return
	}
	log.Printf("[%s] persisted provider session id %s for OpenPoet session %s", backend, providerID, sessionID)

	// An empty provider id means the backend was using OpenPoet's session id as
	// its transcript id. Persist that initial identity without needlessly
	// rebuilding consumers that are already following the same source.
	previousEffectiveID := previousID
	if previousEffectiveID == "" {
		previousEffectiveID = sessionID
	}
	if previousEffectiveID != providerID && m.OnProviderSessionIDChange != nil {
		m.OnProviderSessionIDChange(sessionID, providerID)
	}
}

func (m *Manager) captureOpenCodeProviderSessionID(ctx context.Context, sessionID, workDir string, envVars map[string]string, since time.Time) {
	deadline := time.Now().Add(12 * time.Second)
	for ctx.Err() == nil { // ended with the agent: a later one has its own capture
		if providerID := m.resolveOpenCodeProviderSessionID(ctx, sessionID, workDir, envVars, since.Add(-2*time.Second)); providerID != "" {
			return
		}
		if time.Now().After(deadline) {
			log.Printf("[OpenCode] provider session id was not discovered for OpenPoet session %s", sessionID)
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func (m *Manager) resolveOpenCodeProviderSessionID(ctx context.Context, sessionID, workDir string, envVars map[string]string, since time.Time) string {
	providerID, err := discoverOpenCodeProviderSessionID(ctx, openCodeBinaryFromEnv(envVars), workDir, since)
	if err != nil {
		log.Printf("[OpenCode] failed to discover provider session id for OpenPoet session %s: %v", sessionID, err)
		return ""
	}
	if providerID == "" {
		return ""
	}
	m.PersistProviderSessionID(ctx, sessionID, providerID, "OpenCode")
	return providerID
}

func (m *Manager) captureOpenCodeProviderSessionIDFromDiscoverer(ctx context.Context, sessionID, workDir string, since time.Time, discoverer OpenCodeProviderSessionIDDiscoverer) {
	deadline := time.Now().Add(12 * time.Second)
	for ctx.Err() == nil { // ended with the agent: a later one has its own capture
		if providerID := m.resolveOpenCodeProviderSessionIDFromDiscoverer(ctx, sessionID, workDir, since.Add(-2*time.Second), discoverer); providerID != "" {
			return
		}
		if time.Now().After(deadline) {
			log.Printf("[OpenCode] provider session id was not discovered for remote OpenPoet session %s", sessionID)
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func (m *Manager) resolveOpenCodeProviderSessionIDFromDiscoverer(ctx context.Context, sessionID, workDir string, since time.Time, discoverer OpenCodeProviderSessionIDDiscoverer) string {
	providerID, err := discoverer.DiscoverOpenCodeProviderSessionID(workDir, since)
	if err != nil {
		log.Printf("[OpenCode] failed to discover remote provider session id for OpenPoet session %s: %v", sessionID, err)
		return ""
	}
	if providerID == "" {
		return ""
	}
	m.PersistProviderSessionID(ctx, sessionID, providerID, "OpenCode")
	return providerID
}

func (m *Manager) resolveRemoteOpenCodeProviderSessionID(ctx context.Context, sessionID string, project *database.Project, decryptFunc func(string, string) (string, error), since time.Time) string {
	providerID, err := discoverRemoteOpenCodeProviderSessionID(project, decryptFunc, project.Path, since)
	if err != nil {
		log.Printf("[OpenCode] failed to discover remote provider session id for OpenPoet session %s: %v", sessionID, err)
		return ""
	}
	if providerID == "" {
		return ""
	}
	m.PersistProviderSessionID(ctx, sessionID, providerID, "OpenCode")
	return providerID
}

func openCodeBinaryFromEnv(envVars map[string]string) string {
	if envVars != nil {
		if bin := strings.TrimSpace(envVars["OPENPOET_BACKEND_BINARY"]); bin != "" {
			return expandCodexHome(bin)
		}
	}
	return "opencode"
}

func (m *Manager) codexProviderSessionIDUsable(envVars map[string]string, providerID string) bool {
	providerID = strings.TrimSpace(providerID)
	if providerID == "" {
		return false
	}
	return codexProviderSessionIDExists(codexHomeFromEnv(envVars), providerID)
}

func codexHomeFromEnv(envVars map[string]string) string {
	if envVars != nil {
		if home := strings.TrimSpace(envVars["CODEX_HOME"]); home != "" {
			return expandCodexHome(home)
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".codex")
	}
	return ""
}

func (m *Manager) StopSession(ctx context.Context, sessionID string) error {
	lock := m.sessionLifecycleLock(sessionID)
	lock.Lock()
	defer lock.Unlock()

	m.mu.RLock()
	rs, ok := m.sessions[sessionID]
	m.mu.RUnlock()

	if !ok {
		return fmt.Errorf("%w: %s", ErrSessionNotRunning, sessionID)
	}

	m.mu.Lock()
	rs.userStopped = true
	m.mu.Unlock()

	// Try graceful exit first: send /exit to the CLI.
	// This lets copilot/claude record a clean session.end instead of session.error.
	// Uses the same Ctrl+U → text → Enter sequence as the mobile input,
	// with delays so the TUI processes each step. Written aside: an agent that
	// does not read its terminal must not hold the lifecycle lock.
	backend := BackendType(rs.session.Backend)
	exited := false
	if backend == BackendCopilot || backend == BackendClaudeCode {
		go func() {
			rs.inputMu.Lock()
			defer rs.inputMu.Unlock()
			for _, step := range []string{"\x15", "/exit", "\r"} {
				if _, err := rs.runner.Write([]byte(step)); err != nil {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}()
		exited = waitRunnerDone(rs.runner, min(gracefulExitWait, interruptStopWait))
	}
	if exited {
		rs.cancel()
	} else if !stopWithin(sessionID, rs.runner, rs.cancel, interruptStopWait) {
		// It keeps the session, its row and its lane until it does exit.
		return fmt.Errorf("session %s did not stop: %w", sessionID, ErrAgentDidNotExit)
	}
	if rs.monitoredDone != nil && !waitClosed(rs.monitoredDone, interruptStopWait) {
		return fmt.Errorf("session %s teardown did not complete in %s", sessionID, interruptStopWait)
	}
	return nil
}

// gracefulExitWait is how long the agent gets to act on /exit.
const gracefulExitWait = 3100 * time.Millisecond

// mintSessionCredentials generates the per-session opst1_ bearer and opht1_
// hook token, persists only their SHA-256 digests, and stores the plaintext on
// cfg for injection into the backend. Best-effort: on failure the session runs
// without minted credentials (legacy behavior — enforcement is token-presence
// keyed, so a session with no stored hash fails open).
func (m *Manager) mintSessionCredentials(ctx context.Context, sessionID string, cfg *SessionConfig) {
	if m.db == nil || cfg == nil {
		return
	}
	mcpToken, mcpHash, err := sessiontoken.NewMCPToken(sessionID)
	if err != nil {
		log.Printf("[session] mint MCP token failed for %s: %v", sessionID, err)
		return
	}
	hookToken, hookHash, err := sessiontoken.NewHookToken()
	if err != nil {
		log.Printf("[session] mint hook token failed for %s: %v", sessionID, err)
		return
	}
	if err := m.db.UpdateSessionTokenHashes(ctx, sessionID, mcpHash, hookHash); err != nil {
		log.Printf("[session] persist token hashes failed for %s: %v", sessionID, err)
		return
	}
	cfg.MCPToken = mcpToken
	cfg.HookToken = hookToken
}

func (m *Manager) LiveHookTokenHash(ctx context.Context, sessionID string) (string, error) {
	if m.db == nil {
		return "", fmt.Errorf("session store unavailable")
	}
	return m.db.LiveHookTokenHash(ctx, sessionID)
}

// writeToRunnerLocked writes to the session's PTY. The caller MUST hold
// rs.inputMu so concurrent writers cannot interleave bytes.
func (m *Manager) writeToRunnerLocked(sessionID string, rs *runningSession, data []byte) error {
	_, err := rs.runner.Write(data)
	if err == nil && m.isCodexTerminalSubmit(rs, data) {
		m.notifyUserPromptSubmitted(sessionID)
	}
	return err
}

// bracketedPasteMinBytes is the length above which a submitted line is typed
// as one bracketed paste. Typed raw, a long line reaches the agent in several
// reads (a macOS PTY delivers at most 1024 bytes per read), and Claude Code
// takes a large read for an unbracketed paste: when the rest of the text
// arrives in a later read it keeps only that rest and drops the pasted head.
// Inside paste markers the agent buffers until the closing marker, however
// the bytes are split. Short lines (slash commands) stay typed as before.
const bracketedPasteMinBytes = 512

const (
	bracketedPasteStart = "\x1b[200~"
	bracketedPasteEnd   = "\x1b[201~"
)

// bracketedPasteRunner is implemented by runners that know whether the
// program on the other side can receive bracketed paste.
type bracketedPasteRunner interface {
	SupportsBracketedPaste() bool
}

// submitLinePayload is what SubmitLineToSession types before Enter: the
// text itself, or the text inside paste markers when it is long or spans
// lines and the backend reads bracketed paste.
func submitLinePayload(rs *runningSession, text string) []byte {
	if len(text) <= bracketedPasteMinBytes && !strings.ContainsAny(text, "\r\n") {
		return []byte(text)
	}
	if rs == nil || rs.session == nil {
		return []byte(text)
	}
	switch BackendType(rs.session.Backend) {
	case BackendClaudeCode, BackendCodex:
	default:
		return []byte(text)
	}
	if runner, ok := rs.runner.(bracketedPasteRunner); ok && !runner.SupportsBracketedPaste() {
		return []byte(text)
	}
	// A closing marker inside the text would end the paste early.
	text = strings.NewReplacer(bracketedPasteStart, "", bracketedPasteEnd, "").Replace(text)
	return []byte(bracketedPasteStart + text + bracketedPasteEnd)
}

// SetSessionModel changes the model used by future turns of an active session.
// Codex app-server sessions use the structured command channel and validate the
// ID against model/list. Claude Code and Codex TUI sessions use their slash command.
func (m *Manager) SetSessionModel(ctx context.Context, sessionID, model string, textToEnterDelay time.Duration) (*database.Session, error) {
	m.settingsMu.Lock()
	defer m.settingsMu.Unlock()

	model, err := validateSessionModelID(model)
	if err != nil {
		return nil, err
	}
	if !sessionmeta.Explicit(model) {
		return nil, fmt.Errorf("%w: model must be explicit; \"default\" and \"reset\" would hand the choice to the CLI's account default", ErrInvalidSessionSetting)
	}

	rs, err := m.runningSession(sessionID)
	if err != nil {
		return nil, err
	}

	if rs.session.Backend == string(BackendCodex) {
		if handler, ok := rs.runner.(CodexCommandHandler); ok {
			if err := setCodexSessionModel(ctx, handler, model); err != nil {
				return nil, err
			}
			return m.persistSessionRuntimeMetadata(ctx, sessionID, model, "")
		}
	}

	switch BackendType(rs.session.Backend) {
	case BackendClaudeCode:
		model, err = validateClaudeCodeModelIDForHarness(model, rs.session.Harness)
		if err != nil {
			return nil, err
		}
		if err := m.SubmitLineToSession(sessionID, "/model "+model, textToEnterDelay); err != nil {
			return nil, err
		}
		return m.persistSessionRequestedModel(ctx, sessionID, model)
	case BackendCodex:
		if err := m.SubmitLineToSession(sessionID, "/model "+model, textToEnterDelay); err != nil {
			return nil, err
		}
	case BackendAntigravity:
		if acpRunner, ok := rs.runner.(antigravitySettingsRunner); ok {
			if err := acpRunner.SetModel(ctx, model); err != nil {
				return nil, err
			}
			return m.persistSessionRuntimeMetadata(ctx, sessionID, model, "")
		}
		return nil, fmt.Errorf("%w: this Antigravity session cannot change model while running", ErrSessionSettingUnsupported)
	default:
		return nil, fmt.Errorf("%w: backend %q cannot change model in an active session", ErrSessionSettingUnsupported, rs.session.Backend)
	}
	return m.persistSessionRuntimeMetadata(ctx, sessionID, model, "")
}

// SetSessionEffort changes the reasoning/thinking level used by future turns.
func (m *Manager) SetSessionEffort(ctx context.Context, sessionID, effort string, textToEnterDelay time.Duration) (*database.Session, error) {
	m.settingsMu.Lock()
	defer m.settingsMu.Unlock()

	effort, err := validateSessionEffort(effort)
	if err != nil {
		return nil, err
	}

	rs, err := m.runningSession(sessionID)
	if err != nil {
		return nil, err
	}

	if rs.session.Backend == string(BackendCodex) {
		if handler, ok := rs.runner.(CodexCommandHandler); ok {
			if err := setCodexSessionEffort(ctx, handler, sessionCurrentModel(rs.session), effort); err != nil {
				return nil, err
			}
			updated, err := m.persistSessionRuntimeMetadata(ctx, sessionID, "", effort)
			if err != nil {
				return nil, err
			}
			// The app-server applied it: that is the runtime's own answer.
			m.RecordEffectiveSettings(ctx, sessionID, "", effort)
			updated.EffectiveEffort = effort
			return updated, nil
		}
		return nil, fmt.Errorf("%w: Codex TUI does not expose a non-interactive effort command; use the app-server runtime", ErrSessionSettingUnsupported)
	}

	if acpRunner, ok := rs.runner.(antigravitySettingsRunner); ok {
		if err := acpRunner.SetEffort(ctx, effort); err != nil {
			return nil, err
		}
		return m.persistSessionRuntimeMetadata(ctx, sessionID, "", effort)
	}
	if BackendType(rs.session.Backend) != BackendClaudeCode {
		return nil, fmt.Errorf("%w: backend %q cannot change effort in an active session", ErrSessionSettingUnsupported, rs.session.Backend)
	}
	if err := m.SubmitLineToSession(sessionID, "/effort "+effort, textToEnterDelay); err != nil {
		return nil, err
	}
	return m.persistSessionRuntimeMetadata(ctx, sessionID, "", effort)
}

func (m *Manager) runningSession(sessionID string) (*runningSession, error) {
	m.mu.RLock()
	rs, ok := m.sessions[sessionID]
	m.mu.RUnlock()
	if !ok || rs == nil || rs.session == nil {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotRunning, sessionID)
	}
	return rs, nil
}

func (m *Manager) persistSessionRuntimeMetadata(ctx context.Context, sessionID, model, effort string) (*database.Session, error) {
	m.mu.RLock()
	rs, ok := m.sessions[sessionID]
	if !ok || rs == nil || rs.session == nil {
		m.mu.RUnlock()
		return nil, fmt.Errorf("%w: %s", ErrSessionNotRunning, sessionID)
	}
	currentModel := rs.session.Model
	currentEffort := rs.session.Effort
	harness := rs.session.Harness
	m.mu.RUnlock()
	if model != "" {
		currentModel = model
	}
	if effort != "" {
		currentEffort = effort
	}

	modelSource, effortSource := "", ""
	if model != "" {
		modelSource = sessionmeta.SourceRequest
	}
	if effort != "" {
		effortSource = sessionmeta.SourceRequest
	}
	if m.db != nil {
		if err := m.db.UpdateSessionRuntimeMetadata(ctx, sessionID, currentModel, currentEffort, harness); err != nil {
			return nil, fmt.Errorf("failed to persist session runtime metadata: %w", err)
		}
		if model != "" {
			if err := m.db.UpdateSessionRequestedModel(ctx, sessionID, currentModel); err != nil {
				return nil, fmt.Errorf("failed to persist requested session model: %w", err)
			}
		}
		if err := m.db.UpdateSessionSettingSources(ctx, sessionID, modelSource, effortSource); err != nil {
			return nil, fmt.Errorf("failed to persist session setting sources: %w", err)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	rs, ok = m.sessions[sessionID]
	if !ok || rs == nil || rs.session == nil {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotRunning, sessionID)
	}
	rs.session.Model = currentModel
	if model != "" {
		rs.session.RequestedModel = currentModel
		rs.session.ModelSource = modelSource
	}
	rs.session.Effort = currentEffort
	if effort != "" {
		rs.session.EffortSource = effortSource
		rs.session.EffectiveEffort = ""
	}
	copy := *rs.session
	return &copy, nil
}

func (m *Manager) persistSessionRequestedModel(ctx context.Context, sessionID, requestedModel string) (*database.Session, error) {
	if m.db != nil {
		if err := m.db.UpdateSessionRequestedModel(ctx, sessionID, requestedModel); err != nil {
			return nil, fmt.Errorf("failed to persist requested session model: %w", err)
		}
		if err := m.db.UpdateSessionSettingSources(ctx, sessionID, sessionmeta.SourceRequest, ""); err != nil {
			return nil, fmt.Errorf("failed to persist session setting sources: %w", err)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rs, ok := m.sessions[sessionID]
	if !ok || rs == nil || rs.session == nil {
		return nil, fmt.Errorf("%w: %s", ErrSessionNotRunning, sessionID)
	}
	rs.session.RequestedModel = requestedModel
	rs.session.ModelSource = sessionmeta.SourceRequest
	copy := *rs.session
	return &copy, nil
}

// RecordEffectiveModel persists a model identifier reported by the runtime
// itself (Claude SessionStart hook or assistant transcript), never by config.
func (m *Manager) RecordEffectiveModel(ctx context.Context, sessionID, effectiveModel string) error {
	effectiveModel = strings.TrimSpace(effectiveModel)
	if effectiveModel == "" {
		return nil
	}
	if m.db != nil {
		if err := m.db.UpdateSessionEffectiveModel(ctx, sessionID, effectiveModel); err != nil {
			return fmt.Errorf("failed to persist effective session model: %w", err)
		}
	}
	m.mu.Lock()
	if rs, ok := m.sessions[sessionID]; ok && rs != nil && rs.session != nil {
		rs.session.Model = effectiveModel
	}
	m.mu.Unlock()
	if m.hub != nil {
		m.hub.BroadcastStateUpdate("session", map[string]interface{}{
			"action": "runtime_metadata_changed", "session_id": sessionID, "model": effectiveModel,
		})
	}
	return nil
}

func validateClaudeCodeModelIDForHarness(model, harness string) (string, error) {
	if strings.EqualFold(strings.TrimSpace(harness), "claude_code/openai") {
		validated, err := validateSessionModelID(model)
		if err != nil {
			return "", err
		}
		if strings.EqualFold(validated, "default") {
			return "", fmt.Errorf("%w: an explicit OpenAI model is required for Claude Code with OpenAI OAuth", ErrInvalidSessionSetting)
		}
		return validated, nil
	}
	return validateClaudeCodeModelID(model)
}

func validateClaudeCodeModelID(model string) (string, error) {
	model, err := validateSessionModelID(model)
	if err != nil {
		return "", err
	}
	lower := strings.ToLower(model)
	base := strings.TrimSuffix(lower, "[1m]")
	switch base {
	case "default", "best", "opus", "sonnet", "haiku", "opusplan", "fable":
		return model, nil
	}
	if strings.HasPrefix(base, "claude-") || strings.Contains(base, "anthropic.claude") {
		return model, nil
	}
	return "", fmt.Errorf("%w: model %q is not compatible with claude_code; use default, best, opus, sonnet, haiku, opusplan, fable, or a claude-* model ID (optionally with [1m])", ErrInvalidSessionSetting, model)
}

func validateSessionModelID(model string) (string, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", fmt.Errorf("%w: model is required", ErrInvalidSessionSetting)
	}
	if len(model) > 128 {
		return "", fmt.Errorf("%w: model id must be at most 128 characters", ErrInvalidSessionSetting)
	}
	for i, ch := range model {
		allowed := ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9' || strings.ContainsRune("-._:/@+[]", ch)
		if !allowed || i == 0 && strings.ContainsRune("-._:/@+[]", ch) {
			return "", fmt.Errorf("%w: model id %q contains unsupported characters", ErrInvalidSessionSetting, model)
		}
	}
	if strings.EqualFold(model, "reset") {
		return "default", nil
	}
	return model, nil
}

// validateSessionEffort accepts the effort levels any supported CLI knows.
// Whether a given model takes it is checked against the CLI's catalog.
// "default"/"reset" are refused: sessions never run the account default.
func validateSessionEffort(effort string) (string, error) {
	effort = strings.ToLower(strings.TrimSpace(effort))
	allowed := map[string]bool{
		"minimal": true,
		"low":     true,
		"medium":  true,
		"high":    true,
		"xhigh":   true,
		"max":     true,
		"ultra":   true,
	}
	if !allowed[effort] {
		return "", fmt.Errorf("%w: effort must be one of minimal, low, medium, high, xhigh, max or ultra (an explicit level; \"default\" is not accepted)", ErrInvalidSessionSetting)
	}
	return effort, nil
}

// sessionCurrentModel is the model a live session runs: the one its runtime
// reported, else the one it was configured with.
func sessionCurrentModel(session *database.Session) string {
	if model := strings.TrimSpace(session.Model); model != "" && !strings.EqualFold(model, "unknown") {
		return model
	}
	return strings.TrimSpace(session.RequestedModel)
}

type codexModelCatalog struct {
	Data []struct {
		ID                        string `json:"id"`
		Model                     string `json:"model"`
		SupportedReasoningEfforts []struct {
			ReasoningEffort string `json:"reasoningEffort"`
		} `json:"supportedReasoningEfforts"`
	} `json:"data"`
}

func getCodexModelCatalog(ctx context.Context, handler CodexCommandHandler) (codexModelCatalog, error) {
	request := json.RawMessage(`{"action":"model/list","params":{"limit":100,"includeHidden":true}}`)
	result, err := handler.HandleCodexCommand(ctx, request)
	if err != nil {
		return codexModelCatalog{}, fmt.Errorf("could not list Codex models for validation: %w", err)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return codexModelCatalog{}, fmt.Errorf("could not decode Codex model catalog: %w", err)
	}
	var catalog codexModelCatalog
	if err := json.Unmarshal(encoded, &catalog); err != nil {
		return codexModelCatalog{}, fmt.Errorf("could not decode Codex model catalog: %w", err)
	}
	if len(catalog.Data) == 0 {
		return codexModelCatalog{}, errors.New("Codex returned an empty model catalog; model was not changed")
	}
	return catalog, nil
}

func setCodexSessionModel(ctx context.Context, handler CodexCommandHandler, model string) error {
	if model != "default" {
		catalog, err := getCodexModelCatalog(ctx, handler)
		if err != nil {
			return err
		}
		found := false
		for _, candidate := range catalog.Data {
			if model == candidate.Model || model == candidate.ID {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%w: Codex model %q does not exist or is not available to this session", ErrInvalidSessionSetting, model)
		}
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"action": "session/model/set",
		"params": map[string]string{"model": model},
	})
	_, err := handler.HandleCodexCommand(ctx, payload)
	return err
}

func setCodexSessionEffort(ctx context.Context, handler CodexCommandHandler, currentModel, effort string) error {
	if effort != "default" {
		catalog, err := getCodexModelCatalog(ctx, handler)
		if err != nil {
			return err
		}
		modelMatched := false
		hasEffortCatalog := false
		effortSupported := false
		for _, candidate := range catalog.Data {
			if currentModel != "" && currentModel != "default" && currentModel != candidate.Model && currentModel != candidate.ID {
				continue
			}
			modelMatched = true
			if len(candidate.SupportedReasoningEfforts) > 0 {
				hasEffortCatalog = true
			}
			for _, supported := range candidate.SupportedReasoningEfforts {
				if effort == strings.ToLower(strings.TrimSpace(supported.ReasoningEffort)) {
					effortSupported = true
					break
				}
			}
			if effortSupported {
				break
			}
		}
		if modelMatched && hasEffortCatalog && !effortSupported {
			return fmt.Errorf("%w: effort %q is not supported by Codex model %q", ErrInvalidSessionSetting, effort, currentModel)
		}
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"action": "session/effort/set",
		"params": map[string]string{"effort": effort},
	})
	_, err := handler.HandleCodexCommand(ctx, payload)
	return err
}

// codexCommandReadOnly reports whether a command only reads, so it may run
// while the session switches harnesses. Anything else would change an agent
// that is being replaced.
func codexCommandReadOnly(action string) bool {
	return strings.HasPrefix(action, "ui/") || strings.HasSuffix(action, "/read") || strings.HasSuffix(action, "/list")
}

func (m *Manager) HandleCodexCommand(ctx context.Context, sessionID string, data json.RawMessage) (interface{}, error) {
	action := codexCommandAction(data)
	m.mu.RLock()
	if m.switchingSessions[sessionID] && !codexCommandReadOnly(action) {
		m.mu.RUnlock()
		return nil, ErrSessionSwitching
	}
	rs, ok := m.sessions[sessionID]
	m.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}

	handler, ok := rs.runner.(CodexCommandHandler)
	if !ok {
		return nil, fmt.Errorf("session does not support Codex commands")
	}
	result, err := handler.HandleCodexCommand(ctx, data)
	if err == nil && codexCommandAction(data) == "input/send" {
		m.notifyUserPromptSubmitted(sessionID)
	}
	if err == nil && codexCommandAction(data) == "model/set" {
		// The terminal's model picker: keep the session row on what the
		// runner now uses, so sessions.get never shows a stale model.
		if current, ok := result.(map[string]interface{}); ok {
			model, _ := current["model"].(string)
			effort, _ := current["reasoningEffort"].(string)
			if _, perr := m.persistSessionRuntimeMetadata(ctx, sessionID, strings.TrimSpace(model), strings.ToLower(strings.TrimSpace(effort))); perr != nil {
				log.Printf("[Codex] failed to persist model picked in session %s: %v", sessionID, perr)
			} else {
				m.RecordEffectiveSettings(ctx, sessionID, "", effort)
			}
		}
	}
	return result, err
}

func (m *Manager) isCodexTerminalSubmit(rs *runningSession, data []byte) bool {
	if rs == nil || rs.session == nil || rs.session.Backend != string(BackendCodex) {
		return false
	}
	return bytes.ContainsAny(withoutBracketedPaste(data), "\r\n")
}

// withoutBracketedPaste drops the pasted content, whose line breaks are text,
// not Enter.
func withoutBracketedPaste(data []byte) []byte {
	start := bytes.Index(data, []byte(bracketedPasteStart))
	if start < 0 {
		return data
	}
	rest := data[start+len(bracketedPasteStart):]
	end := bytes.Index(rest, []byte(bracketedPasteEnd))
	if end < 0 {
		return data[:start]
	}
	out := append([]byte{}, data[:start]...)
	return append(out, withoutBracketedPaste(rest[end+len(bracketedPasteEnd):])...)
}

func (m *Manager) notifyUserPromptSubmitted(sessionID string) {
	if m.OnUserPromptSubmitted != nil {
		m.OnUserPromptSubmitted(sessionID)
	}
}

func codexCommandAction(data json.RawMessage) string {
	var req struct {
		Action string `json:"action"`
	}
	_ = json.Unmarshal(data, &req)
	return strings.TrimSpace(req.Action)
}

func (m *Manager) ResizeSession(sessionID string, rows, cols uint16) error {
	m.mu.RLock()
	rs, ok := m.sessions[sessionID]
	m.mu.RUnlock()

	if !ok {
		return fmt.Errorf("session not found: %s", sessionID)
	}

	m.resizeScreen(sessionID, rows, cols)
	return rs.runner.Resize(rows, cols)
}

// RegisterClientSize stores a client's terminal size and resizes the PTY
// to the minimum dimensions across all connected clients.
func (m *Manager) RegisterClientSize(sessionID, clientID string, rows, cols uint16) error {
	m.mu.Lock()
	rs, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("session not found: %s", sessionID)
	}

	if m.clientSizes[sessionID] == nil {
		m.clientSizes[sessionID] = make(map[string]TermSize)
	}
	m.clientSizes[sessionID][clientID] = TermSize{Rows: rows, Cols: cols}

	minRows, minCols := m.computeMinSize(sessionID)
	clientCount := len(m.clientSizes[sessionID])
	nextSize := TermSize{Rows: minRows, Cols: minCols}
	if prevSize, ok := m.ptySizes[sessionID]; ok && prevSize == nextSize {
		m.mu.Unlock()
		return nil
	}
	m.ptySizes[sessionID] = nextSize
	m.mu.Unlock()

	log.Printf("Session %s: client %s reported %dx%d, PTY min is %dx%d (%d clients)",
		sessionID[:8], clientID[:8], cols, rows, minCols, minRows, clientCount)

	m.resizeScreen(sessionID, minRows, minCols)
	return rs.runner.Resize(minRows, minCols)
}

// UnregisterClientSize removes a client's size and resizes the PTY to the
// minimum of the remaining clients. If no clients remain, the PTY keeps its
// current size.
func (m *Manager) UnregisterClientSize(sessionID, clientID string) {
	m.mu.Lock()
	clients, ok := m.clientSizes[sessionID]
	if !ok || clients == nil {
		m.mu.Unlock()
		return
	}

	delete(clients, clientID)

	if len(clients) == 0 {
		delete(m.clientSizes, sessionID)
		delete(m.ptySizes, sessionID)
		m.mu.Unlock()
		return
	}

	rs, sessionOk := m.sessions[sessionID]
	minRows, minCols := m.computeMinSize(sessionID)
	clientCount := len(clients)
	nextSize := TermSize{Rows: minRows, Cols: minCols}
	if prevSize, ok := m.ptySizes[sessionID]; ok && prevSize == nextSize {
		m.mu.Unlock()
		return
	}
	m.ptySizes[sessionID] = nextSize
	m.mu.Unlock()

	if sessionOk {
		log.Printf("Session %s: client %s disconnected, PTY resized to %dx%d (%d clients remain)",
			sessionID[:8], clientID[:8], minCols, minRows, clientCount)
		m.resizeScreen(sessionID, minRows, minCols)
		rs.runner.Resize(minRows, minCols)
	}
}

// computeMinSize returns the minimum rows and cols across all clients for a session.
// Must be called with m.mu held.
func (m *Manager) computeMinSize(sessionID string) (rows, cols uint16) {
	clients := m.clientSizes[sessionID]
	first := true
	for _, s := range clients {
		if first {
			rows, cols = s.Rows, s.Cols
			first = false
		} else {
			if s.Cols < cols {
				cols = s.Cols
			}
			if s.Rows < rows {
				rows = s.Rows
			}
		}
	}
	return
}

func (m *Manager) GetSession(sessionID string) (*database.Session, bool) {
	m.mu.RLock()
	rs, ok := m.sessions[sessionID]
	m.mu.RUnlock()

	if !ok {
		return nil, false
	}

	return rs.session, true
}

// SessionStartedFresh reports whether the live runner of a session began a new
// conversation, as opposed to resuming one after a stop or a restart.
func (m *Manager) SessionStartedFresh(sessionID string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	rs := m.sessions[sessionID]
	return rs != nil && rs.startedFresh
}

func (m *Manager) IsSessionRunning(sessionID string) bool {
	m.mu.RLock()
	_, ok := m.sessions[sessionID]
	m.mu.RUnlock()
	return ok
}

// cleanCopilotSessionErrors removes session.error lines from copilot's events.jsonl
// to prevent "Error: read EIO" from being replayed on resume.
func cleanCopilotSessionErrors(sessionID string) {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	eventsPath := filepath.Join(home, ".copilot", "session-state", sessionID, "events.jsonl")
	data, err := os.ReadFile(eventsPath)
	if err != nil {
		return
	}

	var cleaned []byte
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		if bytes.Contains(line, []byte(`"session.error"`)) {
			continue
		}
		cleaned = append(cleaned, line...)
		cleaned = append(cleaned, '\n')
	}

	if len(cleaned) != len(data) {
		os.WriteFile(eventsPath, cleaned, 0600)
	}
}

// GetSessionOutput returns the buffered output for a session
func (m *Manager) GetSessionOutput(sessionID string) ([]byte, error) {
	m.mu.RLock()
	rs, ok := m.sessions[sessionID]
	m.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}

	return rs.outputBuffer.GetAll(), nil
}

func (m *Manager) ListRunningSessions() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()

	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	return ids
}

func (m *Manager) monitorSession(sessionID string, rs *runningSession) {
	if rs.monitoredDone != nil {
		defer close(rs.monitoredDone)
	}
	err := rs.runner.Wait()
	if rs.cancel != nil {
		rs.cancel()
	}

	// If we're shutting down for restart, keep sessions as "running" in DB
	// so they can be auto-restored on next startup. If this runner was
	// replaced during a harness switch, leave the live replacement untouched.
	m.mu.Lock()
	shuttingDown := m.shuttingDown
	switching := rs.switching
	userStopped := rs.userStopped
	isCurrent := m.sessions[sessionID] == rs
	lostAgent := !exitConfirmed(rs.runner)
	if isCurrent {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()
	if switching || !isCurrent {
		return
	}
	if lostAgent {
		m.holdLaneOfLostAgent(sessionID) // before anything below releases it
	}
	claudeEffortLastScan.Delete(sessionID)
	cleanupAntigravityTempDir(rs.session, sessionID)
	if m.attention != nil {
		m.attention.Forget(sessionID)
	}

	defer m.forgetInteraction(sessionID)

	if shuttingDown {
		log.Printf("Session %s stopped for restart (preserving DB state)", sessionID)
		if m.OnSessionFlush != nil {
			m.OnSessionFlush(sessionID)
		}
		return
	}

	// Capture output snapshot BEFORE cleanup for AI evaluation
	var outputSnapshot []byte
	if rs.outputBuffer != nil {
		outputSnapshot = rs.outputBuffer.GetAll()
	}

	// Determine status: user-initiated stops are not errors
	status := "completed"
	if userStopped {
		status = "stopped"
	} else if err != nil {
		status = "error"
	}

	// Remote transport drop (Phase 7.4): a non-user error exit of a remote
	// runner is far more often an SSH drop than a process death. Give the
	// reconnect handler one shot BEFORE declaring the session dead — if it
	// accepts, the row stays "running" for the re-open path (mirrors the
	// shutdown-preserve branch above).
	if status == "error" && rs.remote && m.OnRemoteSessionDropped != nil {
		if m.OnRemoteSessionDropped(sessionID) {
			log.Printf("Session %s: remote transport dropped — reconnect handler took over (row preserved)", sessionID)
			if m.OnSessionFlush != nil {
				m.OnSessionFlush(sessionID)
			}
			return
		}
	}

	// Send exit message to terminal before cleaning up
	if rs.outputBuffer != nil {
		var exitMsg string
		switch status {
		case "error":
			exitMsg = fmt.Sprintf("\r\n\x1b[31mSession exited with error: %v\x1b[0m\r\n", err)
		case "stopped":
			exitMsg = "\r\n\x1b[33mSession stopped by user\x1b[0m\r\n"
		default:
			exitMsg = "\r\n\x1b[33mSession completed\x1b[0m\r\n"
		}
		if lostAgent {
			exitMsg += "\x1b[33mThe connection closed before the agent's exit was confirmed; it may still be running on the remote host.\x1b[0m\r\n"
		}
		rs.outputBuffer.Write([]byte(exitMsg))
		m.hub.BroadcastSessionOutput(sessionID, []byte(exitMsg))
	}

	ctx := context.Background()
	if status == "error" {
		log.Printf("Session %s ended with error: %v", sessionID, err)
	}

	m.db.EndSession(ctx, sessionID, status)
	if status == "error" {
		reason := m.terminalErrorReason(sessionID, err)
		tail := m.errorOutputTail(sessionID, outputSnapshot)
		if detailErr := m.db.SetSessionErrorDetails(ctx, sessionID, reason, tail); detailErr != nil {
			log.Printf("Session %s: failed to record error details: %v", sessionID, detailErr)
		}
		m.monitorSessionError(sessionID, reason, tail)
	}
	m.hub.BroadcastSessionStatus(sessionID, status)

	log.Printf("Session %s ended with status: %s", sessionID, status)

	// Always flush OTEL metrics regardless of how the session ended
	if m.OnSessionFlush != nil {
		m.OnSessionFlush(sessionID)
	}

	// Trigger AI evaluation for session end (skip for user-stopped sessions)
	if m.OnSessionEnd != nil && !userStopped {
		go m.OnSessionEnd(sessionID, outputSnapshot)
	}
}

func (m *Manager) checkForNotificationTriggers(sessionID string, data []byte) {
	m.feedScreen(sessionID, data)
	m.ScanOutputForAttention(sessionID, data)
	m.observeClaudeEffort(sessionID)
}

// ScanOutputForAttention runs the PTY attention sentinel over one output
// chunk and forwards detections through OnSessionAttention. It is the live
// implementation of the output-chain notification hook: every runner's
// outputHandler funnels here, and test mode injects synthetic output through
// the same entry point.
func (m *Manager) ScanOutputForAttention(sessionID string, data []byte) {
	callback := m.OnSessionAttention
	if callback == nil || m.attention == nil {
		return
	}
	for _, att := range m.attention.Feed(sessionID, data) {
		callback(sessionID, att.Kind, att.Excerpt)
	}
}

// buildMCPConfigJSON builds a JSON string for the --mcp-config CLI flag.
// It includes user-configured MCP servers from the DB plus OpenPoet's own MCP server.
// OpenPoet's MCP server is only included if the effective tool policy allows at least one tool.
// mcpToken, when non-empty, is passed to the injected mcp-serve subprocess so
// its API calls carry verified session identity.
func (m *Manager) buildMCPConfigJSON(ctx context.Context, project *database.Project, sessionID, mcpToken string) (string, error) {
	managed, err := m.db.ManagedSources(ctx, project.ID)
	if err != nil {
		return "", err
	}
	mcpServers := make(map[string]interface{})
	m.mu.RLock()
	decrypt := m.secretDecrypt
	m.mu.RUnlock()

	// Add user-configured MCP servers from DB
	servers, err := m.db.ListEnabledMCPServers(ctx)
	if err != nil {
		log.Printf("Warning: failed to list MCP servers: %v", err)
	}
	targetsWindows := project.TargetsWindows()
	for _, server := range servers {
		if managed.Excluded(server.Name) {
			continue
		}
		rawCommand, rawArgs, rawEnv := server.PartsFor(targetsWindows)
		if managed.Template(server.Name) {
			rawEnv = database.TemplateEnvironment(rawEnv)
		}
		command, args, env, decodeErr := resolveSessionMCPParts(server.Name, rawCommand, rawArgs, rawEnv, decrypt)
		if decodeErr != nil {
			return "", decodeErr
		}
		if !database.GlobalCommandRunsOn(project, command) {
			log.Printf("[MCP inject] project=%d: global MCP server %q left out, its command is a Linux path and the project runs on macOS", project.ID, server.Name)
			continue
		}

		serverConfig := map[string]interface{}{
			"command": command,
		}
		if len(args) > 0 {
			serverConfig["args"] = args
		}
		if len(env) > 0 {
			serverConfig["env"] = env
		}
		mcpServers[server.Name] = serverConfig
	}

	// Add project-specific MCP servers (override global if same name)
	projectServers, err := m.db.ListEnabledProjectMCPServers(ctx, project.ID)
	if err != nil {
		log.Printf("Warning: failed to list project MCP servers: %v", err)
	}
	for _, server := range projectServers {
		if managed.Excluded(server.Name) {
			continue
		}
		if managed.Template(server.Name) {
			server.Env = database.TemplateEnvironment(server.Env)
		}
		command, args, env, decodeErr := resolveSessionMCPParts(server.Name, server.Command, server.Args, server.Env, decrypt)
		if decodeErr != nil {
			return "", decodeErr
		}

		serverConfig := map[string]interface{}{
			"command": command,
		}
		if len(args) > 0 {
			serverConfig["args"] = args
		}
		if len(env) > 0 {
			serverConfig["env"] = env
		}
		mcpServers[server.Name] = serverConfig
	}

	// Named browser profiles replace the plain "playwright" server.
	if err := m.applyBrowserProfiles(ctx, project, mcpServers, decrypt); err != nil {
		return "", fmt.Errorf("browser profiles: %w", err)
	}

	if managed.Template("playwright") {
		delete(mcpServers, "playwright")
	}

	// Resolve effective tool policy for the project to decide whether to inject OpenPoet MCP.
	// If the project has an explicit policy, it overrides the global policy entirely.
	// If the project has no explicit policy, the global session policy is inherited.
	shouldInjectOpenPoet := false
	if m.serverAddr != "" {
		globalPolicy := mcp.ToolPolicy{Mode: "deny_all"}
		globalPolicyStr, _ := m.db.GetSetting(ctx, "mcp_tool_policy_session")
		if globalPolicyStr != "" {
			globalPolicy = mcp.ParsePolicy(globalPolicyStr)
		}
		effectivePolicy := mcp.ResolveProjectPolicy(globalPolicy, project.ToolPolicy)
		// If the project has shares configured, auto-allow the share tools in the policy.
		shares, sharesErr := m.db.ListProjectShares(ctx, project.ID)
		if sharesErr == nil && len(shares) > 0 {
			effectivePolicy = effectivePolicy.AllowTools(mcp.ShareToolNames)
		}
		// The decision tools are always allowed, so every session gets the
		// OpenPoet MCP server to put its questions in the decision queue.
		effectivePolicy = effectivePolicy.WithSessionDefaults()
		shouldInjectOpenPoet = effectivePolicy.HasTools(mcp.AllTools())
		log.Printf("[MCP inject] project=%d globalPolicy=%q projectPolicy=%q effectiveMode=%s shares=%d inject=%v",
			project.ID, globalPolicyStr, project.ToolPolicy, effectivePolicy.Mode, len(shares), shouldInjectOpenPoet)
	}

	if shouldInjectOpenPoet && m.execPath != "" {
		args := []string{"mcp-serve", "--session-id", sessionID, "--api-url", "http://" + m.serverAddr}
		entry := map[string]interface{}{
			"command": m.execPath,
			"args":    args,
		}
		// The bearer travels in the server's environment, never in its
		// arguments: an argument shows up in any process listing.
		if mcpToken != "" {
			entry["env"] = map[string]string{sessionTokenEnvVar: mcpToken}
		}
		mcpServers["openpoet"] = entry
	}

	if len(mcpServers) == 0 {
		return "", nil
	}

	config := map[string]interface{}{
		"mcpServers": mcpServers,
	}
	jsonBytes, err := json.Marshal(config)
	if err != nil {
		return "", fmt.Errorf("marshal MCP configuration: %w", err)
	}
	return string(jsonBytes), nil
}

func resolveSessionMCPParts(name, command, argsJSON, envJSON string, decrypt secretvalue.DecryptFunc) (string, []string, map[string]string, error) {
	command, err := secretvalue.Resolve(command, decrypt)
	if err != nil {
		return "", nil, nil, fmt.Errorf("resolve MCP server %q command: %w", name, err)
	}
	argsJSON, err = secretvalue.Resolve(argsJSON, decrypt)
	if err != nil {
		return "", nil, nil, fmt.Errorf("resolve MCP server %q args: %w", name, err)
	}
	envJSON, err = secretvalue.Resolve(envJSON, decrypt)
	if err != nil {
		return "", nil, nil, fmt.Errorf("resolve MCP server %q environment: %w", name, err)
	}
	var args []string
	var env map[string]string
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return "", nil, nil, fmt.Errorf("MCP server %q args are invalid", name)
		}
	}
	if strings.TrimSpace(envJSON) != "" {
		if err := json.Unmarshal([]byte(envJSON), &env); err != nil {
			return "", nil, nil, fmt.Errorf("MCP server %q environment is invalid", name)
		}
	}
	return command, args, env, nil
}

func (m *Manager) StopAll() {
	m.stopRunners()
}

// StopAllForRestart gracefully stops all sessions but preserves their "running"
// status in the database so they can be auto-restored on next startup.
func (m *Manager) StopAllForRestart() {
	m.mu.Lock()
	m.shuttingDown = true
	m.mu.Unlock()
	m.stopRunners()
}

// stopRunners stops every live agent at once, waiting a bounded time.
func (m *Manager) stopRunners() {
	m.mu.RLock()
	sessions := make(map[string]*runningSession, len(m.sessions))
	for id, rs := range m.sessions {
		sessions[id] = rs
	}
	m.mu.RUnlock()

	var wg sync.WaitGroup
	for id, rs := range sessions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			log.Printf("Stopping session: %s", id)
			if !stopWithin(id, rs.runner, rs.cancel, interruptStopWait) {
				log.Printf("[Session] %s: the agent did not exit", id)
			}
		}()
	}
	wg.Wait()
}

// SetRemoteRunnerFactory allows setting a factory function for creating remote runners
// This will be called from the handlers package to inject the remote runner implementation
type RemoteRunnerFactory func(project *database.Project, envVars map[string]string, outputHandler func([]byte), decryptFunc func(string, string) (string, error), cliArgs []string) (Runner, error)

var remoteRunnerFactory RemoteRunnerFactory

func SetRemoteRunnerFactory(factory RemoteRunnerFactory) {
	remoteRunnerFactory = factory
}

func (m *Manager) StartRemoteSession(ctx context.Context, project *database.Project, envVars map[string]string, decryptFunc func(string, string) (string, error)) (*database.Session, error) {
	backend := GetBackend(project.Backend)
	structuredRemote := (backend.Type() == BackendCodex && useCodexAppServer(project.Backend, project.BackendConfig)) ||
		useAntigravityACP(project.Backend, project.BackendConfig)
	if remoteRunnerFactory == nil && !structuredRemote {
		return nil, fmt.Errorf("remote runner factory not set")
	}
	sessionID := uuid.New().String()
	meta := sessionmeta.FromProjectConfig(project.Backend, project.BackendConfig)
	requestModel, requestEffort := takeRuntimeRequest(envVars)
	settings, settingsErr := m.resolveRuntimeSettings(ctx, project.Backend, project.BackendConfig, requestModel, requestEffort)
	if settingsErr != nil {
		return nil, settingsErr
	}
	session := &database.Session{
		ID:        sessionID,
		ProjectID: project.ID,
		Status:    "starting",
		StartTime: time.Now(),
		Backend:   project.Backend,
		Harness:   meta.Harness,
	}
	applyResolvedSettings(session, backend.Type(), settings)

	if err := m.db.CreateSession(ctx, session); err != nil {
		return nil, fmt.Errorf("failed to create session: %w", err)
	}

	if envVars == nil {
		envVars = make(map[string]string)
	}

	// Build backend-agnostic session config
	cfg := &SessionConfig{
		SessionID:           sessionID,
		ServerAddr:          m.serverAddr,
		ExecPath:            m.execPath,
		BackendConfig:       sessionmeta.ApplyRuntimeValues(project.BackendConfig, settings.Model, settings.Effort),
		OnEffectiveSettings: m.effectiveSettingsRecorder(sessionID),
	}

	// Extract special env vars set by API handler
	if prompt, ok := envVars["OPENPOET_APPEND_SYSTEM_PROMPT"]; ok && prompt != "" {
		cfg.AppendSystemPrompt = prompt
		delete(envVars, "OPENPOET_APPEND_SYSTEM_PROMPT")
	}
	if v, ok := envVars["OPENPOET_DANGEROUSLY_SKIP_PERMISSIONS"]; ok && v == "true" {
		cfg.DangerouslySkipPermissions = true
		delete(envVars, "OPENPOET_DANGEROUSLY_SKIP_PERMISSIONS")
	}
	// Remote lanes (Phase 7.3): persist the lane like the local path does, and
	// run the session inside it by handing the runner a shallow project copy
	// whose Path IS the lane (the runner cds to project.Path on the SSH host).
	if workDir, ok := envVars["OPENPOET_WORKDIR"]; ok && workDir != "" {
		if err := m.db.UpdateSessionWorkspace(ctx, sessionID, envVars["OPENPOET_WORKSPACE_ID"], workDir); err != nil {
			log.Printf("[Session] failed to persist workspace for remote %s: %v", sessionID, err)
		}
		laneProject := *project
		laneProject.Path = workDir
		project = &laneProject
	}
	delete(envVars, "OPENPOET_WORKDIR")
	delete(envVars, "OPENPOET_WORKSPACE_ID")

	// Mint per-session credentials and persist their digests before wiring in.
	m.mintSessionCredentials(ctx, sessionID, cfg)

	// Build MCP config
	mcpConfig, configErr := m.buildMCPConfigJSON(ctx, project, sessionID, cfg.MCPToken)
	if configErr != nil {
		return nil, m.failSession(ctx, sessionID, fmt.Errorf("build MCP configuration: %w", configErr))
	}
	cfg.MCPConfigJSON = mcpConfig

	// Let the backend build its CLI args and env vars
	cliArgs := backend.BuildCLIArgs(cfg)
	for k, v := range backend.BuildEnvVars(cfg) {
		envVars[k] = v
	}

	// Create output buffer (1MB max)
	outputBuffer := NewOutputBuffer(1024 * 1024)

	m.resetScreen(sessionID, 48, 164)
	dumper := newPTYDumper(sessionID, "remote")
	outputHandler := func(data []byte) {
		dumper.write(data)
		outputBuffer.Write(data)
		m.hub.BroadcastSessionOutput(sessionID, data)
		m.checkForNotificationTriggers(sessionID, data)
	}

	var runner Runner
	var err error
	if backend.Type() == BackendCodex && useCodexAppServer(project.Backend, project.BackendConfig) {
		runner, err = NewRemoteCodexRunner(project, envVars, outputHandler, cfg, m.db, m.hub, decryptFunc)
	} else if useAntigravityACP(project.Backend, project.BackendConfig) {
		runner, err = NewRemoteAntigravityACPRunner(project, envVars, outputHandler, cliArgs, cfg, m.db, m.hub, decryptFunc)
	} else {
		if backend.Type() == BackendCodex && cfg.MCPConfigJSON != "" {
			envVars["OPENPOET_MCP_CONFIG_JSON"] = cfg.MCPConfigJSON
		}
		runner, err = remoteRunnerFactory(project, envVars, outputHandler, decryptFunc, cliArgs)
	}

	if err != nil {
		return nil, m.failSession(ctx, sessionID, fmt.Errorf("failed to create remote runner: %w", err))
	}

	sessionCtx, cancel := context.WithCancel(context.Background())
	rs := &runningSession{
		session:      session,
		runner:       runner,
		cancel:       cancel,
		output:       make(chan []byte, 100),
		outputBuffer: outputBuffer,
		remote:       true,
		startedFresh: true,
	}

	m.mu.Lock()
	m.sessions[sessionID] = rs
	m.mu.Unlock()

	if err := m.startManagedRunner(sessionCtx, project, session, runner, false); err != nil {
		m.mu.Lock()
		delete(m.sessions, sessionID)
		m.mu.Unlock()
		m.discardRunner(sessionID, runner, cancel, err)
		return nil, m.failSession(ctx, sessionID, fmt.Errorf("failed to start remote runner: %w", err))
	}

	session.Status = "running"
	m.db.UpdateSessionStatus(ctx, sessionID, "running")
	m.hub.BroadcastSessionStatus(sessionID, "running")
	go m.monitorStarted(sessionID)
	if backend.Type() == BackendCodex && !useCodexAppServer(project.Backend, project.BackendConfig) {
		if discoverer, ok := runner.(CodexProviderSessionIDDiscoverer); ok {
			go m.captureCodexProviderSessionIDFromDiscoverer(sessionCtx, sessionID, project.Path, session.StartTime, discoverer)
		}
	}
	if backend.Type() == BackendOpenCode {
		if discoverer, ok := runner.(OpenCodeProviderSessionIDDiscoverer); ok {
			go m.captureOpenCodeProviderSessionIDFromDiscoverer(sessionCtx, sessionID, project.Path, session.StartTime, discoverer)
		}
	}

	go m.monitorSession(sessionID, rs)

	return session, nil
}

func (m *Manager) startWithLaunchPolicy(ctx context.Context, project *database.Project, runner Runner) error {
	if err := m.applyLaunchPolicy(ctx, project, runner); err != nil {
		return err
	}
	return runner.Start(ctx)
}

// startManagedRunner applies the launch policy before startRunner, which binds
// an SSH launch to its durable record and starts the runner.
func (m *Manager) startManagedRunner(ctx context.Context, project *database.Project, sess *database.Session, runner Runner, restart bool) error {
	if err := m.applyLaunchPolicy(ctx, project, runner); err != nil {
		return err
	}
	return m.startRunner(ctx, sess, runner, restart)
}

// applyLaunchPolicy refuses a launch the project's protected sources do not
// allow, and tells the runner what it must still check. It starts nothing.
func (m *Manager) applyLaunchPolicy(ctx context.Context, project *database.Project, runner Runner) error {
	managed, err := m.db.ManagedSources(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("check launch policy: %w", err)
	}
	var registered string
	if len(managed) > 0 {
		if err := m.db.GetContext(ctx, &registered, "SELECT path FROM projects WHERE id=?", project.ID); err != nil {
			return database.ErrUnsafeConfig
		}
	}
	switch r := runner.(type) {
	case *LocalRunner:
		r.privateLaunch = len(managed) > 0
		if r.privateLaunch {
			if e := r.checkPlatform(runtime.GOOS); e != nil {
				return e
			}
			home, e := os.UserHomeDir()
			if e != nil {
				return database.ErrUnsafeConfig
			}
			for _, dir := range []string{home, r.envVars["HOME"], r.envVars["CLAUDE_CONFIG_DIR"]} {
				if dir == "" {
					continue
				}
				if !filepath.IsAbs(dir) {
					dir = filepath.Join(r.workDir, dir)
				}
				raw, err := os.ReadFile(filepath.Join(dir, ".claude.json"))
				if managed.CheckWorkspaceConfig([]string{r.workDir, registered}, raw, err, filepath.EvalSymlinks) != nil {
					return database.ErrUnsafeConfig
				}
			}
			if e := managed.CheckConfig(os.ReadFile(filepath.Join(r.workDir, ".mcp.json"))); e != nil {
				return e
			}
		}
	case *RemoteRunner:
		r.registeredRoot = registered
		r.protectedSources = managed
		r.privateLaunch = len(managed) > 0
	default:
		if len(managed) > 0 {
			return fmt.Errorf("protected launch unsupported for this runner")
		}
	}
	return nil
}
