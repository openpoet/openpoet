package session

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

type LocalRunner struct {
	privateLaunch bool
	workDir       string
	envVars       map[string]string
	outputHandler func([]byte)
	cliArgs       []string
	backend       BackendStrategy

	mcpConfigPath    string // 0600 MCP config file, removed when the process ends
	systemPromptPath string // 0600 --append-system-prompt-file, removed when the process ends

	mu     sync.Mutex
	cmd    *exec.Cmd
	ptmx   ptyHandle
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

func NewLocalRunner(workDir string, envVars map[string]string, outputHandler func([]byte), cliArgs []string, backend BackendStrategy) (*LocalRunner, error) {
	// Verify work directory exists
	if _, err := os.Stat(workDir); os.IsNotExist(err) {
		return nil, fmt.Errorf("work directory does not exist: %s", workDir)
	}

	return &LocalRunner{
		workDir:       workDir,
		envVars:       envVars,
		outputHandler: outputHandler,
		cliArgs:       cliArgs,
		backend:       backend,
		done:          make(chan struct{}),
	}, nil
}

func (r *LocalRunner) Start(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.ctx, r.cancel = context.WithCancel(ctx)

	// Check if CLI binary exists and get full path.
	// Empty BinaryName means self-exec: use the running openpoet binary directly.
	binaryName := r.backend.BinaryName()
	var binaryPath string
	var err error

	if binaryName == "" {
		// Self-exec mode — use OPENPOET_BIN (the currently running binary)
		if binPath, ok := r.envVars["OPENPOET_BIN"]; ok && binPath != "" {
			binaryPath = binPath
		} else {
			if r.outputHandler != nil {
				r.outputHandler([]byte(r.backend.NotFoundMessage()))
			}
			return fmt.Errorf("OPENPOET_BIN not set for self-exec backend")
		}
	} else {
		if override := strings.TrimSpace(r.envVars["OPENPOET_BACKEND_BINARY"]); override != "" {
			binaryPath = override
		} else {
			binaryPath, err = exec.LookPath(binaryName)
		}
		if err != nil {
			// Try finding the binary as a sibling of the openpoet binary
			if binPath, ok := r.envVars["OPENPOET_BIN"]; ok && binPath != "" {
				sibling := filepath.Join(filepath.Dir(binPath), binaryName)
				if _, statErr := os.Stat(sibling); statErr == nil {
					binaryPath = sibling
					err = nil
				}
			}
		}
		if err != nil {
			if r.outputHandler != nil {
				r.outputHandler([]byte(r.backend.NotFoundMessage()))
			}
			return fmt.Errorf("%s command not found: %w", binaryName, err)
		}
	}

	// Send startup message
	if r.outputHandler != nil {
		r.outputHandler([]byte(r.backend.StartupMessage(binaryPath, r.workDir)))
	}

	// Keep the MCP configuration (session bearer, MCP server tokens) out of
	// the process listing: it goes into a 0600 file removed when the
	// session ends. Windows hosts run the backend through WSL, where a
	// Windows temp path would not resolve, so they keep the inline value.
	args := r.cliArgs
	if r.backend != nil && r.backend.Type() == BackendClaudeCode {
		if idx := claudeResumeIndex(args); idx >= 0 && !claudeConversationExists(localClaudeConfigDir(r.envVars), args[idx]) {
			log.Printf("[local] no conversation to resume for %s; starting it fresh", args[idx])
			args = claudeFreshArgs(args, idx)
		}
	}
	args, err = r.prepareLocalLaunch(runtime.GOOS, args)
	if err != nil {
		return err
	}

	// Create command using full path (avoids needing PATH in env)
	r.cmd = exec.CommandContext(r.ctx, binaryPath, args...)
	r.cmd.Dir = r.workDir

	// NO parent environment variables are inherited.
	// Only use injected envVars for complete isolation from parent shell.
	// Add minimal system vars needed for the process to function.
	r.cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"USER=" + os.Getenv("USER"),
		"TERM=xterm-256color",
	}
	// Add all injected env vars
	for k, v := range r.envVars {
		r.cmd.Env = append(r.cmd.Env, fmt.Sprintf("%s=%s", k, v))
		// Log which ANTHROPIC vars are set, never a value: base URLs and
		// custom headers can carry credentials too.
		if strings.HasPrefix(k, "ANTHROPIC_") {
			log.Printf("[Session] Env: %s (set=%t)", k, v != "")
		}
	}

	// Start with PTY (platform-specific: Unix pty or Windows ConPTY+WSL)
	ptmx, err := startPTY(r.cmd, 24, 80)
	if err != nil {
		errMsg := fmt.Sprintf("\r\n\x1b[31mError starting %s: %v\x1b[0m\r\n", binaryName, err)
		if r.outputHandler != nil {
			r.outputHandler([]byte(errMsg))
		}
		if r.mcpConfigPath != "" {
			_ = os.Remove(r.mcpConfigPath)
			r.mcpConfigPath = ""
		}
		if r.systemPromptPath != "" {
			_ = os.Remove(r.systemPromptPath)
			r.systemPromptPath = ""
		}
		return fmt.Errorf("failed to start PTY: %w", err)
	}
	r.ptmx = ptmx

	// Start reading output
	go r.readOutput()

	return nil
}

func (r *LocalRunner) readOutput() {
	defer close(r.done)
	defer r.removeMCPConfigFile()

	buf := make([]byte, 4096)
	for {
		n, err := r.ptmx.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])
			if r.outputHandler != nil {
				r.outputHandler(data)
			}
		}
		if err != nil {
			// Normal PTY exit errors are suppressed (EIO on Unix, broken pipe on Windows).
			if err != io.EOF && !isNormalExitError(err) && r.outputHandler != nil {
				errMsg := fmt.Sprintf("\r\n\x1b[31mSession read error: %v\x1b[0m\r\n", err)
				r.outputHandler([]byte(errMsg))
			}
			return
		}
	}
}

// removeMCPConfigFile deletes the session's temporary launch files, if any.
func (r *LocalRunner) removeMCPConfigFile() {
	r.mu.Lock()
	configPath := r.mcpConfigPath
	r.mcpConfigPath = ""
	spPath := r.systemPromptPath
	r.systemPromptPath = ""
	r.mu.Unlock()
	if configPath != "" {
		_ = os.Remove(configPath)
	}
	if spPath != "" {
		_ = os.Remove(spPath)
	}
}

func (r *LocalRunner) Stop() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cancel != nil {
		r.cancel()
	}

	if r.cmd != nil && r.cmd.Process != nil {
		// Send graceful termination signal first
		sendTermSignal(r.cmd.Process)

		// Wait for process exit, then close the PTY.
		// Closing the PTY master before the process exits causes spurious
		// errors in the child (e.g. copilot's "Error: read EIO").
		go func() {
			select {
			case <-r.done:
				// Process exited gracefully
			case <-time.After(5 * time.Second):
				// Force kill — process didn't respond to term signal
				r.mu.Lock()
				if r.cmd != nil && r.cmd.Process != nil {
					log.Printf("[local] Process %d did not exit after term signal, sending kill", r.cmd.Process.Pid)
					sendKillSignal(r.cmd.Process)
				}
				r.mu.Unlock()
				// Wait for the kill to take effect
				<-r.done
			}
			// Close PTY after the process has exited
			r.mu.Lock()
			if r.ptmx != nil {
				r.ptmx.Close()
			}
			r.mu.Unlock()
		}()
	} else if r.ptmx != nil {
		r.ptmx.Close()
	}

	return nil
}

// Kill ends the process without the grace period of Stop.
func (r *LocalRunner) Kill() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cmd != nil && r.cmd.Process != nil {
		sendKillSignal(r.cmd.Process)
	}
}

func (r *LocalRunner) Write(data []byte) (int, error) {
	r.mu.Lock()
	ptmx := r.ptmx
	r.mu.Unlock()

	if ptmx == nil {
		return 0, fmt.Errorf("session not started")
	}

	return ptmx.Write(data)
}

// SupportsBracketedPaste is false on Windows, where ConPTY's handling of
// paste markers has not been verified.
func (r *LocalRunner) SupportsBracketedPaste() bool {
	return runtime.GOOS != "windows"
}

func (r *LocalRunner) Resize(rows, cols uint16) error {
	r.mu.Lock()
	ptmx := r.ptmx
	r.mu.Unlock()

	if ptmx == nil {
		return fmt.Errorf("session not started")
	}

	return ptmx.Resize(rows, cols)
}

func (r *LocalRunner) Wait() error {
	if r.cmd == nil {
		return nil
	}

	<-r.done
	return r.cmd.Wait()
}

func (r *LocalRunner) PID() int {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.cmd != nil && r.cmd.Process != nil {
		return r.cmd.Process.Pid
	}
	return 0
}

func (r *LocalRunner) Done() <-chan struct{} {
	return r.done
}

func (r *LocalRunner) checkPlatform(platform string) error {
	if platform == "windows" && r.privateLaunch {
		return fmt.Errorf("protected launch unavailable on Windows")
	}
	return nil
}

func (r *LocalRunner) prepareLocalLaunch(platform string, args []string) ([]string, error) {
	if err := r.checkPlatform(platform); err != nil {
		return nil, err
	}
	if platform != "windows" {
		fileArgs, configPath, ferr := writeLocalMCPConfigFile(args)
		if ferr != nil {
			if r.privateLaunch {
				return nil, fmt.Errorf("private launch unavailable")
			}
			log.Printf("[local] MCP config file failed, passing it inline: %v", ferr)
		} else {
			args, r.mcpConfigPath = fileArgs, configPath
		}
		spArgs, spPath, sperr := writeLocalAppendSystemPromptFile(args)
		if sperr != nil {
			// Inline, the whole handed-over history would show up in the
			// process listing, or not fit in argv at all.
			if r.mcpConfigPath != "" {
				_ = os.Remove(r.mcpConfigPath)
				r.mcpConfigPath = ""
			}
			return nil, fmt.Errorf("prepare system prompt file: %w", sperr)
		}
		args, r.systemPromptPath = spArgs, spPath
	}

	return args, nil
}
