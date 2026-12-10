package mcp

import (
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
	if !strings.Contains(out, `WARNING: the section "Decisões pendentes"`) || !strings.Contains(out, "openpoet_ask_decision") {
		t.Fatalf("no warning: %s", out)
	}
	quiet := FormatArtifactPublished([]byte(`{"id":"a1b2c3d4","version":1,"created":true,"format":"html","questions":2,"size_bytes":10,"sha256":"x","link":"/app/artifact/a1b2c3d4"}`), "openpoet_")
	if strings.Contains(quiet, "WARNING") {
		t.Fatalf("warned without reason: %s", quiet)
	}
}
