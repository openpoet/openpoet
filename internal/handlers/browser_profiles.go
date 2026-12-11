package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/application"
)

// Browser profiles: named browser accounts a project's sessions may drive,
// each injected as its own Playwright MCP server (playwright-<name>).

type browserProfileRequest struct {
	Name           *string `json:"name"`
	Mode           *string `json:"mode"`
	Browser        *string `json:"browser"`
	UserDataDir    *string `json:"user_data_dir"`
	ExtensionToken *string `json:"extension_token"`
	Enabled        *bool   `json:"enabled"`
}

func (req browserProfileRequest) input() application.BrowserProfileInput {
	return application.BrowserProfileInput{
		Name: req.Name, Mode: req.Mode, Browser: req.Browser, UserDataDir: req.UserDataDir,
		ExtensionToken: req.ExtensionToken, Enabled: req.Enabled,
	}
}

func (a *API) browserProfileService(w http.ResponseWriter) (*application.BrowserProfileService, bool) {
	services, ok := requirePlatformApplicationServices(a, w)
	if !ok {
		return nil, false
	}
	if services.BrowserProfiles == nil {
		respondError(w, http.StatusServiceUnavailable, "Browser profiles are unavailable")
		return nil, false
	}
	return services.BrowserProfiles, true
}

func browserProfileIDs(w http.ResponseWriter, r *http.Request, withProfile bool) (int64, int64, bool) {
	projectID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil {
		respondError(w, http.StatusBadRequest, "Invalid project ID")
		return 0, 0, false
	}
	if !withProfile {
		return projectID, 0, true
	}
	profileID, err := strconv.ParseInt(chi.URLParam(r, "profileId"), 10, 64)
	if err != nil {
		respondError(w, http.StatusBadRequest, "Invalid browser profile ID")
		return 0, 0, false
	}
	return projectID, profileID, true
}

// ListBrowserProfilesHandler handles GET /projects/{id}/browser-profiles.
func (a *API) ListBrowserProfilesHandler(w http.ResponseWriter, r *http.Request) {
	service, ok := a.browserProfileService(w)
	if !ok {
		return
	}
	projectID, _, ok := browserProfileIDs(w, r, false)
	if !ok {
		return
	}
	items, err := service.List(platformUIContext(r), projectID)
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]interface{}{"browser_profiles": items})
}

// CreateBrowserProfileHandler handles POST /projects/{id}/browser-profiles.
func (a *API) CreateBrowserProfileHandler(w http.ResponseWriter, r *http.Request) {
	service, ok := a.browserProfileService(w)
	if !ok {
		return
	}
	projectID, _, ok := browserProfileIDs(w, r, false)
	if !ok {
		return
	}
	var req browserProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}
	item, err := service.Create(platformUIContext(r), platformUIAuthorization(r), projectID, req.input())
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusCreated, item)
}

// UpdateBrowserProfileHandler handles PUT /projects/{id}/browser-profiles/{profileId}.
func (a *API) UpdateBrowserProfileHandler(w http.ResponseWriter, r *http.Request) {
	service, ok := a.browserProfileService(w)
	if !ok {
		return
	}
	projectID, profileID, ok := browserProfileIDs(w, r, true)
	if !ok {
		return
	}
	var req browserProfileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}
	item, err := service.Update(platformUIContext(r), platformUIAuthorization(r), projectID, profileID, req.input())
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, item)
}

// DeleteBrowserProfileHandler handles DELETE /projects/{id}/browser-profiles/{profileId}.
func (a *API) DeleteBrowserProfileHandler(w http.ResponseWriter, r *http.Request) {
	service, ok := a.browserProfileService(w)
	if !ok {
		return
	}
	projectID, profileID, ok := browserProfileIDs(w, r, true)
	if !ok {
		return
	}
	if err := service.Delete(platformUIContext(r), platformUIAuthorization(r), projectID, profileID); err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}
