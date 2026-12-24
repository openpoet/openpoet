package configsync

import (
	"openpoet/internal/database"
	"os"
	"path/filepath"
	"testing"
)

func TestSafePlaywrightTemplate(t *testing.T) {
	cs, p := setupConfigSyncTest(t)
	ctx := t.Context()
	if e := cs.db.CreateMCPServer(ctx, &database.MCPServer{Name: "playwright", Command: "playwright-mcp", Args: "[]", Env: `{"DISPLAY":":3"}`, Enabled: true}); e != nil {
		t.Fatal(e)
	}
	_, e := cs.db.Exec("INSERT INTO access_managed_sources VALUES(?,'profile','work')", p.ID)
	if e != nil {
		t.Fatal(e)
	}
	data := []byte(`{"mcpServers":{"playwright":{"command":"playwright-mcp","env":{"DISPLAY":":3"}}}}`)
	if e = os.WriteFile(filepath.Join(p.Path, ".mcp.json"), data, 0600); e != nil {
		t.Fatal(e)
	}
	if e = cs.importMCPsFromDisk(ctx, p.Path, p); e != nil {
		t.Error("safe config refused")
	}
	items, e := cs.antigravityMCPEntries(ctx, p)
	if e != nil || len(items) != 1 || items[0].Env["DISPLAY"] != ":3" {
		t.Error("base launcher missing")
	}
	m, e := cs.db.ManagedSources(ctx, p.ID)
	if e != nil {
		t.Fatal(e)
	}
	if m.CheckConfig([]byte(`{"mcpServers":{"playwright":{"command":"playwright-mcp","env":{"PLAYWRIGHT_MCP_EXTENSION_TOKEN":"invented"}}}}`), nil) == nil {
		t.Fatal("unsafe template allowed")
	}
}
