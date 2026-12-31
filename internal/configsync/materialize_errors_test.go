package configsync

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pkg/sftp"

	"openpoet/internal/database"
)

func newMaterializeFixture(t *testing.T) (*ConfigSyncer, *database.DB, *database.Project) {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	proj := &database.Project{Name: "demo", Path: t.TempDir(), Type: "local", Backend: "claude_code"}
	if err := db.CreateProject(context.Background(), proj); err != nil {
		t.Fatal(err)
	}
	return NewConfigSyncer(db, nil, "127.0.0.1:8080"), db, proj
}

// A lane whose instructions could not be written used to look provisioned.
func TestMaterializeReportsInstructionErrors(t *testing.T) {
	for _, backend := range []string{"antigravity", "codex"} {
		t.Run(backend, func(t *testing.T) {
			cs, db, proj := newMaterializeFixture(t)
			ctx := context.Background()
			lane := *proj
			lane.Path, lane.Backend = t.TempDir(), backend
			if err := cs.MaterializeToWorkspace(ctx, &lane); err != nil {
				t.Fatalf("project without a memory doc: %v", err)
			}
			if _, err := db.UpsertMemoryDoc(ctx, proj.ID, "# Rules", "user", "init"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(lane.Path, "AGENTS.md"), 0o755); err != nil { // cannot be written
				t.Fatal(err)
			}
			if err := cs.MaterializeToWorkspace(ctx, &lane); err == nil || !strings.Contains(err.Error(), "AGENTS.md") {
				t.Fatalf("write failure = %v", err)
			}
			if _, err := db.ExecContext(ctx, `ALTER TABLE memory_docs RENAME TO memory_docs_gone`); err != nil {
				t.Fatal(err)
			}
			if err := cs.MaterializeToWorkspace(ctx, &lane); err == nil || !strings.Contains(err.Error(), "read memory doc") {
				t.Fatalf("database failure = %v", err)
			}
		})
	}
}

func TestAntigravitySyncRefusesUnreadableMCPConfig(t *testing.T) {
	cs, _, proj := newMaterializeFixture(t)
	lane := *proj
	lane.Path, lane.Backend = t.TempDir(), "antigravity"
	if err := os.MkdirAll(filepath.Join(lane.Path, antigravityMCPRelPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cs.MaterializeToWorkspace(context.Background(), &lane); err == nil || !strings.Contains(err.Error(), "failed to read") {
		t.Fatalf("sync = %v", err)
	}
}

type deniedReader struct{ err error }

func (d deniedReader) Fileread(*sftp.Request) (io.ReaderAt, error) { return nil, d.err }

func TestReadRemoteFileStrictTellsMissingFromUnreadable(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		fail bool
	}{"missing": {os.ErrNotExist, false}, "denied": {os.ErrPermission, true}} {
		t.Run(name, func(t *testing.T) {
			clientSide, serverSide := net.Pipe()
			handlers := sftp.InMemHandler()
			handlers.FileGet = deniedReader{tc.err}
			server := sftp.NewRequestServer(serverSide, handlers)
			go func() { _ = server.Serve() }()
			defer server.Close()
			client, err := sftp.NewClientPipe(clientSide, clientSide)
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			data, err := readRemoteFileStrict(client, "/lane/.agents/mcp_config.json")
			if (err != nil) != tc.fail || len(data) != 0 {
				t.Fatalf("read = %q, %v", data, err)
			}
		})
	}
}
