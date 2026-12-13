package session

import (
	"log"
	"strings"

	"openpoet/internal/agyterms"
)

// The agy TUI (the default "cli" runtime) reports two things only on its
// screen, so they are read from the session's emulated terminal:
//
//   - its first-run setup. The first `agy` launch on a host stops at "Welcome
//     to Antigravity CLI! / Choose your color scheme:" (terminal, light, dark,
//     tokyo night...), "↑/↓ Navigate · enter Confirm", before taking any
//     prompt (seen with agy 1.5.25 on 2026-12-06). OpenPoet raises an
//     attention signal so a human finishes it instead of the session looking
//     stuck.
//   - Google's account suspension, which arrives as text in the conversation.
//     The session is then marked suspended and refuses automated input.

// agyScreenFlags is what has been reported for one agy TUI session.
type agyScreenFlags struct {
	version    uint64
	onboarding bool
	suspended  bool
}

const (
	agyOnboardingAttention = "Antigravity first-run setup is waiting in the terminal: choose a color scheme with ↑/↓ and press Enter. agy asks this once per host."
	agyAttentionSuspended  = "account_suspended"
)

// detectAgyScreen reads the agy TUI's screen for its first-run setup and for
// an account-suspension notice. The TUI draws boxes and wraps long text, so
// the lines are joined with box sides and repeated blanks removed.
func detectAgyScreen(lines []string) (onboarding, suspended bool) {
	text := strings.Join(lines, " ")
	text = strings.NewReplacer("│", " ", "┃", " ", "║", " ", "╭", " ", "╮", " ", "╰", " ", "╯", " ", "─", " ").Replace(text)
	text = strings.Join(strings.Fields(text), " ")
	lower := strings.ToLower(text)
	onboarding = strings.Contains(lower, "choose your color scheme")
	suspended = agyterms.IsSuspension(text)
	return onboarding, suspended
}

// observeAntigravityScreen runs after each output chunk of an agy TUI
// session and reports a newly painted setup screen or suspension once.
func (m *Manager) observeAntigravityScreen(sessionID string) {
	m.mu.RLock()
	rs, ok := m.sessions[sessionID]
	m.mu.RUnlock()
	if !ok || rs.session == nil || BackendType(rs.session.Backend) != BackendAntigravity {
		return
	}
	if _, acp := rs.runner.(*AntigravityACPRunner); acp {
		return // the ACP runner reads agy's structured answers itself
	}
	screen := m.screen(sessionID)
	if screen == nil {
		return
	}
	version := screen.Version()

	m.interaction.mu.Lock()
	m.interaction.lazyInit()
	flags := m.interaction.agyScreens[sessionID]
	if flags == nil {
		flags = &agyScreenFlags{}
		m.interaction.agyScreens[sessionID] = flags
	}
	if flags.version == version || (flags.onboarding && flags.suspended) {
		m.interaction.mu.Unlock()
		return
	}
	flags.version = version
	m.interaction.mu.Unlock()

	lines, _ := screen.Lines()
	onboarding, suspended := detectAgyScreen(lines)

	m.interaction.mu.Lock()
	newOnboarding := onboarding && !flags.onboarding
	newSuspended := suspended && !flags.suspended
	flags.onboarding = flags.onboarding || onboarding
	flags.suspended = flags.suspended || suspended
	m.interaction.mu.Unlock()

	callback := m.OnSessionAttention
	if newOnboarding {
		log.Printf("[antigravity] session %s waits on agy's first-run setup", sessionID)
		if callback != nil {
			callback(sessionID, "question", agyOnboardingAttention)
		}
	}
	if newSuspended {
		log.Printf("[antigravity] session %s: account suspended (TOS_VIOLATION); automated input blocked", sessionID)
		if callback != nil {
			callback(sessionID, agyAttentionSuspended, agyterms.Message())
		}
	}
}

// antigravitySuspended reports whether an agy TUI session showed Google's
// account suspension.
func (m *Manager) antigravitySuspended(sessionID string) bool {
	m.interaction.mu.Lock()
	defer m.interaction.mu.Unlock()
	m.interaction.lazyInit()
	flags := m.interaction.agyScreens[sessionID]
	return flags != nil && flags.suspended
}
