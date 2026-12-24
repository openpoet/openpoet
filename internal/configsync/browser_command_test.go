package configsync

import (
	"encoding/json"
	"openpoet/internal/database"
	"slices"
	"testing"
)

func TestBrowserLaunchForms(t *testing.T) {
	for _, tc := range []struct {
		cmd  string
		args []string
	}{
		{"npx", []string{"-y", "@playwright/mcp@latest", "--browser", "chrome"}},
		{"npx", []string{"@playwright/mcp", "--extension"}},
		{"playwright-mcp", []string{"--viewport-size", "1280,720", "--browser=firefox", "--user-data-dir", "/tmp/dev profile"}},
		{"playwright-mcp", []string{"--user-data-dir=./profile", "--headless"}},
	} {
		cs, p := setupConfigSyncTest(t)
		ctx := t.Context()
		args, _ := json.Marshal(tc.args)
		if e := cs.db.CreateMCPServer(ctx, &database.MCPServer{Name: "playwright", Command: tc.cmd, Args: string(args), Enabled: true}); e != nil {
			t.Fatal(e)
		}
		if _, e := cs.db.Exec("INSERT INTO access_managed_sources VALUES(?,'profile','work')", p.ID); e != nil {
			t.Fatal(e)
		}
		m, e := cs.db.ManagedSources(ctx, p.ID)
		if e != nil {
			t.Fatal(e)
		}
		raw, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"playwright": map[string]any{"command": tc.cmd, "args": tc.args}}})
		if m.CheckConfig(raw, nil) != nil {
			t.Error("disk rejected safe launcher")
		}
		items, e := cs.antigravityMCPEntries(ctx, p)
		if e != nil || len(items) != 1 || !slices.Equal(items[0].Args, tc.args) {
			t.Error("launcher missing from Antigravity")
		}
	}
}
func TestUnsafeBrowserForms(t *testing.T) {
	for _, args := range [][]string{
		{"@playwright/mcp", "--browser", "--extension"},
		{"@playwright/mcp", "--user-data-dir", "--storage-state"},
		{"@playwright/mcp", "--user-data-dir=../private"},
		{"@playwright/mcp", "--user-data-dir=\u0024HOME"},
		{"@playwright/mcp", "--user-data-dir=https://example.com"},
		{"@playwright/mcp", "--headers", "invented"},
		{"@playwright/mcp", "--browser"},
		{"@playwright/mcp@other"}, {"@playwright/mcp", "--viewport-size", "invented"},
		{"--package", "@playwright/mcp"},
	} {
		if database.BrowserCommand("npx", args) {
			t.Error("unsafe launcher allowed")
		}
	}
}
