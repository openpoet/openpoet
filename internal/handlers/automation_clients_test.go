package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/automation"
	"openpoet/internal/database"
	"openpoet/internal/sessiontoken"
)

const scopesTestCookie = "ui-secret-for-the-scopes-test"

type scopesFixture struct {
	t      *testing.T
	db     *database.DB
	server http.Handler
}

// newScopesFixture serves the real routes behind the real actor resolver, next
// to the automation API the clients call.
func newScopesFixture(t *testing.T) *scopesFixture {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "scopes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	api := &API{db: db}
	router := chi.NewRouter()
	router.Use(automation.CapturePeerAddress)
	router.Use(ResolveActorMiddleware(db, []byte("jwt"), scopesTestCookie))
	router.Mount("/api/automation/v1", automation.NewHandler(db))
	router.Get("/api/config/automation-clients", api.ListAutomationClients)
	router.Get("/api/config/automation-clients/{id}", api.GetAutomationClient)
	router.Put("/api/config/automation-clients/{id}/scopes", api.SetAutomationClientScopes)
	return &scopesFixture{t: t, db: db, server: router}
}

func (f *scopesFixture) client(name string, scopes ...automation.Scope) *automation.ProvisionedClient {
	f.t.Helper()
	client, err := automation.ProvisionClient(context.Background(), f.db, name, scopes, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return client
}

func (f *scopesFixture) call(method, path string, body any, credential func(*http.Request)) *httptest.ResponseRecorder {
	f.t.Helper()
	encoded := []byte{}
	if body != nil {
		var err error
		if encoded, err = json.Marshal(body); err != nil {
			f.t.Fatal(err)
		}
	}
	request := httptest.NewRequest(method, path, bytes.NewReader(encoded))
	request.RemoteAddr = "127.0.0.1:5000"
	if credential != nil {
		credential(request)
	}
	recorder := httptest.NewRecorder()
	f.server.ServeHTTP(recorder, request)
	return recorder
}

func asPerson(r *http.Request) {
	r.AddCookie(&http.Cookie{Name: uiCookieName, Value: scopesTestCookie})
}

func asBearer(token string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+token) }
}

func (f *scopesFixture) set(id string, expected, scopes []string, credential func(*http.Request)) *httptest.ResponseRecorder {
	return f.call(http.MethodPut, "/api/config/automation-clients/"+id+"/scopes",
		map[string]any{"scopes": scopes, "expected_scopes": expected}, credential)
}

func (f *scopesFixture) stored(id string) string {
	f.t.Helper()
	client, err := f.db.GetAutomationClient(context.Background(), id)
	if err != nil || client == nil {
		f.t.Fatalf("client=%v err=%v", client, err)
	}
	return client.Scopes
}

func (f *scopesFixture) changes(id string) []database.AutomationClientScopeChange {
	f.t.Helper()
	changes, err := f.db.ListAutomationClientScopeChanges(context.Background(), id, 100)
	if err != nil {
		f.t.Fatal(err)
	}
	return changes
}

func TestAutomationClientsAreListedWithoutTheToken(t *testing.T) {
	f := newScopesFixture(t)
	provisioned := f.client("assistant", automation.ScopeTasksRead)
	f.client("backup")
	if r := f.set(provisioned.Client.ID, []string{"tasks:read"}, []string{"tasks:read", "events:read"}, asPerson); r.Code != http.StatusOK {
		t.Fatalf("grant=%d %s", r.Code, r.Body)
	}
	list := f.call(http.MethodGet, "/api/config/automation-clients", nil, asPerson)
	detail := f.call(http.MethodGet, "/api/config/automation-clients/"+provisioned.Client.ID, nil, asPerson)
	if list.Code != http.StatusOK || detail.Code != http.StatusOK {
		t.Fatalf("list=%d detail=%d", list.Code, detail.Code)
	}
	var listed struct {
		Clients []automationClientView `json:"clients"`
		Scopes  []automation.ScopeInfo `json:"scopes"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Clients) != 2 || listed.Clients[0].Name != "assistant" || !slices.Equal(listed.Clients[0].Scopes, []string{"events:read", "tasks:read"}) {
		t.Fatalf("clients=%+v", listed.Clients)
	}
	if len(listed.Clients[1].Scopes) != 0 || len(listed.Scopes) != len(automation.ScopeCatalog()) {
		t.Fatalf("unexpected list: %s", list.Body)
	}
	for _, body := range []string{list.Body.String(), detail.Body.String()} {
		if strings.Contains(body, provisioned.Client.TokenPrefix) || strings.Contains(body, "token_prefix") || strings.Contains(body, "token_hash") {
			t.Fatalf("the answer carries part of the token: %s", body)
		}
	}
	if missing := f.call(http.MethodGet, "/api/config/automation-clients/none", nil, asPerson); missing.Code != http.StatusNotFound {
		t.Fatalf("missing=%d", missing.Code)
	}
}

func TestScopeGrantAndRemovalApplyToTheSameTokenAndAreRecorded(t *testing.T) {
	f := newScopesFixture(t)
	provisioned := f.client("assistant", automation.ScopeTasksRead)
	id := provisioned.Client.ID
	events := func() int {
		return f.call(http.MethodGet, "/api/automation/v1/events", nil, asBearer(provisioned.Token)).Code
	}
	if got := events(); got != http.StatusForbidden {
		t.Fatalf("before the grant=%d", got)
	}
	if r := f.set(id, []string{"tasks:read"}, []string{"events:read", "tasks:read"}, asPerson); r.Code != http.StatusOK {
		t.Fatalf("grant=%d %s", r.Code, r.Body)
	}
	if got := events(); got != http.StatusOK {
		t.Fatalf("after the grant=%d", got)
	}
	if r := f.set(id, []string{"tasks:read", "events:read"}, []string{"tasks:read"}, asPerson); r.Code != http.StatusOK {
		t.Fatalf("removal=%d %s", r.Code, r.Body)
	}
	if got := events(); got != http.StatusForbidden {
		t.Fatalf("after the removal=%d", got)
	}
	// Saving what is already there records nothing.
	if r := f.set(id, []string{"tasks:read"}, []string{"tasks:read"}, asPerson); r.Code != http.StatusOK {
		t.Fatalf("no change=%d", r.Code)
	}
	changes := f.changes(id)
	if len(changes) != 2 {
		t.Fatalf("changes=%+v", changes)
	}
	newest, oldest := changes[0], changes[1]
	if oldest.ScopesBefore != `["tasks:read"]` || oldest.ScopesAfter != `["events:read","tasks:read"]` ||
		newest.ScopesBefore != oldest.ScopesAfter || newest.ScopesAfter != oldest.ScopesBefore {
		t.Fatalf("before/after: %+v", changes)
	}
	if newest.ActorType != "user" || newest.ActorID != platformUIActorID || newest.ActorName == "" || newest.CreatedAt.IsZero() || newest.ClientName != "assistant" {
		t.Fatalf("who/when: %+v", newest)
	}
	// Everything can be removed, and the record outlives the client.
	if r := f.set(id, []string{"tasks:read"}, []string{}, asPerson); r.Code != http.StatusOK || f.stored(id) != "[]" {
		t.Fatalf("remove all=%d %s", r.Code, f.stored(id))
	}
	if err := f.db.DeleteAutomationClient(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if len(f.changes(id)) != 3 {
		t.Fatal("the record went away with the client")
	}
}

func TestInvalidScopeChangesAreRefused(t *testing.T) {
	f := newScopesFixture(t)
	id := f.client("assistant", automation.ScopeTasksRead).Client.ID
	unknown := f.set(id, []string{"tasks:read"}, []string{"tasks:read", "tasks:everything"}, asPerson)
	if unknown.Code != http.StatusBadRequest || !strings.Contains(unknown.Body.String(), "tasks:everything") {
		t.Fatalf("unknown scope=%d %s", unknown.Code, unknown.Body)
	}
	path := "/api/config/automation-clients/" + id + "/scopes"
	for name, body := range map[string]any{
		"no expected scopes": map[string]any{"scopes": []string{}},
		"no scopes":          map[string]any{"expected_scopes": []string{"tasks:read"}},
		"not an object":      []string{"tasks:read"},
	} {
		if r := f.call(http.MethodPut, path, body, asPerson); r.Code != http.StatusBadRequest {
			t.Errorf("%s=%d", name, r.Code)
		}
	}
	if r := f.set("none", []string{}, []string{}, asPerson); r.Code != http.StatusNotFound {
		t.Errorf("missing client=%d", r.Code)
	}
	if f.stored(id) != `["tasks:read"]` || len(f.changes(id)) != 0 {
		t.Fatalf("a refused change was written: %s", f.stored(id))
	}
}

func TestStoredUnknownScopeIsShownAndCanBeRemoved(t *testing.T) {
	f := newScopesFixture(t)
	provisioned := f.client("assistant", automation.ScopeEventsRead)
	id := provisioned.Client.ID
	if _, err := f.db.Exec(`UPDATE automation_clients SET scopes = '["old:scope", "events:read"]' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	list := f.call(http.MethodGet, "/api/config/automation-clients", nil, asPerson)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), "old:scope") {
		t.Fatalf("list=%d %s", list.Code, list.Body)
	}
	if r := f.set(id, []string{"events:read", "old:scope"}, []string{"events:read"}, asPerson); r.Code != http.StatusOK {
		t.Fatalf("removal=%d %s", r.Code, r.Body)
	}
	if got := f.call(http.MethodGet, "/api/automation/v1/events", nil, asBearer(provisioned.Token)).Code; got != http.StatusOK {
		t.Fatalf("client after the repair=%d", got)
	}
}

func TestOnlyThePersonChangesScopes(t *testing.T) {
	f := newScopesFixture(t)
	ctx := context.Background()
	// The strongest client there is: every scope but the one it wants.
	all := []automation.Scope{}
	for _, info := range automation.ScopeCatalog() {
		if info.Name != automation.ScopeEventsRead {
			all = append(all, info.Name)
		}
	}
	strong := f.client("strong", all...)
	other := f.client("other", automation.ScopeTasksRead)

	project := &database.Project{Name: "p", Path: "/tmp/p", Type: "local"}
	if err := f.db.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	session := &database.Session{ID: "11111111-2222-3333-4444-555555555555", ProjectID: project.ID, Status: "running"}
	if err := f.db.CreateSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	sessionToken, tokenHash, err := sessiontoken.NewMCPToken(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.UpdateSessionTokenHashes(ctx, session.ID, tokenHash, ""); err != nil {
		t.Fatal(err)
	}

	before := f.stored(strong.Client.ID)
	for name, credential := range map[string]func(*http.Request){
		"automation client": asBearer(strong.Token),
		"client that also sends the cookie": func(r *http.Request) {
			asBearer(strong.Token)(r)
			asPerson(r)
		},
		"agent session": asBearer(sessionToken),
		"wrong cookie":  func(r *http.Request) { r.AddCookie(&http.Cookie{Name: uiCookieName, Value: "wrong"}) },
		"nobody":        nil,
	} {
		for _, target := range []*automation.ProvisionedClient{strong, other} {
			scopes := storedScopes(f.stored(target.Client.ID))
			r := f.set(target.Client.ID, scopes, append(slices.Clone(scopes), "events:read"), credential)
			if r.Code != http.StatusForbidden && r.Code != http.StatusUnauthorized {
				t.Errorf("%s changed %s: %d %s", name, target.Client.Name, r.Code, r.Body)
			}
		}
		for _, path := range []string{"/api/config/automation-clients", "/api/config/automation-clients/" + other.Client.ID} {
			if r := f.call(http.MethodGet, path, nil, credential); r.Code != http.StatusForbidden && r.Code != http.StatusUnauthorized {
				t.Errorf("%s read %s: %d", name, path, r.Code)
			}
		}
	}
	if f.stored(strong.Client.ID) != before || f.stored(other.Client.ID) != `["tasks:read"]` {
		t.Fatal("scopes changed without the person")
	}
	if len(f.changes(strong.Client.ID))+len(f.changes(other.Client.ID)) != 0 {
		t.Fatal("a refused change was recorded")
	}
}

func TestSimultaneousScopeEditsDoNotOverwriteEachOther(t *testing.T) {
	f := newScopesFixture(t)
	id := f.client("assistant", automation.ScopeTasksRead).Client.ID
	base := []string{"tasks:read"}
	additions := []string{"events:read", "files:read", "git:read", "skills:read", "tags:read", "tools:read"}
	codes := make([]int, len(additions))
	var wg sync.WaitGroup
	for i, scope := range additions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = f.set(id, base, []string{"tasks:read", scope}, asPerson).Code
		}()
	}
	wg.Wait()
	winner := -1
	for i, code := range codes {
		switch {
		case code == http.StatusOK && winner < 0:
			winner = i
		case code != http.StatusConflict:
			t.Fatalf("codes=%v, want one 200 and the rest 409", codes)
		}
	}
	if winner < 0 {
		t.Fatalf("nobody saved: %v", codes)
	}
	stored := storedScopes(f.stored(id))
	want := []string{"tasks:read", additions[winner]}
	slices.Sort(want)
	if !slices.Equal(stored, want) || len(f.changes(id)) != 1 {
		t.Fatalf("stored=%v want=%v changes=%d", stored, want, len(f.changes(id)))
	}
	// Starting from what is stored now, the other edit goes in too.
	if r := f.set(id, stored, append(slices.Clone(stored), "settings:read"), asPerson); r.Code != http.StatusOK {
		t.Fatalf("second edit=%d %s", r.Code, r.Body)
	}
}
