package session

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"openpoet/internal/database"
)

// Invented values: none of them may show up in the log or in a command line.
var exposureSecrets = map[string]string{
	"OPENPOET_SESSION_TOKEN": "invented-session-token-1111",
	"OPENPOET_HOOK_TOKEN":    "invented-hook-token-2222",
	"CUSTOM_API_VALUE":       "invented-custom'value-3333",
	"ANTHROPIC_BASE_URL":     "https://invented-user:invented-pass-4444@example.com",
}

// shellSSHHost is an SSH server that really runs each exec request with sh,
// in a home of its own. It refuses the SFTP subsystem.
type shellSSHHost struct {
	addr, home string

	mu       sync.Mutex
	commands []string
}

func (h *shellSSHHost) commandLines() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Join(h.commands, "\n")
}

func startShellSSHHost(t *testing.T) *shellSSHHost {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	h := &shellSSHHost{addr: ln.Addr().String(), home: t.TempDir()}
	go func() {
		for {
			tcp, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(tcp, cfg)
				if err != nil {
					tcp.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, chReqs, err := nc.Accept()
					if err != nil {
						continue
					}
					go h.serve(ch, chReqs)
				}
			}()
		}
	}()
	return h
}

func (h *shellSSHHost) serve(ch ssh.Channel, reqs <-chan *ssh.Request) {
	for req := range reqs {
		_ = req.Reply(req.Type == "exec" || req.Type == "pty-req", nil)
		if req.Type != "exec" {
			continue
		}
		var payload struct{ Command string }
		_ = ssh.Unmarshal(req.Payload, &payload)
		h.mu.Lock()
		h.commands = append(h.commands, payload.Command)
		h.mu.Unlock()
		go func() {
			cmd := exec.Command("sh", "-c", payload.Command)
			cmd.Env = []string{"HOME=" + h.home, "PATH=/usr/bin:/bin"}
			cmd.Stdout, cmd.Stderr = ch, ch.Stderr()
			stdin, _ := cmd.StdinPipe()
			go func() {
				buf := make([]byte, 4096)
				for {
					n, err := ch.Read(buf)
					_, _ = stdin.Write(buf[:n])
					if err != nil {
						_ = stdin.Close()
						return
					}
				}
			}()
			status := uint32(0)
			if err := cmd.Run(); err != nil {
				status = 1
			}
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			_ = ch.Close()
		}()
	}
}

// installAgent writes an executable into the host's ~/.local/bin. It records
// its environment, its own command line and that of its parent shell first.
func (h *shellSSHHost) installAgent(t *testing.T, name, body string) {
	t.Helper()
	bin := filepath.Join(h.home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nenv > \"$HOME/seen-env\"\n" +
		"[ -r /proc/$$/cmdline ] && tr '\\000' ' ' < /proc/$$/cmdline > \"$HOME/seen-args\"\n" + body
	if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (h *shellSSHHost) project(t *testing.T, backend string) *database.Project {
	t.Helper()
	host, portText, err := net.SplitHostPort(h.addr)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.ParseInt(portText, 10, 64)
	str := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	return &database.Project{
		ID: 1, Name: "example", Path: h.home, Backend: backend,
		SSHHost: str(host), SSHPort: sql.NullInt64{Int64: port, Valid: true}, SSHUser: str("dev"),
		SSHAuthType: str("password"), SSHCredentialEncrypted: str("x"), SSHCredentialIV: str("x"),
	}
}

func exposureEnv() map[string]string {
	env := map[string]string{"OPENPOET_SESSION_ID": "session-1"}
	for k, v := range exposureSecrets {
		env[k] = v
	}
	return env
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

// checkNoExposure looks for the distinctive tail of every invented value, so
// that shell quoting cannot hide one.
func checkNoExposure(t *testing.T, where, text string) {
	t.Helper()
	for key, value := range exposureSecrets {
		if strings.Contains(text, value) || strings.Contains(text, "value-3333") || strings.Contains(text, "invented-pass-4444") {
			t.Errorf("%s exposes the value of %s", where, key)
		}
	}
}

func (h *shellSSHHost) checkLaunch(t *testing.T, logs string) {
	t.Helper()
	checkNoExposure(t, "log", logs)
	checkNoExposure(t, "remote command line", h.commandLines())
	args, _ := os.ReadFile(filepath.Join(h.home, "seen-args"))
	checkNoExposure(t, "agent arguments", string(args))
	seen, err := os.ReadFile(filepath.Join(h.home, "seen-env"))
	if err != nil {
		t.Fatalf("the agent never ran: %v", err)
	}
	for key, value := range exposureSecrets {
		if !strings.Contains(string(seen), key+"="+value+"\n") {
			t.Errorf("the agent did not receive %s", key)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(h.home, remoteLaunchDir, "launch-*")); len(left) != 0 {
		t.Errorf("launcher left on the host: %v", left)
	}
}

func fakeDecrypt(string, string) (string, error) { return "invented-password", nil }

// A minimal app-server: every request gets a thread as its result.
const exposureAppServer = `while read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  [ -n "$id" ] && printf '{"id":%s,"result":{"thread":{"id":"thread-1"}}}\n' "$id"
done
`

func TestRemoteCodexStartKeepsSecretsOutOfLogAndArgs(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantErr    bool
	}{
		{"started", exposureAppServer, false},
		{"agent fails", "echo 'cannot start' >&2\nexit 3\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := startShellSSHHost(t)
			host.installAgent(t, "codex", tc.body)
			logs := captureLog(t)
			r, err := NewRemoteCodexRunner(host.project(t, "codex"), exposureEnv(), func([]byte) {}, &SessionConfig{SessionID: "session-1"}, nil, nil, fakeDecrypt)
			if err != nil {
				t.Fatal(err)
			}
			err = r.Start(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("Start error = %v, want error %v", err, tc.wantErr)
			}
			if err != nil {
				checkNoExposure(t, "start error", err.Error())
			}
			_ = r.Stop()
			host.checkLaunch(t, logs.String())
		})
	}
}

// A host that cannot take the launcher fails the start; the session's
// environment must not fall back to the command line or reach the log.
func TestRemoteCodexUploadFailureKeepsSecretsOut(t *testing.T) {
	host := startShellSSHHost(t)
	host.installAgent(t, "codex", exposureAppServer)
	if err := os.WriteFile(filepath.Join(host.home, ".openpoet"), nil, 0o600); err != nil {
		t.Fatal(err) // a file where the launch directory should go
	}
	logs := captureLog(t)
	r, err := NewRemoteCodexRunner(host.project(t, "codex"), exposureEnv(), func([]byte) {}, &SessionConfig{SessionID: "session-1"}, nil, nil, fakeDecrypt)
	if err != nil {
		t.Fatal(err)
	}
	err = r.Start(context.Background())
	if err == nil {
		_ = r.Stop()
		t.Fatal("Start succeeded without a launcher")
	}
	checkNoExposure(t, "start error", err.Error())
	checkNoExposure(t, "log", logs.String())
	checkNoExposure(t, "remote command line", host.commandLines())
}

func TestRemoteAntigravityStartKeepsSecretsOutOfLogAndArgs(t *testing.T) {
	host := startShellSSHHost(t)
	host.installAgent(t, "agy", "exit 3\n")
	logs := captureLog(t)
	r, err := NewRemoteAntigravityACPRunner(host.project(t, "antigravity"), exposureEnv(), func([]byte) {}, []string{"acp"}, &SessionConfig{SessionID: "session-1"}, nil, nil, fakeDecrypt)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(context.Background()); err == nil {
		t.Fatal("Start succeeded with an agent that exits")
	}
	_ = r.Stop()
	host.checkLaunch(t, logs.String())
}

// The terminal runner on a host without SFTP: the launch files go through
// the shell, MCP configuration included.
func TestRemoteTerminalWithoutSFTPKeepsSecretsOutOfLogAndArgs(t *testing.T) {
	host := startShellSSHHost(t)
	host.installAgent(t, "claude", "cat \"$2\" > \"$HOME/seen-config\"\n")
	logs := captureLog(t)
	config := `{"mcpServers":{"db":{"command":"db","env":{"DB_TOKEN":"` + exposureSecrets["OPENPOET_HOOK_TOKEN"] + `"}}}}`
	r, err := NewRemoteRunner(host.project(t, "claude"), exposureEnv(), func([]byte) {}, fakeDecrypt, []string{"--mcp-config", config})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-r.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("the agent never ended")
	}
	_ = r.Stop()
	host.checkLaunch(t, logs.String())
	if got, _ := os.ReadFile(filepath.Join(host.home, "seen-config")); string(got) != config {
		t.Errorf("the agent did not receive its MCP config")
	}
}

func TestLocalStartKeepsEnvValuesOutOfLog(t *testing.T) {
	logs := captureLog(t)
	bin := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := exposureEnv()
	env["OPENPOET_BACKEND_BINARY"] = bin
	r, err := NewLocalRunner(t.TempDir(), env, func([]byte) {}, nil, &ClaudeCodeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-r.Done()
	if !strings.Contains(logs.String(), "ANTHROPIC_BASE_URL") {
		t.Fatal("the log no longer names the ANTHROPIC variables that are set")
	}
	checkNoExposure(t, "log", logs.String())
}
