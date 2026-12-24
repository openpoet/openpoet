package database

import (
	"fmt"
	"github.com/jmoiron/sqlx"
	"strings"
)

// SQLite also enforces the exclusion when an older binary writes the
// legacy tables after rollback. A cut is never undone by changing a flag.
func migrateV126(tx *sqlx.Tx) error {
	const template = `(s.kind='profile' AND NEW.name='playwright' COLLATE NOCASE AND
 EXISTS(SELECT 1 FROM json_each(CASE WHEN trim(coalesce(NEW.env,'')) IN ('','null') THEN '{}' ELSE NEW.env END)
 WHERE key NOT IN ('DISPLAY','WAYLAND_DISPLAY','LANG','TZ','XDG_RUNTIME_DIR') OR type<>'text'))`
	const match = `(NEW.name=(CASE s.kind WHEN 'profile' THEN 'playwright-'||s.name ELSE s.name END) COLLATE NOCASE)`
	for _, entry := range []struct{ table, cond string }{
		{"mcp_servers", match + " OR " + template + " OR " + strings.ReplaceAll(template, "NEW.env", "NEW.env_windows")},
		{"project_mcp_servers", "NEW.project_id=s.project AND (" + match + " OR " + template + ")"},
		{"browser_profiles", `s.kind='profile' AND (s.project=NEW.project_id OR NEW.shared=1) AND s.name=NEW.name COLLATE NOCASE AND coalesce(NEW.extension_token,'')<>''`},
	} {
		for _, op := range []string{"INSERT", "UPDATE"} {
			q := fmt.Sprintf(`CREATE TRIGGER access_protect_%s_%s BEFORE %s ON %s
 WHEN EXISTS(SELECT 1 FROM access_managed_sources s WHERE %s)
 BEGIN SELECT RAISE(ABORT,'managed source cannot be recreated');END;`, entry.table, op, op, entry.table, entry.cond)
			if _, e := tx.Exec(q); e != nil {
				return e
			}
		}
	}
	return nil
}
