package session

import (
	"fmt"
	"os"
	"path"
	"sort"
	"strings"

	"github.com/pkg/sftp"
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

// inlineNVMNodeBinPATH is nvmNodeBinPATH for a command line run by the SSH
// user's login shell, which may be zsh (where a glob without matches is an
// error): sh evaluates the snippet and hands back the PATH.
func inlineNVMNodeBinPATH() string {
	return `export PATH="$(sh -c ` + shellQuote(nvmNodeBinPATH+`printf %s "$PATH"`) + `)" && `
}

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
	Launcher   string // absolute path of the launcher script (it removes itself)
	MCPConfig  string // absolute path of the MCP config file, "" when none
	LaunchArgs []string
}

// uploadPOSIXLaunchFiles writes the MCP config (when args carry one inline)
// and the launcher script into remoteLaunchDir, both 0600, and returns their
// paths. The returned LaunchArgs reference the config file.
func uploadPOSIXLaunchFiles(sc *sftp.Client, envVars map[string]string, workDir, backendCommand string, args []string, claudeResume bool) (remoteLaunchFiles, error) {
	var files remoteLaunchFiles
	if err := sc.MkdirAll(remoteLaunchDir); err != nil {
		return files, fmt.Errorf("create %s: %w", remoteLaunchDir, err)
	}
	// The backend runs in the project directory, so every path handed to it
	// must be absolute. Some sftp servers (macOS) do not resolve a path that
	// does not exist yet, hence the lookup after MkdirAll and the fallback to
	// the session's working directory (the SSH user's home).
	dir, err := remoteAbsPath(sc, remoteLaunchDir)
	if err != nil {
		return files, err
	}
	if err := sc.Chmod(dir, 0o700); err != nil {
		return files, fmt.Errorf("protect %s: %w", remoteLaunchDir, err)
	}
	suffix, err := randomHex(8)
	if err != nil {
		return files, err
	}
	launchArgs := append([]string(nil), args...)
	if idx := inlineMCPConfigIndex(launchArgs); idx >= 0 {
		files.MCPConfig = path.Join(dir, "mcp-"+suffix+".json")
		if err := writeRemoteFile0600(sc, files.MCPConfig, []byte(launchArgs[idx])); err != nil {
			return files, err
		}
		launchArgs[idx] = files.MCPConfig
	}
	files.Launcher = path.Join(dir, "launch-"+suffix+".sh")
	script := buildPOSIXLauncherScript(envVars, workDir, backendCommand, launchArgs, claudeResume)
	if err := writeRemoteFile0600(sc, files.Launcher, []byte(script)); err != nil {
		if files.MCPConfig != "" {
			_ = sc.Remove(files.MCPConfig)
		}
		return files, err
	}
	files.LaunchArgs = launchArgs
	return files, nil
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
