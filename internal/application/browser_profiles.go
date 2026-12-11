package application

import (
	"context"
	"path"
	"regexp"
	"strings"

	"openpoet/internal/browserprofile"
	"openpoet/internal/database"
)

// BrowserProfileStore persists a project's named browser profiles.
type BrowserProfileStore interface {
	GetProject(context.Context, int64) (*database.Project, error)
	ListBrowserProfiles(context.Context, int64) ([]database.BrowserProfile, error)
	GetBrowserProfile(context.Context, int64) (*database.BrowserProfile, error)
	CreateBrowserProfile(context.Context, *database.BrowserProfile) error
	UpdateBrowserProfile(context.Context, *database.BrowserProfile) error
	DeleteBrowserProfile(context.Context, int64) error
}

// BrowserProfileView is what the UI sees of a profile. The extension token is
// never returned, only whether one is set.
type BrowserProfileView struct {
	ID                int64  `json:"id"`
	ProjectID         int64  `json:"project_id"`
	Name              string `json:"name"`
	MCPServer         string `json:"mcp_server"`
	Mode              string `json:"mode"`
	Browser           string `json:"browser"`
	UserDataDir       string `json:"user_data_dir"`
	HasExtensionToken bool   `json:"has_extension_token"`
	Enabled           bool   `json:"enabled"`
}

// BrowserProfileInput creates a profile, or updates the fields that are set.
// ExtensionToken: nil keeps the stored token, "" clears it.
type BrowserProfileInput struct {
	Name           *string
	Mode           *string
	Browser        *string
	UserDataDir    *string
	ExtensionToken *string
	Enabled        *bool
}

type BrowserProfileService struct {
	store   BrowserProfileStore
	codec   SecretCodec
	effects ApplicationEffects
}

func NewBrowserProfileService(store BrowserProfileStore, codec SecretCodec, effects ApplicationEffects) *BrowserProfileService {
	return &BrowserProfileService{store: store, codec: codec, effects: effects}
}

func (s *BrowserProfileService) List(ctx context.Context, projectID int64) ([]BrowserProfileView, error) {
	if err := s.ensureProject(ctx, projectID); err != nil {
		return nil, err
	}
	items, err := s.store.ListBrowserProfiles(ctx, projectID)
	if err != nil {
		return nil, err
	}
	views := make([]BrowserProfileView, 0, len(items))
	for _, item := range items {
		views = append(views, browserProfileView(item))
	}
	return views, nil
}

func (s *BrowserProfileService) Create(ctx context.Context, boundary R4Boundary, projectID int64, input BrowserProfileInput) (*BrowserProfileView, error) {
	if err := requireR4(boundary); err != nil {
		return nil, err
	}
	if err := s.ensureProject(ctx, projectID); err != nil {
		return nil, err
	}
	item := &database.BrowserProfile{ProjectID: projectID, Mode: database.BrowserProfileDedicated, Browser: "chrome", Enabled: true}
	if err := s.apply(item, input); err != nil {
		return nil, err
	}
	if err := s.ensureUniqueName(ctx, projectID, item.Name, 0); err != nil {
		return nil, err
	}
	if err := s.store.CreateBrowserProfile(ctx, item); err != nil {
		return nil, err
	}
	view := browserProfileView(*item)
	publishApplicationChange(ctx, s.effects, ApplicationChange{Domain: "mcp", Action: "browser_profile_created", ID: item.ID, Meta: map[string]any{"project_id": projectID}})
	return &view, nil
}

func (s *BrowserProfileService) Update(ctx context.Context, boundary R4Boundary, projectID, id int64, input BrowserProfileInput) (*BrowserProfileView, error) {
	if err := requireR4(boundary); err != nil {
		return nil, err
	}
	item, err := s.profile(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	if err := s.apply(item, input); err != nil {
		return nil, err
	}
	if err := s.ensureUniqueName(ctx, projectID, item.Name, item.ID); err != nil {
		return nil, err
	}
	if err := s.store.UpdateBrowserProfile(ctx, item); err != nil {
		return nil, err
	}
	view := browserProfileView(*item)
	publishApplicationChange(ctx, s.effects, ApplicationChange{Domain: "mcp", Action: "browser_profile_updated", ID: item.ID, Meta: map[string]any{"project_id": projectID}})
	return &view, nil
}

func (s *BrowserProfileService) Delete(ctx context.Context, boundary R4Boundary, projectID, id int64) error {
	if err := requireR4(boundary); err != nil {
		return err
	}
	if _, err := s.profile(ctx, projectID, id); err != nil {
		return err
	}
	if err := s.store.DeleteBrowserProfile(ctx, id); err != nil {
		return err
	}
	publishApplicationChange(ctx, s.effects, ApplicationChange{Domain: "mcp", Action: "browser_profile_deleted", ID: id, Meta: map[string]any{"project_id": projectID}})
	return nil
}

var windowsAbsPath = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// apply sets the fields of input on item and validates the result.
func (s *BrowserProfileService) apply(item *database.BrowserProfile, input BrowserProfileInput) error {
	if input.Name != nil {
		item.Name = strings.TrimSpace(*input.Name)
	}
	if input.Mode != nil {
		item.Mode = strings.TrimSpace(*input.Mode)
	}
	if input.Browser != nil {
		item.Browser = strings.TrimSpace(*input.Browser)
	}
	if input.UserDataDir != nil {
		item.UserDataDir = strings.TrimSpace(*input.UserDataDir)
	}
	if input.Enabled != nil {
		item.Enabled = *input.Enabled
	}
	if input.ExtensionToken != nil {
		token := strings.TrimSpace(*input.ExtensionToken)
		if token == "" {
			item.ExtensionToken = ""
		} else {
			envelope, err := encryptEnvelope(s.codec, token)
			if err != nil {
				return err
			}
			item.ExtensionToken = envelope
		}
	}
	if !browserprofile.ValidName(item.Name) {
		return validationError("invalid_browser_profile_name", "Profile name must be 1-40 lowercase letters, digits or dashes")
	}
	if item.Browser == "" {
		item.Browser = "chrome"
	}
	if !browserprofile.Browsers[item.Browser] {
		return validationError("invalid_browser", "Browser must be chrome, msedge, chromium, firefox or webkit")
	}
	switch item.Mode {
	case database.BrowserProfileDedicated:
		dir := item.UserDataDir
		if dir == "" {
			return validationError("browser_data_dir_required", "A dedicated profile needs a browser data directory")
		}
		if !path.IsAbs(dir) && !windowsAbsPath.MatchString(dir) {
			return validationError("invalid_browser_data_dir", "The browser data directory must be an absolute path on the session's host")
		}
	case database.BrowserProfileExtension:
	default:
		return validationError("invalid_browser_profile_mode", "Mode must be dedicated or extension")
	}
	return nil
}

func (s *BrowserProfileService) ensureProject(ctx context.Context, id int64) error {
	if id <= 0 {
		return validationError("invalid_project_id", "Project ID must be positive")
	}
	item, err := s.store.GetProject(ctx, id)
	if err != nil || item == nil {
		return notFoundError("project_not_found", "Project not found", err)
	}
	return nil
}

func (s *BrowserProfileService) profile(ctx context.Context, projectID, id int64) (*database.BrowserProfile, error) {
	if err := s.ensureProject(ctx, projectID); err != nil {
		return nil, err
	}
	item, err := s.store.GetBrowserProfile(ctx, id)
	if err != nil || item == nil || item.ProjectID != projectID {
		return nil, notFoundError("browser_profile_not_found", "Browser profile not found", err)
	}
	return item, nil
}

func (s *BrowserProfileService) ensureUniqueName(ctx context.Context, projectID int64, name string, exceptID int64) error {
	items, err := s.store.ListBrowserProfiles(ctx, projectID)
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.Name == name && item.ID != exceptID {
			return conflictError("browser_profile_name_conflict", "A browser profile with this name already exists in the project")
		}
	}
	return nil
}

func browserProfileView(item database.BrowserProfile) BrowserProfileView {
	return BrowserProfileView{
		ID:                item.ID,
		ProjectID:         item.ProjectID,
		Name:              item.Name,
		MCPServer:         browserprofile.ServerName(item.Name),
		Mode:              item.Mode,
		Browser:           item.Browser,
		UserDataDir:       item.UserDataDir,
		HasExtensionToken: strings.TrimSpace(item.ExtensionToken) != "",
		Enabled:           item.Enabled,
	}
}
