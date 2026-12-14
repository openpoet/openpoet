package session

import (
	"openpoet/internal/database"
	"reflect"
	"strings"
	"testing"
)

func TestGetBackendAntigravity(t *testing.T) {
	b := GetBackend("antigravity")
	if b.Type() != BackendAntigravity {
		t.Fatalf("GetBackend(antigravity) = %s", b.Type())
	}
	if b.BinaryName() != "agy" || !b.SupportsResume() {
		t.Fatalf("binary=%q resume=%v", b.BinaryName(), b.SupportsResume())
	}
}

func TestParseAntigravityConfigDefaults(t *testing.T) {
	cfg := parseAntigravityConfig("")
	if cfg.Runtime != AntigravityRuntimeACP || !cfg.EnableMCP || !cfg.IsolateSessions || cfg.Mode != "default" {
		t.Fatalf("defaults = %+v", cfg)
	}
	cfg = parseAntigravityConfig(`{"runtime":"ACP","mode":"accept_edits","enable_mcp":false,"isolate_sessions":false,"reasoning_effort":" High "}`)
	if cfg.Runtime != AntigravityRuntimeACP || cfg.Mode != "accept-edits" || cfg.EnableMCP || cfg.IsolateSessions || cfg.ReasoningEffort != "high" {
		t.Fatalf("parsed = %+v", cfg)
	}
}

func TestNormalizeAntigravityModeRejectsYolo(t *testing.T) {
	// The agy CLI has no "yolo" mode; sending it fails session setup
	// (t3code 51675e0473). Unknown values fall back to the default mode.
	for in, want := range map[string]string{"": "default", "yolo": "default", "auto_edit": "default", "auto": "auto", "PLAN": "plan", "accept-edits": "accept-edits"} {
		if got := NormalizeAntigravityMode(in); got != want {
			t.Errorf("NormalizeAntigravityMode(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestAntigravityCLIRuntimeRunsOverACP: the agy TUI is not supported; a
// "runtime":"cli" left in a project's backend_config starts `agy acp`, and a
// reopen never passes the TUI's --conversation/--continue flags.
func TestAntigravityCLIRuntimeRunsOverACP(t *testing.T) {
	b := &AntigravityBackend{}
	for _, raw := range []string{"", `{"runtime":"cli","model":"m","mode":"plan"}`, `{"runtime":"tui"}`} {
		if got := parseAntigravityConfig(raw).Runtime; got != AntigravityRuntimeACP {
			t.Fatalf("runtime for %q = %q", raw, got)
		}
		args := b.BuildCLIArgs(&SessionConfig{BackendConfig: raw, IsReopen: true, ProviderSessionID: "conv-1"})
		if !reflect.DeepEqual(args, []string{"acp"}) {
			t.Fatalf("args for %q = %q, want [acp]", raw, args)
		}
	}
}

func TestAntigravityACPArgs(t *testing.T) {
	args := (&AntigravityBackend{}).BuildCLIArgs(&SessionConfig{
		BackendConfig: `{"runtime":"acp","model":"gemini-3-pro","reasoning_effort":"high","mode":"auto","agent":"a","auto_approve":true}`,
	})
	// Model, effort and mode are ACP session config options, not flags.
	want := []string{"acp", "--agent", "a", "--dangerously-skip-permissions"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("acp args = %q, want %q", args, want)
	}
}

func TestAntigravityEnv(t *testing.T) {
	b := &AntigravityBackend{}
	env := b.BuildEnvVars(&SessionConfig{
		SessionID:          "sid",
		ServerAddr:         "localhost:8080",
		ExecPath:           "/opt/openpoet",
		BackendConfig:      `{"binary_path":"/opt/agy/agy"}`,
		AppendSystemPrompt: "task context",
		MCPToken:           "opst1_x",
		HookToken:          "opht1_y",
	})
	checks := map[string]string{
		"OPENPOET_SESSION_ID":         "sid",
		"OPENPOET_API_URL":            "http://localhost:8080",
		"OPENPOET_BIN":                "/opt/openpoet",
		"AGY_CLI_DISABLE_AUTO_UPDATE": "true",
		"OPENPOET_BACKEND_BINARY":     "/opt/agy/agy",
		"OPENPOET_SESSION_TOKEN":      "opst1_x",
		"OPENPOET_HOOK_TOKEN":         "opht1_y",
	}
	for k, want := range checks {
		if env[k] != want {
			t.Errorf("env[%s] = %q, want %q", k, env[k], want)
		}
	}
}

func TestAntigravityEnvMCPConfigAndNoHookURL(t *testing.T) {
	b := &AntigravityBackend{}
	const mcp = `{"mcpServers":{"openpoet":{"command":"/opt/openpoet","args":["mcp-serve"]}}}`
	env := b.BuildEnvVars(&SessionConfig{SessionID: "sid", ServerAddr: "127.0.0.1:8080", MCPConfigJSON: mcp})
	if env[antigravityMCPConfigEnv] != mcp || env["OPENPOET_API_URL"] != "http://127.0.0.1:8080" {
		t.Fatalf("env = %v", env)
	}
	// The ACP runner reports turns, tools and approvals itself; no hook URL.
	if _, ok := env["OPENPOET_HOOK_URL"]; ok {
		t.Fatal("Antigravity sessions must not get a workspace hook URL")
	}
	if _, ok := b.BuildEnvVars(&SessionConfig{BackendConfig: `{"enable_mcp":false}`, MCPConfigJSON: mcp})[antigravityMCPConfigEnv]; ok {
		t.Fatal("enable_mcp=false must not expose the MCP config")
	}
}

func TestUseAntigravityACP(t *testing.T) {
	for _, raw := range []string{"", `{"runtime":"acp"}`, `{"runtime":"cli"}`} {
		if !useAntigravityACP("antigravity", raw) {
			t.Fatalf("antigravity with %q must use ACP", raw)
		}
	}
	if useAntigravityACP("codex", `{"runtime":"acp"}`) {
		t.Fatal("other backends never use the Antigravity ACP runner")
	}
}

func TestAntigravityTempDirIsSanitized(t *testing.T) {
	dir := antigravityTempDir("../../etc/x")
	if strings.Contains(dir, "..") || !strings.HasSuffix(dir, "openpoet-agy-etcx") {
		t.Fatalf("temp dir = %q", dir)
	}
}

func TestProjectForReopenKeepsAntigravity(t *testing.T) {
	project := &database.Project{Backend: "claude_code"}
	got := ProjectForReopen(project, &database.Session{Backend: "antigravity"})
	if got.Backend != "antigravity" || project.Backend != "claude_code" {
		t.Fatalf("reopen backend = %q, project default = %q", got.Backend, project.Backend)
	}
}
