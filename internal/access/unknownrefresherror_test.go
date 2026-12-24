package access

import (
	"context"
	"errors"
	"testing"
)

func TestAccessReviewUnknownRefreshError(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u := f.expire(t, "google-workload")
	n := 0
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) {
		n++
		if n == 1 {
			return RefreshResult{}, errors.New("connection reset")
		}
		return f.fresh(s), nil
	})
	_, e := f.Use(ctx, f.id, u)
	f.clock = f.clock.AddDate(0, 1, 0)
	_, e2 := f.Use(ctx, f.id, u)
	expect(t, e, ErrUnavailable)
	check(t, e2)
	if n != 2 {
		t.Fatal("retry count")
	}
}
