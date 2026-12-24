package access

import (
	"context"
	"testing"
	"time"
)

func TestAccessReviewDiscardNoBackoff(t *testing.T) {
	f := setup(t)
	u := f.expire(t, "google-workload")
	n := 0
	for range 5 {
		op, cancel := context.WithCancel(t.Context())
		f.refresh = refreshFunc(func(context.Context, RefreshSpec) (RefreshResult, error) {
			n++
			cancel()
			return RefreshResult{}, ErrTransient
		})
		f.Use(op, f.id, u)
	}
	if n != 1 {
		t.Fatal("discard bypasses backoff")
	}
}

func TestRenewalWaiterWriterClaims(t *testing.T) {
	f := setup(t)
	u := f.expire(t, "google-workload")
	_, e := f.db.Exec("INSERT INTO access_renewals(credential,version,attempt,state,next_at,tries,service,operation) VALUES('credential',1,'busy','running',?,1,'tool','codex.version')", f.clock.Unix()+30)
	check(t, e)
	calls := 0
	f.now = func() time.Time { calls++; return f.clock }
	ctx, cancel := context.WithTimeout(t.Context(), 350*time.Millisecond)
	defer cancel()
	_ = f.renew(ctx, f.id, u)
	t.Logf("clock checks in claim transactions during 350ms wait: %d", calls)
	if calls > 2 || calls == 0 {
		t.Fatal("waiter repeatedly enters writer")
	}
}

type rotatingProvider struct {
	calls  int
	cancel context.CancelFunc
}

func (*rotatingProvider) InvalidatesPrevious() bool { return false }
func (r *rotatingProvider) SingleUse() bool         { return true }
func (r *rotatingProvider) Refresh(_ context.Context, s RefreshSpec) (RefreshResult, error) {
	r.calls++
	if r.calls == 1 {
		r.cancel()
		return RefreshResult{Identity: s.Identity, Permission: s.Permission, Channel: "private", ExpiresAt: 2000000000, Material: []byte{9}}, nil
	}
	return RefreshResult{}, ErrInvalidGrant
}
func TestDiscardedRotatingCredential(t *testing.T) {
	f := setup(t)
	u := f.expire(t, "google-workload")
	op, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &rotatingProvider{cancel: cancel}
	f.refresh = r
	_, _ = f.Use(op, f.id, u)
	f.clock = f.clock.Add(time.Hour)
	_, e := f.Use(t.Context(), f.id, u)
	expect(t, e, ErrRenew)
	t.Logf("provider calls with single-use input: %d", r.calls)
	if r.calls != 1 {
		t.Fatal("spent refresh credential replayed")
	}
	rows, e := f.Challenges(t.Context(), "owner")
	check(t, e)
	if len(rows) != 1 {
		t.Fatal("missing recovery challenge")
	}
}

type unavailableRotationVault struct{ *MemoryVault }

func (unavailableRotationVault) Put(string, []byte) error { return ErrUnavailable }

func TestSingleUseVaultFailure(t *testing.T) {
	f := setup(t)
	u := f.expire(t, "google-workload")
	r := &rotatingProvider{cancel: func() {}}
	f.refresh = r
	f.vault = unavailableRotationVault{f.mem}
	_, first := f.Use(t.Context(), f.id, u)
	f.clock = f.clock.Add(time.Hour)
	_, second := f.Use(t.Context(), f.id, u)
	if r.calls != 1 {
		t.Fatalf("provider called %d times after losing the replacement", r.calls)
	}
	expect(t, first, ErrRenew)
	expect(t, second, ErrRenew)
	rows, err := f.Challenges(t.Context(), "owner")
	check(t, err)
	if len(rows) != 1 || rows[0].Reason != "rotation_uncertain" {
		t.Fatal("missing private recovery after failed vault write")
	}
}
