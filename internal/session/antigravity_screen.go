package session

import (
	"log"
	"regexp"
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
//   - its folder trust prompt. Every workspace agy has not seen yet (each new
//     project, each isolated lane) stops at "Do you trust the contents of this
//     project? / > Yes, I trust this folder / No, exit" (agy 1.5.30, seen on
//     2026-12-14). The ACP runtime never asks. OpenPoet raises an attention
//     signal: trusting a folder is the person's call, never answered for them.
//   - a question agy asks the person (its ask_question tool): "Question 1/1:
//     <text>" over numbered options and "enter Select · esc Skip" (agy
//     1.5.30, 2026-12-14). No hook reports it, so each question that appears
//     raises an attention signal; it is reported again only after it leaves
//     the screen.
//   - Google's account suspension, which arrives as text in the conversation.
//     The session is then marked suspended and refuses automated input.

// agyScreenFlags is what has been reported for one agy TUI session.
type agyScreenFlags struct {
	version    uint64
	onboarding bool
	trust      bool
	suspended  bool
	// question is the question shown now ("" when none), so the same
	// question repainted is not reported twice.
	question string
}

const (
	agyOnboardingAttention = "Antigravity first-run setup is waiting in the terminal: choose a color scheme with ↑/↓ and press Enter. agy asks this once per host."
	agyTrustAttention      = "Antigravity asks in the terminal whether to trust this workspace folder: answer it there (Yes, I trust this folder / No, exit). agy asks once per folder."
	agyAttentionSuspended  = "account_suspended"
)

// detectAgyScreen reads the agy TUI's screen for its first-run setup and for
// an account-suspension notice. The TUI draws boxes and wraps long text, so
// the lines are joined with box sides and repeated blanks removed.
func detectAgyScreen(lines []string) (onboarding, trust, suspended bool) {
	onboarding, trust, suspended, _ = readAgyScreen(lines)
	return onboarding, trust, suspended
}

// agyQuestionLine is the header of agy's question widget.
var agyQuestionLine = regexp.MustCompile(`(?i)^\s*question\s+(\d+)\s*/\s*(\d+)\s*:\s*(.+?)\s*$`)

// readAgyScreen also returns the question agy is asking on screen, if any:
// "Question 1/1: Qual cor você prefere?" while the widget's key help (enter
// Select · esc Skip) is painted.
func readAgyScreen(lines []string) (onboarding, trust, suspended bool, question string) {
	text := strings.Join(lines, " ")
	text = strings.NewReplacer("│", " ", "┃", " ", "║", " ", "╭", " ", "╮", " ", "╰", " ", "╯", " ", "─", " ").Replace(text)
	text = strings.Join(strings.Fields(text), " ")
	lower := strings.ToLower(text)
	onboarding = strings.Contains(lower, "choose your color scheme")
	trust = strings.Contains(lower, "do you trust the contents of this project")
	suspended = agyterms.IsSuspension(text)
	if strings.Contains(lower, "esc skip") {
		for _, line := range lines {
			if m := agyQuestionLine.FindStringSubmatch(line); m != nil {
				question = m[1] + "/" + m[2] + ": " + m[3]
				break
			}
		}
	}
	return onboarding, trust, suspended, question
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
	if flags.version == version || flags.suspended {
		m.interaction.mu.Unlock()
		return
	}
	flags.version = version
	m.interaction.mu.Unlock()

	lines, _ := screen.Lines()
	onboarding, trust, suspended, question := readAgyScreen(lines)

	m.interaction.mu.Lock()
	newQuestion := question != "" && question != flags.question
	flags.question = question
	newOnboarding := onboarding && !flags.onboarding
	newTrust := trust && !flags.trust
	newSuspended := suspended && !flags.suspended
	flags.onboarding = flags.onboarding || onboarding
	flags.trust = flags.trust || trust
	flags.suspended = flags.suspended || suspended
	m.interaction.mu.Unlock()

	callback := m.OnSessionAttention
	if newOnboarding {
		log.Printf("[antigravity] session %s waits on agy's first-run setup", sessionID)
		if callback != nil {
			callback(sessionID, "question", agyOnboardingAttention)
		}
	}
	if newTrust {
		log.Printf("[antigravity] session %s waits on agy's folder trust prompt", sessionID)
		if callback != nil {
			callback(sessionID, "question", agyTrustAttention)
		}
	}
	if newQuestion {
		log.Printf("[antigravity] session %s: agy asks a question in the terminal", sessionID)
		if callback != nil {
			callback(sessionID, "question", "Antigravity asks in the terminal (Question "+question+"): answer it there.")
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
