package session

import (
	"bufio"
	"io"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"openpoet/internal/acp"
)

// localListener stands in for the SSH client: the "remote" listener is a
// loopback port on this host, which is what the bash script dials.
type localListener struct{}

func (localListener) Listen(network, address string) (net.Listener, error) {
	return net.Listen(network, address)
}

func newTestRelay(t *testing.T) *mcpStdioRelay {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	relay, err := startMCPStdioRelay(localListener{}, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(relay.Close)
	return relay
}

// runRemote runs the stdio server the remote agent would start and talks to
// it like an MCP client: it writes the requests, reads replies lines back, then
// closes stdin (the client shutting the server down) and expects the command
// to exit.
func runRemote(t *testing.T, server acp.MCPServerStdio, input string, replies int) string {
	t.Helper()
	cmd := exec.Command(server.Command, server.Args...)
	for _, kv := range server.Env {
		cmd.Env = append(cmd.Env, kv.Name+"="+kv.Value)
	}
	cmd.Env = append(cmd.Env, "PATH=/usr/bin:/bin")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(stdin, input); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	read := make(chan struct{})
	go func() {
		defer close(read)
		scanner := bufio.NewScanner(stdout)
		for i := 0; i < replies && scanner.Scan(); i++ {
			out.WriteString(scanner.Text() + "\n")
		}
		if replies == 0 {
			_, _ = io.Copy(io.Discard, stdout)
		}
	}()
	select {
	case <-read:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("no reply through the relay; output so far %q", out.String())
	}
	_ = stdin.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("the relay command did not exit after its stdin closed")
	}
	return out.String()
}

// The remote command reaches the server on this host through the tunnel:
// stdin in, stdout back, with the server's local args and env (the session
// bearer) kept on this host.
func TestMCPStdioRelayRunsTheLocalServerForTheRemoteAgent(t *testing.T) {
	relay := newTestRelay(t)
	remote := relay.add(acp.MCPServerStdio{
		Name:    "openpoet",
		Command: "sh",
		Args:    []string{"-c", `while read -r line; do echo "got:$line token:$OPENPOET_SESSION_TOKEN"; done`},
		Env:     []acp.EnvVariable{{Name: "OPENPOET_SESSION_TOKEN", Value: "opst1_secret"}},
	})
	if remote.Name != "openpoet" || remote.Command != "bash" {
		t.Fatalf("remote server = %+v", remote)
	}
	spec := strings.Join(remote.Args, " ")
	for _, kv := range remote.Env {
		spec += " " + kv.Name + "=" + kv.Value
	}
	if strings.Contains(spec, "opst1_secret") || strings.Contains(spec, "while read") {
		t.Fatalf("the local command or its secrets reached the remote spec: %s", spec)
	}
	out := runRemote(t, remote, `{"jsonrpc":"2.0","id":1,"method":"initialize"}`+"\n"+`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`+"\n", 2)
	want := `got:{"jsonrpc":"2.0","id":1,"method":"initialize"} token:opst1_secret` + "\n" +
		`got:{"jsonrpc":"2.0","id":2,"method":"tools/list"} token:opst1_secret` + "\n"
	if out != want {
		t.Fatalf("output = %q, want %q", out, want)
	}
}

// Anyone else on the remote host who finds the tunnel port gets nothing
// without the relay's token.
func TestMCPStdioRelayRefusesAWrongToken(t *testing.T) {
	relay := newTestRelay(t)
	remote := relay.add(acp.MCPServerStdio{Name: "openpoet", Command: "sh", Args: []string{"-c", "echo served"}})
	for i := range remote.Env {
		if remote.Env[i].Name == "OPENPOET_MCP_RELAY_TOKEN" {
			remote.Env[i].Value = "wrong"
		}
	}
	if out := runRemote(t, remote, "x\n", 0); out != "" {
		t.Fatalf("a wrong token was served: %q", out)
	}
}

// With the tunnel up, a remote agy session gets OpenPoet's own MCP server as
// the relay command instead of losing it.
func TestAgyACPRemotePassesOpenPoetMCPThroughTheRelay(t *testing.T) {
	h := newAgyHarness(t, nil, func(cfg *SessionConfig, _ map[string]string) {
		cfg.ExecPath = "/opt/openpoet"
		cfg.MCPConfigJSON = `{"mcpServers":{"openpoet":{"command":"/opt/openpoet","args":["mcp-serve","--session-id","s1"],"env":{"OPENPOET_SESSION_TOKEN":"opst1_secret"}},"db":{"command":"db-mcp"}}}`
	})
	h.runner.remote = true
	h.runner.launch = launchLocalAgy
	h.runner.mcpRelay = newTestRelay(t)
	h.start()
	servers := h.sent("session/new")[0]["mcpServers"].([]interface{})
	if len(servers) != 2 {
		t.Fatalf("servers = %v", servers)
	}
	byName := map[string]map[string]interface{}{}
	for _, s := range servers {
		m := s.(map[string]interface{})
		byName[m["name"].(string)] = m
	}
	op := byName["openpoet"]
	if op == nil || op["command"] != "bash" {
		t.Fatalf("openpoet server = %v", op)
	}
	if raw := strings.Join([]string{op["command"].(string), strings.TrimSpace(strings.Join(toStrings(op["args"]), " "))}, " "); strings.Contains(raw, "mcp-serve") {
		t.Fatalf("the local command reached the remote host: %s", raw)
	}
	for _, e := range op["env"].([]interface{}) {
		if e.(map[string]interface{})["value"] == "opst1_secret" {
			t.Fatal("the session bearer reached the remote host")
		}
	}
	if byName["db"]["command"] != "db-mcp" {
		t.Fatalf("db server = %v", byName["db"])
	}
	for _, e := range h.runner.transcriptSnapshot()["events"].([]codexTranscriptEvent) {
		if strings.Contains(e.Text, "cannot reach") {
			t.Fatalf("warning still emitted: %q", e.Text)
		}
	}
	if relay := h.runner.mcpRelay; relay.servers["openpoet"].Command != "/opt/openpoet" {
		t.Fatalf("relay local server = %+v", relay.servers["openpoet"])
	}
}

func toStrings(v interface{}) []string {
	items, _ := v.([]interface{})
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, _ := item.(string)
		out = append(out, s)
	}
	return out
}
