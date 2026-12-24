package access

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"openpoet/internal/database"
)

// Lab owns a separate database and a deterministic executor with no remote
// transport. Its identities and project are unrelated to the installation.
type Lab struct {
	*Broker
	Session     Identity
	RequestData Request
	Close       func()
}
type exampleProbe struct{}

func (exampleProbe) Probe(context.Context, Destination, []byte) (string, error) { return "0.0.1", nil }

func NewLab(ctx context.Context) (*Lab, error) {
	dir, err := os.MkdirTemp("", "access-lab-")
	if err != nil {
		return nil, err
	}
	db, err := database.New(filepath.Join(dir, "lab.db"))
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	closeLab := func() { db.Close(); os.RemoveAll(dir) }
	ok := false
	defer func() {
		if !ok {
			closeLab()
		}
	}()
	v := &MemoryVault{}
	if err = v.Put("example", []byte{1}); err != nil {
		return nil, err
	}
	b := New(db, v, nil)
	b.executor = exampleProbe{}
	b.guard = emptyLabHost{}
	p := database.Project{Name: "Sample", Path: "/home/dev", Type: "remote", SSHHost: sql.NullString{String: "192.0.2.1", Valid: true}, SSHPort: sql.NullInt64{Int64: 22, Valid: true}, SSHUser: sql.NullString{String: "dev", Valid: true}}
	if err = db.CreateProject(ctx, &p); err != nil {
		return nil, err
	}
	session := Identity{"worker", "adapter", "demo"}
	err = b.Enroll(ctx, Enrollment{
		Principals:   []Principal{{"sample-device", "device", "example.com", "sample-device"}, {"owner", "owner", "example.com", "owner"}, {"worker", "agent", "example.com", "worker"}, {"adapter", "client", "example.com", "adapter"}, {"demo", "session", "example.com", "demo"}},
		Destinations: []Destination{{Host: "sample", Target: "linux", Address: "192.0.2.1", Account: "sample-user", Login: "dev", Service: "cli", Executor: "probe", Revision: "v1", OS: "linux", Environment: "dev", Owner: "owner", Pin: "synthetic", Project: p.ID, Port: 22}},
		Permissions:  []Permission{{"worker", "cli", "codex.version"}, {"adapter", "cli", "codex.version"}},
		Bindings:     []Binding{{session, p.ID}},
		Credentials:  []Credential{{"demo-key", "owner", "sample-user", "ssh", "dev", "example", nil}},
	})
	if err != nil {
		return nil, err
	}
	if err = b.Enroll(ctx, Enrollment{
		Credentials: []Credential{{"sample-input", "owner", "sample-user", "mcp", "dev", "empty", nil}},
		Permissions: []Permission{{"worker", "cli", "service.deliver"}, {"adapter", "cli", "service.deliver"}},
	}); err != nil {
		return nil, err
	}
	if err = b.BindDevice(ctx, "owner", "demo", "sample-device"); err != nil {
		return nil, err
	}
	if err = b.BindDelivery(ctx, "owner", "cli", "sample-input", "v1", "mcp", "example"); err != nil {
		return nil, err
	}
	b.receiver = exampleReceiver{}
	var sample [32]byte
	defer clear(sample[:])
	if _, err = rand.Read(sample[:]); err != nil {
		return nil, ErrUnavailable
	}
	if err = b.Capture(ctx, "owner", "sample-input", bytes.NewReader(sample[:])); err != nil {
		return nil, err
	}
	worker, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.RunMaintenance(worker, time.Hour, func(error) { log.Print("[access] maintenance failed") })
	}()
	shutdown := func() { stop(); <-done; closeLab() }
	ok = true
	return &Lab{b, session, Request{Scope{p.ID, "cli", "codex.version", "compatibility"}, "demo-key", "mediated"}, shutdown}, nil
}

// This in-process stand-in only accepts the lab's invented destination.
type exampleReceiver struct{}

func (exampleReceiver) Verify(_ context.Context, d Destination) error {
	if d.Pin != "synthetic" || d.Account != "sample-user" || d.Service != "cli" || d.Revision != "v1" || d.Environment != "dev" {
		return ErrDenied
	}
	return nil
}
func (exampleReceiver) Deliver(ctx context.Context, d Destination, id string, r io.Reader) (DeliveryProof, error) {
	var sample [32]byte
	defer clear(sample[:])
	if _, err := io.ReadFull(r, sample[:]); err != nil || ctx.Err() != nil {
		return DeliveryProof{}, ErrUnavailable
	}
	return DeliveryProof{true, true}, nil
}
func (exampleReceiver) Recycle(context.Context, Destination, string) error { return nil }
