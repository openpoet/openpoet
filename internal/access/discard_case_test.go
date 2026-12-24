package access

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDiscardEscalation(t *testing.T) {
	for _, missing := range []bool{false, true} {
		f := setup(t)
		ctx := t.Context()
		g := f.isolated(t)
		f.receiver = &ignoringReceiver{ack: missing}
		r, e := f.Use(ctx, f.id, Use{g.Scope, g.ID, "attempt"})
		check(t, e)
		if missing {
			_, e = f.db.Exec("UPDATE access_recycles SET destination=''")
			check(t, e)
		}
		n, e := f.Revoke(ctx, "owner", g.ID)
		check(t, e)
		if n != 1 {
			t.Fatal("missing pending")
		}
		closeCase := func(owner string) int {
			h := NewHandler(f.Broker, func(*http.Request) (Caller, bool) { return Caller{Owner: owner}, true })
			w := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/v1/discards/"+r.ID+"/close", strings.NewReader(`{"Reason":"retired"}`))
			req.Header.Set("Content-Type", "application/json")
			h.ServeHTTP(w, req)
			return w.Code
		}
		f.clock = f.clock.Add(2 * time.Hour)
		n, e = f.recycle(ctx, g.ID)
		if n != 1 || e == nil {
			t.Fatal("no overdue warning")
		}
		if closeCase("outsider") != 403 || closeCase("owner") != 200 {
			t.Fatal("manual close unavailable or wrong owner")
		}
		n, e = f.Revoke(ctx, "owner", g.ID)
		check(t, e)
		if n != 0 {
			t.Fatal("pending after manual close")
		}
		events, e := f.History(ctx, "owner", 0)
		check(t, e)
		kinds := map[string]int{}
		for _, ev := range events {
			kinds[ev.Kind]++
		}
		if kinds["discard_overdue"] != 1 || kinds["closed_unconfirmed"] != 1 || kinds["discarded"] != 0 {
			t.Fatal("misleading audit")
		}
		_, e = f.db.Exec("DELETE FROM projects WHERE id=?", g.Project)
		check(t, e)
	}
}
