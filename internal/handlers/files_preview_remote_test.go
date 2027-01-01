package handlers

import (
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"openpoet/internal/database"
)

// serveTestSFTP serves the local filesystem over SSH on a loopback port to the
// one user and password given.
func serveTestSFTP(t *testing.T, user, password string) int {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{PasswordCallback: func(c ssh.ConnMetadata, given []byte) (*ssh.Permissions, error) {
		if c.User() != user || string(given) != password {
			return nil, ssh.ErrNoAuth
		}
		return nil, nil
	}}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveTestSFTPConn(conn, config)
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

func serveTestSFTPConn(conn net.Conn, config *ssh.ServerConfig) {
	defer conn.Close()
	_, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for newChannel := range channels {
		channel, channelRequests, err := newChannel.Accept()
		if err != nil {
			return
		}
		go func() {
			for request := range channelRequests {
				_ = request.Reply(request.Type == "subsystem", nil)
			}
		}()
		go func() {
			defer channel.Close()
			if server, err := sftp.NewServer(channel, sftp.ReadOnly()); err == nil {
				_ = server.Serve()
			}
		}()
	}
}

func TestRemoteProjectFilesCarryTheSandboxPolicy(t *testing.T) {
	api, platform := platformCompositionFixture(t)
	dir := t.TempDir()
	for name, content := range map[string]string{
		"page.html":   `<img src="/pic.svg">`,
		"pic.svg":     "<svg/>",
		"doc.pdf":     "%PDF",
		"no-ext":      "<script>1</script>",
		"with ç.html": "x",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	credential, iv, err := api.encryptor.Encrypt("test-password")
	if err != nil {
		t.Fatal(err)
	}
	text := func(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
	project := &database.Project{
		Name: "remote-preview", Path: dir, Type: "remote", Backend: "claude_code", BackendConfig: "{}",
		SSHHost: text("127.0.0.1"), SSHPort: sql.NullInt64{Int64: int64(serveTestSFTP(t, "dev", "test-password")), Valid: true},
		SSHUser: text("dev"), SSHAuthType: text("password"), SSHCredentialEncrypted: text(credential), SSHCredentialIV: text(iv),
	}
	if err := platform.DB.CreateProject(t.Context(), project); err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	router.Get("/api/projects/{id}/files/preview/*", platform.FileHandler.PreviewProjectFile)
	router.Get("/api/projects/{id}/files/raw/*", platform.FileHandler.DownloadProjectFile)
	root := "/api/projects/" + strconv.FormatInt(project.ID, 10) + "/files/"
	for _, test := range []struct {
		path, contentType, body string
		status                  int
	}{
		{"preview/page.html", "text/html", `<img src="` + root + `preview/pic.svg">`, http.StatusOK},
		{"preview/with%20%C3%A7.html", "text/html", "x", http.StatusOK},
		{"raw/pic.svg", "image/svg+xml", "<svg/>", http.StatusOK},
		{"preview/doc.pdf", "application/pdf", "%PDF", http.StatusOK},
		{"preview/no-ext", "application/octet-stream", "<script>1</script>", http.StatusOK},
		{"preview/missing.html", "application/json", "", http.StatusNotFound},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, root+test.path, nil))
		if response.Code != test.status || (test.body != "" && response.Body.String() != test.body) {
			t.Errorf("%s = %d %q", test.path, response.Code, response.Body.String())
		}
		if got := response.Header().Get("Content-Type"); got != test.contentType {
			t.Errorf("%s content type = %q", test.path, got)
		}
		if got := response.Header().Get("Content-Security-Policy"); got != previewContentSecurityPolicy {
			t.Errorf("%s policy = %q", test.path, got)
		}
	}
}
