package application

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"openpoet/internal/database"
	"openpoet/internal/sessionname"
)

type recordedRenames struct{ names []string }

func (r *recordedRenames) PublishSessionRename(rename SessionRename) {
	r.names = append(r.names, rename.Name)
}

func sessionNamesFixture(t *testing.T, backend string) (*SessionNameService, *database.DB, *recordedRenames) {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "names.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	project := &database.Project{Name: "Site", Path: "/tmp/site", Type: "local", Backend: backend}
	if err := db.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	first := firstSessionName(project, nil, "", time.Date(2026, 12, 24, 15, 15, 7, 0, time.UTC))
	if err := db.CreateNamedSession(ctx, &database.Session{ID: "s", ProjectID: project.ID, Status: "running", StartTime: time.Now(), Backend: backend}, first); err != nil {
		t.Fatal(err)
	}
	effects := &recordedRenames{}
	return NewSessionNameService(db, effects), db, effects
}

func TestSessionNameFollowsTheConversation(t *testing.T) {
	names, db, effects := sessionNamesFixture(t, "claude_code")
	ctx := context.Background()
	current := func() string {
		view, err := names.Get(ctx, "s")
		if err != nil {
			t.Fatal(err)
		}
		return view.Name
	}
	step := func(err error, want string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if got := current(); got != want {
			t.Fatalf("name = %q, want %q", got, want)
		}
	}
	step(nil, "Site · 24/12 15:15")
	step(names.ObserveRequest(ctx, "s", "/model opus"), "Site · 24/12 15:15")
	step(names.ObserveRequest(ctx, "s", "Fix the login, password="+strings.Repeat("x", 12)), "Fix the login, [REDACTED]")
	step(names.ObserveRequest(ctx, "s", "and the footer"), "Fix the login, [REDACTED]")
	step(names.ObserveTitle(ctx, "s", "Assigned task kickoff"), "Fix the login, [REDACTED]")
	if !names.AwaitsTitle(ctx, "s") {
		t.Fatal("a generic title must not count as one")
	}
	step(names.ObserveTitle(ctx, "s", "Repair login redirect"), "Repair login redirect")
	if names.AwaitsTitle(ctx, "s") {
		t.Fatal("still awaits a title")
	}
	// Linking and unlinking a task leaves the name alone.
	tasks := NewProjectTaskService(db, nil)
	linked, err := tasks.LinkSession(ctx, LinkSessionTaskCommand{SessionID: "s", Title: "Login epic", Actor: Actor{Type: "user", ID: "ui"}})
	if err != nil || linked.SessionName != "Repair login redirect" {
		t.Fatalf("link: %+v %v", linked, err)
	}
	unlinked, err := tasks.UnlinkSession(ctx, "s", Actor{Type: "user", ID: "ui"})
	if err != nil || unlinked.SessionName != "Repair login redirect" {
		t.Fatalf("unlink: %+v %v", unlinked, err)
	}
	if len(effects.names) != 2 {
		t.Fatalf("announced %v, want one announcement per change", effects.names)
	}
}

func TestStandardRequestTakesTheTaskTitle(t *testing.T) {
	names, db, _ := sessionNamesFixture(t, "claude_code")
	ctx := context.Background()
	if _, err := NewProjectTaskService(db, nil).LinkSession(ctx, LinkSessionTaskCommand{SessionID: "s", Title: "Login epic", Actor: Actor{Type: "user", ID: "ui"}}); err != nil {
		t.Fatal(err)
	}
	if err := names.ObserveRequest(ctx, "s", DefaultTaskStartPrompt); err != nil {
		t.Fatal(err)
	}
	if view, _ := names.Get(ctx, "s"); view.Name != "Login epic" {
		t.Fatalf("name = %q", view.Name)
	}
}

func TestRenameByEachActor(t *testing.T) {
	names, _, _ := sessionNamesFixture(t, "claude_code")
	ctx := context.Background()
	rename := func(actorType, actorID, name string) (*SessionNameView, error) {
		return names.Rename(ctx, RenameSessionCommand{SessionID: "s", Name: name, Authorization: ActionAuthorization{Actor: Actor{Type: actorType, ID: actorID}}})
	}
	must := func(view *SessionNameView, err error) *SessionNameView {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return view
	}
	must(rename("session", "s", "Mine"))
	must(rename("automation_client", "c", "Client's"))
	if view := must(rename("session", "s", "Mine again")); view.Name != "Mine again" || view.Locked {
		t.Fatalf("latest agent name must win: %+v", view)
	}
	if _, err := rename("session", "other", "Theirs"); !ErrorIsKind(err, ErrorValidation) {
		t.Fatalf("a session renamed another one: %v", err)
	}
	if view := must(rename("user", "ui", "  Login \n v2 ")); view.Name != "Login v2" || !view.Locked {
		t.Fatalf("user name: %+v", view)
	}
	for _, actor := range [][2]string{{"session", "s"}, {"automation_client", "c"}} {
		if _, err := rename(actor[0], actor[1], "No"); !ErrorIsKind(err, ErrorConflict) {
			t.Fatalf("%s on a locked name: %v", actor[0], err)
		}
		if _, err := names.Rename(ctx, RenameSessionCommand{SessionID: "s", Release: true, Authorization: ActionAuthorization{Actor: Actor{Type: actor[0], ID: actor[1]}}}); !ErrorIsKind(err, ErrorValidation) {
			t.Fatalf("%s released the lock: %v", actor[0], err)
		}
	}
	released := must(names.Rename(ctx, RenameSessionCommand{SessionID: "s", Release: true, Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "ui"}}}))
	if released.Locked || released.Name != "Site · 24/12 15:15" {
		t.Fatalf("release: %+v", released)
	}
	for _, bad := range []string{"", " \n ", strings.Repeat("x", sessionname.MaxLength+1)} {
		if _, err := rename("user", "ui", bad); !ErrorIsKind(err, ErrorValidation) {
			t.Fatalf("accepted %q: %v", bad, err)
		}
	}
	if _, err := names.Get(ctx, "absent"); !ErrorIsKind(err, ErrorNotFound) {
		t.Fatalf("unknown session: %v", err)
	}
}

func TestCodexNamesStayAsTheyWere(t *testing.T) {
	names, db, effects := sessionNamesFixture(t, "codex")
	ctx := context.Background()
	want := func(name string) {
		t.Helper()
		if view, err := names.Get(ctx, "s"); err != nil || view.Name != name {
			t.Fatalf("name = %+v (%v), want %q", view, err, name)
		}
	}
	if err := names.ObserveRequest(ctx, "s", "Fix the login"); err != nil {
		t.Fatal(err)
	}
	if err := names.ObserveTitle(ctx, "s", "Repair login"); err != nil {
		t.Fatal(err)
	}
	if names.AwaitsTitle(ctx, "s") || len(effects.names) != 0 {
		t.Fatalf("codex follows the conversation: %v", effects.names)
	}
	want("Site (15:15:07)")
	if _, err := names.Rename(ctx, RenameSessionCommand{SessionID: "s", Name: "Mine", Authorization: ActionAuthorization{Actor: Actor{Type: "session", ID: "s"}}}); !ErrorIsKind(err, ErrorConflict) {
		t.Fatalf("codex renamed itself: %v", err)
	}
	tasks := NewProjectTaskService(db, nil)
	link := func(title string) {
		t.Helper()
		if _, err := tasks.LinkSession(ctx, LinkSessionTaskCommand{SessionID: "s", Title: title, Actor: Actor{Type: "user", ID: "ui"}}); err != nil {
			t.Fatal(err)
		}
	}
	link("Login")
	want("Task: Login")
	link("Footer")
	want("Task: Footer")
	if _, err := tasks.UnlinkSession(ctx, "s", Actor{Type: "user", ID: "ui"}); err != nil {
		t.Fatal(err)
	}
	want("Session s")
	// The person's name holds on any agent, whatever task comes next.
	user := ActionAuthorization{Actor: Actor{Type: "user", ID: "ui"}}
	if _, err := names.Rename(ctx, RenameSessionCommand{SessionID: "s", Name: "Mine", Authorization: user}); err != nil {
		t.Fatal(err)
	}
	link("Header")
	want("Mine")
	if _, err := names.Rename(ctx, RenameSessionCommand{SessionID: "s", Release: true, Authorization: user}); err != nil {
		t.Fatal(err)
	}
	want("Task: Header")
}
