package database

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
)

// A trigger on projects is compiled even when the project has no grants.
// Use the external client used by the web tests, not just the Go driver.
func TestAccessProjectDeleteSQLiteCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projects.db")
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	var trigger string
	err = db.Get(&trigger, "SELECT sql FROM sqlite_master WHERE type='trigger' AND name='access_archive_project'")
	if closeErr := db.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Run("external", func(t *testing.T) {
		cli, err := exec.LookPath("sqlite3")
		if err != nil {
			t.Skip("sqlite3 CLI not installed")
		}
		cmd := exec.CommandContext(t.Context(), cli, "-batch", "-bail", "-noheader", path)
		cmd.Env = []string{"HOME=" + t.TempDir()}
		cmd.Stdin = strings.NewReader(`
SELECT sqlite_version();
PRAGMA foreign_keys=ON;
INSERT INTO projects(name,path,type) VALUES('ordinary','/home/dev','local');
INSERT INTO project_mcp_servers(project_id,name,command) VALUES(last_insert_rowid(),'sample','sample');
DELETE FROM projects WHERE name='ordinary';
SELECT changes(), (SELECT count(*) FROM projects WHERE name='ordinary'), (SELECT count(*) FROM project_mcp_servers WHERE name='sample');
PRAGMA foreign_key_check;
PRAGMA integrity_check;`)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("delete ordinary project: %v: %s", err, out)
		}
		version, result, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
		t.Logf("SQLite CLI %s", version)
		if strings.ReplaceAll(result, "\r", "") != "1|0|0\nok" {
			t.Fatalf("unexpected delete, cascade or integrity result: %q", result)
		}
	})
	// Keep the regression visible even on hosts with a newer SQLite CLI.
	if strings.Contains(strings.ToLower(trigger), "unixepoch(") {
		t.Error("project deletion requires SQLite 3.38 or later")
	}
}

func TestAccessReplaySQLiteCLI(t *testing.T) {
	cli, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 CLI not installed")
	}
	path := filepath.Join(t.TempDir(), "replay.db")
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), cli, "-batch", "-bail", "-noheader", path)
	cmd.Env = []string{"HOME=" + t.TempDir()}
	cmd.Stdin = strings.NewReader(`
PRAGMA foreign_keys=ON;
INSERT INTO access_intents VALUES(zeroblob(32));
DELETE FROM access_intents;
INSERT OR IGNORE INTO access_intents VALUES(zeroblob(32));
SELECT count(*), (SELECT count(*) FROM access_replay_fences WHERE digest=zeroblob(32)) FROM access_intents;`)
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "0|1" {
		t.Fatalf("retire and reject a repeated intent: %v: %s", err, out)
	}
}

// V133 stores live keys as slash-prefixed hex and retired keys as blobs.
// A failed upgrade must preserve both sets, including the old triggers.
func TestAccessUpgradeReplayMarkers(t *testing.T) {
	db, err := sqlx.Connect("sqlite", filepath.Join(t.TempDir(), "upgrade.db")+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, m := range migrations {
		if m.Version > 133 {
			break
		}
		tx := db.MustBegin()
		if err := m.Up(tx); err != nil {
			tx.Rollback()
			t.Fatalf("v%d: %v", m.Version, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	db.MustExec("CREATE TABLE schema_version(version INTEGER, applied_at TIMESTAMP); INSERT INTO schema_version(version) VALUES (133)")
	live := "/" + strings.Repeat("ab", 32)
	retired := "/" + strings.Repeat("cd", 32)
	db.MustExec("INSERT INTO access_intents VALUES(?),(?)", live, retired)
	db.MustExec("DELETE FROM access_intents WHERE digest=?", retired)
	db.MustExec("CREATE TABLE access_binary_intents(blocker)")
	if RunMigrations(db) == nil {
		t.Fatal("expected interruption")
	}
	var n int
	for _, q := range []string{
		"SELECT count(*) FROM schema_version WHERE version=133",
		"SELECT count(*) FROM access_intents WHERE typeof(digest)='text'",
		"SELECT count(*) FROM access_replay_fences",
		"SELECT count(*) FROM sqlite_master WHERE name='access_archive_project' AND instr(sql,'unixepoch(')>0",
	} {
		if err := db.Get(&n, q); err != nil || n != 1 {
			t.Fatalf("rollback check %s: %d, %v", q, n, err)
		}
	}
	db.MustExec("DROP TABLE access_binary_intents")
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	if err := RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ table, key string }{{"access_intents", live}, {"access_replay_fences", retired}} {
		var got string
		if err := db.Get(&got, "SELECT '/'||lower(hex(digest)) FROM "+tc.table+" WHERE typeof(digest)='blob' AND length(digest)=32"); err != nil || got != tc.key {
			t.Fatalf("lost key in %s: %v", tc.table, err)
		}
	}
	db.MustExec("DELETE FROM access_intents")
	db.MustExec("INSERT OR IGNORE INTO access_intents SELECT digest FROM access_replay_fences")
	if err := db.Get(&n, "SELECT count(*) FROM access_intents"); err != nil || n != 0 {
		t.Fatalf("replayed an old intent: %d, %v", n, err)
	}
	if err := db.Get(&n, "SELECT count(*) FROM access_replay_fences"); err != nil || n != 2 {
		t.Fatalf("lost a marker: %d, %v", n, err)
	}
}
