package database

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestInaccessibleWorkspaceIsAmbiguous(t *testing.T) {
	s := ManagedSources{"sample": true}
	raw := []byte(`{"projects":{"/private/alias":{"mcpServers":{"sample":{}}}}}`)
	for _, tc := range []struct {
		real      string
		err, want error
	}{
		{"/other", nil, nil},
		{"/current", nil, ErrUnsafeConfig},
		{"", os.ErrPermission, ErrUnsafeConfig},
	} {
		resolve := func(name string) (string, error) {
			if name == "/current" {
				return name, nil
			}
			return tc.real, tc.err
		}
		if got := s.CheckWorkspaceConfig([]string{"/current"}, raw, nil, resolve); got != tc.want {
			t.Fatal("unresolved alias policy changed")
		}
	}
}

func TestRegisteredRootResolvesAlias(t *testing.T) {
	s := ManagedSources{"sample": true}
	target := t.TempDir()
	real, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "link")
	if err = os.Symlink(real, alias); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"projects": map[string]any{real: map[string]any{"mcpServers": map[string]any{"sample": struct{}{}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if e := s.CheckWorkspaceConfig([]string{t.TempDir(), alias}, raw, nil, filepath.EvalSymlinks); e != ErrUnsafeConfig {
		t.Fatal("registered alias missed")
	}
}
