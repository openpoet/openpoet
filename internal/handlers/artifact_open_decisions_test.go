package handlers

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"openpoet/internal/application"
)

const openDecisionsBody = `<h2>Decisões em aberto</h2><ul><li>Região: A) EU (recomendada) B) US</li><li>Janela: A) noite (recomendada) B) manhã</li></ul>`

// Every session backend publishes through the REST routes (MCP tools, CLI).
func TestRESTRefusesDecisionsWithoutQuestions(t *testing.T) {
	_, router := artifactTestRouter(t)
	session := &application.Actor{Type: "session", ID: "sess-1"}
	page := "<html><body><h1>Plan</h1>" + openDecisionsBody + "</body></html>"
	refused := func(method, path string, body map[string]any) {
		t.Helper()
		recorder, reply := artifactRequest(t, router, method, path, body, session)
		message, _ := reply["error"].(string)
		if recorder.Code != http.StatusBadRequest || reply["code"] != "undeclared_decisions" || !strings.Contains(message, "openpoet-questions") {
			t.Fatalf("%s %s = %d %v", method, path, recorder.Code, reply)
		}
	}
	refused(http.MethodPost, "/api/artifacts", map[string]any{"title": "Plan", "html": page})
	refused(http.MethodPost, "/api/artifacts", map[string]any{"title": "Plan", "html": page, "dry_run": true})
	refused(http.MethodPost, "/api/artifacts", map[string]any{"title": "Plan", "markdown": "# Plan\n\n## Decisões em aberto\n\n- Região?\n- Janela?\n"})

	recorder, created := artifactRequest(t, router, http.MethodPost, "/api/artifacts", map[string]any{"title": "Plan", "html": "<html><body><h1>Plan</h1><p>x</p></body></html>"}, session)
	if recorder.Code != http.StatusCreated {
		t.Fatalf("create = %d %v", recorder.Code, created)
	}
	path := "/api/artifacts/" + created["id"].(string)
	edits := []map[string]any{{"old": "<p>x</p>", "new": openDecisionsBody}}
	refused(http.MethodPut, path, map[string]any{"html": page})
	refused(http.MethodPost, path+"/patch", map[string]any{"base_version": 1, "edits": edits})

	settled := "The owner made both on December 12, in a meeting"
	if recorder, reply := artifactRequest(t, router, http.MethodPost, path+"/patch", map[string]any{"base_version": 1, "edits": edits, "decisions_settled": settled}, session); recorder.Code != http.StatusOK {
		t.Fatalf("patch with decisions_settled = %d %v", recorder.Code, reply)
	}
	recorder, _ = artifactRequest(t, router, http.MethodGet, path, nil, session)
	if !strings.Contains(recorder.Body.String(), `"decisions_settled":"`+settled+`"`) {
		t.Fatalf("the statement is not in the history: %s", recorder.Body.String())
	}
	for method, target := range map[string]string{http.MethodPost: "/api/artifacts", http.MethodPut: path} {
		if recorder, reply := artifactRequest(t, router, method, target, map[string]any{"title": "Other", "html": page, "decisions_settled": settled}, session); recorder.Code >= 300 {
			t.Fatalf("%s with decisions_settled = %d %v", method, recorder.Code, reply)
		}
	}
}

func TestChatToolsRefuseDecisionsWithoutQuestions(t *testing.T) {
	api, services := platformCompositionFixture(t)
	if err := api.ConfigurePlatformServices(services); err != nil {
		t.Fatal(err)
	}
	auth := application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "ui"}, Approved: true, ApprovedBy: "ui", Reason: "test"}
	call := func(name string, input map[string]interface{}) (string, error) {
		return services.AIHandler.executeTool(context.Background(), name, input, 0, 0, nil, "", auth)
	}
	page := "<html><body><h1>Plan</h1>" + openDecisionsBody + "</body></html>"
	if _, err := call("create_artifact", map[string]interface{}{"title": "Plan", "html": page}); application.ErrorCode(err) != "undeclared_decisions" {
		t.Fatalf("create err = %v", err)
	}
	published, err := call("create_artifact", map[string]interface{}{"title": "Plan", "html": page, "decisions_settled": "The owner made both on December 12"})
	if err != nil {
		t.Fatal(err)
	}
	id := artifactIDInToolResult.FindStringSubmatch(published)[1]
	if _, err := call("update_artifact", map[string]interface{}{"artifact_id": id, "html": page + "\n"}); application.ErrorCode(err) != "undeclared_decisions" {
		t.Fatalf("update err = %v", err)
	}
	edits := []interface{}{map[string]interface{}{"old": "<h1>Plan</h1>", "new": "<h1>Rollout</h1>"}}
	if _, err := call("patch_artifact", map[string]interface{}{"artifact_id": id, "base_version": float64(1), "edits": edits}); application.ErrorCode(err) != "undeclared_decisions" {
		t.Fatalf("patch err = %v", err)
	}
}
