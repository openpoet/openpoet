package configsync

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"openpoet/internal/database"
	"openpoet/internal/secretvalue"
	"openpoet/internal/security"
)

func TestBuildAntigravityHooksJSONKeepsUserHooksAndFlatStop(t *testing.T) {
	existing := []byte(`{"my-linter":{"PostToolUse":[{"matcher":"run_command","hooks":[{"type":"command","command":"./lint.sh"}]}]},"openpoet":{"Stop":[]}}`)
	out, err := buildAntigravityHooksJSON(existing, "/home/dev/it's here")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]map[string][]map[string]interface{}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if _, ok := doc["my-linter"]; !ok {
		t.Fatal("user hook was dropped")
	}
	ours := doc["openpoet"]
	for _, event := range []string{"SessionStart", "PreInvocation", "PreToolUse", "PostToolUse", "Stop"} {
		if len(ours[event]) != 1 {
			t.Fatalf("%s handlers = %v", event, ours[event])
		}
	}
	// Stop (and the other non-tool events) list handlers directly: a group
	// wrapper makes agy reject the whole file.
	if _, wrapped := ours["Stop"][0]["hooks"]; wrapped || ours["Stop"][0]["type"] != "command" {
		t.Fatalf("Stop handler must be bare: %v", ours["Stop"][0])
	}
	if ours["PreToolUse"][0]["matcher"] != "*" {
		t.Fatalf("PreToolUse group = %v", ours["PreToolUse"][0])
	}
	cmd := ours["Stop"][0]["command"].(string)
	if cmd != `sh '/home/dev/it'"'"'s here/.agents/hooks/openpoet-bridge.sh' Stop` {
		t.Fatalf("command = %q", cmd)
	}
	again, _ := buildAntigravityHooksJSON(out, "/home/dev/it's here")
	if string(again) != string(out) {
		t.Fatal("regenerating hooks.json must be stable")
	}
}

func TestBuildAntigravityHooksJSONRejectsInvalidExisting(t *testing.T) {
	if _, err := buildAntigravityHooksJSON([]byte("{not json"), "/p"); err == nil {
		t.Fatal("a broken user hooks.json must not be overwritten silently")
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
	for _, rel := range []string{antigravityHooksRelPath, antigravityBridgeRelPath, antigravityMCPRelPath} {
		data, err := os.ReadFile(filepath.Join(project.Path, rel))
		if err != nil {
			t.Fatalf("%s not written: %v", rel, err)
		}
		if strings.Contains(string(data), "agy-config-secret") {
			t.Fatalf("%s holds an MCP secret", rel)
		}
	}
	mcpJSON, _ := os.ReadFile(filepath.Join(project.Path, antigravityMCPRelPath))
	if !strings.Contains(string(mcpJSON), `"secretive"`) || !strings.Contains(string(mcpJSON), `"openpoet"`) {
		t.Fatalf("mcp_config.json = %s", mcpJSON)
	}
	if info, err := os.Stat(filepath.Join(project.Path, antigravityBridgeRelPath)); err != nil || info.Mode().Perm()&0100 == 0 {
		t.Fatal("bridge must be executable")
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

type agyBridgeHit struct {
	event, id, sessionID, token, body string
}

func agyBridgeServer(t *testing.T, status int, reply string) (*httptest.Server, func() []agyBridgeHit) {
	t.Helper()
	var mu sync.Mutex
	var hits []agyBridgeHit
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		hits = append(hits, agyBridgeHit{event: r.URL.Query().Get("event"), id: r.Header.Get("X-Hook-Event-ID"),
			sessionID: r.Header.Get("X-Session-ID"), token: r.Header.Get("X-Hook-Token"), body: string(body)})
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(server.Close)
	return server, func() []agyBridgeHit {
		mu.Lock()
		defer mu.Unlock()
		return append([]agyBridgeHit(nil), hits...)
	}
}

func runAgyBridge(t *testing.T, env []string, event, input string) string {
	t.Helper()
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not available")
	}
	path := filepath.Join(t.TempDir(), "openpoet-bridge.sh")
	if err := os.WriteFile(path, []byte(antigravityBridgeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", path, event)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("bridge failed: %v", err)
	}
	return strings.TrimSpace(string(out))
}

func TestAgyBridgeScriptParses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "b.sh")
	_ = os.WriteFile(path, []byte(antigravityBridgeScript), 0o755)
	if out, err := exec.Command("sh", "-n", path).CombinedOutput(); err != nil {
		t.Fatalf("bridge does not parse: %v %s", err, out)
	}
}

func TestAgyBridgeForwardsAndEchoesResponse(t *testing.T) {
	server, hits := agyBridgeServer(t, http.StatusOK, `{"decision":"deny","reason":"conflict"}`)
	env := append(os.Environ(), "OPENPOET_HOOK_URL="+server.URL, "OPENPOET_SESSION_ID=sess-agy", "OPENPOET_HOOK_TOKEN=tok")
	got := runAgyBridge(t, env, "PreToolUse", `{"hookEventName":"PreToolUse","toolCall":{"name":"run_command"}}`)
	if got != `{"decision":"deny","reason":"conflict"}` {
		t.Fatalf("bridge output = %q", got)
	}
	h := hits()
	if len(h) != 1 || h[0].event != "PreToolUse" || h[0].sessionID != "sess-agy" || h[0].token != "tok" || h[0].id == "" || !strings.Contains(h[0].body, "run_command") {
		t.Fatalf("hits = %+v", h)
	}
}

func TestAgyBridgeIsNeutralOutsideOpenPoet(t *testing.T) {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "OPENPOET_") {
			env = append(env, kv)
		}
	}
	if got := runAgyBridge(t, env, "PreToolUse", `{}`); got != `{"decision":"allow"}` {
		t.Fatalf("PreToolUse outside a session = %q", got)
	}
	if got := runAgyBridge(t, env, "Stop", `{}`); got != `{}` {
		t.Fatalf("Stop outside a session = %q", got)
	}
}

func TestAgyBridgeFailsOpenWhenServerErrors(t *testing.T) {
	server, _ := agyBridgeServer(t, http.StatusUnauthorized, `{"error":"x"}`)
	env := append(os.Environ(), "OPENPOET_HOOK_URL="+server.URL, "OPENPOET_SESSION_ID=s", "OPENPOET_HOOK_TOKEN=bad")
	if got := runAgyBridge(t, env, "PreToolUse", `{}`); got != `{"decision":"allow"}` {
		t.Fatalf("PreToolUse on server error = %q", got)
	}
}
