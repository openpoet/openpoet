package mcp

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// MCPConfigEnvVar holds a session's resolved MCP configuration
// ({"mcpServers":{...}}) for `openpoet mcp-exec`. It lives only in the agent
// process's environment, never on disk.
const MCPConfigEnvVar = "OPENPOET_MCP_CONFIG_JSON"

// ExecServer is one MCP server of a session's configuration.
type ExecServer struct {
	Command string
	Args    []string
	Env     map[string]string
}

// ResolveExecServer finds the named server in a session's MCP config JSON.
func ResolveExecServer(configJSON, name string) (ExecServer, bool) {
	var config struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if strings.TrimSpace(configJSON) == "" || json.Unmarshal([]byte(configJSON), &config) != nil {
		return ExecServer{}, false
	}
	server, ok := config.MCPServers[name]
	if !ok || strings.TrimSpace(server.Command) == "" {
		return ExecServer{}, false
	}
	return ExecServer{Command: server.Command, Args: server.Args, Env: server.Env}, true
}

// RunExec implements `openpoet mcp-exec <name>`: it starts the named MCP
// server of the current session (from MCPConfigEnvVar) with stdio passed
// through, and exits with its status. Agents whose MCP configuration is a
// shared file (Antigravity's .agents/mcp_config.json) launch every server
// through it, so the file carries no secret and no session-specific value.
//
// When the server is not part of this session (the agent runs outside an
// OpenPoet session, or the session's tool policy left it out) it serves an
// empty MCP server instead of failing, so the agent shows no error.
func RunExec(args []string) int {
	if len(args) < 1 || strings.TrimSpace(args[0]) == "" {
		fmt.Fprintln(os.Stderr, "usage: openpoet mcp-exec <server-name>")
		return 2
	}
	name := strings.TrimSpace(args[0])
	server, ok := ResolveExecServer(os.Getenv(MCPConfigEnvVar), name)
	if !ok {
		fmt.Fprintf(os.Stderr, "[mcp-exec] %s is not configured for this session; serving no tools\n", name)
		ServeEmpty(os.Stdin, os.Stdout)
		return 0
	}
	cmd := exec.Command(server.Command, server.Args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = execServerEnv(os.Environ(), server.Env)
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "[mcp-exec] %s: %v\n", name, err)
		return 1
	}
	return 0
}

// execServerEnv is the parent environment without the session's MCP config
// (the child needs only its own entry) plus the server's env, which wins.
func execServerEnv(parent []string, extra map[string]string) []string {
	out := make([]string, 0, len(parent)+len(extra))
	for _, kv := range parent {
		key := kv
		if i := strings.IndexByte(kv, '='); i >= 0 {
			key = kv[:i]
		}
		if key == MCPConfigEnvVar {
			continue
		}
		if _, overridden := extra[key]; overridden {
			continue
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+extra[k])
	}
	return out
}

// ServeEmpty answers MCP over stdio with no tools, prompts or resources until
// the input ends.
func ServeEmpty(in io.Reader, out io.Writer) {
	reader := bufio.NewReader(in)
	for {
		line, err := reader.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			if resp := emptyServerResponse(line); resp != nil {
				_, _ = out.Write(append(resp, '\n'))
			}
		}
		if err != nil {
			return
		}
	}
}

func emptyServerResponse(line []byte) []byte {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &req) != nil || len(req.ID) == 0 || string(req.ID) == "null" {
		return nil // notifications (and garbage) get no answer
	}
	var result interface{}
	var rpcErr map[string]interface{}
	switch req.Method {
	case "initialize":
		version := req.Params.ProtocolVersion
		if version == "" {
			version = "2025-06-18"
		}
		result = map[string]interface{}{
			"protocolVersion": version,
			"capabilities":    map[string]interface{}{"tools": map[string]interface{}{}},
			"serverInfo":      map[string]interface{}{"name": "openpoet-empty", "version": "1.0.0"},
		}
	case "ping":
		result = map[string]interface{}{}
	case "tools/list":
		result = map[string]interface{}{"tools": []interface{}{}}
	case "prompts/list":
		result = map[string]interface{}{"prompts": []interface{}{}}
	case "resources/list":
		result = map[string]interface{}{"resources": []interface{}{}}
	default:
		rpcErr = map[string]interface{}{"code": -32601, "message": "method not found: " + req.Method}
	}
	resp := map[string]interface{}{"jsonrpc": "2.0", "id": req.ID}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}
	data, _ := json.Marshal(resp)
	return data
}
