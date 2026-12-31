package handlers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/database"
)

func TestInlineProjectFilesCarryTheSandboxPolicy(t *testing.T) {
	_, platform := platformCompositionFixture(t)
	projectDir := t.TempDir()
	for _, name := range []string{"page.html", "pic.svg", "doc.pdf", "p.png", "data.xml", "style.css"} {
		if err := os.WriteFile(filepath.Join(projectDir, name), []byte("content of "+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	project := createSpecializedUIProject(t, platform.DB, projectDir)
	session := &database.Session{
		ID: "preview-session", ProjectID: project.ID, Status: "running", Name: "preview",
		StartTime: time.Now(), Backend: "claude_code",
	}
	if err := platform.DB.CreateSession(context.Background(), session); err != nil {
		t.Fatal(err)
	}

	handler := platform.FileHandler
	router := chi.NewRouter()
	router.Get("/api/projects/{id}/files/preview/*", handler.PreviewProjectFile)
	router.Get("/api/projects/{id}/files/raw/*", handler.DownloadProjectFile)
	router.Get("/api/sessions/{id}/files/preview/*", handler.PreviewFile)
	router.Get("/api/sessions/{id}/files/*", handler.DownloadFile)
	router.Get("/*", func(w http.ResponseWriter, r *http.Request) {
		if !handler.ServePreviewReferrerAsset(w, r) {
			http.NotFound(w, r)
		}
	})
	get := func(path, referer string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, path, nil)
		if referer != "" {
			request.Header.Set("Referer", "http://"+request.Host+referer)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}

	projectRoot := fmt.Sprintf("/api/projects/%d/files/", project.ID)
	sessionRoot := "/api/sessions/" + session.ID + "/files/"
	for _, name := range []string{"page.html", "pic.svg", "doc.pdf", "p.png", "data.xml", "style.css"} {
		for route, response := range map[string]*httptest.ResponseRecorder{
			"project":  get(projectRoot+"preview/"+name, ""),
			"raw":      get(projectRoot+"raw/"+name, ""),
			"session":  get(sessionRoot+"preview/"+name, ""),
			"referrer": get("/"+name, projectRoot+"preview/page.html"),
		} {
			if response.Code != http.StatusOK || response.Body.String() != "content of "+name {
				t.Fatalf("%s %s = %d %q", route, name, response.Code, response.Body.String())
			}
			if policy := response.Header().Get("Content-Security-Policy"); policy != "sandbox allow-scripts" {
				t.Fatalf("%s %s policy = %q", route, name, policy)
			}
			if disposition := response.Header().Get("Content-Disposition"); disposition != "" {
				t.Fatalf("%s %s is not inline: %q", route, name, disposition)
			}
		}
	}

	download := get(sessionRoot+"page.html", "")
	if download.Code != http.StatusOK || download.Header().Get("Content-Disposition") == "" {
		t.Fatalf("download = %d %v", download.Code, download.Header())
	}
}
