package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/application"
	"openpoet/internal/automation"
	"openpoet/internal/database"
)

const automationClientChangesShown = 20

// automationClientView is what the API says about a client. It carries no part
// of the token, not even its prefix.
type automationClientView struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Enabled   bool      `json:"enabled"`
	Scopes    []string  `json:"scopes"`
	CreatedAt time.Time `json:"created_at"`
}

type automationClientChangeView struct {
	ActorType    string    `json:"actor_type"`
	ActorID      string    `json:"actor_id"`
	ActorName    string    `json:"actor_name"`
	ScopesBefore []string  `json:"scopes_before"`
	ScopesAfter  []string  `json:"scopes_after"`
	CreatedAt    time.Time `json:"created_at"`
}

// automationClientAdmin returns the signed-in person behind the request: the
// web app or a paired device. An automation bearer counts as approved
// elsewhere, but never here: a client must not change what clients may do.
func automationClientAdmin(w http.ResponseWriter, r *http.Request) (application.Actor, bool) {
	info, ok := resolvedActorFromContext(r.Context())
	if !ok || !info.approved || info.actor.Type != "user" || info.actor.ID == "" {
		respondError(w, http.StatusForbidden, "only the person signed in to OpenPoet can see and change the permissions of automation clients")
		return application.Actor{}, false
	}
	w.Header().Set("Cache-Control", "no-store")
	return info.actor, true
}

// storedScopes reads the scopes column. A name that is not a scope any more is
// kept, so it can be seen and removed.
func storedScopes(raw string) []string {
	scopes := []string{}
	if err := json.Unmarshal([]byte(raw), &scopes); err != nil || scopes == nil {
		return []string{}
	}
	slices.Sort(scopes)
	return slices.Compact(scopes)
}

func viewAutomationClient(client database.AutomationClient) automationClientView {
	return automationClientView{
		ID: client.ID, Name: client.Name, Enabled: client.Enabled,
		Scopes: storedScopes(client.Scopes), CreatedAt: client.CreatedAt,
	}
}

// ListAutomationClients handles GET /api/config/automation-clients: the
// clients with their scopes, and every scope that can be granted.
func (a *API) ListAutomationClients(w http.ResponseWriter, r *http.Request) {
	if _, ok := automationClientAdmin(w, r); !ok {
		return
	}
	clients, err := a.db.ListAutomationClients(r.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	views := make([]automationClientView, 0, len(clients))
	for _, client := range clients {
		views = append(views, viewAutomationClient(client))
	}
	respondJSON(w, http.StatusOK, map[string]any{"clients": views, "scopes": automation.ScopeCatalog()})
}

// GetAutomationClient handles GET /api/config/automation-clients/{id}: the
// client and the latest changes to its scopes.
func (a *API) GetAutomationClient(w http.ResponseWriter, r *http.Request) {
	if _, ok := automationClientAdmin(w, r); !ok {
		return
	}
	a.respondAutomationClient(w, r, chi.URLParam(r, "id"))
}

func (a *API) respondAutomationClient(w http.ResponseWriter, r *http.Request, id string) {
	client, err := a.db.GetAutomationClient(r.Context(), id)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if client == nil {
		respondError(w, http.StatusNotFound, "automation client not found")
		return
	}
	changes, err := a.db.ListAutomationClientScopeChanges(r.Context(), id, automationClientChangesShown)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	views := make([]automationClientChangeView, 0, len(changes))
	for _, change := range changes {
		views = append(views, automationClientChangeView{
			ActorType: change.ActorType, ActorID: change.ActorID, ActorName: change.ActorName,
			ScopesBefore: storedScopes(change.ScopesBefore), ScopesAfter: storedScopes(change.ScopesAfter),
			CreatedAt: change.CreatedAt,
		})
	}
	respondJSON(w, http.StatusOK, map[string]any{"client": viewAutomationClient(*client), "changes": views})
}

// SetAutomationClientScopes handles PUT /api/config/automation-clients/{id}/scopes
// with {"scopes": [...], "expected_scopes": [...]}. expected_scopes are the
// scopes the person saw: if they are no longer the client's, nothing is written
// and the answer is 409. The change applies to the client's next request, with
// the token it already has.
func (a *API) SetAutomationClientScopes(w http.ResponseWriter, r *http.Request) {
	actor, ok := automationClientAdmin(w, r)
	if !ok {
		return
	}
	var input struct {
		Scopes         *[]string `json:"scopes"`
		ExpectedScopes *[]string `json:"expected_scopes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&input); err != nil {
		respondError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}
	if input.Scopes == nil || input.ExpectedScopes == nil {
		respondError(w, http.StatusBadRequest, "scopes and expected_scopes are required")
		return
	}
	wanted := make([]automation.Scope, 0, len(*input.Scopes))
	for _, scope := range *input.Scopes {
		wanted = append(wanted, automation.Scope(scope))
	}
	scopeSet, err := automation.NewScopeSet(wanted...)
	if err != nil {
		respondError(w, http.StatusBadRequest, err.Error())
		return
	}
	after, err := scopeSet.MarshalJSON()
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}

	id := chi.URLParam(r, "id")
	client, err := a.db.GetAutomationClient(r.Context(), id)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if client == nil {
		respondError(w, http.StatusNotFound, "automation client not found")
		return
	}
	expected := slices.Clone(*input.ExpectedScopes)
	slices.Sort(expected)
	current := storedScopes(client.Scopes)
	if !slices.Equal(slices.Compact(expected), current) {
		respondAutomationScopesConflict(w, client.Name)
		return
	}
	if !slices.Equal(storedScopes(string(after)), current) {
		err = a.db.ChangeAutomationClientScopes(r.Context(), database.AutomationClientScopeChange{
			ClientID: client.ID, ClientName: client.Name,
			ActorType: actor.Type, ActorID: actor.ID, ActorName: a.automationAdminName(r, actor),
			ScopesBefore: client.Scopes, ScopesAfter: string(after),
		})
		if errors.Is(err, database.ErrAutomationClientScopesChanged) {
			respondAutomationScopesConflict(w, client.Name)
			return
		}
		if err != nil {
			respondError(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	a.respondAutomationClient(w, r, id)
}

func respondAutomationScopesConflict(w http.ResponseWriter, name string) {
	respondError(w, http.StatusConflict, fmt.Sprintf("the permissions of %s changed while you were editing; nothing was saved", name))
}

// automationAdminName names the person in the record: the paired device's name
// is copied because the device can be removed later.
func (a *API) automationAdminName(r *http.Request, actor application.Actor) string {
	deviceID, ok := strings.CutPrefix(actor.ID, "device:")
	if !ok {
		return "OpenPoet web app"
	}
	if device, err := a.db.GetPairedDevice(r.Context(), deviceID); err == nil && device != nil {
		return device.DeviceName
	}
	return ""
}
