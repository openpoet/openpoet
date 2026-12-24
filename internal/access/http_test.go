package access

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPContract(t *testing.T) {
	f := setup(t)
	var caller Caller
	handler := NewHandler(f.Broker, func(*http.Request) (Caller, bool) { return caller, true })
	call := func(method, path, body string, status int) string {
		t.Helper()
		r := httptest.NewRequest(method, "/v1/"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status || strings.Contains(w.Body.String(), "private-marker") {
			t.Fatalf("unsafe or unexpected %s response %d", path, w.Code)
		}
		return w.Body.String()
	}
	call("GET", "grants", "", 401)
	caller = Caller{Reporter: "outsider"}
	call("POST", "incidents", `{"Category":"login_required"}`, 200)
	call("GET", "grants", "", 403)
	caller = Caller{Identity: f.id}
	call("GET", "challenges", "", 403)
	call("GET", "inventory", "", 403)
	call("POST", "access-requests", `{"Agent":"private-marker"}`, 403)
	req, err := json.Marshal(Request{f.g.Scope, f.g.Credential, "mediated"})
	check(t, err)
	var d Decision
	check(t, json.Unmarshal([]byte(call("POST", "access-requests", string(req), 202)), &d))
	path := "requests/" + d.ID + "/decision"
	call("POST", path, `{"Approve":true}`, 403)
	caller = Caller{Owner: "owner"}
	call("POST", path, `{"Approve":true}`, 200)
	call("GET", "events", "", 200)
	call("GET", "challenges", "", 200)
	inv := call("GET", "inventory", "", 200)
	if !strings.Contains(inv, "tool") || strings.Contains(inv, "test-pin") {
		t.Fatal("unsafe inventory")
	}
	call("POST", "grants/"+d.ID+"/revoke", "{}", 200)
}
