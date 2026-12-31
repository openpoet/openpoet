package session

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"openpoet/internal/acp"
	"openpoet/internal/agyterms"
	"openpoet/internal/database"
	"openpoet/internal/websocket"
)

// AntigravityACPRunner drives `agy acp` over the Agent Client Protocol and
// renders the session the way CodexRunner renders `codex app-server`: a
// line-input terminal, a structured transcript in codex_transcript_events and
// the codex_state/codex_transcript websocket messages, so the structured view
// serves both. Approvals and questions go through /api/hooks/permission; turn
// boundaries are synthesized as mode_changed/Stop hooks.
//
// The robustness rules come from bugs T3 Code fixed in its agy integration
// (pingdotgg/t3code, cited per rule below and in internal/acp).
type AntigravityACPRunner struct {
	workDir       string
	envVars       map[string]string
	args          []string
	outputHandler func([]byte)
	cfg           *SessionConfig
	agy           AntigravityConfig
	db            *database.DB
	hub           *websocket.Hub

	// Timings, shortened by tests.
	initTimeout   time.Duration
	callTimeout   time.Duration
	cancelGrace   time.Duration
	idleWatchdog  time.Duration
	watchdogEvery time.Duration
	busyRetry     time.Duration

	terminalMu sync.Mutex

	mu     sync.Mutex
	launch agyLauncher
	remote bool
	// mcpRelay serves this host's stdio MCP servers (OpenPoet's own) to agy
	// on an SSH host; nil for a local session or when the tunnel failed.
	mcpRelay               *mcpStdioRelay
	proc                   *agyProcess
	exit                   *remoteExit // nil for a local agent
	stdin                  io.WriteCloser
	conn                   *acp.Conn
	ctx                    context.Context
	cancel                 context.CancelFunc
	done                   chan struct{}
	exitErr                error
	exitReason             string
	initialized            bool
	shuttingDown           bool
	replaying              bool
	providerSessionID      string
	agentVersion           string
	configOptions          []acp.ConfigOption
	modes                  *acp.SessionModes
	currentMode            string
	commands               []agyCommand
	sessionTitle           string
	pendingPreamble        string
	inflightPreamble       string
	inflightPreambleTurnID string
	staging                bool
	transcriptRetired      bool
	stagingEvents          []codexTranscriptEvent

	// Turn state. A turn is open while prompts are in flight (a second
	// prompt steers the running turn) or while the agent works on its own
	// after a prompt ended (a scheduled wake or a command it awaited).
	inflight        int
	background      bool
	turnSeq         int
	activeTurnID    string
	turnDone        chan struct{}
	cancelRequested bool
	turnFailed      bool
	// agentTail holds the end of the turn's assistant text, where agy puts
	// an account-suspension notice (it can arrive split across chunks).
	agentTail string
	// suspended is set once Google answered that Antigravity is suspended
	// on this account: no prompt is sent after that.
	suspended    bool
	lastActivity time.Time
	asks         map[string]*agyPendingAsk
	tools        map[string]*agyToolState

	// Terminal input.
	inputBuffer      []rune
	inputLineVisible bool
	inputPasting     bool
	lastStreamKind   string

	// Transcript and status.
	transcriptSeq     int
	transcript        []codexTranscriptEvent
	transcriptStreams map[string]int
	turnTranscriptSeq int
	turnPrompt        string
	phase             string
	detail            string
	lastInputTokens   float64
	lastOutputTokens  float64
	contextUsed       float64
	contextSize       float64
	stderrTail        []string
	unknownUpdates    []string

	turnHooksOnce sync.Once
	turnHooks     chan map[string]interface{}
}

type agyCommand struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Hint        string `json:"hint,omitempty"`
}

// agyPendingAsk is a permission or question request of the agent waiting
// for the user. It is answered once: by the user, or with "cancelled" when
// the turn is cancelled (ACP requires pending requests to be answered).
type agyPendingAsk struct {
	once    sync.Once
	respond func(result interface{})
	cancel  func()
}

func (a *agyPendingAsk) answer(result interface{}) {
	a.once.Do(func() { a.respond(result) })
}

var agyACPMinVersion = [3]int{1, 5, 1}

const agyACPPromptANSI = "\x1b[36mOpenPoet Antigravity>\x1b[0m "

// NewAntigravityACPRunner builds the runner; args are the `agy acp ...`
// arguments from AntigravityBackend.BuildCLIArgs.
func NewAntigravityACPRunner(workDir string, envVars map[string]string, outputHandler func([]byte), args []string, cfg *SessionConfig, db *database.DB, hub *websocket.Hub) (*AntigravityACPRunner, error) {
	if _, err := os.Stat(workDir); err != nil {
		return nil, fmt.Errorf("work directory does not exist: %s", workDir)
	}
	return newAntigravityACPRunner(workDir, envVars, outputHandler, args, cfg, db, hub), nil
}

func newAntigravityACPRunner(workDir string, envVars map[string]string, outputHandler func([]byte), args []string, cfg *SessionConfig, db *database.DB, hub *websocket.Hub) *AntigravityACPRunner {
	raw := ""
	if cfg != nil {
		raw = cfg.BackendConfig
	}
	return &AntigravityACPRunner{
		workDir:       workDir,
		envVars:       envVars,
		args:          append([]string(nil), args...),
		outputHandler: outputHandler,
		cfg:           cfg,
		agy:           parseAntigravityConfig(raw),
		db:            db,
		hub:           hub,
		initTimeout:   90 * time.Second, // the first launch unpacks agy's runtime
		callTimeout:   30 * time.Second,
		cancelGrace:   15 * time.Second, // t3code: cancel waits for the prompt, then kills
		idleWatchdog:  15 * time.Minute, // t3code: inactivity watchdog
		watchdogEvery: 30 * time.Second,
		busyRetry:     1500 * time.Millisecond,
		done:          make(chan struct{}),
		asks:          make(map[string]*agyPendingAsk),
		tools:         make(map[string]*agyToolState),
		staging:       cfg != nil && cfg.Staging,
	}
}

// IsTurnActive reports whether Antigravity currently has an active turn or
// pending approval/question request.
func (r *AntigravityACPRunner) IsTurnActive() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activeTurnID != "" || r.inflight > 0 || len(r.asks) > 0
}

// RetireTranscript stops this runner from recording transcript rows.
func (r *AntigravityACPRunner) RetireTranscript() {
	r.mu.Lock()
	r.transcriptRetired = true
	r.mu.Unlock()
}

// ResumeTranscript undoes RetireTranscript: the runner was not replaced.
func (r *AntigravityACPRunner) ResumeTranscript() {
	r.mu.Lock()
	r.transcriptRetired = false
	r.mu.Unlock()
}

// CommitStaging transitions a staged Antigravity runner to live mode, flushing
// buffered transcript rows and publishing its state.
func (r *AntigravityACPRunner) CommitStaging() {
	r.mu.Lock()
	if !r.staging {
		r.mu.Unlock()
		return
	}
	r.staging = false
	buffered := append([]codexTranscriptEvent(nil), r.stagingEvents...)
	r.stagingEvents = nil
	r.mu.Unlock()
	for _, ev := range buffered {
		r.persistTranscriptEvent(ev)
		r.publishTranscript(ev)
	}
	r.publishState()
}

// ---------------------------------------------------------------------------
// Runner interface

// agyProcess is a running `agy acp`, local or over SSH.
type agyProcess struct {
	stdin  io.WriteCloser
	stdout io.Reader
	stderr io.Reader
	wait   func() error
	// signal sends SIGTERM/SIGKILL to agy and what it started.
	signal func(sig syscall.Signal)
	pid    int
	// cleanup releases what the launch holds (the SSH connection).
	cleanup func()
	// abort ends the process or its transport at once, waiting for nothing.
	abort func()
}

// agyLauncher starts agy; label names it in the startup message.
type agyLauncher func(r *AntigravityACPRunner) (proc *agyProcess, label string, err error)

func launchLocalAgy(r *AntigravityACPRunner) (*agyProcess, string, error) {
	binary, err := r.resolveBinaryPath()
	if err != nil {
		r.write([]byte((&AntigravityBackend{}).NotFoundMessage()))
		return nil, "", err
	}
	cmd := exec.Command(binary, r.args...)
	cmd.Dir = r.workDir
	cmd.Env = r.buildEnv()
	// Own process group: agy starts MCP servers and commands; Stop ends them all.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", fmt.Errorf("agy stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, "", fmt.Errorf("agy stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, "", fmt.Errorf("agy stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, "", fmt.Errorf("start agy acp: %w", err)
	}
	return &agyProcess{
		stdin: stdin, stdout: stdout, stderr: stderr,
		wait: cmd.Wait,
		signal: func(sig syscall.Signal) {
			if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil {
				_ = cmd.Process.Signal(sig)
			}
		},
		abort: func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) },
		pid:   cmd.Process.Pid,
	}, binary, nil
}

func (r *AntigravityACPRunner) Start(ctx context.Context) error {
	r.mu.Lock()
	if r.initialized || r.proc != nil {
		r.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(context.Background())
	r.ctx, r.cancel = runCtx, cancel
	r.mu.Unlock()

	// A reopened session gets its saved history back first.
	r.loadPersistedTranscript(ctx)
	launch := r.launch
	if launch == nil {
		launch = launchLocalAgy
	}
	proc, label, err := launch(r)
	if err != nil {
		close(r.done)
		return err
	}
	r.write([]byte(fmt.Sprintf("\x1b[90mStarting Antigravity (ACP) from: %s\r\nWorking directory: %s\x1b[0m\r\n\r\n", label, r.workDir)))
	conn := acp.NewConn(proc.stdout, proc.stdin, acp.Handler{
		Notification: r.handleNotification,
		Request:      r.handleRequest,
	})
	r.mu.Lock()
	r.proc, r.stdin, r.conn = proc, proc.stdin, conn
	r.mu.Unlock()

	go r.readStderr(proc.stderr)
	go func() {
		waitErr := proc.wait()
		if proc.cleanup != nil {
			proc.cleanup()
		}
		r.finishProcess(waitErr)
	}()

	if err := r.setup(ctx); err != nil {
		r.write([]byte(fmt.Sprintf("\r\n\x1b[31m%v\x1b[0m\r\n", err)))
		r.mu.Lock()
		r.exitReason = err.Error()
		r.mu.Unlock()
		_ = r.Stop()
		return err
	}

	r.mu.Lock()
	r.initialized = true
	r.lastActivity = time.Now()
	r.mu.Unlock()
	go r.watchdog()
	r.writePrompt()
	r.setPhase("idle", "Waiting for instructions")
	return nil
}

func (r *AntigravityACPRunner) Stop() error {
	r.mu.Lock()
	if r.shuttingDown {
		r.mu.Unlock()
		return nil
	}
	r.shuttingDown = true
	proc, stdin, conn := r.proc, r.stdin, r.conn
	sid, active := r.providerSessionID, r.inflight > 0
	r.mu.Unlock()

	r.cancelPendingAsks()
	if conn != nil && active && sid != "" {
		_ = conn.Notify("session/cancel", map[string]string{"sessionId": sid})
	}
	if stdin != nil {
		_ = stdin.Close()
	}
	if proc != nil {
		proc.signal(syscall.SIGTERM)
		select {
		case <-r.done:
		case <-time.After(3 * time.Second):
			proc.signal(syscall.SIGKILL)
			if proc.cleanup != nil {
				proc.cleanup()
			}
		}
	}
	if r.cancel != nil {
		r.cancel()
	}
	return nil
}

// Kill ends agy, or drops its SSH connection, without the messages Stop sends
// it: they block when agy no longer reads.
func (r *AntigravityACPRunner) Kill() {
	r.mu.Lock()
	r.shuttingDown = true
	proc := r.proc
	r.mu.Unlock()
	if proc != nil && proc.abort != nil {
		proc.abort()
	}
}

func (r *AntigravityACPRunner) ExitConfirmed() bool { return r.exit == nil || r.exit.ExitConfirmed() }
func (r *AntigravityACPRunner) LeftoversGone() bool { return r.exit != nil && r.exit.LeftoversGone() }
func (r *AntigravityACPRunner) StopLeftoversOnStart() {
	if r.exit != nil {
		r.exit.StopLeftoversOnStart()
	}
}

func (r *AntigravityACPRunner) Resize(rows, cols uint16) error { return nil }

// Wait blocks until agy exits. An exit nobody asked for is an error, so the
// manager marks the session failed with the reason.
func (r *AntigravityACPRunner) Wait() error {
	<-r.done
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.exitErr
}

func (r *AntigravityACPRunner) PID() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.proc != nil {
		return r.proc.pid
	}
	return 0
}

func (r *AntigravityACPRunner) Done() <-chan struct{} { return r.done }

// ProviderSessionID is agy's conversation id ("" before session/new).
func (r *AntigravityACPRunner) ProviderSessionID() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.providerSessionID
}

func (r *AntigravityACPRunner) finishProcess(waitErr error) {
	r.mu.Lock()
	stopping := r.shuttingDown
	reason := r.exitReason
	r.mu.Unlock()
	r.cancelPendingAsks()
	if !stopping || reason != "" {
		detail := r.stderrSummary()
		if reason == "" {
			reason = "agy acp exited unexpectedly"
			if waitErr != nil {
				reason += " (" + waitErr.Error() + ")"
			} else {
				reason += " (exit code 0)"
			}
		}
		if detail != "" {
			reason += ": " + detail
		}
		exitErr := errors.New(reason)
		log.Printf("[antigravity] session %s: %v", r.sessionLabel(), exitErr)
		r.mu.Lock()
		r.exitErr = exitErr
		r.mu.Unlock()
		if !stopping {
			r.write([]byte(fmt.Sprintf("\r\n\x1b[31m%v\x1b[0m\r\n", exitErr)))
		}
	}
	r.mu.Lock()
	open := r.activeTurnID != ""
	turnID := r.activeTurnID
	r.activeTurnID, r.inflight, r.background = "", 0, false
	done := r.turnDone
	r.turnDone = nil
	r.mu.Unlock()
	if done != nil {
		close(done)
	}
	if open {
		r.postTurnStopped(turnID, "failed")
	}
	close(r.done)
}

func (r *AntigravityACPRunner) sessionLabel() string {
	if r.cfg == nil {
		return ""
	}
	return r.cfg.SessionID
}

func (r *AntigravityACPRunner) resolveBinaryPath() (string, error) {
	if r.agy.BinaryPath != "" {
		return expandCodexHome(r.agy.BinaryPath), nil
	}
	return exec.LookPath("agy")
}

func (r *AntigravityACPRunner) buildEnv() []string {
	set := make(map[string]string)
	for _, entry := range os.Environ() {
		if i := strings.IndexByte(entry, '='); i > 0 {
			set[entry[:i]] = entry[i+1:]
		}
	}
	for k, v := range r.envVars {
		set[k] = expandCodexHome(v)
	}
	out := make([]string, 0, len(set))
	for k, v := range set {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

func (r *AntigravityACPRunner) readStderr(stderr io.Reader) {
	scanner := bufio.NewScanner(stderr)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		log.Printf("[antigravity] %s stderr: %s", r.sessionLabel(), acp.TruncateHead(line, 2000))
		r.mu.Lock()
		r.stderrTail = append(r.stderrTail, acp.TruncateHead(line, 500))
		if len(r.stderrTail) > 5 {
			r.stderrTail = r.stderrTail[len(r.stderrTail)-5:]
		}
		r.mu.Unlock()
	}
}

func (r *AntigravityACPRunner) stderrSummary() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.stderrTail, " | ")
}

// ---------------------------------------------------------------------------
// Session setup

func (r *AntigravityACPRunner) call(ctx context.Context, method string, params, result interface{}) error {
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	if conn == nil {
		return acp.ErrClosed
	}
	return conn.Call(ctx, method, params, result)
}

func (r *AntigravityACPRunner) setup(ctx context.Context) error {
	initCtx, cancel := context.WithTimeout(ctx, r.initTimeout)
	defer cancel()

	var init acp.InitializeResult
	err := r.call(initCtx, "initialize", acp.InitializeParams{
		ProtocolVersion: 1,
		ClientCapabilities: acp.ClientCapabilities{
			// Reads only: advertising writes swaps agy's diff edits for
			// whole-file writes (t3code 4432fbef71).
			// Over SSH the files are on the remote host, not here.
			FS:          acp.FSCapabilities{ReadTextFile: !r.remote},
			Elicitation: map[string]interface{}{"form": map[string]interface{}{}},
		},
		ClientInfo: acp.ClientInfo{Name: "openpoet", Title: "OpenPoet", Version: "0.1.0"},
	}, &init)
	if err != nil {
		return fmt.Errorf("agy acp initialize: %w", err)
	}
	version := init.Agent().Version
	r.mu.Lock()
	r.agentVersion = version
	r.mu.Unlock()
	if p := acp.ParseVersion(version); p != [3]int{} && !acp.VersionAtLeast(version, agyACPMinVersion) {
		return fmt.Errorf("agy %s is too old for ACP sessions (need 1.5.1 or later): run `agy update`", version)
	}

	method := r.authMethod()
	if err := r.call(initCtx, "authenticate", map[string]string{"methodId": method}, nil); err != nil {
		if acp.ClassifyError(err) == acp.ErrorAuthRequired {
			return antigravitySignInError(err)
		}
		// An agy that needs no explicit authenticate may refuse the call;
		// session/new reports a real sign-in problem.
		log.Printf("[antigravity] %s authenticate(%s): %v", r.sessionLabel(), method, err)
	}

	if err := r.openSession(initCtx, init); err != nil {
		if acp.ClassifyError(err) == acp.ErrorAuthRequired {
			return antigravitySignInError(err)
		}
		return err
	}
	r.applyConfiguredSettings(initCtx)
	r.reportEffectiveSettings()
	return nil
}

func antigravitySignInError(err error) error {
	return fmt.Errorf("Antigravity is not signed in (%v). Sign in once on this host with `agy` (or `agy acp --login`), or set GEMINI_API_KEY in the OpenPoet service environment with backend_config auth_method \"gemini-api-key\", then start the session again", err)
}

func (r *AntigravityACPRunner) authMethod() string {
	if r.agy.AuthMethod != "" {
		return r.agy.AuthMethod
	}
	if strings.TrimSpace(r.envValue("GEMINI_API_KEY")) != "" {
		return "gemini-api-key"
	}
	return "oauth-personal"
}

func (r *AntigravityACPRunner) envValue(key string) string {
	if v, ok := r.envVars[key]; ok {
		return v
	}
	return os.Getenv(key)
}

// openSession resumes the session's agy conversation when there is one
// (session/resume when advertised, else session/load) and starts a new one
// otherwise or when resuming fails.
func (r *AntigravityACPRunner) openSession(ctx context.Context, init acp.InitializeResult) error {
	caps := init.Caps()
	mcpServers := r.mcpServers()
	prior := ""
	reopen := false
	if r.cfg != nil {
		prior = strings.TrimSpace(r.cfg.ProviderSessionID)
		reopen = r.cfg.IsReopen
	}

	var result acp.SessionResult
	opened := ""
	if reopen && prior != "" {
		params := acp.ResumeSessionParams{SessionID: prior, CWD: r.workDir, MCPServers: mcpServers}
		var err error
		switch {
		case caps.SessionCapabilities.SupportsResume():
			err = r.call(ctx, "session/resume", params, &result)
		case caps.LoadSession:
			// session/load replays the conversation as updates; the
			// transcript is already in the database.
			r.mu.Lock()
			r.replaying = true
			r.mu.Unlock()
			err = r.call(ctx, "session/load", params, &result)
			r.mu.Lock()
			r.replaying = false
			r.mu.Unlock()
		default:
			err = errors.New("agy advertises neither session/resume nor session/load")
		}
		if err == nil {
			opened = prior
			r.addTranscriptBlock("status", "Resumed Antigravity conversation "+prior+".", "Antigravity", "", "complete")
		} else {
			if acp.ClassifyError(err) == acp.ErrorAuthRequired {
				return err
			}
			r.writeWarning("Could not resume the Antigravity conversation; starting a new one", err.Error())
		}
	}
	handoffPrompt := ""
	handoffPending := false
	if r.cfg != nil {
		handoffPending = r.cfg.HandoffPending
		// A reopened conversation already has the prompt; a new one started
		// because the old one could not be resumed does not.
		if !reopen || handoffPending || opened == "" {
			handoffPrompt = strings.TrimSpace(r.cfg.AppendSystemPrompt)
		}
	}
	if opened != "" && handoffPending && handoffPrompt != "" {
		// Resuming an idle Antigravity conversation before the first turn was
		// accepted: restore the inline preamble so restarting OpenPoet does not
		// drop the pending handoff context.
		r.mu.Lock()
		r.pendingPreamble = neutralizeAgySlashCommands(handoffPrompt)
		r.mu.Unlock()
	}
	if opened == "" {
		params := acp.NewSessionParams{CWD: r.workDir, MCPServers: mcpServers}
		if handoffPrompt != "" {
			if agyAppendsSystemPrompt(caps) {
				params.Meta, _ = json.Marshal(map[string]interface{}{
					"antigravity": map[string]interface{}{"systemPrompt": map[string]interface{}{"append": handoffPrompt}},
				})
			} else {
				r.mu.Lock()
				r.pendingPreamble = neutralizeAgySlashCommands(handoffPrompt)
				r.mu.Unlock()
			}
		}
		result = acp.SessionResult{}
		if err := r.call(ctx, "session/new", params, &result); err != nil {
			return fmt.Errorf("agy session/new: %w", err)
		}
		opened = strings.TrimSpace(result.SessionID)
		if opened == "" {
			return errors.New("agy session/new returned no session id")
		}
	}

	r.mu.Lock()
	r.providerSessionID = opened
	if len(result.ConfigOptions) > 0 {
		r.configOptions = result.ConfigOptions
	}
	if result.Modes != nil {
		r.modes = result.Modes
		r.currentMode = result.Modes.CurrentModeID
	}
	if mode, ok := acp.FindConfigOption(r.configOptions, "", "mode"); ok && mode.Current() != "" {
		r.currentMode = mode.Current()
	}
	muted := r.staging || r.transcriptRetired
	r.mu.Unlock()
	if !muted && r.db != nil && r.cfg != nil {
		if err := r.db.UpdateSessionProviderSessionID(context.Background(), r.cfg.SessionID, opened); err != nil {
			log.Printf("[antigravity] %s: persist provider session id: %v", r.sessionLabel(), err)
		}
	}
	r.publishState()
	return nil
}

// agyAppendsSystemPrompt reports whether agy takes a system prompt addition
// in session _meta (agentCapabilities._meta.antigravity.systemPrompt.append).
func agyAppendsSystemPrompt(caps acp.AgentCapabilities) bool {
	var meta struct {
		Antigravity struct {
			SystemPrompt struct {
				Append bool `json:"append"`
			} `json:"systemPrompt"`
		} `json:"antigravity"`
	}
	if len(caps.Meta) == 0 || json.Unmarshal(caps.Meta, &meta) != nil {
		return false
	}
	return meta.Antigravity.SystemPrompt.Append
}

// mcpServers turns the session's MCP config into ACP stdio servers. agy's
// ACP server takes stdio servers only (t3code: mcpCapabilities.http is not
// honoured), so URL servers are skipped with a warning. On an SSH host,
// OpenPoet's own server runs here and reaches agy through mcpRelay.
func (r *AntigravityACPRunner) mcpServers() []acp.MCPServerStdio {
	servers := []acp.MCPServerStdio{}
	if r.cfg == nil || !r.agy.EnableMCP || strings.TrimSpace(r.cfg.MCPConfigJSON) == "" {
		return servers
	}
	var parsed struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
			URL     string            `json:"url"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(r.cfg.MCPConfigJSON), &parsed); err != nil {
		r.writeWarning("MCP config ignored", err.Error())
		return servers
	}
	names := make([]string, 0, len(parsed.MCPServers))
	for name := range parsed.MCPServers {
		names = append(names, name)
	}
	sort.Strings(names)
	var skipped []string
	for _, name := range names {
		s := parsed.MCPServers[name]
		if strings.TrimSpace(s.Command) == "" {
			if s.URL != "" {
				skipped = append(skipped, name)
			}
			continue
		}
		local := r.remote && r.cfg.ExecPath != "" && s.Command == r.cfg.ExecPath
		r.mu.Lock()
		relay := r.mcpRelay
		r.mu.Unlock()
		if local && relay == nil {
			// OpenPoet's own MCP server is a binary on this host; without
			// the reverse tunnel agy on the SSH host cannot start it.
			skipped = append(skipped, name)
			continue
		}
		env := make([]acp.EnvVariable, 0, len(s.Env))
		keys := make([]string, 0, len(s.Env))
		for k := range s.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			env = append(env, acp.EnvVariable{Name: k, Value: s.Env[k]})
		}
		args := s.Args
		if args == nil {
			args = []string{}
		}
		server := acp.MCPServerStdio{Name: name, Command: s.Command, Args: args, Env: env}
		if local {
			// agy starts a relay command that reaches it through the tunnel.
			server = relay.add(server)
		}
		servers = append(servers, server)
	}
	if len(skipped) > 0 {
		r.writeWarning("MCP servers agy acp cannot reach (HTTP, or local to OpenPoet on a remote project) were not passed", strings.Join(skipped, ", "))
	}
	return servers
}

// ---------------------------------------------------------------------------
// Model, effort and mode

var errAgyOptionUnsupported = errors.New("agy does not offer this setting")

func (r *AntigravityACPRunner) applyConfiguredSettings(ctx context.Context) {
	try := func(label string, err error) {
		if err == nil {
			return
		}
		// A value agy refuses is skipped; the session runs agy's default.
		r.writeWarning("Antigravity "+label+" not applied", err.Error())
	}
	effort := r.agy.ReasoningEffort
	if r.agy.Model != "" {
		slugEffort, err := r.setModel(ctx, r.agy.Model)
		try("model", err)
		if effort == "" {
			effort = slugEffort
		}
	}
	if effort != "" {
		try("effort", r.setOption(ctx, "", "thought_level", effort))
	}
	if r.agy.Mode != "" && r.agy.Mode != "default" {
		try("mode", r.setMode(ctx, r.agy.Mode))
	}
}

// setOption sets a session config option found by id or category to want
// (matched case-insensitively, sent in the agent's spelling).
func (r *AntigravityACPRunner) setOption(ctx context.Context, id, category, want string) error {
	r.mu.Lock()
	opt, ok := acp.FindConfigOption(r.configOptions, id, category)
	sid := r.providerSessionID
	r.mu.Unlock()
	if !ok {
		return errAgyOptionUnsupported
	}
	value, ok := opt.HasValue(want)
	if !ok {
		values := make([]string, 0)
		for _, v := range opt.Values() {
			values = append(values, v.Value)
		}
		return fmt.Errorf("%w: %q is not offered by agy (available: %s)", ErrInvalidSessionSetting, want, strings.Join(values, ", "))
	}
	if strings.EqualFold(opt.Current(), value) {
		return nil
	}
	callCtx, cancel := context.WithTimeout(ctx, r.callTimeout)
	defer cancel()
	var result acp.SetConfigOptionResult
	err := r.call(callCtx, "session/set_config_option", acp.SetConfigOptionParams{SessionID: sid, ConfigID: opt.ID, Value: value}, &result)
	if err != nil {
		if acp.ClassifyError(err) == acp.ErrorInvalidParams {
			return fmt.Errorf("%w: agy refused %s=%q: %v", ErrInvalidSessionSetting, opt.ID, value, err)
		}
		return err
	}
	r.mu.Lock()
	if len(result.ConfigOptions) > 0 {
		r.configOptions = result.ConfigOptions
	} else {
		r.configOptions = withCurrentValue(r.configOptions, opt.ID, value)
	}
	if category == "mode" || opt.Category == "mode" {
		r.currentMode = value
	}
	r.mu.Unlock()
	r.publishState()
	return nil
}

func withCurrentValue(options []acp.ConfigOption, id, value string) []acp.ConfigOption {
	out := append([]acp.ConfigOption(nil), options...)
	encoded, _ := json.Marshal(value)
	for i := range out {
		if out[i].ID == id {
			out[i].CurrentValue = encoded
		}
	}
	return out
}

// setMode changes agy's mode (default, accept-edits, plan, ...): the mode
// config option when agy lists one, else session/set_mode.
func (r *AntigravityACPRunner) setMode(ctx context.Context, mode string) error {
	err := r.setOption(ctx, "", "mode", mode)
	if !errors.Is(err, errAgyOptionUnsupported) {
		return err
	}
	r.mu.Lock()
	modes := r.modes
	sid := r.providerSessionID
	r.mu.Unlock()
	if modes == nil {
		return errAgyOptionUnsupported
	}
	modeID := ""
	for _, m := range modes.AvailableModes {
		if strings.EqualFold(m.ID, mode) {
			modeID = m.ID
		}
	}
	if modeID == "" {
		return fmt.Errorf("%w: mode %q is not offered by agy", ErrInvalidSessionSetting, mode)
	}
	callCtx, cancel := context.WithTimeout(ctx, r.callTimeout)
	defer cancel()
	if err := r.call(callCtx, "session/set_mode", map[string]string{"sessionId": sid, "modeId": modeID}, nil); err != nil {
		return err
	}
	r.mu.Lock()
	r.currentMode = modeID
	r.mu.Unlock()
	r.publishState()
	return nil
}

// SetModel, SetEffort and SetMode change the running session (manager
// SetSessionModel/SetSessionEffort and the structured view).
func (r *AntigravityACPRunner) SetModel(ctx context.Context, model string) error {
	slugEffort, err := r.setModel(ctx, model)
	if err != nil {
		return r.settingError("model", err)
	}
	if slugEffort != "" {
		if err := r.setOption(ctx, "", "thought_level", slugEffort); err != nil {
			return r.settingError("effort", err)
		}
	}
	r.reportEffectiveSettings()
	return nil
}

// agyEffortSuffixes are the effort levels agy appends to a model slug in
// `agy models` (gemini-4-hydrogen-low, ...).
var agyEffortSuffixes = []string{"xhigh", "medium", "high", "low", "max"}

// splitAgyModelEffort splits a slug from `agy models` into the base model and
// its effort suffix: "gemini-4-hydrogen-low" -> "gemini-4-hydrogen", "low".
func splitAgyModelEffort(slug string) (base, effort string, ok bool) {
	i := strings.LastIndex(slug, "-")
	if i <= 0 || i == len(slug)-1 {
		return "", "", false
	}
	suffix := strings.ToLower(slug[i+1:])
	for _, e := range agyEffortSuffixes {
		if suffix == e {
			return slug[:i], e, true
		}
	}
	return "", "", false
}

// setModel sets the model option. Over ACP agy lists base models
// (gemini-4-hydrogen) with the effort as a separate thought_level option,
// while `agy models` (the model picker) lists one slug per effort
// (gemini-4-hydrogen-low). A slug agy does not offer is retried as its base
// model; slugEffort is then the effort the slug named, for the caller to
// apply.
func (r *AntigravityACPRunner) setModel(ctx context.Context, want string) (slugEffort string, err error) {
	err = r.setOption(ctx, "model", "", want)
	if err == nil || !errors.Is(err, ErrInvalidSessionSetting) {
		return "", err
	}
	base, effort, ok := splitAgyModelEffort(want)
	if !ok {
		return "", err
	}
	if baseErr := r.setOption(ctx, "model", "", base); baseErr != nil {
		return "", err
	}
	return effort, nil
}

func (r *AntigravityACPRunner) SetEffort(ctx context.Context, effort string) error {
	if err := r.setOption(ctx, "", "thought_level", effort); err != nil {
		return r.settingError("effort", err)
	}
	r.reportEffectiveSettings()
	return nil
}

func (r *AntigravityACPRunner) SetMode(ctx context.Context, mode string) error {
	if err := r.setMode(ctx, NormalizeAntigravityMode(mode)); err != nil {
		return r.settingError("mode", err)
	}
	return nil
}

func (r *AntigravityACPRunner) settingError(label string, err error) error {
	if errors.Is(err, errAgyOptionUnsupported) {
		return fmt.Errorf("%w: this agy session does not offer a %s setting", ErrSessionSettingUnsupported, label)
	}
	return err
}

// currentSettings reads the model, effort and mode agy reports.
func (r *AntigravityACPRunner) currentSettings() (model, effort, mode string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if opt, ok := acp.FindConfigOption(r.configOptions, "model", ""); ok {
		model = opt.Current()
	}
	if opt, ok := acp.FindConfigOption(r.configOptions, "", "thought_level"); ok {
		effort = strings.ToLower(opt.Current())
	}
	return model, effort, r.currentMode
}

func (r *AntigravityACPRunner) reportEffectiveSettings() {
	model, effort, _ := r.currentSettings()
	if r.cfg != nil && r.cfg.OnEffectiveSettings != nil && (model != "" || effort != "") {
		r.cfg.OnEffectiveSettings(model, effort)
	}
	r.publishState()
}

// ---------------------------------------------------------------------------
// Turns

// submit sends user input. Input while a turn runs steers it with a second
// session/prompt (agy queues it into the running turn); input while a
// question waits is refused, since agy would take it as the answer's
// replacement (t3code: steering is blocked while a question is pending).
func (r *AntigravityACPRunner) submit(text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return errors.New("empty input")
	}
	r.mu.Lock()
	if !r.initialized || r.shuttingDown {
		r.mu.Unlock()
		return errors.New("the Antigravity session is not ready")
	}
	if r.suspended {
		r.mu.Unlock()
		r.writeWarning("Not sent", agyterms.Message())
		return errAntigravitySuspended
	}
	if len(r.asks) > 0 {
		r.mu.Unlock()
		r.writeWarning("Answer the pending Antigravity question or approval first", "")
		return errors.New("a question or approval is pending")
	}
	opening := r.activeTurnID == ""
	steering := !opening && r.inflight > 0
	if opening {
		r.openTurnLocked()
	}
	r.background = false
	r.inflight++
	turnID := r.activeTurnID
	preamble := ""
	if r.pendingPreamble != "" && !isBareAgySlashCommand(text) {
		preamble = r.pendingPreamble
		r.pendingPreamble = ""
		r.inflightPreamble = preamble
		r.inflightPreambleTurnID = turnID
	}
	r.lastActivity = time.Now()
	r.mu.Unlock()

	r.addTranscriptBlock("user", text, "", "", "")
	if opening {
		r.noteTurnPrompt(text)
		r.postTurnStarted(turnID)
		r.setPhase("thinking", "Starting turn")
	} else if steering {
		r.writeNote("Sent to the running turn.")
	}
	prompt := text
	if preamble != "" {
		prompt = "<openpoet_task_context>\n" + preamble + "\n</openpoet_task_context>\n\n" + text
	}
	go r.runPrompt(turnID, prompt)
	return nil
}

// openTurnLocked starts a turn; r.mu is held.
func (r *AntigravityACPRunner) openTurnLocked() {
	r.turnSeq++
	r.activeTurnID = fmt.Sprintf("agy-turn-%d", r.turnSeq)
	r.turnDone = make(chan struct{})
	r.cancelRequested = false
	r.turnFailed = false
	r.agentTail = ""
	r.lastStreamKind = ""
	r.transcriptStreams = nil
	r.turnTranscriptSeq = r.transcriptSeq
}

func (r *AntigravityACPRunner) runPrompt(turnID, text string) {
	r.mu.Lock()
	sid := r.providerSessionID
	ctx := r.ctx
	r.mu.Unlock()
	params := acp.PromptParams{SessionID: sid, Prompt: []acp.ContentBlock{{Type: "text", Text: text}}}
	var result acp.PromptResult
	// A prompt has no deadline: the watchdog ends a silent one.
	err := r.call(ctx, "session/prompt", params, &result)
	if err != nil && acp.ClassifyError(err) == acp.ErrorBusy {
		// agy is still closing the previous prompt; retry once (t3code).
		select {
		case <-time.After(r.busyRetry):
			result = acp.PromptResult{}
			err = r.call(ctx, "session/prompt", params, &result)
		case <-ctx.Done():
		}
	}
	r.finishPrompt(turnID, result, err)
}

func (r *AntigravityACPRunner) finishPrompt(turnID string, result acp.PromptResult, err error) {
	if result.Usage != nil {
		r.recordPromptUsage(*result.Usage)
	}
	r.mu.Lock()
	stopping := r.shuttingDown
	if r.activeTurnID != turnID {
		// The turn already ended (process exit).
		r.mu.Unlock()
		return
	}
	if err != nil && !stopping {
		r.turnFailed = true
	}
	r.inflight--
	last := r.inflight <= 0
	if !last {
		r.mu.Unlock()
		if err != nil && !stopping {
			r.reportPromptError(err)
		}
		return
	}
	r.inflight = 0
	interrupted := r.cancelRequested || result.StopReason == "cancelled"
	failed := r.turnFailed && !interrupted
	preOutputFailure := failed && strings.TrimSpace(r.agentTail) == ""
	if r.inflightPreambleTurnID == turnID {
		// If the prompt failed before the agent emitted any output (e.g. 429 /
		// rate limit / rejected before prompt), keep the handoff preamble
		// pending so the retry (or a restart) still receives prior context.
		if preOutputFailure && r.pendingPreamble == "" {
			r.pendingPreamble = r.inflightPreamble
		}
		r.inflightPreamble = ""
		r.inflightPreambleTurnID = ""
	}
	markDelivered := !preOutputFailure && !interrupted && r.pendingPreamble == "" && r.cfg != nil && r.cfg.HandoffPending
	if markDelivered {
		r.cfg.HandoffPending = false
	}
	r.mu.Unlock()

	if markDelivered && r.db != nil && r.cfg != nil {
		if derr := r.db.MarkActiveSegmentHandoffDelivered(context.Background(), r.cfg.SessionID); derr != nil {
			log.Printf("[antigravity] %s: mark handoff delivered: %v", r.sessionLabel(), derr)
		}
	}

	if err != nil && !stopping && !interrupted {
		r.reportPromptError(err)
	}
	switch result.StopReason {
	case "max_tokens":
		r.writeNote("Antigravity stopped: output token limit reached.")
	case "max_turn_requests":
		r.writeNote("Antigravity stopped: turn request limit reached.")
	case "refusal":
		r.writeNote("Antigravity refused to continue this turn.")
	}
	status := "completed"
	switch {
	case interrupted:
		status = "interrupted"
		r.addTranscriptBlock("status", "Turn interrupted.", "Antigravity", "", "interrupted")
	case failed:
		status = "failed"
	}
	r.closeTurn(turnID, status)
}

// closeTurn ends the open turn and reports it.
func (r *AntigravityACPRunner) closeTurn(turnID, status string) {
	r.mu.Lock()
	if r.activeTurnID != turnID {
		r.mu.Unlock()
		return
	}
	r.activeTurnID = ""
	r.background = false
	r.inflight = 0
	r.cancelRequested = false
	done := r.turnDone
	r.turnDone = nil
	r.tools = make(map[string]*agyToolState)
	r.mu.Unlock()
	if done != nil {
		close(done)
	}
	r.resetStreams()
	r.postTurnStopped(turnID, status)
	if status == "failed" {
		r.setPhase("error", "Turn failed")
	} else {
		r.setPhase("idle", "Waiting for instructions")
	}
	r.write([]byte("\r\n"))
	r.writePrompt()
}

func (r *AntigravityACPRunner) reportPromptError(err error) {
	msg := err.Error()
	if agyterms.IsSuspension(msg) {
		r.markSuspended()
		return
	}
	if acp.ClassifyError(err) == acp.ErrorAuthRequired {
		msg = antigravitySignInError(err).Error()
	}
	r.resetStreams()
	r.addTranscriptBlock("error", msg, "Antigravity error", "", "failed")
	r.write([]byte(fmt.Sprintf("\r\n\x1b[31mAntigravity error: %s\x1b[0m\r\n", msg)))
}

// errAntigravitySuspended refuses input to a session whose account Google
// suspended.
var errAntigravitySuspended = errors.New("Antigravity is suspended on this account (Terms of Service); appeal at " + agyterms.AppealURL)

// noteAgentText watches the assistant text for agy's suspension notice.
func (r *AntigravityACPRunner) noteAgentText(text string) {
	r.mu.Lock()
	tail := r.agentTail + text
	if len(tail) > 4096 {
		tail = tail[len(tail)-4096:]
	}
	r.agentTail = tail
	r.mu.Unlock()
	if agyterms.IsSuspension(tail) {
		r.markSuspended()
	}
}

// markSuspended fails the turn and blocks every later prompt of the session,
// once. agy answers a suspended account with assistant text and a normal
// end_turn, so without this the session would look healthy and automation
// would keep sending prompts the account is penalised for.
func (r *AntigravityACPRunner) markSuspended() {
	r.mu.Lock()
	if r.suspended {
		r.mu.Unlock()
		return
	}
	r.suspended = true
	r.turnFailed = true
	r.mu.Unlock()
	msg := agyterms.Message()
	log.Printf("[antigravity] %s: account suspended (TOS_VIOLATION); prompts blocked", r.sessionLabel())
	r.resetStreams()
	r.addTranscriptBlock("error", msg, "Antigravity account suspended", "", "failed")
	r.write([]byte("\r\n\x1b[31m" + msg + "\x1b[0m\r\n"))
}

// ensureTurn opens a background turn when agy works without a prompt in
// flight: it replies by itself after a scheduled wake or a command it kept
// running (t3code AntigravityProtocol antigravityToolOutlivesPrompt). The
// turn closes on the next usage_update.
func (r *AntigravityACPRunner) ensureTurn() {
	r.mu.Lock()
	if r.activeTurnID != "" || !r.initialized || r.shuttingDown {
		r.mu.Unlock()
		return
	}
	r.openTurnLocked()
	r.background = true
	turnID := r.activeTurnID
	r.mu.Unlock()
	r.postTurnStarted(turnID)
}

// interruptTurn cancels the running turn: session/cancel, pending
// questions answered "cancelled", then a wait for the prompt to end. agy
// sometimes never ends a cancelled prompt; after the grace period the
// process is killed so the session does not hang (t3code: cancel waits for
// the prompt, then kills after 15s).
func (r *AntigravityACPRunner) interruptTurn() {
	r.mu.Lock()
	if r.activeTurnID == "" {
		r.mu.Unlock()
		return
	}
	turnID := r.activeTurnID
	background := r.background && r.inflight == 0
	r.cancelRequested = true
	done := r.turnDone
	sid := r.providerSessionID
	conn := r.conn
	proc := r.proc
	r.mu.Unlock()

	r.cancelPendingAsks()
	if conn != nil && sid != "" {
		_ = conn.Notify("session/cancel", map[string]string{"sessionId": sid})
	}
	if background {
		r.addTranscriptBlock("status", "Turn interrupted.", "Antigravity", "", "interrupted")
		r.closeTurn(turnID, "interrupted")
		return
	}
	r.setPhase("stopping", "Cancelling turn")
	select {
	case <-done:
	case <-r.done:
	case <-time.After(r.cancelGrace):
		r.mu.Lock()
		stillOpen := r.activeTurnID == turnID
		if stillOpen {
			r.exitReason = fmt.Sprintf("agy did not end the turn within %s of a cancel; the process was stopped", r.cancelGrace)
		}
		r.mu.Unlock()
		if stillOpen && proc != nil {
			proc.signal(syscall.SIGKILL)
		}
	}
}

// watchdog cancels a turn that shows no activity for idleWatchdog while no
// question or approval waits on the user (t3code: inactivity watchdog).
func (r *AntigravityACPRunner) watchdog() {
	ticker := time.NewTicker(r.watchdogEvery)
	defer ticker.Stop()
	for {
		select {
		case <-r.done:
			return
		case <-ticker.C:
			r.mu.Lock()
			stalled := r.activeTurnID != "" && !r.cancelRequested && len(r.asks) == 0 && time.Since(r.lastActivity) > r.idleWatchdog
			r.mu.Unlock()
			if stalled {
				r.writeWarning("Antigravity stalled", fmt.Sprintf("no activity for %s; cancelling the turn", r.idleWatchdog))
				go r.interruptTurn()
			}
		}
	}
}

func (r *AntigravityACPRunner) touch() {
	r.mu.Lock()
	r.lastActivity = time.Now()
	r.mu.Unlock()
}

// trackAsk registers a pending agent request; the returned func removes it.
func (r *AntigravityACPRunner) trackAsk(key string, ask *agyPendingAsk) func() {
	r.mu.Lock()
	r.asks[key] = ask
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		delete(r.asks, key)
		r.lastActivity = time.Now()
		r.mu.Unlock()
	}
}

func (r *AntigravityACPRunner) cancelPendingAsks() {
	r.mu.Lock()
	asks := make([]*agyPendingAsk, 0, len(r.asks))
	for _, a := range r.asks {
		asks = append(asks, a)
	}
	r.mu.Unlock()
	for _, a := range asks {
		a.cancel()
	}
}
