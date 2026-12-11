package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

const resumeID = "00000000-0000-4000-8000-000000000042"

func TestClaudeFreshArgs(t *testing.T) {
	args := []string{"--resume", resumeID, "--mcp-config", "/x.json"}
	idx := claudeResumeIndex(args)
	if idx != 1 {
		t.Fatalf("idx = %d", idx)
	}
	got := claudeFreshArgs(args, idx)
	want := []string{"--session-id", resumeID, "--mcp-config", "/x.json"}
	if !reflect.DeepEqual(got, want) || args[0] != "--resume" {
		t.Fatalf("got %v (input %v)", got, args)
	}
	if claudeResumeIndex([]string{"--session-id", resumeID}) != -1 {
		t.Fatal("found a resume where there is none")
	}
}

func TestClaudeConversationExists(t *testing.T) {
	dir := t.TempDir()
	if claudeConversationExists(dir, resumeID) {
		t.Fatal("found a conversation in an empty directory")
	}
	project := filepath.Join(dir, "projects", "-home-dev-p")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, resumeID+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !claudeConversationExists(dir, resumeID) {
		t.Fatal("conversation not found")
	}
	if claudeConversationExists(dir, "*") {
		t.Fatal("a glob id must never match")
	}
}

// The remote launcher decides on the host: it runs the generated script with a
// fake claude that prints its arguments, with and without the conversation.
func TestPOSIXLauncherResumesOnlyAnExistingConversation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	home := t.TempDir()
	bin := filepath.Join(home, "fake-claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func() string {
		script := buildPOSIXLauncherScript(map[string]string{"HOME": home}, home, bin, []string{"--resume", resumeID, "--model", "m"}, true)
		path := filepath.Join(home, "launch.sh")
		if err := os.WriteFile(path, []byte(script), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", path)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("launcher failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("launcher did not delete itself")
		}
		return strings.TrimSpace(string(out))
	}
	if got := run(); got != "--session-id "+resumeID+" --model m" {
		t.Fatalf("without a conversation: %q", got)
	}
	project := filepath.Join(home, ".claude", "projects", "-home-dev-p")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, resumeID+".jsonl"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := run(); got != "--resume "+resumeID+" --model m" {
		t.Fatalf("with a conversation: %q", got)
	}
}
