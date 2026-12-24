package session

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"net"
	"openpoet/internal/database"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLocalUploadRefusal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fallback")
	}
	root := t.TempDir()
	t.Setenv("TMPDIR", filepath.Join(root, "missing"))
	r, e := NewLocalRunner(root, map[string]string{"OPENPOET_BACKEND_BINARY": "/bin/true"}, nil, []string{"--mcp-config", `{"mcpServers":{}}`}, &ClaudeCodeBackend{})
	if e != nil {
		t.Fatal(e)
	}
	r.privateLaunch = true
	e = r.Start(t.Context())
	if e == nil {
		r.Wait()
		r.ptmx.Close()
	}
	if e == nil || !strings.Contains(e.Error(), "private launch unavailable") || r.PID() != 0 {
		t.Fatal("inline launch after local file failure")
	}
}

// An ephemeral SSH endpoint accepts SFTP reads but rejects the launcher
// upload. Count exec requests without executing or inspecting a command.
func TestRemoteLaunchBarriers(t *testing.T) {
	for _, variant := range []string{"upload", "project", "home", "alias", "registered"} {
		t.Run(variant, func(t *testing.T) {
			root := t.TempDir()
			if variant == "home" {
				if e := os.WriteFile(filepath.Join(root, ".claude.json"), []byte(`{"mcpServers":{"sample":{"command":"invented"}}}`), 0600); e != nil {
					t.Fatal(e)
				}
			}
			if variant == "project" {
				if err := os.WriteFile(filepath.Join(root, ".mcp.json"), []byte(`{"mcpServers":{"sample":{"command":"invented"}}}`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, key, e := ed25519.GenerateKey(rand.Reader)
			if e != nil {
				t.Fatal(e)
			}
			signer, e := ssh.NewSignerFromKey(key)
			if e != nil {
				t.Fatal(e)
			}
			cfg := &ssh.ServerConfig{NoClientAuth: true}
			cfg.AddHostKey(signer)
			ln, e := net.Listen("tcp", "127.0.0.1:0")
			if e != nil {
				t.Fatal(e)
			}
			defer ln.Close()
			var execs, uploads atomic.Int32
			done := make(chan struct{})
			go func() {
				defer close(done)
				tcp, e := ln.Accept()
				if e != nil {
					return
				}
				defer tcp.Close()
				tcp.SetDeadline(time.Now().Add(10 * time.Second))
				_, channels, requests, e := ssh.NewServerConn(tcp, cfg)
				if e != nil {
					return
				}
				go ssh.DiscardRequests(requests)
				for c := range channels {
					ch, reqs, e := c.Accept()
					if e != nil {
						return
					}
					go func() {
						defer ch.Close()
						for req := range reqs {
							switch req.Type {
							case "subsystem":
								if uploads.Add(1) > 1 {
									req.Reply(false, nil)
									return
								}
								req.Reply(true, nil)
								server, err := sftp.NewServer(ch, sftp.ReadOnly(), sftp.WithServerWorkingDirectory(root))
								if err != nil {
									return
								}
								defer server.Close()
								server.Serve()
								return
							case "exec":
								execs.Add(1)
								req.Reply(false, nil)
								return
							default:
								req.Reply(req.Type == "pty-req", nil)
							}
						}
					}()
				}
			}()
			a := ln.Addr().(*net.TCPAddr)
			p := &database.Project{Type: "remote", Backend: "claude_code", Path: root, SSHHost: sql.NullString{String: a.IP.String(), Valid: true}, SSHPort: sql.NullInt64{Int64: int64(a.Port), Valid: true}, SSHAuthType: sql.NullString{String: "password", Valid: true}, SSHCredentialEncrypted: sql.NullString{String: "invented", Valid: true}}
			if variant == "alias" {
				p.Path = filepath.Join(t.TempDir(), "alias")
				if e := os.Symlink(root, p.Path); e != nil {
					t.Fatal(e)
				}
				if e := os.WriteFile(filepath.Join(root, ".claude.json"), []byte(`{"projects":{"`+filepath.ToSlash(root)+`":{"mcpServers":{"sample":{}}}}}`), 0600); e != nil {
					t.Fatal(e)
				}
			}
			r, e := NewRemoteRunner(p, map[string]string{}, nil, func(string, string) (string, error) { return "invented", nil }, nil)
			if e != nil {
				t.Fatal(e)
			}
			if variant == "registered" {
				// The launch directory is a separate worktree. Only the registered
				// project has the protected entry in the remote user's configuration.
				db, err := database.New(filepath.Join(t.TempDir(), "workspace.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				registered := &database.Project{Name: "registered", Type: "remote", Path: t.TempDir()}
				if err = db.CreateProject(t.Context(), registered); err != nil {
					t.Fatal(err)
				}
				if _, err = db.Exec("INSERT INTO access_managed_sources VALUES(?,'mcp','sample')", registered.ID); err != nil {
					t.Fatal(err)
				}
				p.ID = registered.ID
				if err = os.WriteFile(filepath.Join(root, ".claude.json"), []byte(`{"projects":{"`+filepath.ToSlash(registered.Path)+`":{"mcpServers":{"sample":{}}}}}`), 0600); err != nil {
					t.Fatal(err)
				}
				e = (&Manager{db: db}).startWithLaunchPolicy(t.Context(), p, r)
			} else {
				r.privateLaunch = true
				r.protectedSources = database.ManagedSources{"sample": true}
				e = r.Start(t.Context())
			}
			if r.client != nil {
				r.client.Close()
			}
			<-done
			if execs.Load() != 0 {
				t.Fatal("remote inline fallback")
			}
			if variant == "upload" && (uploads.Load() != 2 || e == nil || !strings.Contains(e.Error(), "private launch unavailable")) {
				t.Fatal("upload refusal not exercised")
			}
			if variant != "upload" && (uploads.Load() != 1 || e != database.ErrUnsafeConfig) {
				t.Fatal("protected config reached launch")
			}
		})
	}
}
