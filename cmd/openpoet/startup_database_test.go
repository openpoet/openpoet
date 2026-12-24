package main

import (
	"database/sql"
	"openpoet/internal/database"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStartupKeepsOriginal(t *testing.T) {
	probe, err := database.New(filepath.Join(t.TempDir(), "version.db"))
	if err != nil {
		t.Fatal(err)
	}
	var latest int
	if e := probe.Get(&latest, "SELECT version FROM schema_version"); e != nil {
		t.Fatal(e)
	}
	probe.Close()
	versions := []string{"103"}
	if latest >= 105 {
		versions = append(versions, "104")
	}
	for _, version := range versions {
		t.Run(version, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "existing.db")
			db, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec("CREATE TABLE schema_version(version INTEGER,applied_at); INSERT INTO schema_version VALUES(" + version + ",0);CREATE TABLE project_mcp_servers(id);INSERT INTO project_mcp_servers VALUES(42);CREATE TRIGGER fail_update BEFORE UPDATE ON schema_version BEGIN SELECT RAISE(ABORT,'planned failure');END")
			if err != nil {
				t.Fatal(err)
			}
			db.Close()
			st, _ := os.Stat(path)
			d, e := initDatabase(path)
			if d != nil {
				d.Close()
			}
			after, _ := os.Stat(path)
			if e == nil || !os.SameFile(st, after) {
				t.Fatal("existing file replaced or error hidden")
			}
			if !strings.Contains(e.Error(), "migration") && !strings.Contains(e.Error(), "schema version") {
				t.Fatal("lost original failure")
			}
			backups, _ := filepath.Glob(path + ".bak*")
			if len(backups) > 0 {
				t.Fatal("unexpected backup")
			}
			db, err = sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var n int
			if db.QueryRow("SELECT count(*) FROM project_mcp_servers WHERE id=42").Scan(&n) != nil || n != 1 {
				t.Fatal("project server lost")
			}
		})
	}
}
func TestStartupBusy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	db, e := sql.Open("sqlite", path)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	if _, e = db.Exec("CREATE TABLE projects(id); INSERT INTO projects VALUES(1); BEGIN EXCLUSIVE"); e != nil {
		t.Fatal(e)
	}
	defer db.Exec("ROLLBACK")
	start := time.Now()
	d, e := initDatabase(path)
	if d != nil {
		d.Close()
	}
	if e == nil || !strings.Contains(e.Error(), "after 2 attempts") || !strings.Contains(strings.ToLower(e.Error()), "locked") || time.Since(start) < 100*time.Millisecond || time.Since(start) > 35*time.Second {
		t.Fatal("missing bounded retry or lost cause")
	}
}
