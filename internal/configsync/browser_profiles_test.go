package configsync

import (
	"context"
	"strings"
	"testing"

	"openpoet/internal/database"
)

func TestCodexConfigReplacesPlaywrightWithProfiles(t *testing.T) {
	cs, project := setupConfigSyncTest(t)
	ctx := context.Background()
	if err := cs.db.CreateProjectMCPServer(ctx, &database.ProjectMCPServer{
		ProjectID: project.ID, Name: "playwright", Command: "/home/dev/bin/playwright-mcp",
		Args: `["--extension"]`, Env: `{"PLAYWRIGHT_MCP_EXTENSION_TOKEN":"fixed-old-value"}`, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := cs.db.CreateBrowserProfile(ctx, &database.BrowserProfile{
		ProjectID: project.ID, Name: "work", Mode: database.BrowserProfileDedicated, Browser: "chrome",
		UserDataDir: "/home/dev/.cache/openpoet-browser/work", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	toml, err := cs.buildCodexConfigTOML(ctx, project)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(toml, "[mcp_servers.playwright]") || strings.Contains(toml, "fixed-old-value") {
		t.Fatalf("plain playwright server or its token survived:\n%s", toml)
	}
	if !strings.Contains(toml, "[mcp_servers.playwright-work]") || !strings.Contains(toml, `"--user-data-dir", "/home/dev/.cache/openpoet-browser/work"`) {
		t.Fatalf("profile server missing:\n%s", toml)
	}
}
