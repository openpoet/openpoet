package automation

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"openpoet/internal/application"
	"openpoet/internal/database"
)

// TestArtifactCapabilitiesReturnTheWebURLFromThePublicBaseURL checks that
// every artifact result carries link and url, and that url comes from the
// configured public base URL, never from a fixed host.
func TestArtifactCapabilitiesReturnTheWebURLFromThePublicBaseURL(t *testing.T) {
	t.Setenv(application.PublicBaseURLEnv, "")
	db, err := database.New(filepath.Join(t.TempDir(), "artifact-links.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx := context.Background()
	if err := db.SetSetting(ctx, application.PublicBaseURLSetting, "https://openpoet.example.com/"); err != nil {
		t.Fatal(err)
	}
	services := collaborationTestServices()
	services.Artifacts = application.NewArtifactService(db, nil)
	services.Links = application.NewLinkService(db)
	_, registry := collaborationTestRegistry(t, services)
	actor := collaborationActor(artifactCollaborationDefinitions())

	dispatch := func(capability, target, payload string) any {
		t.Helper()
		result, err := DispatchPlatformCapability(ctx, registry, PlatformDispatchRequest{
			Capability: application.CapabilityName(capability), Target: json.RawMessage(target), Payload: json.RawMessage(payload),
			Actor: actor, Reason: "artifact link test", Approval: collaborationApproval(t),
		})
		if err != nil {
			t.Fatalf("%s: %v", capability, err)
		}
		encoded, _ := json.Marshal(result.Result)
		var decoded any
		_ = json.Unmarshal(encoded, &decoded)
		return decoded
	}

	created, _ := dispatch("artifacts.create", `{}`, `{"title":"Plan","html":"<html><body><h1>v1</h1></body></html>"}`).(map[string]any)
	artifact, _ := created["artifact"].(map[string]any)
	id, _ := artifact["id"].(string)
	want := "https://openpoet.example.com/app/artifact/" + id
	if id == "" || created["url"] != want || created["link"] != "/app/artifact/"+id || artifact["url"] != want {
		t.Fatalf("create result = %v", created)
	}
	target := `{"id":"` + id + `"}`

	if detail, _ := dispatch("artifacts.get", target, `{}`).(map[string]any); detail["url"] != want || detail["id"] != id {
		t.Fatalf("get result = %v", detail)
	}
	listed, _ := dispatch("artifacts.list", `{}`, `{}`).([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["url"] != want {
		t.Fatalf("list result = %v", listed)
	}
	if updated, _ := dispatch("artifacts.update", target, `{"html":"<html><body><h1>v2</h1></body></html>","base_version":1}`).(map[string]any); updated["url"] != want {
		t.Fatalf("update result = %v", updated)
	}
	if patched, _ := dispatch("artifacts.patch", target, `{"edits":[{"old":"v2","new":"v3"}],"base_version":2}`).(map[string]any); patched["url"] != want {
		t.Fatalf("patch result = %v", patched)
	}
	if meta, _ := dispatch("artifacts.update_meta", target, `{"title":"Plan 2"}`).(map[string]any); meta["url"] != want || meta["title"] != "Plan 2" {
		t.Fatalf("update_meta result = %v", meta)
	}

	// Without a public base URL the link stays and url is empty.
	if err := db.SetSetting(ctx, application.PublicBaseURLSetting, ""); err != nil {
		t.Fatal(err)
	}
	services.Links.(*application.LinkService).Invalidate()
	if detail, _ := dispatch("artifacts.get", target, `{}`).(map[string]any); detail["url"] != "" || detail["link"] != "/app/artifact/"+id {
		t.Fatalf("get without public base = %v", detail)
	}
}

type staticLinks string

func (base staticLinks) Absolute(_ context.Context, path string) string {
	if base == "" {
		return ""
	}
	return string(base) + path
}

func TestTaskResultsCarryTheWebURL(t *testing.T) {
	ctx := context.Background()
	task := database.ProjectTask{ID: 12, ProjectID: 3, Title: "Fix", ParentID: sql.NullInt64{}}
	links := staticLinks("https://openpoet.example.com")
	decode := func(value any) string {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	single := decode(withTaskLinks(ctx, links, &task))
	if !strings.Contains(single, `"url":"https://openpoet.example.com/app/task/3/12"`) || !strings.Contains(single, `"link":"/app/task/3/12"`) || !strings.Contains(single, `"title":"Fix"`) {
		t.Fatalf("single task = %s", single)
	}
	list := decode(withTaskLinks(ctx, links, []database.ProjectTask{task}))
	if !strings.HasPrefix(list, "[") || !strings.Contains(list, `"url":"https://openpoet.example.com/app/task/3/12"`) {
		t.Fatalf("task list = %s", list)
	}
	all := decode(withTaskLinks(ctx, nil, &application.AllTasksResult{Tasks: []database.ProjectTask{task}, Summary: map[string]int{"todo": 1}}))
	if !strings.Contains(all, `"Tasks":[`) || !strings.Contains(all, `"Summary":{"todo":1}`) || !strings.Contains(all, `"url":""`) {
		t.Fatalf("all tasks = %s", all)
	}
	other := map[string]any{"deleted": true}
	if got := withTaskLinks(ctx, links, other); decode(got) != decode(other) {
		t.Fatalf("other result changed: %v", got)
	}
}

func TestSessionViewsCarryTheWebURL(t *testing.T) {
	ctx := context.Background()
	session := database.Session{ID: "ab12cd34-0000", ProjectID: 3, Status: "completed"}
	view := (&sessionPlatformExecutor{links: staticLinks("https://openpoet.example.com")}).view(ctx, session)
	if view.Link != "/app/session/ab12cd34-0000" || view.URL != "https://openpoet.example.com/app/session/ab12cd34-0000" {
		t.Fatalf("session view link=%q url=%q", view.Link, view.URL)
	}
	if view := (&sessionPlatformExecutor{}).view(ctx, session); view.URL != "" || view.Link == "" {
		t.Fatalf("session view without links = %+v", view)
	}
}
