package access

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var secondAgent = Identity{"other", "bridge", "sess2"}

func (f *fixture) sharedGrants(t *testing.T) (Use, Use) {
	ctx := t.Context()
	u := f.expire(t, "google-workload")
	check(t, f.Enroll(ctx, Enrollment{Principals: []Principal{{"other", "agent", "example.com", "other"}, {"sess2", "session", "example.com", "s2"}, {"dev2", "device", "example.com", "d2"}}, Permissions: []Permission{{"other", "tool", "codex.version"}}, Bindings: []Binding{{secondAgent, f.g.Project}}}))
	check(t, f.BindDevice(ctx, "owner", "sess2", "dev2"))
	g := f.g
	g.ID, g.Consumer = "other-grant", "other"
	check(t, f.Grant(ctx, "owner", g))
	return u, Use{g.Scope, g.ID, "second"}
}
func TestSharedCredential(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		t.Run(fmt.Sprint(parallel), func(t *testing.T) {
			f := setup(t)
			u, v := f.sharedGrants(t)
			f.executor = exampleProbe{}
			var calls, failed atomic.Int32
			f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) {
				calls.Add(1)
				if parallel {
					time.Sleep(50 * time.Millisecond)
				}
				return f.fresh(s), nil
			})
			var wg sync.WaitGroup
			n := 20
			if parallel {
				n = 16
			}
			for i := range n {
				run := func() {
					x, id := u, f.id
					if i%2 != 0 {
						x, id = v, secondAgent
					}
					x.RequestID = fmt.Sprintf("req-%d", i)
					if _, e := f.Use(t.Context(), id, x); e != nil {
						failed.Add(1)
					}
				}
				if parallel {
					wg.Go(run)
				} else {
					run()
				}
			}
			wg.Wait()
			t.Logf("MEASURE uses=%d calls=%d failed=%d", n, calls.Load(), failed.Load())
			if calls.Load() != 2 || failed.Load() != 0 {
				t.Fatal("shared version interference")
			}
			check(t, f.Prune(t.Context()))
			if len(f.mem.data) != 2 {
				t.Fatal("scoped versions not retained")
			}
			m, e := f.Manifest(t.Context())
			check(t, e)
			if len(m.ActiveHandles) != 2 {
				t.Fatal("recovery would lose a scoped handle")
			}
			check(t, f.Capture(t.Context(), "owner", "credential", strings.NewReader("replacement")))
			m, e = f.Manifest(t.Context())
			check(t, e)
			if len(m.ActiveHandles) != 1 {
				t.Fatal("explicit rotation retained old handles")
			}
		})
	}
}
func TestSharedRunning(t *testing.T) {
	f := setup(t)
	u, v := f.sharedGrants(t)
	ctx := t.Context()
	f.refresh = refreshFunc(func(_ context.Context, s RefreshSpec) (RefreshResult, error) { return f.fresh(s), nil })
	started := make(chan struct{})
	f.executor = probeFunc(func(op context.Context, _ Destination, _ []byte) (string, error) {
		close(started)
		select {
		case <-op.Done():
			return "", op.Err()
		case <-time.After(19 * time.Second):
			return "1.0.0", nil
		}
	})
	start := time.Now()
	done := make(chan error, 1)
	go func() { _, e := f.Use(ctx, f.id, u); done <- e }()
	select {
	case <-started:
	case e := <-done:
		t.Fatal("first use refused", e)
	case <-time.After(30 * time.Second):
		t.Fatal("start timeout")
	}
	check(t, f.renew(ctx, secondAgent, v))
	e := <-done
	t.Logf("MEASURE long elapsed=%s success=%t", time.Since(start), e == nil)
	check(t, e)
}

type exclusiveIssuer struct {
	f          *fixture
	generation byte
}

func (p *exclusiveIssuer) InvalidatesPrevious() bool { return true }
func (p *exclusiveIssuer) Refresh(_ context.Context, s RefreshSpec) (RefreshResult, error) {
	p.generation++
	r := p.f.fresh(s)
	r.Material = []byte{p.generation}
	return r, nil
}

type recipientProbe struct {
	ignoringReceiver
	received byte
}

func (p *recipientProbe) Deliver(_ context.Context, _ Destination, _ string, r io.Reader) (DeliveryProof, error) {
	var b [1]byte
	_, e := io.ReadFull(r, b[:])
	p.received = b[0]
	return DeliveryProof{true, true}, e
}
func TestInvalidatingIssuer(t *testing.T) {
	f := setup(t)
	_, v := f.sharedGrants(t)
	ctx := t.Context()
	g := f.g
	g.ID, g.Operation, g.Delivery = "iso", "service.deliver", "isolated"
	check(t, f.Enroll(ctx, Enrollment{Permissions: []Permission{{"worker", "tool", g.Operation}, {"bridge", "tool", g.Operation}}}))
	check(t, f.BindDelivery(ctx, "owner", "tool", "credential", "v1", "mcp", "x"))
	check(t, f.Grant(ctx, "owner", g))
	issuer := &exclusiveIssuer{f: f}
	r := &recipientProbe{}
	f.refresh = issuer
	f.receiver = r
	f.executor = exampleProbe{}
	_, e := f.Use(ctx, f.id, Use{g.Scope, g.ID, "send"})
	check(t, e)
	_, e = f.Use(ctx, secondAgent, v)
	t.Logf("MEASURE delivered_still_valid=%t second_blocked=%t", r.received == issuer.generation, e == ErrConflict)
	if r.received != issuer.generation || e != ErrConflict {
		t.Fatal("provider invalidated delivered material")
	}
}
