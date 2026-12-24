package database

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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
func BrowserCommand(cmd string, args []string) bool {
	switch filepath.Base(cmd) {
	case "playwright-mcp", "playwright", "mcp-server-playwright", "playwright-mcp.cmd":
	default:
		return false
	}
	for _, arg := range args {
		switch arg {
		case "--headless", "--isolated", "--extension", "--no-sandbox":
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
	for name, cfg := range user.Projects {
		if strings.EqualFold(filepath.Clean(name), filepath.Clean(project)) && s.CheckConfig(cfg, nil) != nil {
			return ErrUnsafeConfig
		}
	}
	return nil
}
