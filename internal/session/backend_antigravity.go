package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// AntigravityBackend implements BackendStrategy for Google's Antigravity CLI
// (`agy`). It has two runtimes, mirroring Codex's app-server/tui split:
//
//   - "cli" (default): the interactive `agy` TUI in a PTY. Integration comes
//     from the workspace hooks file (.agents/hooks.json → `openpoet
//     hook-bridge`) and from what the terminal shows.
//   - "acp": OpenPoet drives `agy acp` over the Agent Client Protocol
//     (JSON-RPC on stdio) with a structured runner. Approvals, questions,
//     model/effort/mode changes, usage and the transcript come from the
//     protocol.
type AntigravityBackend struct{}

const (
	AntigravityRuntimeACP = "acp"
	AntigravityRuntimeCLI = "cli"

	// antigravityMCPConfigEnv mirrors mcp.MCPConfigEnvVar (the session
	// package does not import mcp).
	antigravityMCPConfigEnv = "OPENPOET_MCP_CONFIG_JSON"
)

func (b *AntigravityBackend) Type() BackendType         { return BackendAntigravity }
func (b *AntigravityBackend) BinaryName() string        { return "agy" }
func (b *AntigravityBackend) SupportsResume() bool      { return true }
func (b *AntigravityBackend) SupportsOTEL() bool        { return false }
func (b *AntigravityBackend) SupportsPlanCapture() bool { return true }
func (b *AntigravityBackend) SupportsAskUser() bool     { return true }
func (b *AntigravityBackend) PermissionSkipFlag() string {
	return "--dangerously-skip-permissions"
}
func (b *AntigravityBackend) HookFormat() string { return "antigravity" }

// AntigravityConfig holds Antigravity settings from project.backend_config.
// Credentials never live here: agy reuses the login cached by an interactive
// `agy` (or `agy acp --login`) run, or GEMINI_API_KEY from the service env.
type AntigravityConfig struct {
	Runtime         string `json:"runtime"`
	BinaryPath      string `json:"binary_path"`
	Model           string `json:"model"`
	ReasoningEffort string `json:"reasoning_effort"`
	// Mode is agy's execution mode: "default", "accept-edits", "auto" or "plan".
	Mode        string `json:"mode"`
	Agent       string `json:"agent"`
	Sandbox     bool   `json:"sandbox"`
	AutoApprove bool   `json:"auto_approve"`
	EnableMCP   bool   `json:"enable_mcp"`
	// IsolateSessions gives each OpenPoet session its own agy conversation
	// store in ACP mode, so concurrent `agy acp` processes do not resume (and
	// cancel) each other's interrupted turns (t3code issue #43012).
	IsolateSessions bool `json:"isolate_sessions"`
	// AuthMethod is the ACP authenticate method: "oauth-personal" (the
	// Google sign-in cached by an interactive `agy`), "gemini-api-key"
	// (GEMINI_API_KEY in the service env), "oauth-business" or
	// "agent-platform". Empty picks gemini-api-key when GEMINI_API_KEY is set
	// and oauth-personal otherwise. agy chooses its credential source from it
	// (t3code AntigravityAcpSupport.ts, authenticateEagerly).
	AuthMethod string `json:"auth_method"`
}

func parseAntigravityConfig(raw string) AntigravityConfig {
	cfg := AntigravityConfig{
		Runtime:         AntigravityRuntimeCLI,
		EnableMCP:       true,
		IsolateSessions: true,
	}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &cfg)
	}
	cfg.Runtime = NormalizeAntigravityRuntime(cfg.Runtime)
	cfg.Mode = NormalizeAntigravityMode(cfg.Mode)
	cfg.Model = strings.TrimSpace(cfg.Model)
	cfg.ReasoningEffort = strings.ToLower(strings.TrimSpace(cfg.ReasoningEffort))
	cfg.Agent = strings.TrimSpace(cfg.Agent)
	cfg.BinaryPath = strings.TrimSpace(cfg.BinaryPath)
	cfg.AuthMethod = strings.TrimSpace(cfg.AuthMethod)
	return cfg
}

// NormalizeAntigravityRuntime maps a configured runtime to "acp" or "cli";
// anything else is the CLI, the default.
func NormalizeAntigravityRuntime(v string) string {
	switch strings.TrimSpace(strings.ToLower(v)) {
	case "acp", "agent-client-protocol":
		return AntigravityRuntimeACP
	default:
		return AntigravityRuntimeCLI
	}
}

// NormalizeAntigravityMode maps a configured mode to one agy accepts. "" and
// "default" both mean agy's default (review) mode and normalize to "default".
// There is no "yolo" in the agy CLI: full access is the skip flag.
func NormalizeAntigravityMode(v string) string {
	switch s := strings.TrimSpace(strings.ToLower(v)); s {
	case "accept-edits", "accept_edits", "acceptedits":
		return "accept-edits"
	case "auto", "plan":
		return s
	default:
		return "default"
	}
}

// useAntigravityACP reports whether a project runs Antigravity over ACP.
func useAntigravityACP(backend, rawConfig string) bool {
	return BackendType(strings.TrimSpace(backend)) == BackendAntigravity &&
		parseAntigravityConfig(rawConfig).Runtime == AntigravityRuntimeACP
}

func (b *AntigravityBackend) BuildCLIArgs(cfg *SessionConfig) []string {
	ac := parseAntigravityConfig(cfg.BackendConfig)
	if ac.Runtime == AntigravityRuntimeACP {
		return b.buildACPArgs(cfg, ac)
	}
	var args []string
	if ac.Model != "" {
		args = append(args, "--model", ac.Model)
	}
	if ac.ReasoningEffort != "" {
		args = append(args, "--effort", ac.ReasoningEffort)
	}
	if ac.Mode != "default" {
		args = append(args, "--mode", ac.Mode)
	}
	if ac.Agent != "" {
		args = append(args, "--agent", ac.Agent)
	}
	if ac.Sandbox {
		args = append(args, "--sandbox")
	}
	if cfg.DangerouslySkipPermissions || ac.AutoApprove {
		args = append(args, b.PermissionSkipFlag())
	}
	if cfg.IsReopen {
		if id := strings.TrimSpace(cfg.ProviderSessionID); id != "" {
			args = append(args, "--conversation", id)
		} else {
			args = append(args, "--continue")
		}
	}
	return args
}

// buildACPArgs returns the `agy acp` arguments. Model, effort and mode are
// session config options in ACP, set after session/new, not flags.
func (b *AntigravityBackend) buildACPArgs(cfg *SessionConfig, ac AntigravityConfig) []string {
	args := []string{"acp"}
	if ac.Agent != "" {
		args = append(args, "--agent", ac.Agent)
	}
	if ac.Sandbox {
		args = append(args, "--sandbox")
	}
	if cfg.DangerouslySkipPermissions || ac.AutoApprove {
		args = append(args, b.PermissionSkipFlag())
	}
	return args
}

func (b *AntigravityBackend) BuildEnvVars(cfg *SessionConfig) map[string]string {
	ac := parseAntigravityConfig(cfg.BackendConfig)
	env := map[string]string{
		"OPENPOET_SESSION_ID": cfg.SessionID,
		"OPENPOET_BIN":        cfg.ExecPath,
		// The session must keep the binary it started with; agy updates
		// itself in the background otherwise. Only the exact value "true"
		// is honoured (t3code 4da8d19d08).
		"AGY_CLI_DISABLE_AUTO_UPDATE": "true",
	}
	// mcp-serve reads its API address from here when the MCP config entry
	// carries no --api-url (the workspace mcp_config.json is shared by every
	// session of the project, so it holds no per-session values).
	if cfg.ServerAddr != "" {
		env["OPENPOET_API_URL"] = "http://" + cfg.ServerAddr
	}
	// The workspace hooks reach OpenPoet only in the CLI runtime. Over ACP
	// the runner reports turns, tools and approvals itself; agy may still run
	// .agents/hooks.json, and without a hook URL the bridge answers neutrally
	// instead of reporting every event twice.
	if ac.Runtime == AntigravityRuntimeCLI {
		env["OPENPOET_HOOK_URL"] = "http://" + cfg.ServerAddr
	}
	if ac.BinaryPath != "" {
		env["OPENPOET_BACKEND_BINARY"] = expandCodexHome(ac.BinaryPath)
	}
	if ac.EnableMCP && strings.TrimSpace(cfg.MCPConfigJSON) != "" {
		// The workspace .agents/mcp_config.json launches each server through
		// `openpoet mcp-exec <name>`, which reads the session's servers from
		// here: secrets and session values stay out of the shared file. The
		// ACP runtime passes the same servers in session/new too; whichever
		// agy uses runs the real servers.
		env[antigravityMCPConfigEnv] = cfg.MCPConfigJSON
	}
	applySessionTokenEnv(env, cfg)
	return env
}

// antigravityTempDir is the per-session TMPDIR of a local agy process. The
// agy bundle unpacks a large runtime into TMPDIR on every launch and leaves it
// behind when killed (t3code 8c18b5bb21), so each session gets its own
// directory, removed when the session ends.
func antigravityTempDir(sessionID string) string {
	return filepath.Join(os.TempDir(), "openpoet-agy-"+sanitizeAntigravityPathPart(sessionID))
}

func sanitizeAntigravityPathPart(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "session"
	}
	return b.String()
}

func (b *AntigravityBackend) StartupMessage(binaryPath, workDir string) string {
	return fmt.Sprintf("\x1b[90mStarting Antigravity CLI from: %s\r\nWorking directory: %s\x1b[0m\r\n\r\n", binaryPath, workDir)
}

func (b *AntigravityBackend) NotFoundMessage() string {
	return "\r\n\x1b[31mError: Antigravity CLI (agy) not found in PATH.\r\n" +
		"Install it with: curl -fsSL https://antigravity.google/cli/install.sh | bash\r\n" +
		"then run `agy` once to sign in.\x1b[0m\r\n"
}
