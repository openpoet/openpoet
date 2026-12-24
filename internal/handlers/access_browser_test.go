package handlers

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"

	"openpoet/internal/access"
	"openpoet/web"
)

func TestAccessLabBrowser(t *testing.T) {
	lab, e := access.NewLab(t.Context())
	if e != nil {
		t.Fatal(e)
	}
	defer lab.Close()
	mux := http.NewServeMux()
	mux.Handle("/api/access/", http.StripPrefix("/api/access", AccessLab(lab)))
	mux.Handle("/static/", http.FileServer(http.FS(web.FS)))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<!doctype html><title>Test</title>"))
	})
	secret := rand.Text()
	h := HostOriginGuard(nil)(EnsureUICookieMiddleware(secret)(ResolveActorMiddleware(nil, nil, secret)(mux)))
	server := httptest.NewServer(h)
	defer server.Close()
	for _, tc := range []struct {
		peer, cookie string
		status       int
	}{{"127.0.0.1:1234", "", 403}, {"127.0.0.1:1234", "invalid", 403}, {"192.0.2.1:1234", secret, 403}, {"127.0.0.1:1234", secret, 200}} {
		r := httptest.NewRequest("GET", server.URL+"/api/access/v1/grants", nil)
		r.RemoteAddr = tc.peer
		if tc.cookie != "" {
			r.AddCookie(&http.Cookie{Name: uiCookieName, Value: tc.cookie})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("unexpected access status %d", w.Code)
		}
	}
	if os.Getenv("OPENPOET_TEST_ACCESS_BROWSER") != "1" {
		return
	}
	cmd := exec.CommandContext(t.Context(), "node", "../../tests/access-smoke.js", server.URL)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH"), "NODE_PATH=" + os.Getenv("NODE_PATH"), "PLAYWRIGHT_BROWSERS_PATH=" + os.Getenv("PLAYWRIGHT_BROWSERS_PATH")}
	if cmd.Run() != nil {
		t.Fatal("browser failed against disposable server")
	}
}
