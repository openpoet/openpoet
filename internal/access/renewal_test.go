package access

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type refreshFunc func(context.Context, RefreshSpec) (RefreshResult, error)

func (refreshFunc) InvalidatesPrevious() bool { return false }
func (f refreshFunc) Refresh(ctx context.Context, s RefreshSpec) (RefreshResult, error) {
	return f(ctx, s)
}

func (f *fixture) expire(t *testing.T, provider string) Use {
	t.Helper()
	u := f.pilot(t)
	_, err := f.db.Exec("UPDATE access_credentials SET provider=? WHERE id='credential'", provider)
	check(t, err)
	_, err = f.db.Exec("UPDATE access_versions SET expires_at=?", f.clock.Unix())
	check(t, err)
	f.executor = probeFunc(func(_ context.Context, _ Destination, v []byte) (string, error) {
		if len(v) != 1 || v[0] != 7 {
			return "", ErrUnavailable
		}
		return "1.0.0", nil
	})
	return u
}
func (f *fixture) fresh(s RefreshSpec) RefreshResult {
	return RefreshResult{s.Identity, s.Permission, "private", f.clock.Add(time.Hour).Unix(), []byte{7}}
}
func TestConcurrentRenewal(t *testing.T) {
	f := setup(t)
	u := f.expire(t, "google-workload")
	ctx := t.Context()
	var calls atomic.Int32
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) {
		calls.Add(1)
		if s.Permission != "workload:tool" || s.Identity != "dev" {
			t.Error("wrong identity")
		}
		time.Sleep(75 * time.Millisecond)
		return f.fresh(s), nil
	})
	var wg sync.WaitGroup
	for n := range 10 {
		wg.Go(func() {
			req := u
			req.RequestID = fmt.Sprintf("use-%d", n)
			r, e := f.Use(ctx, f.id, req)
			if e != nil || r.State != "completed" {
				t.Error("renewal failed", e)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal("duplicate refresh")
	}
}
func TestRenewalPrivateChallenge(t *testing.T) {
	for _, reason := range []string{"interaction", "invalid_grant", "identity", "scope", "url", "argv", "console"} {
		t.Run(reason, func(t *testing.T) {
			f := setup(t)
			ctx := t.Context()
			provider := "playwright-extension"
			if reason == "console" {
				provider = "google-console"
			}
			u := f.expire(t, provider)
			calls := 0
			f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) {
				calls++
				r := f.fresh(s)
				switch reason {
				case "interaction":
					return r, ErrInteraction
				case "invalid_grant":
					return r, ErrInvalidGrant
				case "identity":
					r.Identity = "other"
				case "scope":
					r.Permission = "all"
				case "url", "argv":
					r.Channel = reason
				}
				return r, nil
			})
			for range 3 {
				_, err := f.Use(ctx, f.id, u)
				expect(t, err, ErrRenew)
			}
			if (reason == "console" && calls != 0) || (reason != "console" && calls != 1) {
				t.Fatal("unexpected interaction")
			}
			rows, err := f.Challenges(ctx, "owner")
			check(t, err)
			if len(rows) != 1 {
				t.Fatal("not deduplicated")
			}
			rows, err = f.Challenges(ctx, "worker")
			check(t, err)
			if len(rows) != 0 {
				t.Fatal("challenge visible to worker")
			}
			check(t, f.Capture(ctx, "owner", "credential", strings.NewReader(string([]byte{7}))))
			rows, err = f.Challenges(ctx, "owner")
			check(t, err)
			if len(rows) != 0 {
				t.Fatal("stale challenge")
			}
			_, err = f.Use(ctx, f.id, u)
			check(t, err)
		})
	}
}
func TestRenewalRetry(t *testing.T) {
	f := setup(t)
	u := f.expire(t, "github-app")
	n := 0
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) {
		n++
		if s.Permission != "contents:read:tool" {
			t.Error("repository scope widened")
		}
		if n == 1 {
			return RefreshResult{}, ErrTransient
		}
		return f.fresh(s), nil
	})
	for range 2 {
		_, e := f.Use(t.Context(), f.id, u)
		expect(t, e, ErrUnavailable)
	}
	if n != 1 {
		t.Fatal("backoff ignored")
	}
	f.clock = f.clock.Add(3 * time.Second)
	_, e := f.Use(t.Context(), f.id, u)
	check(t, e)
	if n != 2 {
		t.Fatal("no retry")
	}
}
func TestRenewalLateResult(t *testing.T) {
	for _, action := range []string{"revoke", "offline", "disconnect", "rotate"} {
		t.Run(action, func(t *testing.T) {
			f := setup(t)
			ctx := t.Context()
			u := f.expire(t, "google-workload")
			op, cancel := context.WithCancel(ctx)
			defer cancel()
			f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) {
				switch action {
				case "revoke":
					_, e := f.Revoke(ctx, "owner", u.GrantID)
					check(t, e)
				case "offline":
					_, e := f.db.Exec("UPDATE access_bindings SET enabled=0")
					check(t, e)
				case "disconnect":
					cancel()
				case "rotate":
					check(t, f.Capture(ctx, "owner", "credential", strings.NewReader(invented)))
				}
				return f.fresh(s), nil
			})
			_, e := f.Use(op, f.id, u)
			expect(t, e, ErrDenied)
			var active int
			check(t, f.db.Get(&active, "SELECT count(*) FROM access_renewals WHERE state='renewed'"))
			if active != 0 {
				t.Fatal("late result accepted")
			}
			for _, data := range f.mem.data {
				if len(data) == 1 && data[0] == 7 {
					t.Fatal("late material retained")
				}
			}
		})
	}
}
