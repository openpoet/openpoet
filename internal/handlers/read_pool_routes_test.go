package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"openpoet/internal/database"
)

// GET /api/projects and GET /api/sessions/active-details only read, so a
// transaction that holds the single write connection must not delay them, and
// they show what the last committed write left.
func TestProjectAndActiveSessionRoutesDoNotWaitForTheWriter(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(filepath.Join(t.TempDir(), "routes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	project := &database.Project{Name: "before", Path: "/home/dev/p", Type: "local", Backend: "claude_code"}
	if err := db.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	res, err := db.ExecContext(ctx, `INSERT INTO project_tasks (project_id, title) VALUES (?, 'the task')`, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	taskID, _ := res.LastInsertId()
	tag, err := db.ExecContext(ctx, `INSERT INTO tags (name, color) VALUES ('the tag', '#fff')`)
	if err != nil {
		t.Fatal(err)
	}
	tagID, _ := tag.LastInsertId()
	if err := db.ReplaceProjectTagIDs(ctx, project.ID, []int64{tagID}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, &database.Session{ID: "s1", ProjectID: project.ID, Status: "running", StartTime: time.Now(),
		Backend: "claude_code", TaskID: sql.NullInt64{Int64: taskID, Valid: true}}); err != nil {
		t.Fatal(err)
	}

	api := &API{db: db}
	get := func(name string, handler http.HandlerFunc) []map[string]any {
		t.Helper()
		reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		rec := httptest.NewRecorder()
		start := time.Now()
		handler(rec, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(reqCtx))
		if took := time.Since(start); rec.Code != http.StatusOK || took > time.Second {
			t.Fatalf("%s: status %d after %s: %s", name, rec.Code, took, rec.Body)
		}
		var rows []map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("%s: %v %s", name, err, rec.Body)
		}
		return rows
	}
	check := func(name string) {
		t.Helper()
		projects := get("projects", api.ListProjects)
		if tags, _ := projects[0]["tags"].([]any); projects[0]["name"] != name || len(tags) != 1 {
			t.Fatalf("projects: %v", projects)
		}
		details := get("active-details", api.GetActiveSessionDetails)
		if details[0]["project_name"] != name || details[0]["task_title"] != "the task" {
			t.Fatalf("active-details: %v", details)
		}
	}

	if _, err := db.ExecContext(ctx, `UPDATE projects SET name = 'after' WHERE id = ?`, project.ID); err != nil {
		t.Fatal(err)
	}
	check("after") // read right after a committed write

	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET name = 'uncommitted' WHERE id = ?`, project.ID); err != nil {
		t.Fatal(err)
	}
	check("after") // the writer is busy: fast, and without its uncommitted data
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check("uncommitted")
}
