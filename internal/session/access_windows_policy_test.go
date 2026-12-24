package session

import "testing"

func TestAccessReviewWindowsServer(t *testing.T) {
	args := []string{"--mcp-config", `{"mcpServers":{"example":{"command":"test"}}}`}
	r := &LocalRunner{privateLaunch: true}
	if got, e := r.prepareLocalLaunch("windows", args); e == nil || got != nil {
		t.Fatal("inline configuration on Windows")
	}
	r.privateLaunch = false
	if _, e := r.prepareLocalLaunch("windows", args); e != nil {
		t.Fatal("legacy launch changed")
	}
}
