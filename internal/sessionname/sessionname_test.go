package sessionname

import (
	"errors"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestPrecedence(t *testing.T) {
	apply := func(state State, name string, source Source) State {
		t.Helper()
		next, err := state.Apply(Name{name, source})
		if err != nil {
			t.Fatalf("%s %q: %v", source, name, err)
		}
		return next
	}
	want := func(state State, name string) {
		t.Helper()
		if state.Shown.Text != name {
			t.Fatalf("name = %q, want %q", state.Shown.Text, name)
		}
	}
	s := apply(State{}, "Site · 24/12 15:15", SourceClock)
	s = apply(s, "Fix the login", SourceRequest)
	want(s, "Fix the login")
	s = apply(s, "Now the footer", SourceRequest)
	want(s, "Fix the login") // only the first request names it
	s = apply(s, "Repair login redirect", SourceProgram)
	s = apply(s, "Repair login and footer", SourceProgram)
	want(s, "Repair login and footer") // the program's latest title
	s = apply(s, "Login", SourceSession)
	s = apply(s, "Login (client A)", SourceExternal)
	want(s, "Login (client A)")
	s = apply(s, "Login v2", SourceSession)
	want(s, "Login v2") // latest of session and external agent
	s = apply(s, "Another title", SourceProgram)
	want(s, "Login v2")
	s = apply(s, "Mine", SourceUser)
	if !s.Locked() {
		t.Fatal("the person's name must lock")
	}
	for _, source := range []Source{SourceSession, SourceExternal} {
		if _, err := s.Apply(Name{"Agent's", source}); !errors.Is(err, ErrLocked) {
			t.Fatalf("%s on a locked name: %v", source, err)
		}
	}
	s = apply(s, "Newest title", SourceProgram)
	want(s, "Mine")
	s = apply(s, "Mine again", SourceUser)
	want(s, "Mine again")
	s = s.Release()
	want(s, "Newest title")
	if s.Locked() {
		t.Fatal("a released name must not be locked")
	}
	if _, err := s.Apply(Name{" \n", SourceUser}); !errors.Is(err, ErrEmpty) {
		t.Fatalf("blank name: %v", err)
	}
}

func TestEarlierNameImprovesOnlyWithATitle(t *testing.T) {
	old := Name{"Task: Login", SourceEarlier}
	s, _ := State{Shown: old, Automatic: old}.Apply(Name{"please continue", SourceRequest})
	if s.Shown.Text != "Task: Login" {
		t.Fatalf("a later request renamed an existing session: %q", s.Shown.Text)
	}
	if s, _ = s.Apply(Name{"Repair login", SourceProgram}); s.Shown.Text != "Repair login" {
		t.Fatalf("title ignored: %q", s.Shown.Text)
	}
}

func TestFromRequest(t *testing.T) {
	long := FromRequest("Corrija a tela de login para que a mensagem de erro apareça também no celular, por favor")
	if utf8.RuneCountInString(long) > 60 || !strings.HasSuffix(long, "…") || !strings.HasPrefix(long, "Corrija a tela de login") {
		t.Fatalf("long request = %q", long)
	}
	for in, want := range map[string]string{
		"  Fix\n\tthe   login ":            "Fix the login",
		"# Plan\nfirst step":               "Plan first step",
		`<pasted id="1">Build it</pasted>`: "Build it",
		"/clear":                           "",
		"/model opus":                      "",
		"/home/dev/site is broken":         "/home/dev/site is broken",
		"":                                 "",
		" ... ":                            "",
		"a\u202eb":                         "ab",
		strings.Repeat("é", 80):            strings.Repeat("é", 59) + "…",
	} {
		if got := FromRequest(in); got != want {
			t.Errorf("FromRequest(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFromTitleIgnoresGenericTitles(t *testing.T) {
	for _, title := range []string{"", "Assigned task", "Assigned task kickoff", "Start working on assigned task", "Task #12", "Iniciar tarefa atribuída", "New session"} {
		if got := FromTitle(title); got != "" {
			t.Errorf("FromTitle(%q) = %q, want it ignored", title, got)
		}
	}
	for _, title := range []string{"Task scheduler rewrite", "Login", "Nova tela de login", "修复登录"} {
		if got := FromTitle(title); got != title {
			t.Errorf("FromTitle(%q) = %q", title, got)
		}
	}
}

func TestFirstName(t *testing.T) {
	at := time.Date(2026, 12, 24, 15, 15, 7, 0, time.UTC)
	for _, tc := range []struct {
		what, backend string
		b             Beginning
		want          Name
	}{
		{"request", "claude_code", Beginning{Project: "Site", Request: "Fix the login", At: at}, Name{"Fix the login", SourceRequest}},
		{"own request on a task", "claude_code", Beginning{Project: "Site", TaskTitle: "Login", Request: "Only study it", At: at}, Name{"Only study it", SourceRequest}},
		{"standard request", "claude_code", Beginning{Project: "Site", TaskTitle: "Login", Request: "Start", Standard: true, At: at}, Name{"Login", SourceRequest}},
		{"task without a request", "claude_code", Beginning{Project: "Site", TaskTitle: "Login", At: at}, Name{"Site · 24/12 15:15", SourceClock}},
		{"nothing", "", Beginning{At: at}, Name{"Sessão · 24/12 15:15", SourceClock}},
		// Unchanged from before the rules.
		{"codex", "codex", Beginning{Project: "Site", Request: "Fix the login", At: at}, Name{"Site (15:15:07)", SourceEarlier}},
		{"codex on a task", "codex", Beginning{Project: "Site", TaskTitle: "Login", Standard: true, At: at}, Name{"Task: Login", SourceEarlier}},
	} {
		if got := First(tc.backend, tc.b); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.what, got, tc.want)
		}
	}
}

func TestLinkingRenamesOnlyBackendsOutsideTheRules(t *testing.T) {
	if _, ok := AfterLink("claude_code", "Login"); ok {
		t.Fatal("linking a task renamed a Claude Code session")
	}
	if _, ok := AfterUnlink("claude_code", "1234567890", "Task: Login"); ok {
		t.Fatal("unlinking a task renamed a Claude Code session")
	}
	if name, ok := AfterLink("codex", "Login"); !ok || name.Text != "Task: Login" {
		t.Fatalf("codex link: %+v %v", name, ok)
	}
	if name, ok := AfterUnlink("codex", "1234567890", "Task: Login"); !ok || name.Text != "Session 12345678" {
		t.Fatalf("codex unlink: %+v %v", name, ok)
	}
	if _, ok := AfterUnlink("codex", "1234567890", "Site (15:15:07)"); ok {
		t.Fatal("unlinking replaced a name that did not come from a task")
	}
}
