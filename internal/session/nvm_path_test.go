package session

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runNVMNodeBinPATH runs the launcher's nvm snippet under sh with home as
// $HOME and a minimal PATH, and returns the resulting PATH.
func runNVMNodeBinPATH(t *testing.T, home string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", nvmNodeBinPATH+`printf %s "$PATH"`)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("snippet failed: %v\n%s", err, out)
	}
	return string(out)
}

func makeNodeVersions(t *testing.T, home string, versions ...string) {
	t.Helper()
	for _, v := range versions {
		if err := os.MkdirAll(filepath.Join(home, ".nvm", "versions", "node", v, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

func writeNVMDefault(t *testing.T, home, alias string) {
	t.Helper()
	dir := filepath.Join(home, ".nvm", "alias")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "default"), []byte(alias+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A macOS host keeps nvm's Node under ~/.nvm/versions/node/<v>/bin with no
// ~/.nvm/current link; the launcher must still put it on the PATH, or npx
// (and the MCP servers it starts) is not found.
func TestNVMNodeBinPATHFindsNodeWithoutCurrentLink(t *testing.T) {
	cases := []struct {
		name     string
		versions []string
		alias    string
		want     string
	}{
		{"exact default alias", []string{"v20.19.5", "v22.17.0", "v24.22.1"}, "20.19.5", "v20.19.5"},
		{"default alias with v", []string{"v20.19.5", "v22.17.0"}, "v22.17.0", "v22.17.0"},
		{"major default alias", []string{"v20.19.5", "v22.17.0"}, "20", "v20.19.5"},
		{"symbolic default alias", []string{"v20.19.5", "v22.17.0"}, "lts/*", "v22.17.0"},
		{"no default alias", []string{"v20.19.5", "v22.17.0"}, "", "v22.17.0"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			makeNodeVersions(t, home, tc.versions...)
			if tc.alias != "" {
				writeNVMDefault(t, home, tc.alias)
			}
			got := runNVMNodeBinPATH(t, home)
			want := filepath.Join(home, ".nvm", "versions", "node", tc.want, "bin") + ":/usr/bin:/bin"
			if got != want {
				t.Fatalf("PATH = %q, want %q", got, want)
			}
		})
	}
}

func TestNVMNodeBinPATHLeavesPATHAloneWithCurrentLinkOrNoNVM(t *testing.T) {
	withCurrent := t.TempDir()
	makeNodeVersions(t, withCurrent, "v20.19.5")
	if err := os.MkdirAll(filepath.Join(withCurrent, ".nvm", "current", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := runNVMNodeBinPATH(t, withCurrent); got != "/usr/bin:/bin" {
		t.Fatalf("with ~/.nvm/current the PATH changed: %q", got)
	}
	if got := runNVMNodeBinPATH(t, t.TempDir()); got != "/usr/bin:/bin" {
		t.Fatalf("without nvm the PATH changed: %q", got)
	}
	empty := t.TempDir()
	if err := os.MkdirAll(filepath.Join(empty, ".nvm", "versions", "node"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := runNVMNodeBinPATH(t, empty); strings.Contains(got, ".nvm") {
		t.Fatalf("with no installed version the PATH got %q", got)
	}
}

// The inline fallback runs in the SSH user's login shell; with zsh, a bare
// glob without matches would abort the command, so sh evaluates it.
func TestInlineNVMNodeBinPATHUnderLoginShells(t *testing.T) {
	home := t.TempDir()
	makeNodeVersions(t, home, "v20.19.5", "v22.17.0")
	writeNVMDefault(t, home, "20.19.5")
	want := filepath.Join(home, ".nvm", "versions", "node", "v20.19.5", "bin") + ":/usr/bin:/bin"
	for _, shell := range []string{"sh", "bash", "zsh"} {
		if _, err := exec.LookPath(shell); err != nil {
			t.Logf("%s not installed, skipped", shell)
			continue
		}
		cmd := exec.Command(shell, "-c", inlineNVMNodeBinPATH()+`printf %s "$PATH"`)
		cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", shell, err, out)
		}
		if string(out) != want {
			t.Fatalf("%s: PATH = %q, want %q", shell, out, want)
		}
	}
}

func TestRemoteExecCommandPrefersNVMDefault(t *testing.T) {
	home := t.TempDir()
	makeNodeVersions(t, home, "v20.19.5", "v24.22.1")
	writeNVMDefault(t, home, "20.19.5")
	script := buildRemotePOSIXExecCommand(nil, home, "true", "codex", "Codex", nil)
	script = strings.Replace(script, `exec "$OPENPOET_CODEX_BIN"`, `printf %s "$PATH"; :`, 1)
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	first := strings.SplitN(string(out), ":", 2)[0]
	if first != filepath.Join(home, ".nvm", "versions", "node", "v20.19.5", "bin") {
		t.Fatalf("PATH starts with %q, want the default alias version; PATH=%s", first, out)
	}
}
