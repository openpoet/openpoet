package session

import (
	"database/sql"
	"openpoet/internal/database"
	"openpoet/internal/websocket"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestStartWithBusyReaders(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux launcher")
	}
	db, err := database.New(filepath.Join(t.TempDir(), "launch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	p := &database.Project{Name: "sample", Path: t.TempDir(), Type: "local", Backend: "claude_code", BackendConfig: "{}"}
	if err = db.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"playwright", "a", "b", "c"} {
		if err = db.CreateMCPServer(ctx, &database.MCPServer{Name: name, Command: "/bin/true", Args: "[]", Env: "{}", Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	db.MustExec("INSERT OR REPLACE INTO settings(key,value) VALUES('default_model_claude_code','opus'),('default_effort_claude_code','high')")
	hub := websocket.NewHub()
	go hub.Run()
	defer hub.Stop()
	m := NewManager(db, hub, "127.0.0.1:1")
	for _, hold := range []time.Duration{300 * time.Millisecond, 1500 * time.Millisecond} {
		var readers []*sql.Conn
		for range 4 {
			c, e := db.Reader().Conn(ctx)
			if e != nil {
				t.Fatal(e)
			}
			readers = append(readers, c)
		}
		released := make(chan struct{})
		time.AfterFunc(hold, func() {
			for _, c := range readers {
				c.Close()
			}
			close(released)
		})
		start := time.Now()
		_, e := m.StartSession(ctx, p, map[string]string{"OPENPOET_BACKEND_BINARY": "/bin/true"})
		elapsed := time.Since(start)
		t.Logf("MEASURE hold=%s elapsed=%s success=%t", hold, elapsed, e == nil)
		<-released
		if e != nil || elapsed >= hold {
			t.Error("launch waited for reader pool")
		}
	}
}
