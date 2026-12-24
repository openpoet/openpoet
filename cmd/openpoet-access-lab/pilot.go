package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"time"

	"openpoet/internal/access"
	"openpoet/internal/database"
)

// Restrict this process to one synthetic mediated operation. The UI demo's
// extra delivery capabilities and its precomputed response stay separate.
type pilot struct {
	*access.Lab
	db     *database.DB
	target *target
	record controlRecord
	saved  backup
}

func newPilot(ctx context.Context) (*pilot, error) {
	host, err := newTarget()
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "access-lab-")
	if err != nil {
		host.close()
		return nil, err
	}
	db, err := database.New(filepath.Join(dir, "lab.db"))
	if err != nil {
		host.close()
		os.RemoveAll(dir)
		return nil, err
	}
	p := &pilot{db: db, target: host, Lab: &access.Lab{}}
	p.Close = func() { db.Close(); host.close(); clear(p.saved.image); os.RemoveAll(dir) }
	if err := p.enroll(ctx); err != nil {
		p.Close()
		return nil, err
	}
	return p, nil
}

func (p *pilot) enroll(ctx context.Context) error {
	expiry := time.Now().Add(time.Hour)
	v, err := access.NewSecretManagerVault(&p.target.manager, "123456", "7", expiry)
	if err != nil {
		return err
	}
	p.Broker = access.NewWithConnectors(p.db, recordedVault{p, v}, nil, access.Connectors{Executor: p.target.executor()})
	project := database.Project{Name: "Sample", Path: "/home/dev", Type: "remote",
		SSHHost: sql.NullString{String: "192.0.2.1", Valid: true}, SSHPort: sql.NullInt64{Int64: 22, Valid: true}, SSHUser: sql.NullString{String: "dev", Valid: true}}
	if err := p.db.CreateProject(ctx, &project); err != nil {
		return err
	}
	p.Session = access.Identity{Agent: "worker", Client: "adapter", Session: "demo"}
	s := access.Scope{Project: project.ID, Service: "cli", Operation: "codex.version", Purpose: "compatibility"}
	p.RequestData = access.Request{Scope: s, Credential: "demo-key", Delivery: "mediated"}
	ends := expiry.Unix()
	e := access.Enrollment{
		Bindings:     []access.Binding{{Identity: p.Session, Project: project.ID}},
		Destinations: []access.Destination{{Host: "sample", Target: "linux", Address: project.SSHHost.String, Account: "sample-user", Login: "dev", Service: s.Service, Executor: "probe", Revision: "v1", OS: "linux", Environment: "dev", Owner: "owner", Pin: p.target.pin, Project: project.ID, Port: 22}},
		Permissions:  []access.Permission{{Principal: p.Session.Agent, Service: s.Service, Operation: s.Operation}, {Principal: p.Session.Client, Service: s.Service, Operation: s.Operation}},
		Credentials:  []access.Credential{{ID: p.RequestData.Credential, Owner: "owner", Account: "sample-user", Provider: "ssh", ExternalID: "dev", Handle: v.Handle(), ExpiresAt: &ends}},
	}
	for id, kind := range map[string]string{"sample-device": "device", "owner": "owner", p.Session.Agent: "agent", p.Session.Client: "client", p.Session.Session: "session"} {
		e.Principals = append(e.Principals, access.Principal{ID: id, Kind: kind, Issuer: "example.com", Subject: id})
	}
	if err := p.Enroll(ctx, e); err != nil {
		return err
	}
	if err := p.BindDevice(ctx, "owner", p.Session.Session, "sample-device"); err != nil {
		return err
	}
	return p.record.checkpoint(ctx, p.Broker, false, nil)
}

// The broker has committed its intent before invoking With. Require an
// independent copy before the first external effect, including a vault read.
type recordedVault struct {
	p *pilot
	v access.Vault
}

func (v recordedVault) With(ctx context.Context, ref string, use func([]byte) error) error {
	if err := v.p.record.checkpoint(ctx, v.p.Broker, false, nil); err != nil {
		return err
	}
	return v.v.With(ctx, ref, use)
}

func (p *pilot) Request(ctx context.Context, i access.Identity, q access.Request) (d access.Decision, err error) {
	err = p.record.checkpoint(ctx, p.Broker, false, func() error {
		var e error
		d, e = p.Broker.Request(ctx, i, q)
		return e
	})
	return
}

func (p *pilot) Decide(ctx context.Context, owner, id string, approve bool) error {
	return p.record.checkpoint(ctx, p.Broker, false, func() error {
		if err := p.Broker.Decide(ctx, owner, id, approve); err != nil {
			return err
		}
		if approve && p.saved.image == nil {
			var err error
			p.saved, err = snapshot(p.db)
			if err != nil {
				// The approval has committed. Prevent dispatch without the baseline.
				p.record.offline = true
				return access.ErrUnavailable
			}
		}
		return nil
	})
}

func (p *pilot) Use(ctx context.Context, i access.Identity, u access.Use) (access.Receipt, error) {
	if _, err := p.record.Current(ctx); err != nil {
		return access.Receipt{}, err
	}
	out, err := p.Broker.Use(ctx, i, u)
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if e := p.record.checkpoint(finish, p.Broker, false, nil); e != nil {
		return access.Receipt{}, e
	}
	return out, err
}

func (p *pilot) Cut(ctx context.Context, owner string, cut access.Cut) (n int, err error) {
	err = p.record.checkpoint(ctx, p.Broker, true, func() error {
		var e error
		n, e = p.Broker.Cut(ctx, owner, cut)
		return e
	})
	return
}

type report struct {
	Reads, Commands                                   int32
	Revoked, GrantCuts, DeviceCuts, Intents, Bindings int
}

// Run only after draining the listener. Never swap the offline copy into use.
func (p *pilot) rehearse(ctx context.Context) (report, error) {
	out := report{Reads: p.target.manager.reads.Load(), Commands: p.target.commands.Load()}
	expected, err := p.record.Current(ctx)
	if err != nil {
		return report{}, err
	}
	err = p.saved.restore(ctx, &p.record, func(db *database.DB, b *access.Broker) error {
		got, e := b.Manifest(ctx)
		if e != nil || !advances(expected, got) {
			return access.ErrUnavailable
		}
		if db.Get(&out.Bindings, "SELECT count(*) FROM access_bindings WHERE enabled=1") != nil || out.Bindings != 0 {
			return access.ErrDenied
		}
		for _, g := range got.Grants {
			if g.RevokedAt != 0 {
				out.Revoked++
			}
		}
		for _, c := range got.Cuts {
			switch c.Scope {
			case "grant":
				out.GrantCuts++
			case "device":
				out.DeviceCuts++
			default:
				return access.ErrDenied
			}
		}
		out.Intents = len(got.Intents)
		return nil
	})
	return out, err
}
