package session

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"openpoet/internal/database"
)

func TestIsAntigravityCLISession(t *testing.T) {
	cases := map[string]bool{"antigravity/cli": true, "": true, "antigravity/acp": false}
	for harness, want := range cases {
		if got := isAntigravityCLISession(&database.Session{Backend: "antigravity", Harness: harness}); got != want {
			t.Errorf("harness %q = %v, want %v", harness, got, want)
		}
	}
	if isAntigravityCLISession(&database.Session{Backend: "codex", Harness: "antigravity/cli"}) || isAntigravityCLISession(nil) {
		t.Fatal("only antigravity sessions are agy CLI sessions")
	}
}

func TestAntigravityTempDirLifecycle(t *testing.T) {
	env := map[string]string{}
	sessionID := "agy-tmp-test-" + strings.ReplaceAll(t.Name(), "/", "-")
	prepareAntigravityTempDir(&AntigravityBackend{}, sessionID, env)
	dir := env["TMPDIR"]
	if dir == "" || dir != antigravityTempDir(sessionID) {
		t.Fatalf("TMPDIR = %q", dir)
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		t.Fatalf("temp dir not created: %v", err)
	}
	cleanupAntigravityTempDir(&database.Session{Backend: "antigravity"}, sessionID)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("temp dir not removed: %v", err)
	}
	other := map[string]string{}
	prepareAntigravityTempDir(&CodexBackend{}, sessionID, other)
	if _, ok := other["TMPDIR"]; ok {
		t.Fatal("other backends keep the inherited TMPDIR")
	}
}

func TestManagerSetAntigravityCLISettingsUsesSlashCommands(t *testing.T) {
	runner := &fakeRunner{}
	m := &Manager{sessions: map[string]*runningSession{
		"sess-1": {
			session: &database.Session{ID: "sess-1", Backend: string(BackendAntigravity), Harness: "antigravity/cli", Model: "gemini-3-flash", Effort: "low"},
			runner:  runner,
		},
	}}
	updated, err := m.SetSessionModel(context.Background(), "sess-1", "gemini-3-pro", 0)
	if err != nil {
		t.Fatalf("SetSessionModel: %v", err)
	}
	if updated.RequestedModel != "gemini-3-pro" {
		t.Fatalf("requested model = %q", updated.RequestedModel)
	}
	if _, err := m.SetSessionEffort(context.Background(), "sess-1", "high", 0); err != nil {
		t.Fatalf("SetSessionEffort: %v", err)
	}
	runner.mu.Lock()
	var got []string
	for _, w := range runner.writes {
		got = append(got, string(w))
	}
	runner.mu.Unlock()
	if strings.Join(got, "|") != "/model gemini-3-pro|\r|/effort high|\r" {
		t.Fatalf("writes = %q", got)
	}
}

func TestManagerRejectsLiveSettingsForAntigravityACPWithoutStructuredRunner(t *testing.T) {
	m := &Manager{sessions: map[string]*runningSession{
		"sess-1": {session: &database.Session{ID: "sess-1", Backend: string(BackendAntigravity), Harness: "antigravity/acp"}, runner: &fakeRunner{}},
	}}
	if _, err := m.SetSessionModel(context.Background(), "sess-1", "gemini-3-pro", 0); !errors.Is(err, ErrSessionSettingUnsupported) {
		t.Fatalf("err = %v", err)
	}
}
