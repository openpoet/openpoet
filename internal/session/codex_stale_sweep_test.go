package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// The sweep runs for real against local processes: only the codex
// app-server carrying this session's OPENPOET_SESSION_ID is stopped; a codex
// app-server of another session and a non-codex process of this session are
// left alone.
func TestStaleCodexAppServerSweepStopsOnlyThisSessionsAppServer(t *testing.T) {
	if _, err := os.Stat("/proc/self/environ"); err != nil {
		t.Skip("needs /proc")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "codex")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nwhile :; do sleep 1; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	const target = "00000000-0000-4000-8000-000000000001"
	start := func(sessionID string, name string, args ...string) *exec.Cmd {
		cmd := exec.Command(name, args...)
		cmd.Env = append(os.Environ(), "OPENPOET_SESSION_ID="+sessionID)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _, _ = cmd.Process.Wait() })
		return cmd
	}
	stale := start(target, "/bin/sh", fake, "app-server")
	otherSession := start("00000000-0000-4000-8000-000000000002", "/bin/sh", fake, "app-server")
	sameSessionNotCodex := start(target, "sleep", "300")
	time.Sleep(200 * time.Millisecond)

	out, err := exec.Command("sh", "-c", buildStaleCodexAppServerSweep(target)).CombinedOutput()
	if err != nil {
		t.Fatalf("sweep failed: %v\n%s", err, out)
	}
	exited := make(chan struct{})
	go func() { _, _ = stale.Process.Wait(); close(exited) }()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatalf("stale app-server still running; sweep output:\n%s", out)
	}
	for name, cmd := range map[string]*exec.Cmd{"other session": otherSession, "same session, not codex": sameSessionNotCodex} {
		if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("%s was stopped: %v\n%s", name, err, out)
		}
	}
}

// With nothing to stop the sweep prints nothing and succeeds.
func TestStaleCodexAppServerSweepWithoutMatchIsQuiet(t *testing.T) {
	out, err := exec.Command("sh", "-c", buildStaleCodexAppServerSweep("no-such-session")).CombinedOutput()
	if err != nil || len(out) != 0 {
		t.Fatalf("err=%v out=%q", err, out)
	}
}
