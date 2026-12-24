package access

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
)

type inventedDriver struct {
	fail             string
	staged, consumed map[string]bool
	public           ed25519.PublicKey
}

func (d *inventedDriver) Stage(ctx context.Context, p ImportPlan, handle string, v WritableVault) error {
	if !d.staged[handle] {
		if p.Kind == "apk-signing" {
			pub, key, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				return err
			}
			defer clear(key)
			d.public = pub
			if err = v.Put(handle, key); err != nil {
				return err
			}
		} else if err := v.Put(handle, []byte(invented)); err != nil {
			return err
		}
		d.staged[handle] = true
	}
	if d.fail == "stage" {
		return errors.New(invented)
	}
	return nil
}
func (d *inventedDriver) Verify(ctx context.Context, p ImportPlan, handle string, v Vault) error {
	if d.fail == "verify" {
		return errors.New(invented)
	}
	return v.With(ctx, handle, func(data []byte) error {
		if p.Kind == "apk-signing" {
			message := []byte("synthetic-package")
			if len(data) != ed25519.PrivateKeySize || !ed25519.Verify(d.public, message, ed25519.Sign(ed25519.PrivateKey(data), message)) {
				return ErrDenied
			}
		} else if string(data) != invented {
			return ErrDenied
		}
		return nil
	})
}
func (d *inventedDriver) Consume(ctx context.Context, p ImportPlan, handle, id string, v Vault) (DeliveryProof, error) {
	if d.fail == "received" {
		return DeliveryProof{Received: true}, nil
	}
	if !d.consumed[id] {
		if err := d.Verify(ctx, p, handle, v); err != nil {
			return DeliveryProof{}, err
		}
		d.consumed[id] = true
	}
	if d.fail == "ack" {
		return DeliveryProof{}, errors.New(invented)
	}
	return DeliveryProof{true, true}, nil
}
func TestMigrationRehearsal(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	for _, kind := range []string{"ssh", "ai", "mcp", "profile", "dev-env", "test-login", "oauth", "apk-signing"} {
		t.Run(kind, func(t *testing.T) {
			p := ImportPlan{"source-" + kind, kind, "item-" + kind, "tool"}
			check(t, f.Enroll(ctx, Enrollment{Credentials: []Credential{{p.Credential, "owner", "account", kind, "test", "initial-" + kind, nil}}}))
			d := &inventedDriver{staged: map[string]bool{}, consumed: map[string]bool{}}
			_, err := f.Rehearse(ctx, "worker", p, d)
			expect(t, err, ErrDenied)
			var id string
			for _, failure := range []string{"stage", "verify", "received", "ack", "cutover", "", ""} {
				d.fail = failure
				if failure == "cutover" {
					_, err = f.db.Exec(`CREATE TRIGGER fail_import BEFORE UPDATE ON access_migration_items WHEN NEW.state='active' BEGIN SELECT RAISE(ABORT,'simulated interruption'); END`)
					check(t, err)
				}
				r, err := f.Rehearse(ctx, "owner", p, d)
				if id == "" {
					id = r.ID
				}
				if id == "" || id != r.ID {
					t.Fatal("receipt changed")
				}
				want := int64(1)
				if failure == "" {
					check(t, err)
					if r.State != "active" {
						t.Fatal("missing cutover")
					}
					want = 2
				} else if failure == "verify" {
					expect(t, err, ErrDenied)
				} else {
					expect(t, err, ErrUnavailable)
				}
				var version int64
				check(t, f.db.Get(&version, "SELECT version FROM access_versions WHERE credential=? AND active=1", p.Credential))
				if version != want {
					t.Fatal("premature cutover")
				}
				if failure == "cutover" {
					_, err = f.db.Exec("DROP TRIGGER fail_import")
					check(t, err)
				}
			}
			if kind == "apk-signing" {
				g := f.g
				g.Credential = p.Credential
				expect(t, f.Grant(ctx, "owner", g), ErrDenied)
			}
			if len(d.staged) != 1 || len(d.consumed) != 1 {
				t.Fatal("duplicated effect")
			}
		})
	}
}
