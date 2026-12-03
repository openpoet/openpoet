package handlers

import "testing"

func TestValidateProjectBackendAcceptsRemoteCodex(t *testing.T) {
	if got := validateProjectBackend("remote", "codex"); got != "" {
		t.Fatalf("expected remote Codex backend to be accepted, got %q", got)
	}
}

func TestValidateProjectBackendAcceptsLocalCodex(t *testing.T) {
	if got := validateProjectBackend("local", "codex"); got != "" {
		t.Fatalf("expected local Codex backend to be accepted, got %q", got)
	}
}

func TestValidateProjectBackendAcceptsOpenCode(t *testing.T) {
	if got := validateProjectBackend("local", "opencode"); got != "" {
		t.Fatalf("expected OpenCode backend to be accepted, got %q", got)
	}
	if got := validateProjectBackend("remote", "opencode"); got != "" {
		t.Fatalf("expected remote OpenCode backend to be accepted, got %q", got)
	}
}

func TestValidateProjectBackendRejectsUnknownBackend(t *testing.T) {
	if got := validateProjectBackend("local", "unknown"); got == "" {
		t.Fatal("expected unknown backend to be rejected")
	}
}

func TestValidateProjectBackendAcceptsAntigravity(t *testing.T) {
	for _, projectType := range []string{"local", "remote"} {
		if got := validateProjectBackend(projectType, "antigravity"); got != "" {
			t.Fatalf("expected %s Antigravity backend to be accepted, got %q", projectType, got)
		}
	}
	if got := hookBackendDisplayName("antigravity"); got != "Antigravity" {
		t.Fatalf("display name = %q", got)
	}
}
