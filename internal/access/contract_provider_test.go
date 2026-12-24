package access

import (
	"context"
	"sync"
)

// A second, single-resource in-memory contract fixture. It has no SQL,
// vault, broker or dependency on the application runtime.
type sampleProvider struct {
	mu       sync.Mutex
	approval Decision
	receipt  Receipt
	scope    Scope
}

func (p *sampleProvider) Inventory(context.Context, string) ([]Destination, error) {
	return []Destination{{Service: "tool"}}, nil
}
func (p *sampleProvider) Targets(context.Context, Identity) ([]Capability, error) {
	return []Capability{{p.scope.Project, "tool", "test", p.scope.Operation}}, nil
}
func (p *sampleProvider) Request(_ context.Context, i Identity, r Request) (Decision, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i.Agent != "worker" || r.Scope != p.scope {
		return Decision{}, ErrDenied
	}
	if p.approval.ID == "" {
		p.approval = Decision{"intent", "pending"}
	}
	return p.approval, nil
}
func (p *sampleProvider) Incident(_ context.Context, _ string, category string) error {
	if category != "login_required" {
		return ErrDenied
	}
	return nil
}
func (p *sampleProvider) Use(_ context.Context, i Identity, u Use) (Receipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i.Agent != "worker" || u.Scope != p.scope || u.GrantID != p.approval.ID || p.approval.State != "approved" {
		return Receipt{}, ErrDenied
	}
	p.receipt = Receipt{"receipt", "completed", "0.0.1"}
	return p.receipt, nil
}
func (p *sampleProvider) Receipt(_ context.Context, i Identity, id string) (Receipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id != p.receipt.ID || i.Agent != "worker" || p.approval.State != "approved" {
		return Receipt{}, ErrDenied
	}
	return p.receipt, nil
}
func (p *sampleProvider) List(context.Context, string, Identity) ([]AccessRow, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return []AccessRow{{ID: p.approval.ID, State: p.approval.State}}, nil
}
func (p *sampleProvider) Challenges(context.Context, string) ([]Challenge, error) {
	return []Challenge{}, nil
}
func (p *sampleProvider) History(context.Context, string, int64) ([]Event, error) {
	return []Event{{Seq: 1, Kind: "requested"}}, nil
}
func (p *sampleProvider) Decide(_ context.Context, owner, id string, ok bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if owner != "owner" || id != p.approval.ID {
		return ErrDenied
	}
	if ok {
		p.approval.State = "approved"
	} else {
		p.approval.State = "declined"
	}
	return nil
}
func (p *sampleProvider) Cut(_ context.Context, owner string, c Cut) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if owner != "owner" || c.Target != p.approval.ID || c.Scope != "grant" {
		return 0, ErrDenied
	}
	p.approval.State = "revoked"
	return 0, nil
}
