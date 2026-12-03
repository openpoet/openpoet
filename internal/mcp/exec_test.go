package mcp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestResolveExecServer(t *testing.T) {
	cfg := `{"mcpServers":{"openpoet":{"command":"/opt/openpoet","args":["mcp-serve","--session-id","s1"]},"db":{"command":"node","args":["db.js"],"env":{"TOKEN":"x"}},"blank":{"command":" "}}}`
	s, ok := ResolveExecServer(cfg, "db")
	if !ok || s.Command != "node" || len(s.Args) != 1 || s.Env["TOKEN"] != "x" {
		t.Fatalf("db = %+v ok=%v", s, ok)
	}
	for _, name := range []string{"missing", "blank"} {
		if _, ok := ResolveExecServer(cfg, name); ok {
			t.Fatalf("%s must not resolve", name)
		}
	}
	if _, ok := ResolveExecServer("", "db"); ok {
		t.Fatal("no config must not resolve")
	}
	if _, ok := ResolveExecServer("{bad", "db"); ok {
		t.Fatal("bad config must not resolve")
	}
}

func TestExecServerEnvDropsSessionConfigAndOverrides(t *testing.T) {
	env := execServerEnv([]string{"PATH=/bin", MCPConfigEnvVar + "={...}", "TOKEN=parent"}, map[string]string{"TOKEN": "child", "B": "1"})
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, MCPConfigEnvVar) {
		t.Fatal("child must not inherit the whole session MCP config")
	}
	if !strings.Contains(joined, "TOKEN=child") || strings.Contains(joined, "TOKEN=parent") || !strings.Contains(joined, "PATH=/bin") || !strings.Contains(joined, "B=1") {
		t.Fatalf("env = %v", env)
	}
}

func TestServeEmptyAnswersRequestsOnly(t *testing.T) {
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/roots/list_changed"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":"x","method":"tools/call"}`,
	}, "\n")
	var out bytes.Buffer
	ServeEmpty(strings.NewReader(in), &out)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("responses = %q", lines)
	}
	var init struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
		} `json:"result"`
	}
	_ = json.Unmarshal([]byte(lines[0]), &init)
	if init.Result.ProtocolVersion != "2025-03-26" {
		t.Fatalf("initialize = %s", lines[0])
	}
	if !strings.Contains(lines[1], `"tools":[]`) {
		t.Fatalf("tools/list = %s", lines[1])
	}
	if !strings.Contains(lines[2], `-32601`) || !strings.Contains(lines[2], `"id":"x"`) {
		t.Fatalf("tools/call = %s", lines[2])
	}
}
