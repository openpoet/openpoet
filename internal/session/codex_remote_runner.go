package session

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"openpoet/internal/database"
	"openpoet/internal/websocket"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// RemoteCodexRunner runs `codex app-server` on a remote SSH host and reuses
// CodexRunner's app-server protocol handling so approvals and MCP elicitations
// still flow through OpenPoet modals.
type RemoteCodexRunner struct {
	inner       *CodexRunner
	project     *database.Project
	decryptFunc func(string, string) (string, error)

	mu             sync.Mutex
	client         *ssh.Client
	session        *ssh.Session
	tunnelListener net.Listener
	launcherPath   string
	isWindows      bool
	transport      atomic.Pointer[ssh.Client] // the same client, for Kill: mu may be held by a stuck cleanup

	remoteExit
}

func NewRemoteCodexRunner(
	project *database.Project,
	envVars map[string]string,
	outputHandler func([]byte),
	cfg *SessionConfig,
	db *database.DB,
	hub *websocket.Hub,
	decryptFunc func(string, string) (string, error),
) (*RemoteCodexRunner, error) {
	inner, err := newCodexRunner(project.Path, envVars, outputHandler, cfg, db, hub, false)
	if err != nil {
		return nil, err
	}
	return &RemoteCodexRunner{
		inner:       inner,
		project:     project,
		decryptFunc: decryptFunc,
	}, nil
}

func (r *RemoteCodexRunner) Start(ctx context.Context) error {
	r.inner.mu.Lock()
	if r.inner.initialized {
		r.inner.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	r.inner.ctx = runCtx
	r.inner.cancel = cancel
	r.inner.mu.Unlock()

	// Like the local runner: a reopened session gets its saved history back
	// and keeps numbering after it.
	r.inner.loadPersistedCodexTranscript(ctx)

	remote := &RemoteRunner{
		project:       r.project,
		envVars:       r.inner.envVars,
		outputHandler: r.inner.outputHandler,
		decryptFunc:   r.decryptFunc,
		backend:       &CodexBackend{},
		done:          make(chan struct{}),
	}

	config, err := remote.buildSSHConfig()
	if err != nil {
		close(r.inner.done)
		return fmt.Errorf("failed to build SSH config: %w", err)
	}

	addr := fmt.Sprintf("%s:%d", r.project.SSHHost.String, r.project.SSHPort.Int64)
	log.Printf("[remote-codex] Connecting to SSH server: %s", addr)
	client, err := ssh.Dial("tcp", addr, config)
	if err != nil {
		close(r.inner.done)
		return fmt.Errorf("failed to connect to SSH server: %w", err)
	}
	r.client = client
	r.transport.Store(client)
	remote.client = client
	startSSHKeepalive(client, sshKeepaliveConfigFromEnv(), "remote-codex "+addr)
	r.isWindows = isWindowsServer(client)
	remote.isWindows = r.isWindows
	log.Printf("[remote-codex] SSH connection established to %s (server=%s, windows=%v)", addr, client.ServerVersion(), r.isWindows)

	remote.setupReverseTunnel(client)
	r.tunnelListener = remote.tunnelListener
	rewriteCodexMCPConfigForRemote(r.inner.cfg, r.tunnelListener)

	if r.inner.cfg != nil && r.inner.cfg.IsReopen && !r.isWindows {
		r.stopStaleAppServers(client, r.inner.cfg.SessionID)
	}

	if err := r.prepare(client, r.isWindows, r.inner.envVars); err != nil {
		r.cleanup()
		close(r.inner.done)
		return err
	}

	session, err := client.NewSession()
	if err != nil {
		r.cleanup()
		close(r.inner.done)
		return fmt.Errorf("failed to create SSH session: %w", err)
	}
	r.session = session

	stdin, err := session.StdinPipe()
	if err != nil {
		r.cleanup()
		close(r.inner.done)
		return fmt.Errorf("failed to get stdin pipe: %w", err)
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		r.cleanup()
		close(r.inner.done)
		return fmt.Errorf("failed to get stdout pipe: %w", err)
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		r.cleanup()
		close(r.inner.done)
		return fmt.Errorf("failed to get stderr pipe: %w", err)
	}

	command := remote.backendCommand()
	r.inner.write([]byte((&CodexBackend{}).StartupMessage(command, r.project.Path)))
	cmd, err := r.remoteAppServerCommand(client, command)
	if err != nil {
		r.cleanup()
		close(r.inner.done)
		return err
	}

	r.inner.mu.Lock()
	r.inner.stdin = stdin
	r.inner.mu.Unlock()

	if err := session.Start(cmd); err != nil {
		r.cleanup()
		close(r.inner.done)
		return fmt.Errorf("failed to start remote codex app-server: %w", err)
	}
	r.started.Store(true)
	// The launch command and its script stay out of the log: the script
	// carries the session's tokens and environment.
	log.Printf("[remote-codex] started codex app-server on %s for session %s", addr, r.sessionLabel())
	if !r.isWindows {
		r.launcherPath = "" // the POSIX launcher deletes itself
	}

	go r.inner.readStdout(stdout)
	go r.inner.readStderr(stderr)
	go func() {
		r.inner.finishProcess("remote codex app-server", r.observe(session.Wait(), client, r.isWindows, r.sessionLabel()))
	}()

	initCtx, initCancel := context.WithTimeout(ctx, 30*time.Second)
	defer initCancel()
	if err := r.inner.initialize(initCtx); err != nil {
		_ = r.Stop()
		return err
	}
	if err := r.inner.openThread(initCtx); err != nil {
		_ = r.Stop()
		return err
	}
	r.inner.warnUnsupportedCodexModel(initCtx)

	r.inner.mu.Lock()
	r.inner.initialized = true
	r.inner.mu.Unlock()
	r.inner.writePrompt()
	r.inner.setCodexPhase("idle", "Waiting for instructions")
	return nil
}

// stopStaleAppServers ends the codex app-server a previous connection of
// this session left on the host. When the SSH transport dies without a FIN
// (the network path stalls), the remote sshd keeps that process alive until
// TCP gives up (~15 min), and it holds the thread's writer lock: resuming
// the thread meanwhile fails with "already has an active writer". Best
// effort: a failure is logged and the resume goes on.
func (r *RemoteCodexRunner) stopStaleAppServers(client *ssh.Client, sessionID string) {
	if strings.TrimSpace(sessionID) == "" {
		return
	}
	session, err := client.NewSession()
	if err != nil {
		log.Printf("[remote-codex] stale app-server check skipped: %v", err)
		return
	}
	defer session.Close()
	done := make(chan struct{})
	var out []byte
	go func() {
		out, err = session.CombinedOutput(buildStaleCodexAppServerSweep(sessionID))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		_ = session.Close()
		log.Printf("[remote-codex] stale app-server check timed out for session %s", sessionID)
		return
	}
	if text := strings.TrimSpace(string(out)); text != "" || err != nil {
		log.Printf("[remote-codex] stale app-server check for session %s: %s (err=%v)", sessionID, text, err)
	}
}

// buildStaleCodexAppServerSweep is the POSIX script that terminates every
// codex app-server whose environment carries this session's
// OPENPOET_SESSION_ID (TERM, then KILL after 10s; a zombie counts as
// gone, its lock is already released). Only processes of the
// SSH user are visible to it; hosts without /proc are left alone.
func buildStaleCodexAppServerSweep(sessionID string) string {
	script := `marker=` + shellQuote("OPENPOET_SESSION_ID="+sessionID) + `
[ -d /proc ] || exit 0
found=
for d in /proc/[0-9]*; do
  pid=${d#/proc/}
  [ "$pid" = "$$" ] && continue
  [ -r "$d/environ" ] || continue
  tr '\000' '\n' 2>/dev/null < "$d/environ" | grep -qxF "$marker" || continue
  case "$(tr '\000' ' ' 2>/dev/null < "$d/cmdline")" in
    *codex*app-server*) found="$found $pid" ;;
  esac
done
[ -n "$found" ] || exit 0
echo "stopping stale codex app-server:$found"
kill -TERM $found 2>/dev/null
i=0
while [ $i -lt 20 ]; do
  alive=
  for pid in $found; do
    state=$(sed 's/.*) //' 2>/dev/null "/proc/$pid/stat" | cut -c1)
    [ -n "$state" ] && [ "$state" != Z ] && alive="$alive $pid"
  done
  [ -z "$alive" ] && exit 0
  sleep 0.5
  i=$((i+1))
done
echo "killing:$alive"
kill -KILL $alive 2>/dev/null
exit 0
`
	return "sh -c " + shellQuote(script)
}

func (r *RemoteCodexRunner) remoteAppServerCommand(client *ssh.Client, command string) (string, error) {
	if r.isWindows {
		script := buildWindowsBatchScript(r.inner.envVars, r.project.Path, command, []string{"app-server"})
		sftpPath, cmdPath, err := uploadWindowsLauncher(client, script)
		if err != nil {
			return "", fmt.Errorf("failed to upload Windows launcher: %w", err)
		}
		r.launcherPath = sftpPath
		return fmt.Sprintf(`"%s"`, cmdPath), nil
	}

	cmd, launcher, err := uploadRemoteExecScript(client, buildRemoteCodexPOSIXScript(r.inner.envVars, r.project.Path, command))
	if err != nil {
		return "", fmt.Errorf("failed to upload the codex launcher: %w", err)
	}
	r.launcherPath = launcher
	return cmd, nil
}

func (r *RemoteCodexRunner) sessionLabel() string {
	if r.inner.cfg == nil {
		return ""
	}
	return r.inner.cfg.SessionID
}

func buildRemoteCodexPOSIXScript(envVars map[string]string, workDir, command string) string {
	return buildRemotePOSIXExecScript(envVars, workDir, command, "codex", "Codex", []string{"app-server"})
}

// buildRemotePOSIXExecScript is the bash script that runs a structured
// agent (codex app-server, agy acp) over SSH: it loads the login profile so
// user-installed binaries resolve, exports the session env, enters workDir
// and execs command (defaultBinary when empty) with args. It holds the
// session's tokens: it goes to the host as a file (uploadRemoteExecScript),
// never as a command line, and is never logged.
func buildRemotePOSIXExecScript(envVars map[string]string, workDir, command, defaultBinary, displayName string, args []string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		command = defaultBinary
	}

	var script strings.Builder
	script.WriteString("set +e\n")
	script.WriteString("for f in \"$HOME/.profile\" \"$HOME/.bash_profile\" \"$HOME/.bashrc\"; do\n")
	script.WriteString("  if [ -r \"$f\" ]; then . \"$f\" >/dev/null 2>&1 || true; fi\n")
	script.WriteString("done\n")
	script.WriteString("PATH=\"$HOME/.local/bin:$HOME/bin:$HOME/.bun/bin:$HOME/.cargo/bin:$HOME/.npm-global/bin:$HOME/.yarn/bin:$HOME/.config/yarn/global/node_modules/.bin:$HOME/.nvm/current/bin:/usr/local/bin:/opt/homebrew/bin:$PATH\"\n")
	script.WriteString("for d in \"$HOME\"/.nvm/versions/node/*/bin; do\n")
	script.WriteString("  [ -d \"$d\" ] && PATH=\"$d:$PATH\"\n")
	script.WriteString("done\n")
	// The default alias goes first when there is no ~/.nvm/current link.
	script.WriteString(nvmNodeBinPATH)
	script.WriteString("export PATH\n")
	script.WriteString("hash -r 2>/dev/null || true\n")

	keys := make([]string, 0, len(envVars))
	for k := range envVars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		script.WriteString(fmt.Sprintf("export %s=%s\n", k, shellQuote(envVars[k])))
	}

	binVar := "OPENPOET_" + strings.ToUpper(defaultBinary) + "_BIN"
	script.WriteString(fmt.Sprintf("%s=%s\n", binVar, shellQuote(command)))
	script.WriteString(fmt.Sprintf("cd %s\n", shellQuote(workDir)))
	script.WriteString(fmt.Sprintf("if ! command -v \"$%s\" >/dev/null 2>&1; then\n", binVar))
	script.WriteString(fmt.Sprintf("  echo \"OpenPoet remote %s error: %s not found for this non-interactive SSH shell.\" >&2\n", displayName, defaultBinary))
	script.WriteString(fmt.Sprintf("  echo \"Configure %s Binary with an absolute remote path, or expose %s from ~/.profile, ~/.bash_profile, or ~/.bashrc.\" >&2\n", displayName, defaultBinary))
	script.WriteString("  echo \"PATH=$PATH\" >&2\n")
	script.WriteString("  exit 127\n")
	script.WriteString("fi\n")
	script.WriteString(remoteAgentRecord)
	script.WriteString(fmt.Sprintf("exec \"$%s\"", binVar))
	for _, a := range args {
		script.WriteString(" " + shellWord(a))
	}
	script.WriteString("\n")

	return script.String()
}

func rewriteCodexMCPConfigForRemote(cfg *SessionConfig, listener net.Listener) {
	if cfg == nil || strings.TrimSpace(cfg.MCPConfigJSON) == "" || listener == nil {
		return
	}

	var config struct {
		MCPServers map[string]map[string]interface{} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(cfg.MCPConfigJSON), &config); err != nil || len(config.MCPServers) == 0 {
		return
	}
	if _, ok := config.MCPServers["openpoet"]; !ok {
		return
	}

	mcpURL := fmt.Sprintf("http://%s/mcp", listener.Addr().String())
	if cfg.SessionID != "" {
		mcpURL += "?session_id=" + cfg.SessionID
	}
	openpoetEntry := map[string]interface{}{
		"url": mcpURL,
	}
	// Codex's mcp_servers schema has no "headers" key — it takes http_headers,
	// bearer_token_env_var or http_headers_helper — so an entry keyed "headers"
	// is dropped silently and the MCP client calls the tunnel anonymously.
	// Reads still pass (the REST actor resolver only gates mutations), so the
	// breakage surfaces as a 401 on the first write. Point Codex at the env var
	// name instead of embedding the token, mirroring the PTY path in
	// RemoteRunner.injectCodexOpenPoetMCPForRemote; the backend already exports
	// OPENPOET_SESSION_TOKEN into the remote shell (POSIX and Windows).
	if cfg.MCPToken != "" {
		openpoetEntry["bearer_token_env_var"] = sessionTokenEnvVar
	}
	config.MCPServers["openpoet"] = openpoetEntry

	out, err := json.Marshal(config)
	if err != nil {
		return
	}
	cfg.MCPConfigJSON = string(out)
	log.Printf("[remote-codex] MCP rewrite: openpoet -> HTTP %s (bearer=%v)", mcpURL, cfg.MCPToken != "")
}

func (r *RemoteCodexRunner) Stop() error {
	r.inner.mu.Lock()
	if r.inner.shuttingDown {
		r.inner.mu.Unlock()
		return nil
	}
	r.inner.shuttingDown = true
	cancel := r.inner.cancel
	stdin := r.inner.stdin
	r.inner.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if stdin != nil {
		_ = stdin.Close() // app-server exits at the end of its input
	}
	if r.started.Load() && !waitRunnerDone(r, remoteStopWait) {
		r.mu.Lock()
		client := r.client
		r.mu.Unlock()
		r.stopAgent(client, r.isWindows, r.sessionLabel())
	}
	r.cleanup()
	return nil
}

// Kill drops the SSH connection, which is what a stuck Stop waits on.
func (r *RemoteCodexRunner) Kill() {
	if client := r.transport.Load(); client != nil {
		_ = client.Close()
	}
}

func (r *RemoteCodexRunner) cleanup() {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.tunnelListener != nil {
		_ = r.tunnelListener.Close()
		r.tunnelListener = nil
	}
	if r.session != nil {
		_ = r.session.Close()
		r.session = nil
	}
	if r.launcherPath != "" {
		removeRemoteFile(r.client, r.launcherPath)
		r.launcherPath = ""
	}
	if r.client != nil {
		_ = r.client.Close()
		r.client = nil
	}
}

// Transport is remote, but the inner app-server owns the turn and transcript.
func (r *RemoteCodexRunner) ProviderSessionID() string { return r.inner.ProviderSessionID() }
func (r *RemoteCodexRunner) CommitStaging()            { r.inner.CommitStaging() }
func (r *RemoteCodexRunner) RetireTranscript()         { r.inner.RetireTranscript() }
func (r *RemoteCodexRunner) ResumeTranscript()         { r.inner.ResumeTranscript() }
func (r *RemoteCodexRunner) IsTurnActive() bool        { return r.inner.IsTurnActive() }

func (r *RemoteCodexRunner) Write(data []byte) (int, error) { return r.inner.Write(data) }

func (r *RemoteCodexRunner) HandleCodexCommand(ctx context.Context, data json.RawMessage) (interface{}, error) {
	return r.inner.HandleCodexCommand(ctx, data)
}

func (r *RemoteCodexRunner) Resize(rows, cols uint16) error { return nil }

func (r *RemoteCodexRunner) Wait() error { return r.inner.Wait() }

func (r *RemoteCodexRunner) PID() int { return 0 }

func (r *RemoteCodexRunner) Done() <-chan struct{} { return r.inner.Done() }

// shellWord quotes a shell argument only when it needs it.
func shellWord(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./=:,@+", r)) {
			return shellQuote(s)
		}
	}
	return s
}
