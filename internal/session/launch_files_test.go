package session

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pkg/sftp"

	"openpoet/internal/database"
)

const testBearer = "opst1_session-1.c2VjcmV0LWJlYXJlci12YWx1ZQ"

func TestOpenPoetMCPEntryCarriesBearerInEnvNotArgs(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "bearer-env.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	project := &database.Project{Name: "p", Path: t.TempDir(), Type: "local", Backend: "claude_code", BackendConfig: "{}"}
	if err := db.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	m := &Manager{db: db, serverAddr: "localhost:8080", execPath: "/usr/bin/openpoet"}
	raw, err := m.buildMCPConfigJSON(ctx, project, "session-1", testBearer)
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		MCPServers map[string]map[string]interface{} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(raw), &config); err != nil {
		t.Fatal(err)
	}
	entry := config.MCPServers["openpoet"]
	if entry == nil {
		t.Fatalf("openpoet MCP not injected: %s", raw)
	}
	args, _ := json.Marshal(entry["args"])
	if strings.Contains(string(args), testBearer) || strings.Contains(string(args), "--session-token") {
		t.Fatalf("bearer still in args: %s", args)
	}
	if got := extractMCPServeToken(entry); got != testBearer {
		t.Fatalf("extractMCPServeToken = %q, want the bearer from env", got)
	}
}

func TestExtractMCPServeTokenReadsLegacyArg(t *testing.T) {
	entry := map[string]interface{}{"args": []interface{}{"mcp-serve", "--session-token", testBearer}}
	if got := extractMCPServeToken(entry); got != testBearer {
		t.Fatalf("got %q", got)
	}
}

func TestWriteLocalMCPConfigFileMovesInlineJSON(t *testing.T) {
	config := `{"mcpServers":{"openpoet":{"env":{"OPENPOET_SESSION_TOKEN":"` + testBearer + `"}}}}`
	args := []string{"--session-id", "s", "--mcp-config", config, "--model", "x"}
	out, file, err := writeLocalMCPConfigFile(args)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(file) })
	if file == "" || out[3] != file {
		t.Fatalf("args not rewritten: %v", out)
	}
	if args[3] != config {
		t.Fatal("input args were modified in place")
	}
	for _, a := range out {
		if strings.Contains(a, testBearer) {
			t.Fatalf("bearer still in args: %v", out)
		}
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
	data, _ := os.ReadFile(file)
	if string(data) != config {
		t.Fatal("file content differs from the inline config")
	}
}

func TestWriteLocalMCPConfigFileLeavesPathsAlone(t *testing.T) {
	args := []string{"--mcp-config", "/tmp/already.json"}
	out, file, err := writeLocalMCPConfigFile(args)
	if err != nil || file != "" || out[1] != "/tmp/already.json" {
		t.Fatalf("got %v %q %v", out, file, err)
	}
}

func TestBuildPOSIXLauncherScript(t *testing.T) {
	script := buildPOSIXLauncherScript(
		map[string]string{"B_VAR": "it's", "A_VAR": "plain"},
		"/home/dev/project", "claude",
		[]string{"--mcp-config", "/home/dev/.openpoet/run/mcp-1.json", "--append-system-prompt", "a b"},
		true,
	)
	want := "#!/bin/sh\n" +
		"rm -f -- \"$0\"\n" +
		"export PATH=\"$HOME/.local/bin:$HOME/.nvm/current/bin:/usr/local/bin:$PATH\"\n" +
		nvmNodeBinPATH +
		"export A_VAR='plain'\n" +
		"export B_VAR='it'\\''s'\n" +
		"cd '/home/dev/project' || exit 1\n" +
		remoteAgentRecord +
		"exec claude '--mcp-config' '/home/dev/.openpoet/run/mcp-1.json' '--append-system-prompt' 'a b'\n"
	if script != want {
		t.Fatalf("script:\n%s\nwant:\n%s", script, want)
	}
}

// pipeSFTP returns an SFTP client served from a temporary directory of the
// local filesystem (the in-memory handler does not implement chmod).
func pipeSFTP(t *testing.T) (*sftp.Client, string) {
	t.Helper()
	root := t.TempDir()
	cr, sw := io.Pipe()
	sr, cw := io.Pipe()
	server, err := sftp.NewServer(struct {
		io.Reader
		io.WriteCloser
	}{sr, sw}, sftp.WithServerWorkingDirectory(root))
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve()
	client, err := sftp.NewClientPipe(cr, cw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// Close the server's side first so the client's reader sees EOF.
		sw.Close()
		cw.Close()
		client.Close()
	})
	return client, root
}

func TestUploadPOSIXLaunchFiles(t *testing.T) {
	sc, root := pipeSFTP(t)
	config := `{"mcpServers":{"playwright":{"env":{"PLAYWRIGHT_MCP_EXTENSION_TOKEN":"ext-value-123"}}}}`
	env := map[string]string{"OPENPOET_SESSION_TOKEN": testBearer}
	files, err := uploadPOSIXLaunchFiles(sc, env, "/home/dev/p", "claude", []string{"--mcp-config", config}, true)
	if err != nil {
		t.Fatal(err)
	}
	if files.MCPConfig == "" || files.Launcher == "" || files.LaunchArgs[1] != files.MCPConfig {
		t.Fatalf("unexpected files: %+v", files)
	}
	read := func(name string) string {
		f, err := sc.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		b, _ := io.ReadAll(f)
		return string(b)
	}
	if read(files.MCPConfig) != config {
		t.Fatal("MCP config file content differs")
	}
	launcher := read(files.Launcher)
	if strings.Contains(launcher, "ext-value-123") {
		t.Fatal("launcher embeds the MCP config instead of its path")
	}
	if !strings.Contains(launcher, files.MCPConfig) || !strings.Contains(launcher, "export OPENPOET_SESSION_TOKEN=") {
		t.Fatalf("launcher misses the config path or env:\n%s", launcher)
	}
	if !strings.HasPrefix(files.MCPConfig, "/") || !strings.HasPrefix(files.Launcher, "/") || files.LaunchArgs[1] != files.MCPConfig {
		t.Fatalf("launch paths must be absolute: %+v", files)
	}
	if !strings.HasPrefix(files.Launcher, root) {
		t.Fatalf("launcher %s outside the working directory %s", files.Launcher, root)
	}
	dirInfo, err := sc.Stat(filepath.Dir(files.Launcher))
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("launch dir mode = %v (%v), want 700", dirInfo, err)
	}
	for _, name := range []string{files.MCPConfig, files.Launcher} {
		info, err := sc.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 600", name, info.Mode().Perm())
		}
	}
}

func TestRemoteLaunchFilesAreHandedOverOnce(t *testing.T) {
	r := &RemoteRunner{launcherPath: "/home/dev/.openpoet/run/launch-a.sh", mcpConfigPath: "/home/dev/.openpoet/run/mcp-a.json"}
	_, paths := r.takeLaunchFiles()
	if len(paths) != 2 || paths[0] != "/home/dev/.openpoet/run/launch-a.sh" || paths[1] != "/home/dev/.openpoet/run/mcp-a.json" {
		t.Fatalf("first take = %v, want launcher and MCP config", paths)
	}
	if _, again := r.takeLaunchFiles(); len(again) != 0 {
		t.Fatalf("second take = %v, want nothing: Stop and the exit watcher must not both delete", again)
	}
	removeRemoteFiles(nil, []string{"/home/dev/x"}) // no client: a no-op, not a panic
}
