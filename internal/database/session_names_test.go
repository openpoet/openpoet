package database

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"openpoet/internal/sessionname"
)

func namedSessionFixture(t *testing.T, backend string) (*DB, *Project) {
	t.Helper()
	db := setupTestDB(t)
	project := &Project{Name: "Site", Path: "/tmp/site-" + backend, Type: "local", Backend: backend}
	if err := db.CreateProject(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	return db, project
}

func sessionNameNow(t *testing.T, db *DB, id string) string {
	t.Helper()
	session, err := db.GetSession(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return session.Name
}

func TestSessionNamePrecedenceIsKeptInTheDatabase(t *testing.T) {
	db, project := namedSessionFixture(t, "claude_code")
	ctx := context.Background()
	clock := sessionname.Name{Text: "Site · 24/12 15:15", Source: sessionname.SourceClock}
	if err := db.CreateNamedSession(ctx, &Session{ID: "s", ProjectID: project.ID, Status: "starting", StartTime: time.Now(), Backend: "claude_code"},
		sessionname.State{Shown: clock, Automatic: clock}); err != nil {
		t.Fatal(err)
	}
	set := func(text string, source sessionname.Source, want string, wantRenamed bool) {
		t.Helper()
		_, renamed, err := db.SetSessionName(ctx, "s", sessionname.Name{Text: text, Source: source})
		if err != nil {
			t.Fatal(err)
		}
		if got := sessionNameNow(t, db, "s"); got != want || renamed != wantRenamed {
			t.Fatalf("after %s %q: name %q renamed %v, want %q %v", source, text, got, renamed, want, wantRenamed)
		}
	}
	set("Fix login", sessionname.SourceRequest, "Fix login", true)
	set("Fix login", sessionname.SourceProgram, "Fix login", false)
	set("Login", sessionname.SourceUser, "Login", true)
	set("Repair login", sessionname.SourceProgram, "Login", false)
	if _, _, err := db.SetSessionName(ctx, "s", sessionname.Name{Text: "Bot", Source: sessionname.SourceExternal}); !errors.Is(err, sessionname.ErrLocked) {
		t.Fatalf("locked name: %v", err)
	}
	if _, _, err := db.SetSessionName(ctx, "s", sessionname.Name{Text: " ", Source: sessionname.SourceUser}); !errors.Is(err, sessionname.ErrEmpty) {
		t.Fatalf("blank name: %v", err)
	}
	if _, _, err := db.SetSessionName(ctx, "absent", clock); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown session: %v", err)
	}
	if _, renamed, err := db.ReleaseSessionName(ctx, "s"); err != nil || !renamed || sessionNameNow(t, db, "s") != "Repair login" {
		t.Fatalf("release: %v %v %q", renamed, err, sessionNameNow(t, db, "s"))
	}
	// An earlier server version renames the session without this record: the
	// name it wrote is taken as given and still improves with a title.
	if _, err := db.Exec(`UPDATE sessions SET name = 'Task: Login' WHERE id = 's'`); err != nil {
		t.Fatal(err)
	}
	set("please go on", sessionname.SourceRequest, "Task: Login", false)
	set("Login screen", sessionname.SourceProgram, "Login screen", true)
	// The record leaves with the session.
	if err := db.DeleteSession(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.Get(&left, `SELECT COUNT(*) FROM session_view_state`); err != nil || left != 0 {
		t.Fatalf("records left = %d (%v)", left, err)
	}
}

func TestDatabaseNeverKeepsABlankSessionName(t *testing.T) {
	start := time.Date(2026, 12, 24, 15, 15, 7, 0, time.Local)
	for backend, want := range map[string]string{"claude_code": "Site · 24/12 15:15", "codex": "Site (15:15:07)"} {
		db, project := namedSessionFixture(t, backend)
		ctx := context.Background()
		if err := db.CreateSession(ctx, &Session{ID: "s", ProjectID: project.ID, Status: "starting", StartTime: start, Backend: backend}); err != nil {
			t.Fatal(err)
		}
		if got := sessionNameNow(t, db, "s"); got != want {
			t.Fatalf("%s: inserted without a name: %q, want %q", backend, got, want)
		}
		// What the server writes and what the database falls back to agree.
		if first := sessionname.First(backend, sessionname.Beginning{Project: "Site", At: start}); first.Text != want {
			t.Fatalf("%s: package sessionname says %q, the trigger %q", backend, first.Text, want)
		}
		if _, err := db.Exec(`UPDATE sessions SET name = 'Login' WHERE id = 's'`); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE sessions SET name = '  ' WHERE id = 's'`); err != nil {
			t.Fatal(err)
		}
		if got := sessionNameNow(t, db, "s"); got != "Login" {
			t.Fatalf("%s: blanked: %q", backend, got)
		}
	}
}

func TestMigrationV136NamesOnlyUnnamedSessions(t *testing.T) {
	db, project := namedSessionFixture(t, "claude_code")
	ctx := context.Background()
	start := time.Date(2026, 12, 5, 9, 3, 0, 0, time.Local)
	// Back to the state before the migration.
	if _, err := db.Exec(`DROP TRIGGER sessions_name_on_insert; DROP TRIGGER sessions_name_on_update; DROP TABLE session_view_state`); err != nil {
		t.Fatal(err)
	}
	for id, name := range map[string]string{"blank": "", "task": "Task: Login", "clock": "Site (09:03:00)"} {
		if err := db.CreateSession(ctx, &Session{ID: id, ProjectID: project.ID, Status: "error", StartTime: start, Name: name, Backend: "claude_code"}); err != nil {
			t.Fatal(err)
		}
	}
	for round := 0; round < 2; round++ { // running it again changes nothing
		tx, err := db.Beginx()
		if err != nil {
			t.Fatal(err)
		}
		if err := migrateV136(tx); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]string{"blank": "Site · 05/12 09:03", "task": "Task: Login", "clock": "Site (09:03:00)"} {
			if got := sessionNameNow(t, db, id); got != want {
				t.Fatalf("%s: %q, want %q", id, got, want)
			}
		}
	}
}
