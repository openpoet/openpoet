package database

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

var ErrUnsafeConfig = errors.New("cannot verify removal of protected project configuration")

func (s ManagedSources) CheckConfig(raw []byte, readErr error) error {
	if len(s) == 0 || os.IsNotExist(readErr) {
		return nil
	}
	if readErr != nil {
		return ErrUnsafeConfig
	}
	var cfg struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return ErrUnsafeConfig
	}
	for name := range cfg.Servers {
		if s.Excluded(name) || s.Template(name) && !SafeBrowserTemplate(cfg.Servers[name]) {
			return ErrUnsafeConfig
		}
	}
	return nil
}

// Only known non-credential settings may cross a profile boundary. Opaque
// envelopes and arbitrary CLI arguments are not evidence of a clean file.
func TemplateEnvironment(raw string) string {
	var env map[string]string
	if json.Unmarshal([]byte(raw), &env) != nil {
		return "{}"
	}
	for key := range env {
		switch key {
		case "DISPLAY", "WAYLAND_DISPLAY", "LANG", "TZ", "XDG_RUNTIME_DIR":
		default:
			delete(env, key)
		}
	}
	if len(env) == 0 {
		return "{}"
	}
	filtered, _ := json.Marshal(env)
	return string(filtered)
}

var playwrightPackage = regexp.MustCompile(`^@playwright/mcp(@(latest|[0-9]+\.[0-9]+\.[0-9]+))?$`)
var viewportSize = regexp.MustCompile(`^[1-9][0-9]{0,4},[1-9][0-9]{0,4}$`)
var plainDirectory = regexp.MustCompile(`^([A-Za-z]:/|~/)?[\pL\pN_./][\pL\pN_./ -]*$`)

func browserPath(name string) bool {
	name = strings.ReplaceAll(name, `\`, "/")
	return len(name) <= 4096 && plainDirectory.MatchString(name) && !strings.Contains("/"+name+"/", "/../") && !strings.Contains(name, "//")
}

// Parse only the known CLI grammar. Never evaluate command strings or
// accept arbitrary npx packages, config files, headers or substitutions.
func BrowserCommand(cmd string, args []string) bool {
	if !browserPath(cmd) {
		return false
	}
	switch path.Base(strings.ReplaceAll(cmd, `\`, "/")) {
	case "playwright-mcp", "playwright", "mcp-server-playwright", "playwright-mcp.cmd":
	case "npx", "npx.cmd":
		if len(args) > 0 && (args[0] == "-y" || args[0] == "--yes") {
			args = args[1:]
		}
		if len(args) == 0 || !playwrightPackage.MatchString(args[0]) {
			return false
		}
		args = args[1:]
	default:
		return false
	}
	for len(args) > 0 {
		flag, value, inline := strings.Cut(args[0], "=")
		args = args[1:]
		switch flag {
		case "--headless", "--isolated", "--extension", "--no-sandbox":
			if inline {
				return false
			}
		case "--browser", "--user-data-dir", "--viewport-size":
			if !inline {
				if len(args) == 0 {
					return false
				}
				value, args = args[0], args[1:]
			}
			if flag == "--viewport-size" {
				if !viewportSize.MatchString(value) {
					return false
				}
				continue
			}
			if flag == "--user-data-dir" {
				if !browserPath(value) {
					return false
				}
				continue
			}
			switch value {
			case "chrome", "chromium", "firefox", "webkit", "msedge":
			default:
				return false
			}
		default:
			return false
		}
	}
	return true
}
func SafeBrowserTemplate(raw []byte) bool {
	var entry struct {
		Command string
		Args    []string
		Env     map[string]string
		Type    string
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&entry) != nil || !BrowserCommand(entry.Command, entry.Args) || entry.Type != "" && entry.Type != "stdio" {
		return false
	}
	if len(entry.Env) == 0 {
		return true
	}
	env, _ := json.Marshal(entry.Env)
	return TemplateEnvironment(string(env)) == string(env)
}

// Claude loads user-wide MCP entries and per-workspace entries from the
// same file. No credential data is returned to the caller or logged.
func (s ManagedSources) CheckUserConfig(project string, raw []byte, readErr error) error {
	return s.CheckWorkspaceConfig([]string{project}, raw, readErr, filepath.EvalSymlinks)
}

// Resolve aliases on the machine where the runner will execute. A worktree
// can inherit project settings as well as have its own entry.
func (s ManagedSources) CheckWorkspaceConfig(roots []string, raw []byte, readErr error, resolve func(string) (string, error)) error {
	if e := s.CheckConfig(raw, readErr); e != nil {
		return e
	}
	if os.IsNotExist(readErr) {
		return nil
	}
	var user struct{ Projects map[string]json.RawMessage }
	if json.Unmarshal(raw, &user) != nil {
		return ErrUnsafeConfig
	}
	keys := map[string]bool{}
	add := func(v string) { keys[strings.ToLower(filepath.Clean(v))] = true }
	for _, root := range roots {
		if root == "" {
			continue
		}
		add(root)
		real, e := resolve(root)
		if e != nil {
			return ErrUnsafeConfig
		}
		add(real)
	}
	for name, cfg := range user.Projects {
		if s.CheckConfig(cfg, nil) == nil {
			continue
		}
		if keys[strings.ToLower(filepath.Clean(name))] {
			return ErrUnsafeConfig
		}
		real, e := resolve(name)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil || keys[strings.ToLower(filepath.Clean(real))] {
			return ErrUnsafeConfig
		}
	}
	return nil
}
