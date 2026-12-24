package session

import (
	"context"
	"database/sql"
	"openpoet/internal/database"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLaunchReaderPressure(t *testing.T) {
	db, e := database.New(filepath.Join(t.TempDir(), "test.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	p := &database.Project{Name: "project", Type: "local", Path: t.TempDir()}
	if e = db.CreateProject(ctx, p); e != nil {
		t.Fatal(e)
	}
	m := Manager{db: db}
	var conns []*sql.Conn
	for range 4 {
		c, e := db.Reader().Conn(ctx)
		if e != nil {
			t.Fatal(e)
		}
		defer c.Close()
		conns = append(conns, c)
	}
	started := time.Now()
	data, e := m.buildMCPConfigJSON(ctx, p, "test", "")
	if data != "" || e == nil || !strings.Contains(e.Error(), "access policy") || time.Since(started) > 2*time.Second {
		t.Fatal("missing bounded policy error")
	}
	timer := time.AfterFunc(350*time.Millisecond, func() { conns[0].Close() })
	defer timer.Stop()
	_, e = m.buildMCPConfigJSON(ctx, p, "test", "")
	if e != nil {
		t.Fatal("no retry")
	}
}
