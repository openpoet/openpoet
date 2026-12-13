package session

import (
	"errors"
	"strings"
	"testing"

	"openpoet/internal/database"
)

// The first agy launch on a host, as agy 1.5.25 painted it on 2026-12-06
// (escape codes removed).
var agyOnboardingScreen = []string{
	" Welcome to Antigravity CLI!",
	"Choose your color scheme: ╭─────────────────────────────────────────────╮",
	" > terminal                │ > you: add a greeting function              │",
	"   light                   │ Here's the change:                          │",
	"   dark                    ╰─────────────────────────────────────────────╯",
	"[Next]",
	" ↑/↓ Navigate · enter Confirm      Gemini 4 Neon · high      auto",
}

var agySuspendedScreen = []string{
	"> fix the failing test",
	"⚠ This service has been disabled in this account for violation of Terms",
	"of Service. Please submit an appeal to continue using this product.",
	"Submit Appeal: https://antigravity.google.com/appeal",
}

func TestDetectAgyScreen(t *testing.T) {
	if on, sus := detectAgyScreen(agyOnboardingScreen); !on || sus {
		t.Fatalf("onboarding screen: onboarding=%v suspended=%v", on, sus)
	}
	if on, sus := detectAgyScreen(agySuspendedScreen); on || !sus {
		t.Fatalf("suspension (wrapped over two lines): onboarding=%v suspended=%v", on, sus)
	}
	if on, sus := detectAgyScreen([]string{"> explain the terms of service of this repo", "Sure, the LICENSE says..."}); on || sus {
		t.Fatalf("ordinary screen: onboarding=%v suspended=%v", on, sus)
	}
}

func agyScreenManager(t *testing.T, backend string) (*Manager, *unsyncRunner, *[]string) {
	t.Helper()
	runner := &unsyncRunner{}
	var signals []string
	m := &Manager{sessions: map[string]*runningSession{
		"s1": {session: &database.Session{ID: "s1", Backend: backend}, runner: runner},
	}}
	m.OnSessionAttention = func(sessionID, kind, excerpt string) {
		signals = append(signals, kind+": "+excerpt)
	}
	m.resetScreen("s1", 24, 100)
	return m, runner, &signals
}

func paint(m *Manager, lines []string) {
	m.feedScreen("s1", []byte("\x1b[2J\x1b[H"+strings.Join(lines, "\r\n")))
	m.observeAntigravityScreen("s1")
}

func TestAgyTUIOnboardingRaisesAttentionOnce(t *testing.T) {
	m, _, signals := agyScreenManager(t, "antigravity")
	paint(m, agyOnboardingScreen)
	paint(m, append(agyOnboardingScreen, " "))
	if len(*signals) != 1 || !strings.HasPrefix((*signals)[0], "question: Antigravity first-run setup") {
		t.Fatalf("signals = %q", *signals)
	}
}

func TestAgyTUISuspensionBlocksAutomatedInput(t *testing.T) {
	m, runner, signals := agyScreenManager(t, "antigravity")
	if err := m.SubmitLineToSession("s1", "first", 0); err != nil {
		t.Fatal(err)
	}
	paint(m, agySuspendedScreen)
	if len(*signals) != 1 || !strings.HasPrefix((*signals)[0], agyAttentionSuspended+": ") || !strings.Contains((*signals)[0], "antigravity.google.com/appeal") {
		t.Fatalf("signals = %q", *signals)
	}
	writes := len(runner.writes)
	if err := m.SubmitLineToSession("s1", "second", 0); !errors.Is(err, errAntigravitySuspended) {
		t.Fatalf("submit after suspension: %v", err)
	}
	if len(runner.writes) != writes {
		t.Fatal("the refused prompt reached the terminal")
	}
}

func TestOtherBackendsIgnoreAgyScreens(t *testing.T) {
	m, _, signals := agyScreenManager(t, "claude_code")
	paint(m, agySuspendedScreen)
	if len(*signals) != 0 || m.antigravitySuspended("s1") {
		t.Fatalf("claude_code session reacted to an agy screen: %q", *signals)
	}
	if err := m.SubmitLineToSession("s1", "hello", 0); err != nil {
		t.Fatal(err)
	}
}
