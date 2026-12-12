package configsync

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"openpoet/internal/database"
	"openpoet/internal/secretvalue"
	"openpoet/internal/security"
)

func TestConfigSyncResolvesEncryptedMCPForOpenCodeAndCodex(t *testing.T) {
	cs, project := setupConfigSyncTest(t)
	encryptor, err := security.NewEncryptor("configsync-mcp-runtime-test")
	if err != nil {
		t.Fatal(err)
	}
	cs.decryptFunc = encryptor.Decrypt
	command, _ := secretvalue.Encrypt(encryptor, "node")
	args, _ := secretvalue.Encrypt(encryptor, `["server.js"]`)
	env, _ := secretvalue.Encrypt(encryptor, `{"TOKEN":"config-secret"}`)
	if err := cs.db.CreateMCPServer(context.Background(), &database.MCPServer{
		Name: "encrypted", Command: command, Args: args, Env: env, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	openCode, err := cs.buildOpenCodeMCPConfig(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	entry := openCode["encrypted"].(map[string]interface{})
	parts := entry["command"].([]string)
	if len(parts) != 2 || parts[0] != "node" || parts[1] != "server.js" {
		t.Fatalf("OpenCode command = %#v", parts)
	}
	if entry["environment"].(map[string]string)["TOKEN"] != "config-secret" {
		t.Fatalf("OpenCode environment = %#v", entry["environment"])
	}

	toml, err := cs.buildCodexConfigTOML(context.Background(), project)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(toml, `command = "node"`) || !strings.Contains(toml, `TOKEN = "config-secret"`) {
		t.Fatalf("Codex config did not contain resolved values:\n%s", toml)
	}
	if strings.Contains(toml, "ciphertext") || strings.Contains(toml, command) {
		t.Fatal("Codex config retained the storage envelope")
	}
}

func TestConfigSyncEncryptsNewMCPImportsWhenCompositionProvidesEncryptor(t *testing.T) {
	cs, project := setupConfigSyncTest(t)
	encryptor, err := security.NewEncryptor("configsync-mcp-import-test")
	if err != nil {
		t.Fatal(err)
	}
	cs.SetSecretEncryptor(encryptor)
	content := `{"mcpServers":{"imported":{"command":"node","args":["server.js"],"env":{"TOKEN":"import-secret"}}}}`
	if err := os.WriteFile(filepath.Join(project.Path, ".mcp.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cs.importMCPsFromDisk(context.Background(), project.Path, project); err != nil {
		t.Fatal(err)
	}
	stored, err := cs.db.GetProjectMCPServerByName(context.Background(), project.ID, "imported")
	if err != nil {
		t.Fatal(err)
	}
	for label, value := range map[string]string{"command": stored.Command, "args": stored.Args, "env": stored.Env} {
		if !secretvalue.IsEncrypted(value) {
			t.Fatalf("%s import was stored as plaintext", label)
		}
	}
	resolved, err := secretvalue.Resolve(stored.Env, encryptor.Decrypt)
	if err != nil || !strings.Contains(resolved, "import-secret") {
		t.Fatalf("resolved env = %q, err=%v", resolved, err)
	}
}

// A global MCP server is injected into every project, so on a fleet mixing a
// Linux host with a Windows one its single absolute command could only ever
// satisfy one of them — the Windows sessions died with os error 3.
func TestConfigSyncWritesWindowsVariantForWindowsProjects(t *testing.T) {
	cs, posixProject := setupConfigSyncTest(t)
	encryptor, err := security.NewEncryptor("configsync-mcp-windows-test")
	if err != nil {
		t.Fatal(err)
	}
	cs.decryptFunc = encryptor.Decrypt
	ctx := context.Background()

	command, _ := secretvalue.Encrypt(encryptor, "/home/dev/.nvm/current/bin/playwright-mcp")
	args, _ := secretvalue.Encrypt(encryptor, `["--headless"]`)
	commandWindows, _ := secretvalue.Encrypt(encryptor, "node")
	argsWindows, _ := secretvalue.Encrypt(encryptor, `["C:\\Users\\dev\\AppData\\Roaming\\npm\\node_modules\\@playwright\\mcp\\cli.js","--headless"]`)
	if err := cs.db.CreateMCPServer(ctx, &database.MCPServer{
		Name: "playwright", Command: command, Args: args, Env: "",
		CommandWindows: commandWindows, ArgsWindows: argsWindows, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	windowsProject := &database.Project{
		Name: "sample", Path: `C:\Users\dev\projects\sample`,
		Type: "remote", Backend: "codex", BackendConfig: "{}",
	}
	if err := cs.db.CreateProject(ctx, windowsProject); err != nil {
		t.Fatal(err)
	}

	windowsTOML, err := cs.buildCodexConfigTOML(ctx, windowsProject)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(windowsTOML, `command = "node"`) || !strings.Contains(windowsTOML, `cli.js`) {
		t.Fatalf("Windows project did not get the variant:\n%s", windowsTOML)
	}
	if strings.Contains(windowsTOML, "/home/dev") {
		t.Fatalf("Windows project inherited the Linux path:\n%s", windowsTOML)
	}

	posixTOML, err := cs.buildCodexConfigTOML(ctx, posixProject)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(posixTOML, "/home/dev/.nvm/current/bin/playwright-mcp") {
		t.Fatalf("POSIX project lost its command:\n%s", posixTOML)
	}
	if strings.Contains(posixTOML, "cli.js") {
		t.Fatalf("POSIX project got the Windows variant:\n%s", posixTOML)
	}
}

func TestConfigSyncLeavesLinuxGlobalOutOfMacProjects(t *testing.T) {
	cs, _ := setupConfigSyncTest(t)
	encryptor, err := security.NewEncryptor("configsync-mcp-mac-test")
	if err != nil {
		t.Fatal(err)
	}
	cs.decryptFunc = encryptor.Decrypt
	ctx := context.Background()

	command, _ := secretvalue.Encrypt(encryptor, "/home/dev/.nvm/current/bin/playwright-mcp")
	if err := cs.db.CreateMCPServer(ctx, &database.MCPServer{
		Name: "playwright", Command: command, Args: `["--headless"]`, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	macProject := &database.Project{
		Name: "mac", Path: "/Users/dev/app",
		Type: "remote", Backend: "codex", BackendConfig: "{}",
	}
	if err := cs.db.CreateProject(ctx, macProject); err != nil {
		t.Fatal(err)
	}

	toml, err := cs.buildCodexConfigTOML(ctx, macProject)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(toml, "/home/dev") {
		t.Fatalf("Mac Codex config got the Linux path:\n%s", toml)
	}
	openCode, err := cs.buildOpenCodeMCPConfig(ctx, macProject)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := openCode["playwright"]; ok {
		t.Fatalf("Mac OpenCode config got the Linux playwright server: %+v", openCode)
	}
	antigravity, err := cs.antigravityMCPEntries(ctx, macProject)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range antigravity {
		if e.Name == "playwright" {
			t.Fatalf("Mac Antigravity config got the Linux playwright server: %+v", e)
		}
	}
}
