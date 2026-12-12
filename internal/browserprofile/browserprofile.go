// Package browserprofile turns a project's named browser profiles into
// Playwright MCP servers, one per profile ("playwright-<name>").
//
// The Playwright MCP server configured as "playwright" (global or project)
// supplies the launcher: its command, its arguments minus the ones that pick
// a browser or a connection mode, and its environment minus the extension
// token. Each profile then adds its own mode:
//
//   - dedicated: --browser <browser> --user-data-dir <dir>. The profile owns a
//     browser data directory; its account is signed in there once and no
//     token exists.
//   - extension: --extension, with PLAYWRIGHT_MCP_EXTENSION_TOKEN set from the
//     profile's encrypted token when it has one (without a token the
//     extension asks for approval on each connection), and
//     --profile-dir-name when the profile names the browser profile
//     directory the extension lives in (otherwise the server picks the last
//     used one that has the extension).
//
// When a project has enabled profiles, the plain "playwright" server is not
// injected: a session picks the account by the server it calls. A project's
// default profile is the exception: it is also served as "playwright", which
// shadows a host-level server of that name (a Mac's own ~/.claude.json one).
//
// Profiles marked shared are offered to every project on the same host.
package browserprofile

import (
	"fmt"
	"regexp"
	"strings"

	"openpoet/internal/database"
	"openpoet/internal/secretvalue"
)

// BaseServerName is the configured Playwright MCP server profiles derive from.
const BaseServerName = "playwright"

// ServerPrefix starts every profile's MCP server name.
const ServerPrefix = "playwright-"

// DefaultCommand runs the Playwright MCP server when no "playwright" server is
// configured.
const DefaultCommand = "playwright-mcp"

// ExtensionTokenEnv is the variable the Playwright MCP server reads the
// extension token from.
const ExtensionTokenEnv = "PLAYWRIGHT_MCP_EXTENSION_TOKEN"

// Server is one MCP server launch: command, arguments and environment.
type Server struct {
	Command string
	Args    []string
	Env     map[string]string
}

// Named is a profile's server and the MCP name it is injected under.
type Named struct {
	Name   string
	Server Server
}

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// ValidName reports whether name can be a profile name (lowercase letters,
// digits and dashes, up to 40 characters, starting with a letter or digit).
func ValidName(name string) bool { return nameRE.MatchString(name) }

// ServerName is the MCP server name of a profile.
func ServerName(profile string) string { return ServerPrefix + profile }

// Browsers a dedicated profile may launch (Playwright channel names).
var Browsers = map[string]bool{"chrome": true, "msedge": true, "chromium": true, "firefox": true, "webkit": true}

// flags that select the browser or the connection mode, with whether each
// takes a value. A profile sets these itself.
var modeFlags = map[string]bool{
	"--extension":        false,
	"--isolated":         false,
	"--user-data-dir":    true,
	"--browser":          true,
	"--cdp-endpoint":     true,
	"--storage-state":    true,
	"--executable-path":  true,
	"--profile-dir-name": true,
}

// stripModeArgs removes the browser and mode flags from args, in both the
// "--flag value" and "--flag=value" forms.
func stripModeArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		flag := arg
		if eq := strings.IndexByte(arg, '='); eq > 0 {
			flag = arg[:eq]
			if _, ok := modeFlags[flag]; ok {
				continue
			}
		}
		if takesValue, ok := modeFlags[flag]; ok {
			if takesValue && i+1 < len(args) {
				i++
			}
			continue
		}
		out = append(out, arg)
	}
	return out
}

// Servers returns the MCP servers of the enabled profiles, built on base (the
// configured "playwright" server, or nil for DefaultCommand). Disabled
// profiles are skipped. A dedicated profile without a data directory, or an
// unreadable token, is an error: the session must not start with a server
// that would silently drive the wrong account.
func Servers(base *Server, profiles []database.BrowserProfile, decrypt secretvalue.DecryptFunc) ([]Named, error) {
	command := DefaultCommand
	var baseArgs []string
	baseEnv := map[string]string{}
	if base != nil && strings.TrimSpace(base.Command) != "" {
		command = base.Command
		baseArgs = stripModeArgs(base.Args)
		for k, v := range base.Env {
			if k != ExtensionTokenEnv {
				baseEnv[k] = v
			}
		}
	}
	out := make([]Named, 0, len(profiles))
	for _, p := range profiles {
		if !p.Enabled {
			continue
		}
		args := append([]string(nil), baseArgs...)
		env := make(map[string]string, len(baseEnv)+1)
		for k, v := range baseEnv {
			env[k] = v
		}
		switch p.Mode {
		case database.BrowserProfileExtension:
			args = append(args, "--extension")
			if dir := strings.TrimSpace(p.ProfileDirName); dir != "" {
				args = append(args, "--profile-dir-name", dir)
			}
			if strings.TrimSpace(p.ExtensionToken) != "" {
				token, err := secretvalue.Resolve(p.ExtensionToken, decrypt)
				if err != nil {
					return nil, fmt.Errorf("browser profile %q: read extension token: %w", p.Name, err)
				}
				if token != "" {
					env[ExtensionTokenEnv] = token
				}
			}
		case database.BrowserProfileDedicated, "":
			if strings.TrimSpace(p.UserDataDir) == "" {
				return nil, fmt.Errorf("browser profile %q has no data directory", p.Name)
			}
			browser := p.Browser
			if browser == "" {
				browser = "chrome"
			}
			args = append(args, "--browser", browser, "--user-data-dir", p.UserDataDir)
		default:
			return nil, fmt.Errorf("browser profile %q has unknown mode %q", p.Name, p.Mode)
		}
		server := Server{Command: command, Args: args}
		if len(env) > 0 {
			server.Env = env
		}
		out = append(out, Named{Name: ServerName(p.Name), Server: server})
	}
	return out, nil
}

// WithDefault appends the default profile's server once more under
// BaseServerName, when def names one of named.
func WithDefault(named []Named, def string) []Named {
	if def == "" {
		return named
	}
	for _, n := range named {
		if n.Name == ServerName(def) {
			return append(named, Named{Name: BaseServerName, Server: n.Server})
		}
	}
	return named
}
