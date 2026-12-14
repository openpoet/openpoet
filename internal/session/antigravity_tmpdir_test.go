package session

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"openpoet/internal/database"
)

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

func TestManagerRejectsLiveSettingsForAntigravityACPWithoutStructuredRunner(t *testing.T) {
	m := &Manager{sessions: map[string]*runningSession{
		"sess-1": {session: &database.Session{ID: "sess-1", Backend: string(BackendAntigravity), Harness: "antigravity/acp"}, runner: &fakeRunner{}},
	}}
	if _, err := m.SetSessionModel(context.Background(), "sess-1", "gemini-3-pro", 0); !errors.Is(err, ErrSessionSettingUnsupported) {
		t.Fatalf("err = %v", err)
	}
}
