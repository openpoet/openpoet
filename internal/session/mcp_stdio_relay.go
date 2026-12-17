package session

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"openpoet/internal/acp"
)

// mcpStdioRelay lets an agent on an SSH host use stdio MCP servers that live
// on this host (OpenPoet's own mcp-serve). agy acp takes stdio servers only,
// and the openpoet binary, the session bearer and the API URL are all on this
// host, so the agent gets a small bash command instead: it opens the SSH
// reverse tunnel with /dev/tcp, names the server after a per-relay token, and
// pipes its stdio through. On this side every connection starts the server
// as configured, exactly as a local session would.
type mcpStdioRelay struct {
	listener net.Listener
	port     int
	token    string
	label    string

	mu      sync.Mutex
	closed  bool
	servers map[string]acp.MCPServerStdio
	procs   map[*exec.Cmd]struct{}
	conns   map[net.Conn]struct{}
}

// mcpRelayHeaderTimeout bounds how long a tunnel connection may take to name
// its server.
const mcpRelayHeaderTimeout = 10 * time.Second

// mcpRelayScript is the remote end: stdin goes to the tunnel, the tunnel to
// stdout, and either side ending stops both. A CHLD trap stops both copies
// when one ends (it also interrupts wait); the check after both started covers
// a copy that ended before its pid was known. `wait -n` is not used: it misses
// a job that ended before it was called (a refused connection closes at once).
// Needs bash (/dev/tcp) and cat.
const mcpRelayScript = `exec 3<>"/dev/tcp/127.0.0.1/$OPENPOET_MCP_RELAY_PORT" || exit 1
printf '%s %s\n' "$OPENPOET_MCP_RELAY_TOKEN" "$OPENPOET_MCP_RELAY_SERVER" >&3
exec 4<&0
r= w=
trap 'kill $r $w 2>/dev/null' CHLD
trap 'kill $r $w 2>/dev/null; exit 0' TERM HUP INT
cat <&3 & r=$!
cat <&4 >&3 & w=$!
kill -0 $r 2>/dev/null && kill -0 $w 2>/dev/null || kill $r $w 2>/dev/null
wait
exit 0`

// startMCPStdioRelay opens the reverse tunnel listener on the remote host.
func startMCPStdioRelay(client remoteListenerClient, label string) (*mcpStdioRelay, error) {
	listener, err := client.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	_, portText, err := net.SplitHostPort(listener.Addr().String())
	port, convErr := strconv.Atoi(portText)
	if err != nil || convErr != nil || port <= 0 {
		_ = listener.Close()
		return nil, errors.New("reverse tunnel listener has no port")
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		_ = listener.Close()
		return nil, err
	}
	relay := &mcpStdioRelay{
		listener: listener,
		port:     port,
		token:    hex.EncodeToString(buf),
		label:    label,
		servers:  map[string]acp.MCPServerStdio{},
		procs:    map[*exec.Cmd]struct{}{},
		conns:    map[net.Conn]struct{}{},
	}
	go relay.serve()
	return relay, nil
}

// add registers a server that runs on this host and returns the stdio server
// the remote agent starts in its place. The local command, its arguments and
// env (the session bearer) never reach the remote host.
func (m *mcpStdioRelay) add(local acp.MCPServerStdio) acp.MCPServerStdio {
	m.mu.Lock()
	m.servers[local.Name] = local
	m.mu.Unlock()
	return acp.MCPServerStdio{
		Name:    local.Name,
		Command: "bash",
		Args:    []string{"-c", mcpRelayScript},
		Env: []acp.EnvVariable{
			{Name: "OPENPOET_MCP_RELAY_PORT", Value: strconv.Itoa(m.port)},
			{Name: "OPENPOET_MCP_RELAY_SERVER", Value: local.Name},
			{Name: "OPENPOET_MCP_RELAY_TOKEN", Value: m.token},
		},
	}
}

func (m *mcpStdioRelay) serve() {
	for {
		conn, err := m.listener.Accept()
		if err != nil {
			return
		}
		go m.handle(conn)
	}
}

func (m *mcpStdioRelay) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(mcpRelayHeaderTimeout))
	reader := bufio.NewReader(conn)
	header, err := reader.ReadString('\n')
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})
	token, name, _ := strings.Cut(strings.TrimSpace(header), " ")
	if subtle.ConstantTimeCompare([]byte(token), []byte(m.token)) != 1 {
		log.Printf("[mcp-relay] %s: refused a tunnel connection with a wrong token", m.label)
		return
	}
	m.mu.Lock()
	server, ok := m.servers[name]
	if m.closed || !ok {
		m.mu.Unlock()
		log.Printf("[mcp-relay] %s: no MCP server %q to relay", m.label, name)
		return
	}
	m.conns[conn] = struct{}{}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.conns, conn)
		m.mu.Unlock()
	}()

	cmd := exec.Command(server.Command, server.Args...)
	cmd.Env = os.Environ()
	for _, kv := range server.Env {
		cmd.Env = append(cmd.Env, kv.Name+"="+kv.Value)
	}
	cmd.Stdout = conn
	cmd.Stderr = &mcpRelayLog{prefix: "[mcp-relay] " + m.label + " " + name + ": "}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	if err := cmd.Start(); err != nil {
		log.Printf("[mcp-relay] %s: start %s: %v", m.label, name, err)
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return
	}
	m.procs[cmd] = struct{}{}
	m.mu.Unlock()
	log.Printf("[mcp-relay] %s: serving %s to the remote agent (pid %d)", m.label, name, cmd.Process.Pid)

	// The remote side closing ends the server's input; the server exiting
	// closes the connection (deferred), which ends this copy.
	go func() {
		_, _ = io.Copy(stdin, reader)
		_ = stdin.Close()
	}()
	_ = cmd.Wait()
	m.mu.Lock()
	delete(m.procs, cmd)
	m.mu.Unlock()
}

// Close stops listening, ends every relayed server and drops its connection.
func (m *mcpStdioRelay) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	procs := make([]*exec.Cmd, 0, len(m.procs))
	for cmd := range m.procs {
		procs = append(procs, cmd)
	}
	conns := make([]net.Conn, 0, len(m.conns))
	for conn := range m.conns {
		conns = append(conns, conn)
	}
	m.mu.Unlock()
	_ = m.listener.Close()
	for _, cmd := range procs {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		}
	}
	for _, conn := range conns {
		_ = conn.Close()
	}
}

// mcpRelayLog writes a relayed server's stderr to the log, line by line.
type mcpRelayLog struct {
	prefix string
	mu     sync.Mutex
	buf    []byte
}

func (l *mcpRelayLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	for {
		i := strings.IndexByte(string(l.buf), '\n')
		if i < 0 {
			break
		}
		log.Printf("%s%s", l.prefix, strings.TrimRight(string(l.buf[:i]), "\r"))
		l.buf = l.buf[i+1:]
	}
	if len(l.buf) > 4096 {
		log.Printf("%s%s", l.prefix, string(l.buf))
		l.buf = l.buf[:0]
	}
	return len(p), nil
}
