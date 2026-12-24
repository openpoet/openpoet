package access

import (
	"context"
	"strings"
	"testing"
)

func TestRestoreSeparatesScopedVersionFromCredential(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	u, v := f.sharedGrants(t)
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) { return f.fresh(s), nil })
	_, e := f.Use(ctx, f.id, u)
	check(t, e)
	_, e = f.Use(ctx, secondAgent, v)
	check(t, e)
	m, e := f.Manifest(ctx)
	check(t, e)
	changed := 0
	for key := range m.ActiveHandles {
		if strings.HasPrefix(key, f.g.Credential+"/") {
			m.ActiveHandles[key] = "different"
			changed++
		}
	}
	if changed != 1 {
		t.Fatal("expected one older scoped version")
	}
	_, e = Restore(ctx, f.db, f.mem, f.now, Connectors{}, controlPlane{m})
	check(t, e)
	var enabled bool
	check(t, f.db.Get(&enabled, "SELECT enabled FROM access_credentials WHERE id=?", f.g.Credential))
	if enabled {
		t.Fatal("scoped mismatch did not disable parent credential")
	}
}
