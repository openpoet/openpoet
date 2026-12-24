package access

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestScopedRevocation(t *testing.T) {
	for _, scope := range []string{"device", "credential", "consumer"} {
		t.Run(scope, func(t *testing.T) {
			f := setup(t)
			ctx := t.Context()
			u := f.pilot(t)
			target := map[string]string{"device": "laptop", "credential": "credential", "consumer": "worker"}[scope]
			if scope == "device" {
				check(t, f.Enroll(ctx, Enrollment{Principals: []Principal{{"laptop", "device", "example.com", "test-device"}}}))
				e := f.BindDevice(ctx, "owner", "first", "laptop")
				check(t, e)
			}
			caller := Caller{Operator: "operator"}
			h := NewHandler(f.Broker, func(*http.Request) (Caller, bool) { return caller, true })
			call := func(reason string) int {
				r := httptest.NewRequest("POST", "/v1/revocations", strings.NewReader(`{"Scope":"`+scope+`","Target":"`+target+`","Reason":"`+reason+`"}`))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w.Code
			}
			if call("security_incident") != 403 {
				t.Fatal("wrong role handling")
			}
			caller = Caller{Owner: "owner"}
			if call("") != 403 || call("security_incident") != 200 {
				t.Fatal("owner cut failed")
			}
			expect(t, f.Check(ctx, f.id, u.GrantID, u.Scope), ErrDenied)
			other := f.id
			other.Session = "second"
			e := f.Check(ctx, other, u.GrantID, u.Scope)
			if scope == "device" {
				check(t, e)
			} else {
				expect(t, e, ErrDenied)
			}
			var n int
			check(t, f.db.Get(&n, "SELECT count(*) FROM access_cuts WHERE reason='security_incident' AND scope=?", scope))
			if n != 1 {
				t.Fatal("reason missing")
			}
		})
	}
}
