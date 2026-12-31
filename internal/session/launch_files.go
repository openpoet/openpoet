package session

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Session launch files keep credentials out of process listings. A backend's
// MCP configuration carries the session bearer and the tokens of user MCP
// servers; passed inline as `--mcp-config '{...}'` it is readable in `ps` by
// anything on the host, including the session itself, which then quotes it
// into its transcript. The configuration goes into a 0600 file instead, and
// the argument becomes the file's path.

// inlineMCPConfigIndex returns the index of an inline JSON value given to
// --mcp-config in args, or -1 when there is none (absent or already a path).
func inlineMCPConfigIndex(args []string) int {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--mcp-config" && strings.HasPrefix(strings.TrimSpace(args[i+1]), "{") {
			return i + 1
		}
	}
	return -1
}

// writeLocalMCPConfigFile moves an inline --mcp-config value of args into a
// 0600 temporary file and returns the rewritten args and the file's path
// ("" when there was nothing to move). The caller removes the file.
func writeLocalMCPConfigFile(args []string) ([]string, string, error) {
	idx := inlineMCPConfigIndex(args)
	if idx < 0 {
		return args, "", nil
	}
	f, err := os.CreateTemp("", "openpoet-mcp-*.json")
	if err != nil {
		return args, "", fmt.Errorf("create MCP config file: %w", err)
	}
	name := f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(name)
		return args, "", fmt.Errorf("protect MCP config file: %w", err)
	}
	if _, err := f.WriteString(args[idx]); err != nil {
		f.Close()
		os.Remove(name)
		return args, "", fmt.Errorf("write MCP config file: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return args, "", fmt.Errorf("close MCP config file: %w", err)
	}
	out := append([]string(nil), args...)
	out[idx] = name
	return out, name, nil
}

// inlineAppendSystemPromptIndex returns the index of an inline
// --append-system-prompt value in args that should be moved into a 0600 file
// (large payloads or harness handoff prompts) to avoid argv limits and ps
// exposure, or -1 when there is none.
func inlineAppendSystemPromptIndex(args []string) int {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--append-system-prompt" {
			v := args[i+1]
			if len(v) > 2048 || strings.Contains(v, "# OpenPoet Harness Handoff Context") {
				return i + 1
			}
		}
	}
	return -1
}

// writeLocalAppendSystemPromptFile moves a large or handoff
// --append-system-prompt value into a 0600 temporary file and rewrites the
// flag to --append-system-prompt-file. The caller removes the returned file.
func writeLocalAppendSystemPromptFile(args []string) ([]string, string, error) {
	idx := inlineAppendSystemPromptIndex(args)
	if idx < 0 {
		return args, "", nil
	}
	f, err := os.CreateTemp("", "openpoet-sysprompt-*.md")
	if err != nil {
		return args, "", fmt.Errorf("create system prompt file: %w", err)
	}
	name := f.Name()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		os.Remove(name)
		return args, "", fmt.Errorf("protect system prompt file: %w", err)
	}
	if _, err := f.WriteString(args[idx]); err != nil {
		f.Close()
		os.Remove(name)
		return args, "", fmt.Errorf("write system prompt file: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return args, "", fmt.Errorf("close system prompt file: %w", err)
	}
	out := append([]string(nil), args...)
	out[idx-1] = "--append-system-prompt-file"
	out[idx] = name
	return out, name, nil
}

// remoteLaunchDir is where a POSIX remote host keeps a session's launch
// files, relative to the SSH user's home. It is created 0700.
const remoteLaunchDir = ".openpoet/run"

// nvmNodeBinPATH puts nvm's Node on the PATH of a host that has no
// ~/.nvm/current link. That link is a convention of the OpenPoet host; nvm
// itself does not create it (macOS hosts, for one, lack it), and without
// Node on the PATH the backend cannot start the MCP servers the host
// configures with npx or a global npm install (ENOENT).
//
// It takes the version of nvm's default alias ("20.19.5", "v20", "20"); when
// the alias is missing or symbolic ("lts/*", "node"), the last installed
// version in glob order. The script runs under sh, where a glob without
// matches stays literal and fails the -d test.
const nvmNodeBinPATH = `if [ ! -d "$HOME/.nvm/current/bin" ] && [ -d "$HOME/.nvm/versions/node" ]; then
  nvm_bin=
  nvm_default=$(cat "$HOME/.nvm/alias/default" 2>/dev/null)
  if [ -n "$nvm_default" ]; then
    for d in "$HOME"/.nvm/versions/node/v"${nvm_default#v}"*/bin; do [ -d "$d" ] && nvm_bin=$d; done
  fi
  if [ -z "$nvm_bin" ]; then
    for d in "$HOME"/.nvm/versions/node/*/bin; do [ -d "$d" ] && nvm_bin=$d; done
  fi
  [ -n "$nvm_bin" ] && export PATH="$nvm_bin:$PATH"
  unset nvm_bin nvm_default d
fi
`

// buildPOSIXLauncherScript returns the sh script that starts the backend on a
// POSIX remote host. It deletes itself first, exports the session's
// environment, enters the project and execs the backend, so neither the
// environment values nor the arguments appear in the remote shell's command
// line.
//
// With claudeResume set, a `--resume <id>` in args is kept only when the
// remote host has that conversation; otherwise the same id starts fresh with
// `--session-id` (see claude_resume.go).
func buildPOSIXLauncherScript(envVars map[string]string, workDir, backendCommand string, args []string, claudeResume bool) string {
	var sb strings.Builder
	sb.WriteString("#!/bin/sh\n")
	sb.WriteString("rm -f -- \"$0\"\n")
	sb.WriteString("export PATH=\"$HOME/.local/bin:$HOME/.nvm/current/bin:/usr/local/bin:$PATH\"\n")
	sb.WriteString(nvmNodeBinPATH)
	keys := make([]string, 0, len(envVars))
	for k := range envVars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		sb.WriteString("export " + k + "=" + shellQuote(envVars[k]) + "\n")
	}
	sb.WriteString("cd " + shellQuote(workDir) + " || exit 1\n")
	sb.WriteString(remoteAgentRecord)
	execLine := func(args []string) string {
		line := "exec " + shellCommandWord(backendCommand)
		for _, arg := range args {
			line += " " + shellQuote(arg)
		}
		return line + "\n"
	}
	if idx := claudeResumeIndex(args); claudeResume && idx >= 0 {
		sb.WriteString("if ls \"${CLAUDE_CONFIG_DIR:-$HOME/.claude}\"/projects/*/" + shellQuote(args[idx]+".jsonl") + " >/dev/null 2>&1; then\n")
		sb.WriteString("  " + execLine(args))
		sb.WriteString("fi\n")
		sb.WriteString(execLine(claudeFreshArgs(args, idx)))
		return sb.String()
	}
	sb.WriteString(execLine(args))
	return sb.String()
}

// remoteLaunchFiles are the files a POSIX remote session was started with.
type remoteLaunchFiles struct {
	Launcher     string // absolute path of the launcher script (it removes itself)
	MCPConfig    string // absolute path of the MCP config file, "" when none
	SystemPrompt string // absolute path of the 0600 system prompt file, "" when none
	LaunchArgs   []string
}

// launchFileWriter writes a 0600 file called name into remoteLaunchDir and
// returns its absolute path. It leaves nothing behind when it fails.
type launchFileWriter struct {
	write  func(name string, data []byte) (string, error)
	remove func(name string)
}

// uploadPOSIXLaunchFiles writes the launch files over SFTP.
func uploadPOSIXLaunchFiles(sc *sftp.Client, envVars map[string]string, workDir, backendCommand string, args []string, claudeResume bool) (remoteLaunchFiles, error) {
	if err := sc.MkdirAll(remoteLaunchDir); err != nil {
		return remoteLaunchFiles{}, fmt.Errorf("create %s: %w", remoteLaunchDir, err)
	}
	// The backend runs in the project directory, so every path handed to it
	// must be absolute. Some sftp servers (macOS) do not resolve a path that
	// does not exist yet, hence the lookup after MkdirAll and the fallback to
	// the session's working directory (the SSH user's home).
	dir, err := remoteAbsPath(sc, remoteLaunchDir)
	if err != nil {
		return remoteLaunchFiles{}, err
	}
	if err := sc.Chmod(dir, 0o700); err != nil {
		return remoteLaunchFiles{}, fmt.Errorf("protect %s: %w", remoteLaunchDir, err)
	}
	w := launchFileWriter{
		write: func(name string, data []byte) (string, error) {
			abs := path.Join(dir, name)
			return abs, writeRemoteFile0600(sc, abs, data)
		},
		remove: func(abs string) { _ = sc.Remove(abs) },
	}
	return writePOSIXLaunchFiles(w, envVars, workDir, backendCommand, args, claudeResume)
}

// writePOSIXLaunchFiles writes the MCP config (when args carry one inline)
// and the launcher script into remoteLaunchDir, both 0600, and returns their
// paths. The returned LaunchArgs reference the config file.
func writePOSIXLaunchFiles(w launchFileWriter, envVars map[string]string, workDir, backendCommand string, args []string, claudeResume bool) (remoteLaunchFiles, error) {
	var files remoteLaunchFiles
	suffix, err := randomHex(8)
	if err != nil {
		return files, err
	}
	launchArgs := append([]string(nil), args...)
	if idx := inlineMCPConfigIndex(launchArgs); idx >= 0 {
		config, err := w.write("mcp-"+suffix+".json", []byte(launchArgs[idx]))
		if err != nil {
			return files, err
		}
		files.MCPConfig = config
		launchArgs[idx] = config
	}
	if idx := inlineAppendSystemPromptIndex(launchArgs); idx >= 0 {
		spPath, err := w.write("sysprompt-"+suffix+".md", []byte(launchArgs[idx]))
		if err != nil {
			if files.MCPConfig != "" {
				w.remove(files.MCPConfig)
			}
			return remoteLaunchFiles{}, err
		}
		files.SystemPrompt = spPath
		launchArgs[idx-1] = "--append-system-prompt-file"
		launchArgs[idx] = spPath
	}
	script := buildPOSIXLauncherScript(envVars, workDir, backendCommand, launchArgs, claudeResume)
	launcher, err := w.write("launch-"+suffix+".sh", []byte(script))
	if err != nil {
		if files.MCPConfig != "" {
			w.remove(files.MCPConfig)
		}
		if files.SystemPrompt != "" {
			w.remove(files.SystemPrompt)
		}
		return remoteLaunchFiles{}, err
	}
	files.Launcher = launcher
	files.LaunchArgs = launchArgs
	return files, nil
}

// remoteShellTimeout bounds the short helper commands run on a remote host.
const remoteShellTimeout = 30 * time.Second

// remoteLaunchPathMarker precedes the path printed by the upload command, so
// that anything a login profile prints is not taken for it.
const remoteLaunchPathMarker = "openpoet-launch-file:"

// runRemoteShell runs a short command over SSH with stdin as its input and
// returns its stdout. command shows up in the remote process list, so it must
// not carry any secret; those go through stdin.
func runRemoteShell(client *ssh.Client, command string, stdin []byte) (string, error) {
	session, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer session.Close()
	session.Stdin = bytes.NewReader(stdin)
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := session.Output(command)
		done <- result{out, err}
	}()
	select {
	case res := <-done:
		return string(res.out), res.err
	case <-time.After(remoteShellTimeout):
		return "", errors.New("remote command timed out")
	}
}

// shellLaunchWriter writes launch files with a plain shell command, the
// content on its stdin. It needs no SFTP subsystem on the host.
func shellLaunchWriter(client *ssh.Client) launchFileWriter {
	return launchFileWriter{
		write: func(name string, data []byte) (string, error) {
			script := `umask 077; d="$HOME/` + remoteLaunchDir + `"; f="$d/` + name + `"
mkdir -p "$d" && chmod 700 "$d" || exit 1
if cat > "$f" && chmod 600 "$f"; then echo "` + remoteLaunchPathMarker + `$f"; else rm -f "$f"; exit 1; fi`
			out, err := runRemoteShell(client, "sh -c "+shellQuote(script), data)
			if err != nil {
				return "", fmt.Errorf("write %s on the remote host: %w", name, err)
			}
			_, rest, found := strings.Cut(out, remoteLaunchPathMarker)
			file, _, _ := strings.Cut(rest, "\n")
			if !found || !path.IsAbs(file) {
				return "", fmt.Errorf("write %s on the remote host: no path returned", name)
			}
			return file, nil
		},
		remove: func(abs string) { removeRemoteFile(client, abs) },
	}
}

// uploadRemoteExecScript puts a bash script that carries the session's
// environment into a 0600 file on the host and returns the command that runs
// it, which holds only the file's path. The script deletes its own file as
// soon as it starts; the caller removes launcher if it never does.
func uploadRemoteExecScript(client *ssh.Client, script string) (command, launcher string, err error) {
	suffix, err := randomHex(8)
	if err != nil {
		return "", "", err
	}
	launcher, err = shellLaunchWriter(client).write("launch-"+suffix+".sh", []byte("rm -f -- \"$0\"\n"+script))
	if err != nil {
		return "", "", err
	}
	return "bash " + shellQuote(launcher), launcher, nil
}

// remoteAbsPath returns rel as an absolute path on the sftp server.
func remoteAbsPath(sc *sftp.Client, rel string) (string, error) {
	if real, err := sc.RealPath(rel); err == nil && path.IsAbs(real) {
		return real, nil
	}
	wd, err := sc.Getwd()
	if err != nil || !path.IsAbs(wd) {
		return "", fmt.Errorf("resolve %s to an absolute path: %v", rel, err)
	}
	return path.Join(wd, rel), nil
}

// writeRemoteFile0600 creates path with mode 0600 before any byte is written.
func writeRemoteFile0600(sc *sftp.Client, name string, data []byte) error {
	f, err := sc.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		_ = sc.Remove(name)
		return fmt.Errorf("protect %s: %w", name, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		_ = sc.Remove(name)
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := f.Close(); err != nil {
		_ = sc.Remove(name)
		return fmt.Errorf("close %s: %w", name, err)
	}
	return nil
}
