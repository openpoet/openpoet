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

// A workspace agy has not seen yet, as agy 1.5.30 painted it in an OpenPoet
// TUI session on 2026-12-14 (escape codes removed).
var agyTrustScreen = []string{
	" Welcome to the Antigravity CLI. You are currently not signed in.",
	" Accessing workspace:",
	"/home/dev/project",
	"Do you trust the contents of this project?",
	"Antigravity CLI requires permission to read, edit, and execute files here.",
	"> Yes, I trust this folder",
	"  No, exit",
	"  ↑/↓ Navigate · enter Confirm      Gemini 4 Hydrogen · low      auto",
}

func TestDetectAgyScreen(t *testing.T) {
	if on, trust, sus := detectAgyScreen(agyOnboardingScreen); !on || trust || sus {
		t.Fatalf("onboarding screen: onboarding=%v trust=%v suspended=%v", on, trust, sus)
	}
	if on, trust, sus := detectAgyScreen(agyTrustScreen); on || !trust || sus {
		t.Fatalf("trust screen: onboarding=%v trust=%v suspended=%v", on, trust, sus)
	}
	if on, trust, sus := detectAgyScreen(agySuspendedScreen); on || trust || !sus {
		t.Fatalf("suspension (wrapped over two lines): onboarding=%v trust=%v suspended=%v", on, trust, sus)
	}
	if on, trust, sus := detectAgyScreen([]string{"> explain the terms of service of this repo", "Sure, the LICENSE says..."}); on || trust || sus {
		t.Fatalf("ordinary screen: onboarding=%v trust=%v suspended=%v", on, trust, sus)
	}
}

func TestAgyTUITrustPromptRaisesAttentionOnce(t *testing.T) {
	m, _, signals := agyScreenManager(t, "antigravity")
	paint(m, agyTrustScreen)
	paint(m, append(agyTrustScreen, " "))
	if len(*signals) != 1 || !strings.HasPrefix((*signals)[0], "question: Antigravity asks in the terminal whether to trust") {
		t.Fatalf("signals = %q", *signals)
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

// agy's question widget (ask_question tool), as agy 1.5.30 painted it in an
// OpenPoet TUI session on 2026-12-14 (escape codes removed).
var agyQuestionScreen = []string{
	"> Use sua ferramenta de perguntar ao usuário para me perguntar qual cor eu",
	"  prefiro, com as opções Azul e Verde.",
	"? Qual cor você prefere?",
	"Question",
	"────────────────────",
	"Question 1/1: Qual cor você prefere?",
	"> 1. Azul",
	"  2. Verde",
	"  3. Write-in...",
	"  ↑/↓ Navigate · enter Select · esc Skip",
}

func TestReadAgyScreenQuestion(t *testing.T) {
	if _, _, _, q := readAgyScreen(agyQuestionScreen); q != "1/1: Qual cor você prefere?" {
		t.Fatalf("question = %q", q)
	}
	// The header alone (no widget key help) is ordinary text.
	if _, _, _, q := readAgyScreen([]string{"Question 1/2: is this a quiz?", "> answer"}); q != "" {
		t.Fatalf("question without the widget = %q", q)
	}
}

func TestAgyTUIQuestionRaisesAttentionPerQuestion(t *testing.T) {
	m, _, signals := agyScreenManager(t, "antigravity")
	paint(m, agyQuestionScreen)
	paint(m, append(agyQuestionScreen, " ")) // repainted: not reported again
	if len(*signals) != 1 || !strings.Contains((*signals)[0], "question: Antigravity asks in the terminal (Question 1/1: Qual cor você prefere?)") {
		t.Fatalf("signals = %q", *signals)
	}
	paint(m, []string{"Azul, anotado.", "> "})
	paint(m, agyQuestionScreen) // asked again after it was answered
	if len(*signals) != 2 {
		t.Fatalf("signals after a second question = %q", *signals)
	}
}
