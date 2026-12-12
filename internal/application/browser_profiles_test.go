package application

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"openpoet/internal/database"
	"openpoet/internal/secretvalue"
	"openpoet/internal/security"
)

func newBrowserProfileFixture(t *testing.T) (*BrowserProfileService, *database.DB, int64, *security.Encryptor) {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "browser-profiles.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	project := &database.Project{Name: "p", Path: t.TempDir(), Type: "local", Backend: "claude_code", BackendConfig: "{}"}
	if err := db.CreateProject(context.Background(), project); err != nil {
		t.Fatal(err)
	}
	encryptor, err := security.NewEncryptor("browser-profile-service-test")
	if err != nil {
		t.Fatal(err)
	}
	return NewBrowserProfileService(db, encryptor, nil), db, project.ID, encryptor
}

var approvedUI = ActionAuthorization{Actor: Actor{Type: "user", ID: "local-ui"}, Approved: true, ApprovedBy: "local-ui", Reason: "test"}

func strp(s string) *string { return &s }

func TestBrowserProfileServiceEncryptsTokenAndHidesIt(t *testing.T) {
	service, db, projectID, encryptor := newBrowserProfileFixture(t)
	ctx := context.Background()
	view, err := service.Create(ctx, approvedUI, projectID, BrowserProfileInput{
		Name: strp("personal"), Mode: strp("extension"), ExtensionToken: strp("ext-token-value"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !view.HasExtensionToken || view.MCPServer != "playwright-personal" {
		t.Fatalf("view = %+v", view)
	}
	encoded, _ := json.Marshal(view)
	if strings.Contains(string(encoded), "ext-token-value") {
		t.Fatal("view exposes the token")
	}
	stored, err := db.GetBrowserProfile(ctx, view.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ExtensionToken == "ext-token-value" || !secretvalue.IsEncrypted(stored.ExtensionToken) {
		t.Fatal("token stored in plaintext")
	}
	plain, err := secretvalue.Resolve(stored.ExtensionToken, encryptor.Decrypt)
	if err != nil || plain != "ext-token-value" {
		t.Fatalf("stored token does not decrypt back: %v", err)
	}
	// Updating another field keeps the token; an empty token clears it.
	if view, err = service.Update(ctx, approvedUI, projectID, view.ID, BrowserProfileInput{Enabled: boolp(false)}); err != nil || !view.HasExtensionToken || view.Enabled {
		t.Fatalf("update kept? %+v %v", view, err)
	}
	if view, err = service.Update(ctx, approvedUI, projectID, view.ID, BrowserProfileInput{ExtensionToken: strp("")}); err != nil || view.HasExtensionToken {
		t.Fatalf("token not cleared: %+v %v", view, err)
	}
}

func boolp(b bool) *bool { return &b }

func TestBrowserProfileServiceValidates(t *testing.T) {
	service, _, projectID, _ := newBrowserProfileFixture(t)
	ctx := context.Background()
	cases := map[string]BrowserProfileInput{
		"bad name":         {Name: strp("Work"), UserDataDir: strp("/home/dev/x")},
		"dedicated no dir": {Name: strp("work")},
		"relative dir":     {Name: strp("work"), UserDataDir: strp("~/x")},
		"unknown mode":     {Name: strp("work"), Mode: strp("cdp"), UserDataDir: strp("/x")},
		"unknown browser":  {Name: strp("work"), Browser: strp("opera"), UserDataDir: strp("/x")},
	}
	for name, input := range cases {
		if _, err := service.Create(ctx, approvedUI, projectID, input); err == nil {
			t.Errorf("%s: expected a validation error", name)
		}
	}
	if _, err := service.Create(ctx, approvedUI, projectID, BrowserProfileInput{Name: strp("work"), UserDataDir: strp("/home/dev/.cache/openpoet-browser/work")}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Create(ctx, approvedUI, projectID, BrowserProfileInput{Name: strp("work"), UserDataDir: strp("/y")}); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if _, err := service.Create(ctx, ActionAuthorization{Actor: Actor{Type: "user", ID: "ui"}}, projectID, BrowserProfileInput{Name: strp("other"), UserDataDir: strp("/z")}); err == nil {
		t.Fatal("unapproved mutation accepted")
	}
}

func TestBrowserProfileServiceListsHostSharedProfilesAndSetsTheDefault(t *testing.T) {
	service, db, ownerID, _ := newBrowserProfileFixture(t)
	ctx := context.Background()
	// The fixture's project is local; a second local project shares its host.
	consumer := &database.Project{Name: "c", Path: t.TempDir(), Type: "local", Backend: "claude_code", BackendConfig: "{}"}
	if err := db.CreateProject(ctx, consumer); err != nil {
		t.Fatal(err)
	}
	shared, err := service.Create(ctx, approvedUI, ownerID, BrowserProfileInput{Name: strp("personal"), Mode: strp("extension"), Shared: boolp(true)})
	if err != nil || !shared.Shared {
		t.Fatalf("create shared: %+v %v", shared, err)
	}
	if _, err := service.Create(ctx, approvedUI, ownerID, BrowserProfileInput{Name: strp("private"), Mode: strp("extension")}); err != nil {
		t.Fatal(err)
	}
	list, err := service.List(ctx, consumer.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Profiles) != 1 || list.Profiles[0].Name != "personal" || !list.Profiles[0].Inherited {
		t.Fatalf("consumer sees %+v, want only the shared profile, marked inherited", list.Profiles)
	}
	if _, err := service.SetDefault(ctx, approvedUI, consumer.ID, "private"); err == nil {
		t.Fatal("an unshared profile of another project became the default")
	}
	if list, err = service.SetDefault(ctx, approvedUI, consumer.ID, "personal"); err != nil || list.DefaultProfile != "personal" || !list.Profiles[0].IsDefault {
		t.Fatalf("set default: %+v %v", list, err)
	}
	if _, err := service.SetDefault(ctx, ActionAuthorization{}, consumer.ID, ""); err == nil {
		t.Fatal("setting the default skipped the approval boundary")
	}
	if list, err = service.SetDefault(ctx, approvedUI, consumer.ID, ""); err != nil || list.DefaultProfile != "" {
		t.Fatalf("clear default: %+v %v", list, err)
	}
}

func TestBrowserProfileServiceKeepsTheBrowserProfileDirectoryName(t *testing.T) {
	service, _, projectID, _ := newBrowserProfileFixture(t)
	ctx := context.Background()
	view, err := service.Create(ctx, approvedUI, projectID, BrowserProfileInput{Name: strp("personal"), Mode: strp("extension"), ProfileDirName: strp(" Profile 1 ")})
	if err != nil || view.ProfileDirName != "Profile 1" {
		t.Fatalf("create: %+v %v", view, err)
	}
	for _, bad := range []string{"../Default", "/Users/dev/Profile 1", ".."} {
		if _, err := service.Update(ctx, approvedUI, projectID, view.ID, BrowserProfileInput{ProfileDirName: strp(bad)}); err == nil {
			t.Fatalf("profile directory %q accepted", bad)
		}
	}
}
