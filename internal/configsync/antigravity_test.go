package configsync

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"openpoet/internal/database"
	"openpoet/internal/secretvalue"
	"openpoet/internal/security"
)

// TestDropAntigravityHooksKeepsUserHooks: the hook set the removed agy CLI
// runtime used goes; the user's own hooks and a hooks.json OpenPoet never
// wrote stay untouched.
func TestDropAntigravityHooksKeepsUserHooks(t *testing.T) {
	existing := []byte(`{"my-linter":{"PostToolUse":[{"matcher":"run_command","hooks":[{"type":"command","command":"./lint.sh"}]}]},"openpoet":{"Stop":[]}}`)
	out, changed, empty := dropAntigravityHooks(existing)
	if !changed || empty {
		t.Fatalf("changed=%v empty=%v", changed, empty)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["openpoet"]; ok || doc["my-linter"] == nil {
		t.Fatalf("hooks.json = %s", out)
	}
	if _, changed, empty := dropAntigravityHooks([]byte(`{"openpoet":{"Stop":[]}}`)); !changed || !empty {
		t.Fatal("a hooks.json with only OpenPoet's hooks must be removed")
	}
	for _, untouched := range []string{"", "{not json", `{"my-linter":{}}`} {
		if _, changed, _ := dropAntigravityHooks([]byte(untouched)); changed {
			t.Fatalf("%q must be left alone", untouched)
		}
	}
}

func TestBuildAntigravityMCPConfigLocalUsesLaunchersOnly(t *testing.T) {
	existing := []byte(`{"mcpServers":{"mine":{"serverUrl":"https://example.com/mcp/"},"gone":{"command":"/bin/sh","args":["-c","exec \"$OPENPOET_BIN\" mcp-exec \"$0\"","gone"]}}}`)
	out, err := buildAntigravityMCPConfigLocal(existing, []string{"github"})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		MCPServers map[string]struct {
			Command   string   `json:"command"`
			Args      []string `json:"args"`
			ServerURL string   `json:"serverUrl"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.MCPServers["mine"].ServerURL != "https://example.com/mcp/" {
		t.Fatal("user's own server was dropped")
	}
	if _, ok := doc.MCPServers["gone"]; ok {
		t.Fatal("a launcher for a server no longer in OpenPoet must be removed")
	}
	for _, name := range []string{"openpoet", "github"} {
		e := doc.MCPServers[name]
		if e.Command != "/bin/sh" || len(e.Args) != 3 || e.Args[2] != name || !strings.Contains(e.Args[1], "mcp-exec") {
			t.Fatalf("%s launcher = %+v", name, e)
		}
	}
}

func TestSyncToLocalAntigravityWritesNoSecretsAndExcludesFiles(t *testing.T) {
	cs, project := setupConfigSyncTest(t)
	project.Backend = "antigravity"
	encryptor, err := security.NewEncryptor("configsync-agy-test")
	if err != nil {
		t.Fatal(err)
	}
	cs.decryptFunc = encryptor.Decrypt
	env, _ := secretvalue.Encrypt(encryptor, `{"TOKEN":"agy-config-secret"}`)
	if err := cs.db.CreateMCPServer(context.Background(), &database.MCPServer{
		Name: "secretive", Command: "node", Args: `["server.js"]`, Env: env, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(project.Path, ".git", "info"), 0755); err != nil {
		t.Fatal(err)
	}

	if err := cs.SyncToProject(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(project.Path, antigravityMCPRelPath))
	if err != nil {
		t.Fatalf("%s not written: %v", antigravityMCPRelPath, err)
	}
	if strings.Contains(string(data), "agy-config-secret") {
		t.Fatalf("%s holds an MCP secret", antigravityMCPRelPath)
	}
	// ACP needs no workspace hooks: neither file is written.
	for _, rel := range []string{antigravityHooksRelPath, antigravityBridgeRelPath} {
		if _, err := os.Stat(filepath.Join(project.Path, rel)); !os.IsNotExist(err) {
			t.Fatalf("%s must not be written (err=%v)", rel, err)
		}
	}
	mcpJSON, _ := os.ReadFile(filepath.Join(project.Path, antigravityMCPRelPath))
	if !strings.Contains(string(mcpJSON), `"secretive"`) || !strings.Contains(string(mcpJSON), `"openpoet"`) {
		t.Fatalf("mcp_config.json = %s", mcpJSON)
	}
	if _, err := os.Stat(filepath.Join(project.Path, ".agents", "skills")); err != nil {
		t.Fatal(".agents/skills not created")
	}
	exclude, _ := os.ReadFile(filepath.Join(project.Path, ".git", "info", "exclude"))
	for _, line := range antigravityExcludeLines {
		if strings.Count(string(exclude), line) != 1 {
			t.Fatalf("exclude lacks %q:\n%s", line, exclude)
		}
	}
	// A second sync adds nothing to the exclude file.
	if err := cs.SyncToProject(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(filepath.Join(project.Path, ".git", "info", "exclude"))
	if string(again) != string(exclude) {
		t.Fatal("exclude lines duplicated on resync")
	}
}

func TestBuildAntigravityMCPConfigRemoteWritesServers(t *testing.T) {
	out, err := buildAntigravityMCPConfigRemote(nil, []codexMCPConfigEntry{{Name: "db", Command: "node", Args: []string{"s.js"}, Env: map[string]string{"A": "b"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), `"command": "node"`) || strings.Contains(string(out), "openpoet") {
		t.Fatalf("remote config = %s", out)
	}
}

// TestSyncToLocalAntigravityRemovesCLIHooks: a workspace synced while the agy
// CLI runtime existed loses OpenPoet's hook set and bridge on the next sync,
// and keeps the user's own hooks.
func TestSyncToLocalAntigravityRemovesCLIHooks(t *testing.T) {
	cs, project := setupConfigSyncTest(t)
	project.Backend = "antigravity"
	hooksPath := filepath.Join(project.Path, antigravityHooksRelPath)
	bridgePath := filepath.Join(project.Path, antigravityBridgeRelPath)
	if err := os.MkdirAll(filepath.Dir(bridgePath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bridgePath, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hooksPath, []byte(`{"mine":{"Stop":[]},"openpoet":{"Stop":[]}}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := cs.SyncToProject(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bridgePath); !os.IsNotExist(err) {
		t.Fatalf("bridge left behind (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Dir(bridgePath)); !os.IsNotExist(err) {
		t.Fatalf("empty hooks dir left behind (err=%v)", err)
	}
	data, err := os.ReadFile(hooksPath)
	if err != nil || strings.Contains(string(data), "openpoet") || !strings.Contains(string(data), `"mine"`) {
		t.Fatalf("hooks.json = %s (err=%v)", data, err)
	}
}
