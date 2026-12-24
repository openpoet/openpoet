package session

import (
	"openpoet/internal/database"
	"os"
	"path/filepath"
	"testing"
)

func TestPrivateHomeConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	db, e := database.New(filepath.Join(t.TempDir(), "lab.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	p := &database.Project{Name: "project", Path: t.TempDir(), Type: "local"}
	if e = db.CreateProject(t.Context(), p); e != nil {
		t.Fatal(e)
	}
	_, e = db.Exec("INSERT INTO access_managed_sources VALUES(?,'mcp','sample')", p.ID)
	if e != nil {
		t.Fatal(e)
	}
	for _, data := range []string{`{"mcpServers":{"sample":{"command":"invented"}}}`, `{"projects":{"` + filepath.ToSlash(p.Path) + `":{"mcpServers":{"sample":{}}}}}`} {
		if e = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(data), 0600); e != nil {
			t.Fatal(e)
		}
		r, _ := NewLocalRunner(p.Path, map[string]string{}, nil, nil, &ClaudeCodeBackend{})
		if e = (&Manager{db: db}).startWithLaunchPolicy(t.Context(), p, r); e != database.ErrUnsafeConfig || r.ctx != nil {
			t.Fatal("home entry reached startup")
		}
	}
}
