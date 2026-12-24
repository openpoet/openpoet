package session

import (
	"context"
	"openpoet/internal/database"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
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
	must(db.CreateProjectMCPServer(ctx, &database.ProjectMCPServer{ProjectID: p.ID, Name: "visible", Command: "invented-public-tool", Args: "[]", Env: "{}", Enabled: true}))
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
	if err = os.WriteFile(filepath.Join(p.Path, ".mcp.json"), []byte(`{"mcpServers":{"sample":{"command":"tool"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &LocalRunner{workDir: p.Path}
	if e := m.startWithLaunchPolicy(ctx, p, runner); e != database.ErrUnsafeConfig || runner.ctx != nil {
		t.Fatal("stale project configuration reached Start")
	}
	if runtime.GOOS == "linux" {
		// Exercise a real PTY with a disposable stand-in for the CLI. Only
		// the child sees the launch file before the reader removes it.
		must(os.Remove(filepath.Join(p.Path, ".mcp.json")))
		t.Setenv("TMPDIR", t.TempDir())
		const verify = `test "$1" = --mcp-config && test -f "$2" &&
			test "$(stat -c %a "$2")" = 600 &&
			grep -q invented-public-tool "$2"`
		childArgs := append([]string{"-c", verify, "probe"}, args...)
		launch, err := NewLocalRunner(p.Path, map[string]string{"OPENPOET_BACKEND_BINARY": "/bin/sh"}, nil, childArgs, &ClaudeCodeBackend{})
		must(err)
		op, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		must(m.startWithLaunchPolicy(op, p, launch))
		defer launch.ptmx.Close()
		must(launch.Wait())
		for _, arg := range append(launch.cmd.Args, launch.cmd.Env...) {
			if strings.Contains(arg, marker) || strings.Contains(arg, cfg) {
				t.Fatal("protected input or configuration in child arguments or environment")
			}
		}
		path := launch.cmd.Args[len(launch.cmd.Args)-1]
		if !launch.privateLaunch || launch.PID() <= 0 || path == cfg || filepath.Dir(path) != os.TempDir() {
			t.Fatal("private runner did not start with an isolated file")
		}
		if _, e := os.Stat(path); !os.IsNotExist(e) {
			t.Fatal("private launch file survived the child")
		}
	}
	sc, root := pipeSFTP(t)
	must(os.WriteFile(filepath.Join(root, ".openpoet"), nil, 0600))
	_, err = uploadPOSIXLaunchFiles(sc, env, p.Path, "cli", args, false)
	if err == nil || (&RemoteRunner{privateLaunch: true}).checkLauncherFailure() == nil {
		t.Fatal("inline fallback allowed")
	}
}

type observedRunner struct {
	fakeRunner
	started bool
}

func (r *observedRunner) Start(context.Context) error { r.started = true; return nil }
func TestAccessReviewRunner(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "lab.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	p := &database.Project{Name: "sample", Path: t.TempDir(), Type: "local", Backend: "claude_code", BackendConfig: "{}"}
	if err = db.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	m := &Manager{db: db}
	r := &observedRunner{}
	if m.startWithLaunchPolicy(ctx, p, r) != nil || !r.started {
		t.Fatal("ordinary start blocked")
	}
	if _, err = db.Exec("INSERT INTO access_managed_sources VALUES(?,'mcp','sample')", p.ID); err != nil {
		t.Fatal(err)
	}
	r.started = false
	if m.startWithLaunchPolicy(ctx, p, r) == nil || r.started {
		t.Fatal("uncovered runner started")
	}
	for _, other := range []Runner{&RemoteCodexRunner{}, &AntigravityACPRunner{remote: true}} {
		if m.startWithLaunchPolicy(ctx, p, other) == nil {
			t.Fatal("unsupported backend allowed")
		}
	}
}

func TestProtectionReadFailureWithLabDisabled(t *testing.T) {
	t.Setenv("OPENPOET_ACCESS_DEV", "")
	db, err := database.New(filepath.Join(t.TempDir(), "policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	manager := &Manager{db: db}
	var projects []*database.Project
	for _, name := range []string{"protected", "ordinary"} {
		p := &database.Project{Name: name, Path: t.TempDir(), Type: "local", Backend: "claude_code", BackendConfig: "{}"}
		if err = db.CreateProject(ctx, p); err != nil {
			t.Fatal(err)
		}
		projects = append(projects, p)
	}
	db.MustExec("INSERT INTO access_managed_sources VALUES(?,'mcp','sample')", projects[0].ID)
	r := &observedRunner{}
	if manager.startWithLaunchPolicy(ctx, projects[1], r) != nil || !r.started {
		t.Fatal("ordinary launch failed with readable policy")
	}
	// Failure to load the policy must never be interpreted as an empty policy.
	db.MustExec("ALTER TABLE access_managed_sources RENAME TO unavailable_sources")
	for _, p := range projects {
		r := &observedRunner{}
		if manager.startWithLaunchPolicy(ctx, p, r) == nil || r.started {
			t.Fatal("runner started without a readable policy")
		}
		if _, e := manager.buildMCPConfigJSON(ctx, p, "sample", ""); e == nil {
			t.Fatal("configuration built without exclusions")
		}
	}
	db.MustExec("ALTER TABLE unavailable_sources RENAME TO access_managed_sources")
	r.started = false
	if manager.startWithLaunchPolicy(ctx, projects[1], r) != nil || !r.started {
		t.Fatal("ordinary launch did not recover")
	}
}
