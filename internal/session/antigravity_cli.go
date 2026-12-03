package session

import (
	"errors"
	"log"
	"os"
	"strings"
	"sync"

	"openpoet/internal/database"
)

// antigravityPromptStore keeps the task context of Antigravity CLI sessions
// until the session's first SessionStart hook takes it. agy has no
// system-prompt flag; the hook answers with an injected system message
// instead. The context is taken once: injected messages stay in the
// conversation, so a resumed conversation already carries it.
type antigravityPromptStore struct {
	mu      sync.Mutex
	prompts map[string]string
}

func (s *antigravityPromptStore) put(sessionID, prompt string) {
	if strings.TrimSpace(prompt) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prompts == nil {
		s.prompts = make(map[string]string)
	}
	s.prompts[sessionID] = prompt
}

func (s *antigravityPromptStore) take(sessionID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	prompt := s.prompts[sessionID]
	delete(s.prompts, sessionID)
	return prompt
}

// rememberAntigravitySystemPrompt stores the task context of a new
// Antigravity CLI session for its SessionStart hook. Reopened sessions and the
// ACP runtime (which passes the context over the protocol) store nothing.
func (m *Manager) rememberAntigravitySystemPrompt(backend BackendStrategy, cfg *SessionConfig) {
	if backend == nil || backend.Type() != BackendAntigravity || cfg == nil || cfg.IsReopen {
		return
	}
	if parseAntigravityConfig(cfg.BackendConfig).Runtime != AntigravityRuntimeCLI {
		return
	}
	m.agyPrompts.put(cfg.SessionID, cfg.AppendSystemPrompt)
}

// TakeAntigravitySystemPrompt returns, once, the task context waiting for an
// Antigravity CLI session's SessionStart hook ("" when there is none).
func (m *Manager) TakeAntigravitySystemPrompt(sessionID string) string {
	return m.agyPrompts.take(sessionID)
}

// isAntigravityCLISession reports whether a session runs the agy TUI (the
// "antigravity/cli" harness) rather than the ACP runtime.
func isAntigravityCLISession(sess *database.Session) bool {
	if sess == nil || BackendType(sess.Backend) != BackendAntigravity {
		return false
	}
	return !strings.HasSuffix(strings.TrimSpace(sess.Harness), "/"+AntigravityRuntimeACP)
}

// prepareAntigravityTempDir gives a local agy process its own TMPDIR: the
// agy bundle unpacks a large runtime there on every launch and a killed
// process leaves it behind (t3code 8c18b5bb21). Removed when the session ends.
func prepareAntigravityTempDir(backend BackendStrategy, sessionID string, envVars map[string]string) {
	if backend == nil || backend.Type() != BackendAntigravity || envVars == nil {
		return
	}
	dir := antigravityTempDir(sessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("[antigravity] session %s: temp dir: %v", sessionID, err)
		return
	}
	envVars["TMPDIR"] = dir
}

func cleanupAntigravityTempDir(sess *database.Session, sessionID string) {
	if sess == nil || BackendType(sess.Backend) != BackendAntigravity {
		return
	}
	if err := os.RemoveAll(antigravityTempDir(sessionID)); err != nil {
		log.Printf("[antigravity] session %s: remove temp dir: %v", sessionID, err)
	}
}

// errAntigravityACPRemote refuses the ACP runtime on SSH projects until the
// remote ACP runner exists; the CLI runtime runs remotely.
var errAntigravityACPRemote = errors.New("the Antigravity ACP runtime runs on local projects only for now; set backend_config runtime to \"cli\" for this remote project")
