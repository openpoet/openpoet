package session

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/crypto/ssh"

	"openpoet/internal/database"
	"openpoet/internal/websocket"
)

// NewRemoteAntigravityACPRunner runs `agy acp` on a project's SSH host. The
// protocol, approvals, questions and transcript are handled here exactly as
// for a local session; only the process lives on the remote host. Hooks are
// posted by the runner on this host, so they need no tunnel.
//
// OpenPoet's own MCP server is a binary on this host and agy acp takes stdio
// servers only: it runs here and reaches agy through an SSH reverse tunnel
// (mcpStdioRelay; the remote host needs bash).
//
// Limits over SSH: agy's file reads are not offered (the files are remote),
// and Windows hosts are not supported.
func NewRemoteAntigravityACPRunner(
	project *database.Project,
	envVars map[string]string,
	outputHandler func([]byte),
	args []string,
	cfg *SessionConfig,
	db *database.DB,
	hub *websocket.Hub,
	decryptFunc func(string, string) (string, error),
) (*AntigravityACPRunner, error) {
	remoteEnv := make(map[string]string, len(envVars))
	for k, v := range envVars {
		remoteEnv[k] = v
	}
	// The session's MCP config carries decrypted secrets; it must not reach
	// a remote command line (the workspace launchers serve nothing remotely).
	delete(remoteEnv, antigravityMCPConfigEnv)
	r := newAntigravityACPRunner(project.Path, remoteEnv, outputHandler, args, cfg, db, hub)
	r.remote = true
	r.exit = &remoteExit{}
	r.launch = func(r *AntigravityACPRunner) (*agyProcess, string, error) {
		return launchRemoteAgy(r, project, decryptFunc)
	}
	return r, nil
}

func launchRemoteAgy(r *AntigravityACPRunner, project *database.Project, decryptFunc func(string, string) (string, error)) (*agyProcess, string, error) {
	remote := &RemoteRunner{
		project:       project,
		envVars:       r.envVars,
		outputHandler: r.outputHandler,
		decryptFunc:   decryptFunc,
		backend:       &AntigravityBackend{},
		done:          make(chan struct{}),
	}
	config, err := remote.buildSSHConfig()
	if err != nil {
		return nil, "", fmt.Errorf("failed to build SSH config: %w", err)
	}
	addr := fmt.Sprintf("%s:%d", project.SSHHost.String, project.SSHPort.Int64)
	client, err := ssh.Dial("tcp", addr, config)
	if err != nil {
		return nil, "", fmt.Errorf("failed to connect to SSH server: %w", err)
	}
	startSSHKeepalive(client, sshKeepaliveConfigFromEnv(), "remote-agy "+addr)
	if isWindowsServer(client) {
		_ = client.Close()
		return nil, "", errors.New("the Antigravity ACP runtime does not support Windows SSH hosts; use the cli runtime")
	}
	exit := r.exit
	if exit == nil {
		exit = &remoteExit{}
	}
	if err := exit.prepare(client, false, r.envVars); err != nil {
		_ = client.Close()
		return nil, "", err
	}
	var relay *mcpStdioRelay
	if r.agy.EnableMCP && r.cfg != nil && r.cfg.ExecPath != "" && strings.TrimSpace(r.cfg.MCPConfigJSON) != "" {
		relay, err = startMCPStdioRelay(client, r.sessionLabel())
		if err != nil {
			// sshd may refuse remote forwarding; mcpServers then skips
			// OpenPoet's server with a warning.
			log.Printf("[remote-agy] %s: no reverse tunnel for OpenPoet's MCP server: %v", r.sessionLabel(), err)
		}
	}
	r.mu.Lock()
	r.mcpRelay = relay
	r.mu.Unlock()
	session, err := client.NewSession()
	if err != nil {
		if relay != nil {
			relay.Close()
		}
		_ = client.Close()
		return nil, "", fmt.Errorf("failed to create SSH session: %w", err)
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			if relay != nil {
				relay.Close()
			}
			_ = session.Close()
			_ = client.Close()
		})
	}
	stdin, err := session.StdinPipe()
	if err != nil {
		cleanup()
		return nil, "", fmt.Errorf("failed to get stdin pipe: %w", err)
	}
	stdout, err := session.StdoutPipe()
	if err != nil {
		cleanup()
		return nil, "", fmt.Errorf("failed to get stdout pipe: %w", err)
	}
	stderr, err := session.StderrPipe()
	if err != nil {
		cleanup()
		return nil, "", fmt.Errorf("failed to get stderr pipe: %w", err)
	}
	command := remote.backendCommand()
	script := buildRemotePOSIXExecScript(r.envVars, project.Path, command, "agy", "Antigravity", r.args)
	launch, launcher, err := uploadRemoteExecScript(client, script)
	if err != nil {
		cleanup()
		return nil, "", fmt.Errorf("failed to upload the agy launcher: %w", err)
	}
	if err := session.Start(launch); err != nil {
		removeRemoteFile(client, launcher)
		cleanup()
		return nil, "", fmt.Errorf("failed to start remote agy acp: %w", err)
	}
	exit.started.Store(true)
	log.Printf("[remote-agy] started agy acp on %s for session %s", addr, r.sessionLabel())
	return &agyProcess{
		stdin: stdin, stdout: stdout, stderr: stderr,
		wait: func() error { return exit.observe(session.Wait(), client, false, r.sessionLabel()) },
		signal: func(sig syscall.Signal) {
			if sig == syscall.SIGKILL {
				// Many sshd builds ignore signal requests: the process is
				// stopped through a second channel, then this one closes.
				_ = session.Signal(ssh.SIGKILL)
				exit.stopAgent(client, false, r.sessionLabel())
				cleanup()
				return
			}
			_ = session.Signal(ssh.SIGTERM)
		},
		abort:   func() { _ = client.Close() },
		cleanup: cleanup,
	}, command + " (ssh " + addr + ")", nil
}
