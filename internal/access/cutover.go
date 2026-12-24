package access

import (
	"context"

	"github.com/jmoiron/sqlx"
)

// CutoverGuard is supplied by the trusted host controller, never the agent.
// Hold freezes new launches and configuration writes. VerifyClean attests
// removal from all legacy stores, project files and generated configurations.
// The controller must keep the project quarantined on any incomplete step.
type CutoverGuard interface {
	Hold(context.Context, int64, string, string) (func(), error)
	VerifyClean(context.Context, int64, string, string) error
	ResyncAndRecycle(context.Context, int64) error
}

func (b *Broker) prepareCutover(ctx context.Context, project int64, kind, name string) (func(), error) {
	if b.guard == nil {
		return nil, ErrDenied
	}
	release, err := b.guard.Hold(ctx, project, kind, name)
	if err != nil || release == nil {
		return nil, ErrDenied
	}
	// Do not regenerate configurations from a stale database even if
	// the host sees a clean filesystem. Recheck in the activation transaction.
	if b.write(ctx, func(tx *sqlx.Tx) error { return cleanLegacy(ctx, tx, project, kind, name) }) != nil ||
		b.guard.VerifyClean(ctx, project, kind, name) != nil || b.guard.ResyncAndRecycle(ctx, project) != nil || b.guard.VerifyClean(ctx, project, kind, name) != nil {
		release()
		return nil, ErrDenied
	}
	return release, nil
}

// Check for a legacy source without selecting any material. Older binaries
// bypass the broker, so an encrypted legacy entry is unsafe as well.
func cleanLegacy(ctx context.Context, tx *sqlx.Tx, project int64, kind, name string) error {
	if kind != "mcp" && kind != "profile" {
		return nil
	}
	server := name
	if kind == "profile" {
		server = "playwright-" + name
		// A pre-cutover binary can inherit either environment from the
		// generic template. Treat opaque envelopes as non-empty, too.
		var inherited bool
		if tx.GetContext(ctx, &inherited, `SELECT EXISTS(
 SELECT 1 FROM (
 SELECT env AS raw FROM mcp_servers WHERE name='playwright' COLLATE NOCASE
 UNION ALL SELECT env_windows FROM mcp_servers WHERE name='playwright' COLLATE NOCASE
 UNION ALL SELECT env FROM project_mcp_servers WHERE project_id=? AND name='playwright' COLLATE NOCASE)
 WHERE trim(coalesce(raw,'')) NOT IN ('','{}','null') AND
 (NOT json_valid(raw) OR json_type(raw)<>'object' OR EXISTS(SELECT 1 FROM json_each(raw) WHERE key NOT IN ('DISPLAY','WAYLAND_DISPLAY','LANG','TZ','XDG_RUNTIME_DIR') OR type<>'text')))`, project) != nil || inherited {
			return ErrDenied
		}
		var n int
		if tx.GetContext(ctx, &n, "SELECT count(*) FROM browser_profiles WHERE (project_id=? OR shared=1) AND name=? COLLATE NOCASE AND coalesce(extension_token,'')<>''", project, name) != nil || n != 0 {
			return ErrDenied
		}
	}
	var found int
	if tx.GetContext(ctx, &found, `SELECT EXISTS(SELECT 1 FROM mcp_servers WHERE name=? COLLATE NOCASE
 UNION ALL SELECT 1 FROM project_mcp_servers WHERE project_id=? AND name=? COLLATE NOCASE)`, server, project, server) != nil || found != 0 {
		return ErrDenied
	}
	return nil
}

// The lab owns a freshly generated project without files, sessions or
// external stores. Never install this guard on an existing project.
type emptyLabHost struct{}

func (emptyLabHost) Hold(context.Context, int64, string, string) (func(), error) {
	return func() {}, nil
}
func (emptyLabHost) VerifyClean(context.Context, int64, string, string) error { return nil }
func (emptyLabHost) ResyncAndRecycle(context.Context, int64) error            { return nil }
