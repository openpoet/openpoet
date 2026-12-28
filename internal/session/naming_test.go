package session

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"openpoet/internal/database"
	"openpoet/internal/sessionname"
)

func TestAgentIsAskedToNameItsSessionOnlyWhenItCan(t *testing.T) {
	db, err := database.New(filepath.Join(t.TempDir(), "naming.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	m := &Manager{db: db}
	const open = `{"mode":"deny_all","allowed":["openpoet_rename_session"]}`
	for _, tc := range []struct {
		what, backend, policy string
		source                sessionname.Source
		want                  bool
	}{
		{"allowed", "claude_code", open, sessionname.SourceRequest, true},
		{"closed by default", "claude_code", "", sessionname.SourceRequest, false},
		{"denied", "claude_code", `{"mode":"allow_all","denied":["openpoet_rename_session"]}`, sessionname.SourceRequest, false},
		{"already named", "claude_code", open, sessionname.SourceExternal, false},
		{"codex", "codex", open, sessionname.SourceEarlier, false},
	} {
		cfg := &SessionConfig{AppendSystemPrompt: "Task context."}
		name := sessionname.State{Shown: sessionname.Name{Text: "x", Source: tc.source}}
		m.askForName(context.Background(), &database.Project{ID: 1, Backend: tc.backend, ToolPolicy: tc.policy}, name, cfg)
		if got := strings.Contains(cfg.AppendSystemPrompt, renameSessionTool); got != tc.want || !strings.HasPrefix(cfg.AppendSystemPrompt, "Task context.") {
			t.Errorf("%s: %q", tc.what, cfg.AppendSystemPrompt)
		}
	}
	if strings.ContainsAny(namingInstruction, "\n\"%'") {
		t.Error("the instruction must survive any shell quoting")
	}
}
