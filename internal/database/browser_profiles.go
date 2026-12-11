package database

import (
	"context"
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
	ID             int64     `db:"id" json:"id"`
	ProjectID      int64     `db:"project_id" json:"project_id"`
	Name           string    `db:"name" json:"name"`
	Mode           string    `db:"mode" json:"mode"`
	Browser        string    `db:"browser" json:"browser"`
	UserDataDir    string    `db:"user_data_dir" json:"user_data_dir"`
	ExtensionToken string    `db:"extension_token" json:"-"` // secretvalue envelope
	Enabled        bool      `db:"enabled" json:"enabled"`
	CreatedAt      time.Time `db:"created_at" json:"created_at"`
	UpdatedAt      time.Time `db:"updated_at" json:"updated_at"`
}

const browserProfileColumns = `id, project_id, name, mode, browser, user_data_dir, extension_token, enabled, created_at, updated_at`

func (d *DB) CreateBrowserProfile(ctx context.Context, p *BrowserProfile) error {
	result, err := d.ExecContext(ctx,
		`INSERT INTO browser_profiles (project_id, name, mode, browser, user_data_dir, extension_token, enabled) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		p.ProjectID, p.Name, p.Mode, p.Browser, p.UserDataDir, p.ExtensionToken, p.Enabled)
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
	err := d.SelectContext(ctx, &items, `SELECT `+browserProfileColumns+` FROM browser_profiles WHERE project_id = ? AND enabled = 1 ORDER BY name`, projectID)
	return items, err
}

func (d *DB) UpdateBrowserProfile(ctx context.Context, p *BrowserProfile) error {
	_, err := d.ExecContext(ctx,
		`UPDATE browser_profiles SET name=?, mode=?, browser=?, user_data_dir=?, extension_token=?, enabled=?, updated_at=? WHERE id=?`,
		p.Name, p.Mode, p.Browser, p.UserDataDir, p.ExtensionToken, p.Enabled, time.Now(), p.ID)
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
