package session

import (
	"path/filepath"
	"strings"
	"testing"

	"openpoet/internal/database"
)

func TestAccessReviewOtherProfiles(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "l.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	p := &database.Project{Name: "s", Path: t.TempDir(), Type: "local", Backend: "claude_code", BackendConfig: "{}"}
	if err = db.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	db.CreateMCPServer(ctx, &database.MCPServer{Name: "playwright", Command: "/opt/custom/playwright-mcp", Args: `["--headless"]`, Env: `{"DISPLAY":":3"}`, Enabled: true})
	for _, n := range []string{"work", "personal"} {
		if err = db.CreateBrowserProfile(ctx, &database.BrowserProfile{ProjectID: p.ID, Name: n, Mode: database.BrowserProfileDedicated, Browser: "chrome", UserDataDir: "/tmp/" + n, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	m := &Manager{db: db}
	a, err := m.buildMCPConfigJSON(ctx, p, "x", "")
	if err != nil || strings.Count(a, "/opt/custom/playwright-mcp") != 2 {
		t.Fatal("bad fixture")
	}
	db.Exec("INSERT INTO access_managed_sources VALUES(?,'profile','work')", p.ID)
	b, err := m.buildMCPConfigJSON(ctx, p, "x", "")
	if !strings.Contains(b, "DISPLAY") {
		t.Error("unrelated environment removed")
	}
	if err != nil || strings.Count(b, "/opt/custom/playwright-mcp") != 1 || !strings.Contains(b, "--headless") || !strings.Contains(b, "playwright-personal") || strings.Contains(b, "playwright-work") {
		t.Fatal("lost unrelated profile")
	}
}
