package configsync

import (
	"encoding/json"
	"openpoet/internal/database"
	"strings"
	"testing"
)

func TestProtectedBrowserDirectory(t *testing.T) {
	cs, p := setupConfigSyncTest(t)
	ctx := t.Context()
	profile := database.BrowserProfile{ProjectID: p.ID, Name: "work", Mode: database.BrowserProfileDedicated, UserDataDir: "/srv/browsers/private-dir", Enabled: true}
	if err := cs.db.CreateBrowserProfile(ctx, &profile); err != nil {
		t.Fatal(err)
	}
	if _, e := cs.db.Exec("INSERT INTO access_managed_sources VALUES(?,'profile','work')", p.ID); e != nil {
		t.Fatal(e)
	}
	m, e := cs.db.ManagedSources(ctx, p.ID)
	if e != nil {
		t.Fatal(e)
	}
	for idx, dir := range []string{profile.UserDataDir, "/srv/browsers/./PRIVATE-dir/", "/home/dev/.cache/openpoet-browser/work", "/tmp/" + strings.Repeat("Aa0z", 10), "/tmp/ghp_" + "invented", "/tmp/sk-" + "example", "/tmp/eyJabc.def.ghi"} {
		args := []string{"--user-data-dir", dir}
		if idx%2 == 1 {
			args = []string{"--user-data-dir=" + dir}
		}
		raw, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"playwright": map[string]any{"command": "playwright-mcp", "args": args}}})
		if m.CheckConfig(raw, nil) == nil {
			t.Errorf("unsafe disk directory case %d", idx)
		}
		if idx == 0 {
			encoded, _ := json.Marshal(args)
			if e = cs.db.CreateMCPServer(ctx, &database.MCPServer{Name: "playwright", Command: "playwright-mcp", Args: string(encoded), Enabled: true}); e != nil {
				t.Fatal(e)
			}
			items, err := cs.antigravityMCPEntries(ctx, p)
			if err != nil || len(items) != 0 {
				t.Error("protected directory reached launcher")
			}
		}
	}
	if m.CheckConfig([]byte(`{"mcpServers":{"playwright":{"command":"playwright-mcp","args":["--user-data-dir","/srv/browsers/other"]}}}`), nil) != nil {
		t.Error("unrelated directory blocked")
	}
}
