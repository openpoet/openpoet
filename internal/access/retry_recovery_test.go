package access

import (
	"context"
	"testing"
	"time"
)

func TestRenewalResumes(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		f := setup(t)
		u := f.expire(t, "google-workload")
		for range 6 {
			op, cancel := context.WithCancel(t.Context())
			f.refresh = refreshFunc(func(context.Context, RefreshSpec) (RefreshResult, error) {
				if disconnect {
					cancel()
				}
				return RefreshResult{}, ErrTransient
			})
			_, _ = f.Use(op, f.id, u)
			cancel()
			f.clock = f.clock.Add(time.Hour)
		}
		var attempts int
		check(t, f.db.Get(&attempts, "SELECT tries FROM access_renewals"))
		if disconnect && attempts != 0 {
			t.Fatal("counted disconnects")
		}
		if !disconnect && attempts != 6 {
			t.Fatal("abandoned transient failures")
		}
		f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) { return f.fresh(s), nil })
		_, e := f.Use(t.Context(), f.id, u)
		check(t, e)
		rows, e := f.Challenges(t.Context(), "owner")
		check(t, e)
		if len(rows) != 0 {
			t.Fatal("spurious challenge")
		}
	}
}
