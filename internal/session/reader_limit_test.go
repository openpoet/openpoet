package session

import (
	"context"
	"errors"
	"openpoet/internal/database"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLaunchPolicyConnectionBusy(t *testing.T) {
	db, e := database.New(filepath.Join(t.TempDir(), "test.db"))
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	p := &database.Project{Name: "project", Type: "local", Path: t.TempDir()}
	if e = db.CreateProject(ctx, p); e != nil {
		t.Fatal(e)
	}
	m := Manager{db: db}
	c, e := db.Conn(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	data, e := m.buildMCPConfigJSON(short, p, "test", "")
	if data != "" || !errors.Is(e, context.DeadlineExceeded) || !strings.Contains(e.Error(), "access policy") {
		t.Fatal("caller deadline ignored")
	}
	// Keep the only writer occupied beyond the old three-attempt limit.
	// Each of the six launches must queue exactly once for its policy read.
	before := db.Stats().WaitCount
	results := make(chan error, 6)
	for range 6 {
		go func() { _, err := m.buildMCPConfigJSON(ctx, p, "test", ""); results <- err }()
	}
	for db.Stats().WaitCount-before < 6 && ctx.Err() == nil {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(time.Second)
	waits := db.Stats().WaitCount - before
	c.Close()
	failed := 0
	for range 6 {
		if <-results != nil {
			failed++
		}
	}
	t.Logf("MEASURE launches=6 waits=%d refused=%d", waits, failed)
	if failed != 0 || waits != 6 {
		t.Fatal("policy lost queue position")
	}
}
