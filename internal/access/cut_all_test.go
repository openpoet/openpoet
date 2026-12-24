package access

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type selectiveReceiver struct {
	ignoringReceiver
	fail string
	seen map[string]int
}

func (r *selectiveReceiver) Recycle(_ context.Context, _ Destination, id string) error {
	r.seen[id]++
	if id == r.fail {
		return ErrUnavailable
	}
	return nil
}
func TestCutAllReceivers(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	g := f.isolated(t)
	rc := &selectiveReceiver{seen: map[string]int{}}
	f.receiver = rc
	var ids []string
	for j, p := range []string{g.Purpose, "two", "three", "four"} {
		h := g
		if j > 0 {
			h.ID, h.Purpose = "z"+p, p
			check(t, f.Grant(ctx, "owner", h))
		}
		r, e := f.Use(ctx, f.id, Use{h.Scope, h.ID, "u" + p})
		check(t, e)
		ids = append(ids, r.ID)
	}
	rc.fail = ids[0]
	_, e := f.Revoke(ctx, "owner", g.ID)
	check(t, e)
	f.clock = f.clock.Add(2 * time.Hour)
	clear(rc.seen)
	n, e := f.Cut(ctx, "owner", Cut{"consumer", "worker", "security_incident"})
	t.Logf("MEASURE receivers=%d pending=%d warning=%t", len(rc.seen), n, e != nil)
	if n != 1 || !errors.Is(e, ErrUnavailable) {
		t.Error("lost pending count or warning")
	}
	for _, id := range ids {
		if rc.seen[id] != 1 {
			t.Error("receiver skipped or duplicated")
		}
	}
	h := NewHandler(f.Broker, func(*http.Request) (Caller, bool) { return Caller{Owner: "owner"}, true })
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/v1/revocations", strings.NewReader(`{"Scope":"consumer","Target":"worker","Reason":"security_incident"}`))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(w, req)
	var report struct{ Pending int }
	if w.Code != 503 || json.Unmarshal(w.Body.Bytes(), &report) != nil || report.Pending != 1 {
		t.Error("missing pending count on warning")
	}
}
