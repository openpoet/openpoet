package database

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type waitLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *waitLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *waitLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func holdWriter(t *testing.T, d *DB) func() {
	t.Helper()
	tx, err := d.BeginTxx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return func() { _ = tx.Rollback() }
}

func TestSlowConnectionWaitIsLoggedWithoutContent(t *testing.T) {
	d, err := New(filepath.Join(t.TempDir(), "wait.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	logs := &waitLog{}
	d.writePool.logf, d.readPool.logf = logs.logf, logs.logf
	ctx := context.Background()

	// No wait: nothing logged, however slow the query itself is not a wait.
	if _, err := d.ListSessions(ctx); err != nil {
		t.Fatal(err)
	}
	release := holdWriter(t, d)
	time.AfterFunc(200*time.Millisecond, release)
	if _, err := d.ListSessions(ctx); err != nil { // short wait
		t.Fatal(err)
	}
	if got := logs.all(); len(got) != 0 {
		t.Fatalf("logged without a slow wait: %v", got)
	}

	release = holdWriter(t, d)
	time.AfterFunc(1200*time.Millisecond, release)
	if err := d.SetSetting(ctx, "secret-name", "secret-value"); err != nil {
		t.Fatal(err)
	}
	got := logs.all()
	if len(got) != 1 || !strings.HasPrefix(got[0], "[db-wait] write connection: op=database.(*DB).SetSetting waited 1.") ||
		!strings.HasSuffix(got[0], " behind=database.holdWriter") {
		t.Fatalf("log: %v", got)
	}
	if strings.Contains(got[0], "secret") || strings.Contains(strings.ToUpper(got[0]), "INSERT") {
		t.Fatalf("the log carries content: %s", got[0])
	}

	// A caller that gives up is logged too; the read pool does not wait.
	release = holdWriter(t, d)
	defer release()
	short, cancel := context.WithTimeout(ctx, 1100*time.Millisecond)
	defer cancel()
	if _, err := d.ListSessions(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if _, err := d.ListProjects(ctx); err != nil {
		t.Fatal(err)
	}
	got = logs.all()
	if len(got) != 2 || !strings.Contains(got[1], "op=database.(*DB).ListSessions gave up after 1.1") {
		t.Fatalf("log: %v", got)
	}
}
