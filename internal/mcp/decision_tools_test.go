package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDecisionToolsCallTheDecisionRoutes(t *testing.T) {
	var gotPath, gotMethod string
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.RequestURI(), r.Method
		gotBody = nil
		if data, _ := io.ReadAll(r.Body); len(data) > 0 {
			_ = json.Unmarshal(data, &gotBody)
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/decisions":
			_, _ = io.WriteString(w, `{"card":{"ref":"D-3","urgency":"now","status":"on_desk"},"created":true,"position":1}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/decisions/D-3":
			_, _ = io.WriteString(w, `{"ref":"D-3","status":"answered","question":"Drop it?","urgency":"today","effort":"quick",
				"options":[{"id":"sim","label":"Sim"},{"id":"nao","label":"Não"}],"recommended":"sim",
				"answers":[{"kind":"answer","option_id":"sim","option_label":"Sim","text":"go","channel":"web","created_at":"2026-12-09T12:00:00Z"}]}`)
		default:
			_, _ = io.WriteString(w, `{"cards":[]}`)
		}
	}))
	defer server.Close()
	client := NewAPIClient(server.URL)

	out, err := executeDecisionTool(client, "openpoet_ask_decision", map[string]interface{}{
		"question": "Drop it?", "context": "context", "kind": "yes_no", "urgency": "now", "effort": "quick",
		"blocked": "deploy", "recommended": float64(1), "options": []interface{}{map[string]interface{}{"label": "Sim"}, map[string]interface{}{"label": "Não"}},
	})
	if err != nil || !strings.Contains(out, "D-3") || !strings.Contains(out, "on the desk now") {
		t.Fatalf("ask = %q, %v", out, err)
	}
	if gotMethod != http.MethodPost || gotBody["recommended"] != "1" || gotBody["blocked"] != "deploy" || len(gotBody["options"].([]any)) != 2 {
		t.Fatalf("ask request = %s %v", gotMethod, gotBody)
	}
	if _, ok := gotBody["session_id"]; ok {
		t.Fatal("the tool names the session: the server must derive it")
	}

	out, err = executeDecisionTool(client, "openpoet_get_decision", map[string]interface{}{"ref": "D-3"})
	if err != nil || !strings.Contains(out, "option Sim") || !strings.Contains(out, "(recommended)") {
		t.Fatalf("get = %q, %v", out, err)
	}
	if _, err := executeDecisionTool(client, "openpoet_list_decisions", map[string]interface{}{"status": "answered"}); err != nil || gotPath != "/api/decisions?status=answered" {
		t.Fatalf("list path = %s, %v", gotPath, err)
	}
	if _, err := executeDecisionTool(client, "openpoet_update_decision", map[string]interface{}{"ref": "D-3", "deadline": ""}); err != nil || gotMethod != http.MethodPatch || gotBody["deadline"] != "" {
		t.Fatalf("update = %s %v %v", gotMethod, gotBody, err)
	}
	if _, err := executeDecisionTool(client, "openpoet_cancel_decision", map[string]interface{}{"ref": "D-3", "reason": "settled"}); err != nil || gotPath != "/api/decisions/D-3/cancel" {
		t.Fatalf("cancel path = %s, %v", gotPath, err)
	}
}

func TestDecisionToolsCarryContextRequests(t *testing.T) {
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody = nil
		if data, _ := io.ReadAll(r.Body); len(data) > 0 {
			_ = json.Unmarshal(data, &gotBody)
		}
		_, _ = io.WriteString(w, `{"ref":"D-9","status":"snoozed","question":"Which account?","urgency":"today","effort":"quick",
			"link":"https://console.example.com/billing","awaiting_context":true,
			"context_request":{"text":"send me the link","count":1,"requested_at":"2026-12-10T12:00:00Z","return_by":"2026-12-10T12:30:00Z"}}`)
	}))
	defer server.Close()
	client := NewAPIClient(server.URL)
	out, err := executeDecisionTool(client, "openpoet_update_decision", map[string]interface{}{
		"ref": "D-9", "received": true, "hold": "true", "link": "https://console.example.com/billing", "context_reply": "here it is",
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotBody["received"] != true || gotBody["hold"] != true || gotBody["link"] != "https://console.example.com/billing" || gotBody["context_reply"] != "here it is" {
		t.Fatalf("update body = %v", gotBody)
	}
	for _, want := range []string{`Context request #1`, `"send me the link"`, "update_decision D-9 received=true", "Link: https://console.example.com/billing"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q: %s", want, out)
		}
	}
	if _, err := executeDecisionTool(client, "openpoet_update_decision", map[string]interface{}{"ref": "D-9", "received": false}); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotBody["received"]; ok {
		t.Fatalf("received=false was sent: %v", gotBody)
	}
}
