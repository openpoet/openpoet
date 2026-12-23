package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSessionDefaultsAlwaysAllowTheDecisionTools(t *testing.T) {
	policies := []ToolPolicy{
		{Mode: "deny_all"},
		{Mode: "deny_all", Allowed: []string{"openpoet_create_artifact"}},
		{Mode: "custom", Allowed: []string{"openpoet_create_artifact"}},
		{Mode: "allow_all", Denied: []string{"openpoet_ask_decision", "openpoet_get_decision"}},
		{Mode: "custom", Denied: DecisionToolNames},
	}
	for _, policy := range policies {
		effective := policy.WithSessionDefaults()
		for _, name := range DecisionToolNames {
			if !effective.IsAllowed(name) {
				t.Errorf("policy %+v hides %s from a session", policy, name)
			}
		}
		if !effective.HasTools(AllTools()) {
			t.Errorf("policy %+v leaves the session without the OpenPoet MCP server", policy)
		}
	}
	closed := ToolPolicy{Mode: "deny_all"}.WithSessionDefaults()
	if closed.IsAllowed("openpoet_delete_skill") {
		t.Fatal("the session defaults must not open anything but the decision tools")
	}
	for _, name := range DecisionToolNames {
		if !decisionToolNames[name] {
			t.Errorf("%s is not a decision tool the server executes", name)
		}
	}
}

func TestPublishedArtifactWarnsAboutUndeclaredDecisions(t *testing.T) {
	body := []byte(`{"id":"a1b2c3d4","version":1,"created":true,"format":"html","questions":0,"undeclared_decisions":"Decisões pendentes","size_bytes":10,"sha256":"x","link":"/app/artifact/a1b2c3d4"}`)
	out := FormatArtifactPublished(body, "openpoet_")
	if !strings.Contains(out, `WARNING: the section "Decisões pendentes"`) || strings.Contains(out, "ask_decision") {
		t.Fatalf("no warning: %s", out)
	}
	quiet := FormatArtifactPublished([]byte(`{"id":"a1b2c3d4","version":1,"created":true,"format":"html","questions":2,"size_bytes":10,"sha256":"x","link":"/app/artifact/a1b2c3d4"}`), "openpoet_")
	if strings.Contains(quiet, "WARNING") {
		t.Fatalf("warned without reason: %s", quiet)
	}
}

// The refusal reaches the agent whole, and decisions_settled the server.
func TestArtifactToolsRelayTheDecisionRefusal(t *testing.T) {
	var bodies []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		bodies = append(bodies, body)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"Not published: the text leaves 2 decision(s).\nDeclare one question per decision","code":"undeclared_decisions"}`)
	}))
	t.Cleanup(server.Close)
	for name, args := range map[string]string{
		"openpoet_create_artifact": `{"title":"Plan","html":"<p>x</p>","decisions_settled":"made on December 12"}`,
		"openpoet_update_artifact": `{"artifact_id":"ab12cd34","html":"<p>x</p>","decisions_settled":"made on December 12"}`,
		"openpoet_patch_artifact":  `{"artifact_id":"ab12cd34","base_version":1,"edits":[{"old":"a","new":"b"}],"decisions_settled":"made on December 12"}`,
	} {
		_, err := executeTool(NewAPIClient(server.URL), name, json.RawMessage(args), "sess-1", "")
		if err == nil || !strings.Contains(err.Error(), "Declare one question per decision") {
			t.Fatalf("%s err = %v", name, err)
		}
		if last := bodies[len(bodies)-1]; last["decisions_settled"] != "made on December 12" {
			t.Fatalf("%s sent %v", name, last)
		}
	}
}
