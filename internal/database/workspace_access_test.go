package database

import (
	"os"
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
