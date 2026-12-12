package session

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"openpoet/internal/database"
	"openpoet/internal/secretvalue"
	"openpoet/internal/security"
)

// A Mac session must not get the global "playwright" server's Linux path: it
// fails with ENOENT there and, under the same name, hides the playwright
// server the Mac configures for itself.
func TestBuildMCPConfigLeavesLinuxGlobalOutOfMacSessions(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "session-mac-mcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	encryptor, err := security.NewEncryptor("session-mac-mcp-test")
	if err != nil {
		t.Fatal(err)
	}
	command, _ := secretvalue.Encrypt(encryptor, "/home/dev/.nvm/current/bin/playwright-mcp")
	if err := db.CreateMCPServer(ctx, &database.MCPServer{
		Name: "playwright", Command: command, Args: `["--headless"]`, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateMCPServer(ctx, &database.MCPServer{
		Name: "portable", Command: "npx", Args: `["some-mcp"]`, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	newProject := func(name, path string) *database.Project {
		p := &database.Project{Name: name, Path: path, Type: "remote", Backend: "claude_code", BackendConfig: "{}"}
		if err := db.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	manager := &Manager{db: db}
	manager.SetSecretDecryptor(encryptor.Decrypt)
	servers := func(p *database.Project) map[string]struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	} {
		raw, err := manager.buildMCPConfigJSON(ctx, p, "session-1", "")
		if err != nil {
			t.Fatal(err)
		}
		var config struct {
			MCPServers map[string]struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"mcpServers"`
		}
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &config); err != nil {
				t.Fatal(err)
			}
		}
		return config.MCPServers
	}

	mac := servers(newProject("mac", "/Users/dev/app"))
	if got, ok := mac["playwright"]; ok {
		t.Fatalf("Mac session got the Linux playwright server: %+v", got)
	}
	if mac["portable"].Command != "npx" {
		t.Fatalf("Mac session lost the portable global server: %+v", mac)
	}

	linux := servers(newProject("linux", "/home/dev/app"))
	if linux["playwright"].Command != "/home/dev/.nvm/current/bin/playwright-mcp" {
		t.Fatalf("Linux session lost the global playwright server: %+v", linux)
	}

	overridden := newProject("mac-override", "/Users/dev/other")
	if err := db.CreateProjectMCPServer(ctx, &database.ProjectMCPServer{
		ProjectID: overridden.ID, Name: "playwright", Command: "/Users/dev/.nvm/versions/node/v20/bin/playwright-mcp",
		Args: `["--extension"]`, Env: `{}`, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	got := servers(overridden)["playwright"]
	if got.Command != "/Users/dev/.nvm/versions/node/v20/bin/playwright-mcp" || len(got.Args) != 1 || got.Args[0] != "--extension" {
		t.Fatalf("Mac project override was not injected: %+v", got)
	}
}
