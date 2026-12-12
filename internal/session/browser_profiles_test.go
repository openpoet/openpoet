package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"openpoet/internal/database"
)

func TestBuildMCPConfigInjectsOneServerPerBrowserProfile(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "browser-profiles.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	project := &database.Project{Name: "p", Path: t.TempDir(), Type: "local", Backend: "claude_code", BackendConfig: "{}"}
	if err := db.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateMCPServer(ctx, &database.MCPServer{Name: "playwright", Command: "/home/dev/bin/playwright-mcp", Args: `["--extension"]`, Env: `{}`, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []database.BrowserProfile{
		{ProjectID: project.ID, Name: "work", Mode: database.BrowserProfileDedicated, Browser: "chrome", UserDataDir: "/home/dev/.cache/openpoet-browser/work", Enabled: true},
		{ProjectID: project.ID, Name: "personal", Mode: database.BrowserProfileDedicated, Browser: "chrome", UserDataDir: "/home/dev/.cache/openpoet-browser/personal", Enabled: true},
	} {
		p := p
		if err := db.CreateBrowserProfile(ctx, &p); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := (&Manager{db: db}).buildMCPConfigJSON(ctx, project, "s", "")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		t.Fatal(err)
	}
	if _, ok := config.MCPServers["playwright"]; ok {
		t.Fatal("plain playwright server still injected")
	}
	work, ok := config.MCPServers["playwright-work"]
	if !ok || work.Command != "/home/dev/bin/playwright-mcp" {
		t.Fatalf("playwright-work missing or wrong: %s", raw)
	}
	want := []string{"--browser", "chrome", "--user-data-dir", "/home/dev/.cache/openpoet-browser/work"}
	if len(work.Args) != len(want) {
		t.Fatalf("args = %v, want %v", work.Args, want)
	}
	for i := range want {
		if work.Args[i] != want[i] {
			t.Fatalf("args = %v, want %v", work.Args, want)
		}
	}
	if _, ok := config.MCPServers["playwright-personal"]; !ok {
		t.Fatal("playwright-personal missing")
	}
}

// A browser and its extension belong to a machine: a profile shared in one
// project reaches every project on the same SSH host and user, and the
// project's default profile is also served as the plain "playwright" server,
// which shadows the host's own server of that name.
func TestBuildMCPConfigSharesHostProfilesAndServesTheDefaultAsPlaywright(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "shared-profiles.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	mac := func(name, path, host string) *database.Project {
		p := &database.Project{Name: name, Path: path, Type: "remote", Backend: "claude_code", BackendConfig: "{}",
			SSHHost: sql.NullString{String: host, Valid: true}, SSHUser: sql.NullString{String: "dev", Valid: true}}
		if err := db.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	owner := mac("owner", "/Users/dev", "192.0.2.10")
	consumer := mac("consumer", "/Users/dev/app", "192.0.2.10")
	elsewhere := mac("elsewhere", "/Users/dev/other", "192.0.2.20")
	// The global server is the Linux host's own: macOS sessions leave it out.
	if err := db.CreateMCPServer(ctx, &database.MCPServer{Name: "playwright", Command: "/home/dev/bin/playwright-mcp", Args: `["--headless"]`, Env: `{}`, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []database.BrowserProfile{
		{ProjectID: owner.ID, Name: "personal", Mode: database.BrowserProfileExtension, Browser: "chrome", ExtensionToken: "fake-extension-token-for-test", Enabled: true, Shared: true},
		{ProjectID: owner.ID, Name: "work", Mode: database.BrowserProfileDedicated, Browser: "chrome", UserDataDir: "/Users/dev/.cache/openpoet-browser/work", Enabled: true, Shared: true},
		{ProjectID: owner.ID, Name: "private", Mode: database.BrowserProfileDedicated, Browser: "chrome", UserDataDir: "/Users/dev/.cache/openpoet-browser/private", Enabled: true},
	} {
		p := p
		if err := db.CreateBrowserProfile(ctx, &p); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.SetDefaultBrowserProfile(ctx, consumer.ID, "personal"); err != nil {
		t.Fatal(err)
	}

	type server struct {
		Command string            `json:"command"`
		Args    []string          `json:"args"`
		Env     map[string]string `json:"env"`
	}
	build := func(p *database.Project) map[string]server {
		raw, err := (&Manager{db: db}).buildMCPConfigJSON(ctx, p, "s", "")
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			MCPServers map[string]server `json:"mcpServers"`
		}
		if raw == "" {
			return nil
		}
		if err := json.Unmarshal([]byte(raw), &config); err != nil {
			t.Fatal(err)
		}
		return config.MCPServers
	}

	got := build(consumer)
	personal, ok := got["playwright-personal"]
	if !ok {
		t.Fatalf("shared profile not injected: %v", got)
	}
	if personal.Command != "playwright-mcp" || len(personal.Args) != 1 || personal.Args[0] != "--extension" {
		t.Fatalf("playwright-personal = %+v, want the host's playwright-mcp with --extension", personal)
	}
	if personal.Env["PLAYWRIGHT_MCP_EXTENSION_TOKEN"] != "fake-extension-token-for-test" {
		t.Fatal("extension token not injected into the profile's environment")
	}
	if _, ok := got["playwright-work"]; !ok {
		t.Fatal("second shared profile missing")
	}
	if _, ok := got["playwright-private"]; ok {
		t.Fatal("an unshared profile reached another project")
	}
	alias, ok := got["playwright"]
	if !ok || len(alias.Args) != 1 || alias.Args[0] != "--extension" || alias.Env["PLAYWRIGHT_MCP_EXTENSION_TOKEN"] == "" {
		t.Fatalf("default profile not served as playwright: %+v", alias)
	}

	other := build(elsewhere)
	for name := range other {
		if strings.HasPrefix(name, "playwright") {
			t.Fatalf("a profile shared on another host reached %q: %v", name, other)
		}
	}
}
