package handlers

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"openpoet/internal/access"
	"openpoet/internal/application"
)

func TestAccessLabLifecycle(t *testing.T) {
	lab, err := access.NewLab(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer lab.Close()
	h := AccessLab(lab)
	info := resolvedActorInfo{}
	call := func(path, body string, status int) string {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:12345"
		r.Header.Set("Content-Type", "application/json")
		if path == "/delivery" {
			r.Header.Set("Idempotency-Key", "delivery")
		} else {
			r.Header.Set("Idempotency-Key", "test")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r.WithContext(withResolvedActor(r.Context(), info)))
		if w.Code != status {
			t.Fatalf("status %d", w.Code)
		}
		return w.Body.String()
	}
	call("/", "", 403)
	info = resolvedActorInfo{actor: application.Actor{Type: "user", ID: platformUIActorID}, approved: true}
	call("/", "", 200)
	var d access.Decision
	if json.Unmarshal([]byte(call("/simulate", "{}", 200)), &d) != nil || d.State != "pending" {
		t.Fatal("request missing")
	}
	call("/v1/requests/"+d.ID+"/decision", `{"Approve":true}`, 200)
	if !strings.Contains(call("/simulate", "{}", 200), "0.0.1") {
		t.Fatal("no version returned")
	}
	call("/v1/grants/"+d.ID+"/revoke", "{}", 200)
	if !strings.Contains(call("/v1/events", "", 200), "revoked") {
		t.Fatal("missing event")
	}
	if json.Unmarshal([]byte(call("/delivery", "{}", 200)), &d) != nil || d.State != "pending" {
		t.Fatal("missing delivery request")
	}
	call("/v1/requests/"+d.ID+"/decision", `{"Approve":true}`, 200)
	if !strings.Contains(call("/delivery", "{}", 200), "completed") {
		t.Fatal("delivery failed")
	}
}
