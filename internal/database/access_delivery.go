package database

import (
	"context"
	"fmt"
	"github.com/jmoiron/sqlx"
	"strings"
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
	var rows []struct{ Kind, Name, Directory string }
	// Keep our place on the launch connection until the caller cancels.
	if err := d.SelectContext(ctx, &rows, `SELECT s.kind,s.name,coalesce(b.user_data_dir,'') directory
 FROM access_managed_sources s LEFT JOIN browser_profiles b ON s.kind='profile'
 AND b.name=s.name COLLATE NOCASE AND (b.project_id=s.project OR b.shared=1)
 WHERE s.project=?`, project); err != nil {
		return nil, fmt.Errorf("access policy unavailable, launch refused: %w", err)
	}
	for _, r := range rows {
		if r.Kind == "profile" {
			if !out.Contains("playwright") {
				out["playwright"] = false
			}
			out["playwright-"+strings.ToLower(r.Name)] = true
			if r.Directory != "" {
				out[directoryKey+cleanDirectory(r.Directory)] = true
			}
		} else {
			out[strings.ToLower(r.Name)] = true
		}
	}
	return out, nil
}
