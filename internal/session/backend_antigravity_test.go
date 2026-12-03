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
	if cfg.Runtime != AntigravityRuntimeCLI || !cfg.EnableMCP || !cfg.IsolateSessions || cfg.Mode != "default" {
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

func TestAntigravityCLIArgs(t *testing.T) {
	b := &AntigravityBackend{}
	args := b.BuildCLIArgs(&SessionConfig{
		BackendConfig:              `{"runtime":"cli","model":"gemini-3-pro","reasoning_effort":"high","mode":"plan","agent":"reviewer","sandbox":true}`,
		DangerouslySkipPermissions: true,
	})
	want := []string{"--model", "gemini-3-pro", "--effort", "high", "--mode", "plan", "--agent", "reviewer", "--sandbox", "--dangerously-skip-permissions"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
}

func TestAntigravityCLIArgsDefaultModeOmitsFlag(t *testing.T) {
	args := (&AntigravityBackend{}).BuildCLIArgs(&SessionConfig{BackendConfig: `{"runtime":"cli","model":"m","reasoning_effort":"low"}`})
	for _, a := range args {
		if a == "--mode" || a == "--dangerously-skip-permissions" {
			t.Fatalf("unexpected %s in %q", a, args)
		}
	}
}

func TestAntigravityCLIArgsResume(t *testing.T) {
	b := &AntigravityBackend{}
	args := b.BuildCLIArgs(&SessionConfig{BackendConfig: `{"runtime":"cli"}`, IsReopen: true, ProviderSessionID: " 0f6f107f-c720-4c9a-8e12-7d4b1f9a2c08 "})
	if !reflect.DeepEqual(args, []string{"--conversation", "0f6f107f-c720-4c9a-8e12-7d4b1f9a2c08"}) {
		t.Fatalf("resume args = %q", args)
	}
	args = b.BuildCLIArgs(&SessionConfig{BackendConfig: `{"runtime":"cli"}`, IsReopen: true})
	if !reflect.DeepEqual(args, []string{"--continue"}) {
		t.Fatalf("continue args = %q", args)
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
		BackendConfig:      `{"runtime":"cli","binary_path":"/opt/agy/agy"}`,
		AppendSystemPrompt: "task context",
		MCPToken:           "opst1_x",
		HookToken:          "opht1_y",
	})
	checks := map[string]string{
		"OPENPOET_SESSION_ID":         "sid",
		"OPENPOET_HOOK_URL":           "http://localhost:8080",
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

func TestAntigravitySystemPromptIsTakenOnceByTheFirstCLIStart(t *testing.T) {
	m := &Manager{}
	b := &AntigravityBackend{}
	m.rememberAntigravitySystemPrompt(b, &SessionConfig{SessionID: "s1", BackendConfig: `{"runtime":"cli"}`, AppendSystemPrompt: "ctx"})
	if got := m.TakeAntigravitySystemPrompt("s1"); got != "ctx" {
		t.Fatalf("first take = %q", got)
	}
	if got := m.TakeAntigravitySystemPrompt("s1"); got != "" {
		t.Fatalf("second take = %q, want empty (injected messages persist)", got)
	}
	m.rememberAntigravitySystemPrompt(b, &SessionConfig{SessionID: "s2", BackendConfig: `{"runtime":"cli"}`, AppendSystemPrompt: "ctx", IsReopen: true})
	m.rememberAntigravitySystemPrompt(b, &SessionConfig{SessionID: "s3", BackendConfig: `{"runtime":"acp"}`, AppendSystemPrompt: "ctx"})
	m.rememberAntigravitySystemPrompt(&CodexBackend{}, &SessionConfig{SessionID: "s4", AppendSystemPrompt: "ctx"})
	for _, id := range []string{"s2", "s3", "s4"} {
		if got := m.TakeAntigravitySystemPrompt(id); got != "" {
			t.Fatalf("%s: unexpected prompt %q", id, got)
		}
	}
}

func TestAntigravityEnvMCPConfigAndHookURLPerRuntime(t *testing.T) {
	b := &AntigravityBackend{}
	const mcp = `{"mcpServers":{"openpoet":{"command":"/opt/openpoet","args":["mcp-serve"]}}}`
	cli := b.BuildEnvVars(&SessionConfig{ServerAddr: "127.0.0.1:8080", BackendConfig: `{"runtime":"cli"}`, MCPConfigJSON: mcp})
	if cli[antigravityMCPConfigEnv] != mcp || cli["OPENPOET_HOOK_URL"] != "http://127.0.0.1:8080" {
		t.Fatalf("cli env = %v", cli)
	}
	if _, ok := b.BuildEnvVars(&SessionConfig{BackendConfig: `{"runtime":"cli","enable_mcp":false}`, MCPConfigJSON: mcp})[antigravityMCPConfigEnv]; ok {
		t.Fatal("enable_mcp=false must not expose the MCP config")
	}
	acpEnv := b.BuildEnvVars(&SessionConfig{ServerAddr: "127.0.0.1:8080", BackendConfig: `{"runtime":"acp"}`, MCPConfigJSON: mcp})
	// The workspace launchers serve the real servers in ACP too.
	if acpEnv[antigravityMCPConfigEnv] != mcp {
		t.Fatalf("acp env MCP config = %q", acpEnv[antigravityMCPConfigEnv])
	}
	// The runner reports ACP events; the hook bridge must stay neutral.
	if _, ok := acpEnv["OPENPOET_HOOK_URL"]; ok {
		t.Fatal("ACP sessions must not give the workspace hook bridge a URL")
	}
	if acpEnv["OPENPOET_SESSION_ID"] == "" && acpEnv["OPENPOET_API_URL"] == "" {
		t.Fatalf("acp env lost its session values: %v", acpEnv)
	}
}

func TestUseAntigravityACP(t *testing.T) {
	if !useAntigravityACP("antigravity", `{"runtime":"acp"}`) {
		t.Fatal("runtime acp must use ACP")
	}
	if useAntigravityACP("antigravity", "") || useAntigravityACP("antigravity", `{"runtime":"cli"}`) || useAntigravityACP("codex", `{"runtime":"acp"}`) {
		t.Fatal("the CLI is the default runtime; other backends never use it")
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
