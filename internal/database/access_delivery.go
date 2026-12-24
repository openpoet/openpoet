package database

import (
	"context"
	"errors"
	"fmt"
	"github.com/jmoiron/sqlx"
	"strings"
	"time"
)

func migrateV108(tx *sqlx.Tx) error {
	_, err := tx.Exec(`
 CREATE TABLE access_delivery_bindings(
 service TEXT NOT NULL REFERENCES access_services ON DELETE CASCADE,
 credential TEXT NOT NULL REFERENCES access_credentials, executor_revision TEXT NOT NULL,
 enabled INTEGER NOT NULL DEFAULT 1, PRIMARY KEY(service,credential)
 );
 CREATE TABLE access_deliveries(
 use_id TEXT PRIMARY KEY NOT NULL REFERENCES access_uses,
 version INTEGER NOT NULL, received INTEGER NOT NULL, consumed INTEGER NOT NULL,
 CHECK(received IN (0,1) AND consumed IN (0,1) AND consumed<=received)
 );
 CREATE TABLE access_managed_sources(
 project INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 kind TEXT NOT NULL CHECK(kind IN ('mcp','profile')), name TEXT NOT NULL COLLATE NOCASE,
 PRIMARY KEY(project,kind,name)
 );`)
	return err
}

// ManagedSources survives revocation and outages. Excluding the old entry
// before decryption prevents fallback to project or global literal values.
type ManagedSources map[string]bool

// A protected profile suppresses the generic entry but may still use
// its launcher as a template for the remaining named profiles.
func (s ManagedSources) Contains(name string) bool { _, ok := s[strings.ToLower(name)]; return ok }
func (s ManagedSources) Excluded(name string) bool { return s[strings.ToLower(name)] }
func (s ManagedSources) Template(name string) bool { return s.Contains(name) && !s.Excluded(name) }
func (d *DB) ManagedSources(ctx context.Context, project int64) (ManagedSources, error) {
	out := ManagedSources{}
	var rows []struct{ Kind, Name string }
	for attempt := 1; ; attempt++ {
		op, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		// Use the same connection pool as the surrounding launch reads.
		// Restoration of a local session is not retried by the reconnect loop.
		err := d.SelectContext(op, &rows, `SELECT kind,name FROM access_managed_sources WHERE project=?`, project)
		cancel()
		if err == nil {
			break
		}
		if attempt == 3 || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("access policy unavailable after %d read attempt(s), launch refused: %w", attempt, err)
		}
		rows = nil
	}
	for _, r := range rows {
		if r.Kind == "profile" {
			if !out.Contains("playwright") {
				out["playwright"] = false
			}
			out["playwright-"+strings.ToLower(r.Name)] = true
		} else {
			out[strings.ToLower(r.Name)] = true
		}
	}
	return out, nil
}
