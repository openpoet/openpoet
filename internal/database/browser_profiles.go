package database

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Browser profile modes.
const (
	// BrowserProfileDedicated launches its own browser on a data directory of
	// its own (no token; the account is signed in once in that directory).
	BrowserProfileDedicated = "dedicated"
	// BrowserProfileExtension connects to the user's running browser through
	// the Playwright extension, authenticated by the extension's token.
	BrowserProfileExtension = "extension"
)

// BrowserProfile is a named browser account a project's sessions may drive.
// Each enabled profile is injected as the MCP server "playwright-<name>".
type BrowserProfile struct {
	ID             int64  `db:"id" json:"id"`
	ProjectID      int64  `db:"project_id" json:"project_id"`
	Name           string `db:"name" json:"name"`
	Mode           string `db:"mode" json:"mode"`
	Browser        string `db:"browser" json:"browser"`
	UserDataDir    string `db:"user_data_dir" json:"user_data_dir"`
	ExtensionToken string `db:"extension_token" json:"-"` // secretvalue envelope
	// ProfileDirName is, for an extension profile, the browser profile
	// directory holding the extension ("Profile 1"); "" lets the Playwright
	// MCP server pick the last used one.
	ProfileDirName string    `db:"profile_dir_name" json:"profile_dir_name"`
	Enabled        bool      `db:"enabled" json:"enabled"`
	Shared         bool      `db:"shared" json:"shared"` // offered to every project on the same host
	CreatedAt      time.Time `db:"created_at" json:"created_at"`
	UpdatedAt      time.Time `db:"updated_at" json:"updated_at"`
}

const browserProfileColumns = `id, project_id, name, mode, browser, user_data_dir, extension_token, profile_dir_name, enabled, shared, created_at, updated_at`

func (d *DB) CreateBrowserProfile(ctx context.Context, p *BrowserProfile) error {
	result, err := d.ExecContext(ctx,
		`INSERT INTO browser_profiles (project_id, name, mode, browser, user_data_dir, extension_token, profile_dir_name, enabled, shared) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ProjectID, p.Name, p.Mode, p.Browser, p.UserDataDir, p.ExtensionToken, p.ProfileDirName, p.Enabled, p.Shared)
	if err != nil {
		return err
	}
	p.ID, _ = result.LastInsertId()
	if fresh, err := d.GetBrowserProfile(ctx, p.ID); err == nil {
		*p = *fresh
	}
	return nil
}

func (d *DB) GetBrowserProfile(ctx context.Context, id int64) (*BrowserProfile, error) {
	var p BrowserProfile
	err := d.GetContext(ctx, &p, `SELECT `+browserProfileColumns+` FROM browser_profiles WHERE id = ?`, id)
	return &p, err
}

func (d *DB) ListBrowserProfiles(ctx context.Context, projectID int64) ([]BrowserProfile, error) {
	var items []BrowserProfile
	err := d.SelectContext(ctx, &items, `SELECT `+browserProfileColumns+` FROM browser_profiles WHERE project_id = ? ORDER BY name`, projectID)
	return items, err
}

func (d *DB) ListEnabledBrowserProfiles(ctx context.Context, projectID int64) ([]BrowserProfile, error) {
	var items []BrowserProfile
	err := d.SelectContext(ctx, &items, `SELECT `+browserProfileColumns+` FROM browser_profiles WHERE project_id = ? AND enabled = 1 AND NOT EXISTS (SELECT 1 FROM access_managed_sources m WHERE m.project=browser_profiles.project_id AND m.kind='profile' AND m.name=browser_profiles.name) ORDER BY name`, projectID)
	return items, err
}

func (d *DB) UpdateBrowserProfile(ctx context.Context, p *BrowserProfile) error {
	_, err := d.ExecContext(ctx,
		`UPDATE browser_profiles SET name=?, mode=?, browser=?, user_data_dir=?, extension_token=?, profile_dir_name=?, enabled=?, shared=?, updated_at=? WHERE id=?`,
		p.Name, p.Mode, p.Browser, p.UserDataDir, p.ExtensionToken, p.ProfileDirName, p.Enabled, p.Shared, time.Now(), p.ID)
	if err != nil {
		return err
	}
	if fresh, err := d.GetBrowserProfile(ctx, p.ID); err == nil {
		*p = *fresh
	}
	return nil
}

func (d *DB) DeleteBrowserProfile(ctx context.Context, id int64) error {
	_, err := d.ExecContext(ctx, `DELETE FROM browser_profiles WHERE id = ?`, id)
	return err
}

// SameBrowserHost reports whether two projects run their sessions on the same
// machine as the same user: equal SSH host, port and user, or both local.
func SameBrowserHost(a, b *Project) bool {
	if a == nil || b == nil {
		return false
	}
	host := func(p *Project) string { return strings.ToLower(strings.TrimSpace(p.SSHHost.String)) }
	if host(a) != host(b) {
		return false
	}
	if host(a) == "" {
		return true
	}
	port := func(p *Project) int64 {
		if p.SSHPort.Valid && p.SSHPort.Int64 > 0 {
			return p.SSHPort.Int64
		}
		return 22
	}
	return port(a) == port(b) && strings.TrimSpace(a.SSHUser.String) == strings.TrimSpace(b.SSHUser.String)
}

// ListSharedBrowserProfilesForProject returns the shared profiles other
// projects on project's host offer it (enabledOnly keeps the enabled ones).
func (d *DB) ListSharedBrowserProfilesForProject(ctx context.Context, project *Project, enabledOnly bool) ([]BrowserProfile, error) {
	if project == nil {
		return nil, nil
	}
	query := `SELECT ` + browserProfileColumns + ` FROM browser_profiles WHERE shared = 1 AND project_id <> ?`
	if enabledOnly {
		query += ` AND enabled = 1 AND NOT EXISTS (SELECT 1 FROM access_managed_sources m WHERE m.project=browser_profiles.project_id AND m.kind='profile' AND m.name=browser_profiles.name)`
	}
	var candidates []BrowserProfile
	if err := d.SelectContext(ctx, &candidates, query+` ORDER BY name, id`, project.ID); err != nil {
		return nil, err
	}
	owners := map[int64]*Project{}
	var out []BrowserProfile
	for _, c := range candidates {
		owner, ok := owners[c.ProjectID]
		if !ok {
			owner, _ = d.GetProject(ctx, c.ProjectID)
			owners[c.ProjectID] = owner
		}
		if SameBrowserHost(project, owner) {
			out = append(out, c)
		}
	}
	return out, nil
}

// ResolveSessionBrowserProfiles returns the enabled profiles a project's
// sessions get, its own and the ones shared on its host (an own profile wins
// over a shared one of the same name; among shared ones, the oldest), and the
// name of its default profile when that is among them.
func (d *DB) ResolveSessionBrowserProfiles(ctx context.Context, project *Project) ([]BrowserProfile, string, error) {
	if project == nil {
		return nil, "", nil
	}
	own, err := d.ListEnabledBrowserProfiles(ctx, project.ID)
	if err != nil {
		return nil, "", err
	}
	shared, err := d.ListSharedBrowserProfilesForProject(ctx, project, true)
	if err != nil {
		return nil, "", err
	}
	managed, err := d.ManagedSources(ctx, project.ID)
	if err != nil {
		return nil, "", err
	}
	seen := map[string]bool{}
	out := make([]BrowserProfile, 0, len(own)+len(shared))
	for _, p := range own {
		if managed.Contains("playwright-" + p.Name) {
			continue
		}
		seen[p.Name] = true
		out = append(out, p)
	}
	for _, p := range shared {
		if managed.Contains("playwright-" + p.Name) {
			continue
		}
		if !seen[p.Name] {
			seen[p.Name] = true
			out = append(out, p)
		}
	}
	def, err := d.GetDefaultBrowserProfile(ctx, project.ID)
	if err != nil {
		return nil, "", err
	}
	if !seen[def] || managed.Contains("playwright") {
		def = ""
	}
	return out, def, nil
}

// GetDefaultBrowserProfile returns the name of the project's default browser
// profile ("" when none is set).
func (d *DB) GetDefaultBrowserProfile(ctx context.Context, projectID int64) (string, error) {
	var name string
	err := d.GetContext(ctx, &name, `SELECT default_profile FROM project_browser_settings WHERE project_id = ?`, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// SetDefaultBrowserProfile records the project's default profile ("" clears it).
func (d *DB) SetDefaultBrowserProfile(ctx context.Context, projectID int64, name string) error {
	_, err := d.ExecContext(ctx, `INSERT INTO project_browser_settings (project_id, default_profile, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(project_id) DO UPDATE SET default_profile = excluded.default_profile, updated_at = excluded.updated_at`, projectID, name, time.Now())
	return err
}
