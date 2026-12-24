package configsync

import (
	"encoding/json"
	"openpoet/internal/database"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedSources(t *testing.T) {
	cs, p := setupConfigSyncTest(t)
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const marker = "invented-marker"
	must(cs.db.CreateMCPServer(ctx, &database.MCPServer{Name: "playwright", Command: marker, Enabled: true, Args: "[]", Env: "{}"}))
	must(cs.db.CreateProjectMCPServer(ctx, &database.ProjectMCPServer{ProjectID: p.ID, Name: "old", Command: marker, Enabled: true, Args: "[]", Env: "{}"}))
	must(cs.db.CreateBrowserProfile(ctx, &database.BrowserProfile{ProjectID: p.ID, Name: "sample", Mode: database.BrowserProfileDedicated, Browser: "chrome", UserDataDir: marker, Enabled: true, Shared: true}))
	_, err := cs.db.Exec("INSERT INTO access_managed_sources VALUES(?,'mcp','OLD'),(?,'profile','sample'),(?,'mcp','imported')", p.ID, p.ID, p.ID)
	must(err)
	assertClean := func(value any) {
		t.Helper()
		data, err := json.Marshal(value)
		must(err)
		if strings.Contains(string(data), marker) {
			t.Fatal("legacy entry leaked")
		}
	}
	toml, err := cs.buildCodexConfigTOML(ctx, p)
	must(err)
	assertClean(toml)
	oc, err := cs.buildOpenCodeMCPConfig(ctx, p)
	must(err)
	assertClean(oc)
	config := map[string]any{"mcp": map[string]any{"Old": marker}}
	must(cs.mergeOpenCodeConfig(ctx, config, p))
	assertClean(config)
	ag, err := cs.antigravityMCPEntries(ctx, p)
	must(err)
	assertClean(ag)
	raw := []byte(`{"mcpServers":{"imported":{"command":"invented-marker"},"kept":{"command":"ok"}}}`)
	filtered, err := cs.filterManagedMCP(ctx, p, raw)
	must(err)
	assertClean(string(filtered))
	if !strings.Contains(string(filtered), "kept") {
		t.Fatal("unrelated server lost")
	}
	must(os.WriteFile(filepath.Join(p.Path, ".mcp.json"), raw, 0600))
	if cs.importMCPsFromDisk(ctx, p.Path, p) == nil {
		t.Fatal("stale entry accepted")
	}
	if _, err = cs.db.GetProjectMCPServerByName(ctx, p.ID, "imported"); err == nil {
		t.Fatal("reimported")
	}
	other := &database.Project{Name: "other", Type: "local", Path: t.TempDir(), Backend: "codex", BackendConfig: "{}"}
	must(cs.db.CreateProject(ctx, other))
	profiles, _, err := cs.db.ResolveSessionBrowserProfiles(ctx, other)
	must(err)
	if len(profiles) > 0 {
		t.Fatal("protected profile shared")
	}
}
func TestAccessReviewStaleDiskEntry(t *testing.T) {
	cs, p := setupConfigSyncTest(t)
	_, err := cs.db.Exec("INSERT INTO access_managed_sources VALUES(?,'mcp','sample')", p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if os.WriteFile(filepath.Join(p.Path, ".mcp.json"), []byte(`{"mcpServers":{"sample":{"command":"test"}}}`), 0600) != nil {
		t.Fatal("fixture")
	}
	if cs.importMCPsFromDisk(t.Context(), p.Path, p) == nil {
		t.Fatal("Claude can still read a stale entry")
	}
}
