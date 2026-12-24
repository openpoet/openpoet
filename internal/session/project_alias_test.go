package session

import (
	"encoding/json"
	"openpoet/internal/database"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestProtectedProjectAliases(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	db, e := database.New(filepath.Join(t.TempDir(), "lab.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	root := t.TempDir()
	p := database.Project{Name: "sample", Type: "local", Path: root}
	if e = db.CreateProject(ctx, &p); e != nil {
		t.Fatal(e)
	}
	if _, e = db.Exec("INSERT INTO access_managed_sources VALUES(?,'mcp','sample')", p.ID); e != nil {
		t.Fatal(e)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if e = os.Symlink(root, alias); e != nil {
		t.Fatal(e)
	}
	wt := filepath.Join(root, ".openpoet", "worktrees", "lab")
	git := func(args ...string) {
		c := exec.Command("git", args...)
		c.Dir = root
		if e := c.Run(); e != nil {
			t.Fatal(e)
		}
	}
	git("init", "-q")
	git("-c", "user.name=Dev", "-c", "user.email=dev@example.com", "commit", "--allow-empty", "-qm", "example")
	git("worktree", "add", "--detach", wt)
	for name, pair := range map[string][2]string{"symlink": {alias, root}, "reverse": {root, alias}, "worktree": {wt, root}, "worktree-direct": {wt, wt}} {
		t.Run(name, func(t *testing.T) {
			cwd, key := pair[0], pair[1]
			data, _ := json.Marshal(map[string]any{"projects": map[string]any{key: map[string]any{"mcpServers": map[string]any{"sample": struct{}{}}}}})
			if e := os.WriteFile(filepath.Join(home, ".claude.json"), data, 0600); e != nil {
				t.Fatal(e)
			}
			lane := p
			lane.Path = cwd
			r, _ := NewLocalRunner(cwd, map[string]string{"OPENPOET_BACKEND_BINARY": "/bin/true"}, nil, nil, &ClaudeCodeBackend{})
			err := (&Manager{db: db}).startWithLaunchPolicy(ctx, &lane, r)
			if err == nil {
				r.Wait()
				r.ptmx.Close()
			}
			if err != database.ErrUnsafeConfig || r.ctx != nil {
				t.Fatal("protected workspace reached launch")
			}
		})
	}
}
