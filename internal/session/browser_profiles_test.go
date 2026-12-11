package session

import (
	"context"
	"encoding/json"
	"path/filepath"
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
