package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"openpoet/internal/access"
	"openpoet/internal/database"
)

func approvedPilot(t *testing.T) (*pilot, access.Use) {
	t.Helper()
	ctx := t.Context()
	p, err := newPilot(ctx)
	check(t, err)
	t.Cleanup(p.Close)
	d, err := p.Request(ctx, p.Session, p.RequestData)
	check(t, err)
	check(t, p.Decide(ctx, "owner", d.ID, true))
	return p, access.Use{Scope: p.RequestData.Scope, GrantID: d.ID, RequestID: "once"}
}

func TestPilotAuditAndRecovery(t *testing.T) {
	ctx := t.Context()
	p, u := approvedPilot(t)
	out, err := p.Use(ctx, p.Session, u)
	check(t, err)
	events, err := p.History(ctx, "owner", 0)
	check(t, err)
	var completed int
	for _, e := range events {
		if e.Kind == "completed" && e.Actor == p.Session.Agent && e.Client == p.Session.Client && e.Session == p.Session.Session &&
			e.UseID == out.ID && e.GrantID == u.GrantID && e.Operation == u.Operation && e.Purpose == u.Purpose &&
			e.Target == "linux" && e.Project == u.Project && e.Service == u.Service && e.At > 0 {
			completed++
		}
	}
	if completed != 1 || out.Result != "1.0.3" {
		t.Fatal("incomplete owner history")
	}
	data, err := json.Marshal([]any{out, events})
	check(t, err)
	current, err := snapshot(p.db)
	check(t, err)
	material := p.target.manager.material
	encoded := base64.StdEncoding.EncodeToString(material)
	for _, b := range [][]byte{data, current.image, p.saved.image, p.record.latest} {
		if bytes.Contains(b, material) || bytes.Contains(b, []byte(encoded)) || bytes.Contains(b, bytes.Split(material, []byte("\n"))[1]) {
			t.Fatal("private material persisted or returned")
		}
	}
	// The backup predates dispatch. Prove the replay barrier independently
	// of disabled bindings and grant revocation, using a new valid session.
	for _, revoked := range []bool{false, true} {
		if revoked {
			_, err = p.Cut(ctx, "owner", access.Cut{Scope: "grant", Target: u.GrantID, Reason: "requested"})
			check(t, err)
		}
		check(t, p.saved.restore(ctx, &p.record, func(_ *database.DB, b *access.Broker) error {
			if b.Check(ctx, p.Session, u.GrantID, u.Scope) != access.ErrDenied {
				t.Fatal("old session survived restore")
			}
			fresh := p.Session
			fresh.Session = "fresh"
			check(t, b.Enroll(ctx, access.Enrollment{
				Principals: []access.Principal{{ID: "fresh", Kind: "session", Issuer: "example.com", Subject: "fresh"}},
				Bindings:   []access.Binding{{Identity: fresh, Project: u.Project}},
			}))
			check(t, b.BindDevice(ctx, "owner", fresh.Session, "sample-device"))
			if revoked {
				if b.Check(ctx, fresh, u.GrantID, u.Scope) != access.ErrDenied {
					t.Fatal("grant revived by restore")
				}
				return nil
			}
			check(t, b.Check(ctx, fresh, u.GrantID, u.Scope))
			if _, err := b.Use(ctx, fresh, u); err != access.ErrConflict {
				t.Fatal("lost replay barrier on restore")
			}
			return nil
		}))
	}
	if p.target.manager.reads.Load() != 1 || p.target.commands.Load() != 1 {
		t.Fatal("rehearsal repeated a side effect")
	}
}

func TestPilotCutInFlight(t *testing.T) {
	ctx := t.Context()
	p, u := approvedPilot(t)
	start, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	p.target.reply = func(ssh.Channel) { close(start); <-release }
	done := make(chan bool, 1)
	go func() {
		r, err := p.Use(ctx, p.Session, u)
		done <- err == access.ErrDenied && r.State == "stopped" && r.Result == ""
	}()
	select {
	case <-start:
	case <-time.After(5 * time.Second):
		t.Fatal("probe never started")
	}
	m, err := p.record.Current(ctx)
	check(t, err)
	if len(m.Intents) != 1 {
		t.Error("intent not recorded before dispatch")
	}
	_, err = p.Cut(ctx, "owner", access.Cut{Scope: "grant", Target: u.GrantID, Reason: "requested"})
	check(t, err)
	select {
	case stopped := <-done:
		if !stopped {
			t.Fatal("cancelled operation returned a result")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("revoke did not stop the probe")
	}
	m, err = p.record.Current(ctx)
	check(t, err)
	if m.Grants[u.GrantID].RevokedAt == 0 || len(m.Intents) != 1 {
		t.Fatal("incomplete recovery state")
	}
}

func TestPilotOffline(t *testing.T) {
	ctx := t.Context()
	p, u := approvedPilot(t)
	p.record.offline = true
	if _, err := p.Use(ctx, p.Session, u); err != access.ErrUnavailable || p.target.manager.reads.Load() != 0 || p.target.commands.Load() != 0 {
		t.Fatal("dispatch without controller")
	}
	if _, err := p.Cut(ctx, "owner", access.Cut{Scope: "grant", Target: u.GrantID, Reason: "requested"}); err != access.ErrUnavailable ||
		p.Check(ctx, p.Session, u.GrantID, u.Scope) != access.ErrDenied {
		t.Fatal("unconfirmed cut must deny locally")
	}
	p.record.offline = false
	if _, err := p.rehearse(ctx); err == nil {
		t.Fatal("unacknowledged cut allowed recovery")
	}
}
