package session

import (
	"openpoet/internal/database"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrivateLaunch(t *testing.T) {
	must := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	db, err := database.New(filepath.Join(t.TempDir(), "lab.db"))
	must(err)
	defer db.Close()
	ctx := t.Context()
	p := &database.Project{Name: "sample", Path: t.TempDir(), Type: "local", Backend: "claude_code", BackendConfig: "{}"}
	must(db.CreateProject(ctx, p))
	const marker = "invented-marker"
	must(db.CreateMCPServer(ctx, &database.MCPServer{Name: "old", Command: marker, Args: "[]", Env: "{}", Enabled: true}))
	must(db.CreateProjectMCPServer(ctx, &database.ProjectMCPServer{ProjectID: p.ID, Name: "sample", Command: "tool", Args: "[]", Env: `{"SAMPLE":"invented-marker"}`, Enabled: true}))
	_, err = db.Exec("INSERT INTO access_managed_sources VALUES(?,'mcp','old'),(?,'mcp','sample')", p.ID, p.ID)
	must(err)
	m := &Manager{db: db}
	cfg, err := m.buildMCPConfigJSON(ctx, p, "session", "")
	must(err)
	args := []string{"--mcp-config", cfg}
	env := map[string]string{"OPENPOET_MCP_CONFIG_JSON": cfg}
	for _, data := range []string{cfg, buildPOSIXLauncherScript(env, p.Path, "cli", args, false), buildWindowsBatchScript(env, p.Path, "cli", args)} {
		if strings.Contains(data, marker) {
			t.Fatal("private input in launcher")
		}
	}
	sc, root := pipeSFTP(t)
	must(os.WriteFile(filepath.Join(root, ".openpoet"), nil, 0600))
	_, err = uploadPOSIXLaunchFiles(sc, env, p.Path, "cli", args, false)
	if err == nil || (&RemoteRunner{privateLaunch: true}).checkLauncherFailure() == nil {
		t.Fatal("inline fallback allowed")
	}
}
