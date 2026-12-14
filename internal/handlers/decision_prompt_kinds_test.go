package handlers

import (
	"context"
	"strings"
	"testing"

	"openpoet/internal/application"
	"openpoet/internal/sessionprompt"
)

// promptKindCase is one prompt a session can stop on, in the shape its
// backend parks it (hook) or paints it (terminal).
type promptKindCase struct {
	name     string
	msgType  string                 // hook: how hooks.go parks it ("permission", "askUser", "exitPlan")
	event    map[string]interface{} // hook: the PermissionRequest event the backend posts
	terminal *sessionprompt.Question
	kind     string
	card     bool
}

func promptKindCases() []promptKindCase {
	// A codex Bash approval:
	// codex_runner.go forwards item/commandExecution/requestApproval with the
	// raw params as tool_input.
	codexBash := map[string]interface{}{
		"hook_event_name": "PermissionRequest", "tool_name": "Bash",
		"tool_input": map[string]interface{}{
			"availableDecisions": []interface{}{"accept",
				map[string]interface{}{"acceptWithExecpolicyAmendment": map[string]interface{}{"execpolicy_amendment": []interface{}{"git", "status"}}},
				"cancel"},
			"command":                     "/bin/bash -lc 'git status -sb'",
			"commandActions":              []interface{}{map[string]interface{}{"command": "git status -sb", "type": "unknown"}},
			"cwd":                         "/workspace/app",
			"proposedExecpolicyAmendment": []interface{}{"git", "status"},
		},
		"permission_suggestions": []interface{}{"git", "status"},
	}
	questions := []interface{}{map[string]interface{}{
		"question": "Which database?", "header": "DB",
		"options": []interface{}{map[string]interface{}{"label": "Postgres"}, map[string]interface{}{"label": "SQLite"}},
	}}
	terminal := func(id, kind string, acceptsText bool, labels ...string) *sessionprompt.Question {
		q := &sessionprompt.Question{ID: id, Source: sessionprompt.SourceTerminal, Kind: kind, Text: "A dialog", AcceptsText: acceptsText}
		for i, label := range labels {
			q.Options = append(q.Options, sessionprompt.Option{Index: i + 1, Label: label})
		}
		return q
	}
	return []promptKindCase{
		{name: "claude Bash permission", msgType: "permission", kind: sessionprompt.KindToolPermission,
			event: map[string]interface{}{"tool_name": "Bash", "tool_input": map[string]interface{}{"command": "make build", "description": "Build"}}},
		{name: "claude MCP tool permission", msgType: "permission", kind: sessionprompt.KindToolPermission,
			event: map[string]interface{}{"tool_name": "mcp__openpoet__openpoet_list_artifacts", "tool_input": map[string]interface{}{}}},
		{name: "codex Bash approval (git status -sb)", msgType: "permission", kind: sessionprompt.KindToolPermission, event: codexBash},
		{name: "codex file change approval", msgType: "permission", kind: sessionprompt.KindToolPermission,
			event: map[string]interface{}{"tool_name": "FileChange", "tool_input": map[string]interface{}{"grantRoot": "/workspace/app", "reason": "edit"}}},
		{name: "codex permissions approval", msgType: "permission", kind: sessionprompt.KindToolPermission,
			event: map[string]interface{}{"tool_name": "Permissions", "tool_input": map[string]interface{}{"permissions": map[string]interface{}{"network": true}}}},
		{name: "codex MCP elicitation", msgType: "permission", kind: sessionprompt.KindToolPermission,
			event: map[string]interface{}{"tool_name": "MCP:openpoet", "tool_input": map[string]interface{}{"message": "Allow the tool call?"}}},
		{name: "ACP request_permission", msgType: "permission", kind: sessionprompt.KindToolPermission,
			event: map[string]interface{}{"tool_name": "run_command", "tool_input": map[string]interface{}{"command": "ls"}, "tool_use_id": "call-1", "message": "Run ls"}},
		{name: "claude AskUserQuestion", msgType: "askUser", kind: sessionprompt.KindAskUserQuestion, card: true,
			event: map[string]interface{}{"tool_name": "AskUserQuestion", "tool_input": map[string]interface{}{"questions": questions}}},
		{name: "codex requestUserInput", msgType: "askUser", kind: sessionprompt.KindAskUserQuestion, card: true,
			event: map[string]interface{}{"hook_event_name": "PermissionRequest", "tool_name": "AskUserQuestion", "tool_input": map[string]interface{}{"questions": questions}}},
		{name: "claude ExitPlanMode", msgType: "exitPlan", kind: sessionprompt.KindPlanApproval, card: true,
			event: map[string]interface{}{"tool_name": "ExitPlanMode", "tool_input": map[string]interface{}{"plan": "1. Do it"}}},
		{name: "terminal workspace trust", kind: sessionprompt.KindWorkspaceTrust,
			terminal: terminal("t_trust", sessionprompt.KindWorkspaceTrust, false, "Yes, proceed", "No, exit")},
		{name: "terminal bypass permissions", kind: sessionprompt.KindBypassPermissions,
			terminal: terminal("t_bypass", sessionprompt.KindBypassPermissions, false, "No, exit", "Yes, I accept")},
		{name: "terminal tool permission", kind: sessionprompt.KindToolPermission,
			terminal: terminal("t_perm", sessionprompt.KindToolPermission, true, "Yes", "Yes, and don't ask again", "No, and tell Claude what to do differently")},
		{name: "terminal y/n confirmation", kind: sessionprompt.KindConfirm,
			terminal: terminal("t_confirm", sessionprompt.KindConfirm, true)},
		{name: "terminal menu", kind: sessionprompt.KindSelection,
			terminal: terminal("t_menu", sessionprompt.KindSelection, false, "One", "Two", "Three")},
		{name: "unknown kind", kind: "something_new",
			terminal: terminal("t_new", "something_new", true, "One", "Two")},
	}
}

func TestEveryPromptKindBecomesACardOnlyWhenItIsThePersonsDecision(t *testing.T) {
	api, _ := decisionEnforcementFixture(t)
	ctx := context.Background()
	open := func() []application.DecisionCardView {
		return sessionCards(t, api, "sess-enf", "queued", "on_desk", "snoozed")
	}
	for _, tc := range promptKindCases() {
		t.Run(tc.name, func(t *testing.T) {
			q := tc.terminal
			if q == nil {
				hooks := NewHookHandler(nil, nil, nil)
				parkHook(hooks, "sess-enf", tc.msgType, tc.event)
				var err error
				q, err = platformSessionQuestions{hook: hooks}.PendingQuestion(ctx, "sess-enf")
				if err != nil || q == nil {
					t.Fatalf("pending question = %v, %v", q, err)
				}
			}
			if q.Kind != tc.kind {
				t.Fatalf("kind = %q, want %q", q.Kind, tc.kind)
			}
			if tc.name == "codex Bash approval (git status -sb)" &&
				(!strings.HasPrefix(q.Text, "The agent wants to use Bash") || !strings.Contains(q.Text, "git status -sb") || !strings.Contains(q.ToolInput, "availableDecisions")) {
				t.Fatalf("codex question = %+v", q)
			}

			// The monitor: when it appears, and on every tick it keeps waiting.
			gate := newPromptCardGate()
			due := gate.changed("sess-enf", q)
			for i := 0; i < 3; i++ {
				if gate.waiting("sess-enf", q) {
					due = true
				}
			}
			if due != tc.card {
				t.Fatalf("the monitor sends it to the queue = %v, want %v", due, tc.card)
			}
			// Even when asked to create it (the worst case), only the person's
			// decision makes a card.
			api.syncDecisionPromptState(ctx, "sess-enf", q, true, true)
			cards := open()
			if (len(cards) == 1) != tc.card || len(cards) > 1 {
				t.Fatalf("open cards = %d, want card=%v: %+v", len(cards), tc.card, cards)
			}
			// sessions.escalate_prompt cannot make one either.
			escalated, err := decisionPromptEscalator{api: api}.EscalateQuestion(ctx, "sess-enf", q, "now")
			if err != nil || (escalated != nil) != tc.card {
				t.Fatalf("escalated = %+v, %v", escalated, err)
			}
			if !tc.card && len(open()) != 0 {
				t.Fatalf("an escalated %s made a card", q.Kind)
			}
			// The question goes away: no card stays open.
			api.syncDecisionPromptState(ctx, "sess-enf", nil, true, false)
			if left := open(); len(left) != 0 {
				t.Fatalf("cards left open: %+v", left)
			}
		})
	}
}

// A card made before this change for a tool permission is cancelled
// as soon as the monitor looks at the session again, even while the session
// still waits on that same permission.
func TestAnOldPermissionCardIsCancelledWhileItsPromptStillWaits(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	services, _ := api.platformApplicationServices()
	pid := project.ID
	allow := true
	_, err := services.Collaboration.Decisions.Create(ctx, application.CreateDecisionCommand{
		Owner: application.DecisionOwner{Type: application.DecisionOwnerSession, ID: "sess-enf"}, ProjectID: &pid,
		Question: "The agent wants to use Bash command: /bin/bash -lc 'git fetch'", Context: "Session is stopped waiting for this answer.",
		Kind: "choice", Urgency: "today", Effort: "quick", DedupeKey: decisionPromptPrefix + "h_old", Source: decisionPromptSource,
		Authorizes: "only this call of Bash", AllowCustomAnswer: &allow,
		Options:       []application.DecisionOptionInput{{ID: "1", Label: "Allow"}, {ID: "2", Label: "Allow always in this session"}, {ID: "3", Label: "Deny"}},
		Authorization: application.ActionAuthorization{Actor: application.Actor{Type: "system", ID: "session-question-monitor"}, Reason: "test"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessionCards(t, api, "sess-enf", "queued", "on_desk", "snoozed")) != 1 {
		t.Fatal("setup: the old card is not open")
	}
	still := &sessionprompt.Question{ID: "h_old", Source: sessionprompt.SourceHook, Kind: sessionprompt.KindToolPermission, Text: "The agent wants to use Bash"}
	api.syncDecisionPromptState(ctx, "sess-enf", still, true, false)
	if left := sessionCards(t, api, "sess-enf", "queued", "on_desk", "snoozed"); len(left) != 0 {
		t.Fatalf("the old permission card stayed open: %+v", left)
	}
}

func TestPermissionPushSkipsSessionsAnAutomationClientDrives(t *testing.T) {
	api, _ := decisionEnforcementFixture(t)
	ctx := context.Background()
	hooks := NewHookHandler(nil, nil, nil)
	hooks.api = api
	if hooks.sessionDrivenByAutomation("sess-enf") {
		t.Fatal("a session opened in the UI is not driven by an automation client")
	}
	if err := api.db.UpdateSessionLineage(ctx, "sess-enf", "", "automation_client:client-a"); err != nil {
		t.Fatal(err)
	}
	if !hooks.sessionDrivenByAutomation("sess-enf") {
		t.Fatal("a session an automation client created has an operator")
	}
	if err := api.db.UpdateSessionLineage(ctx, "sess-enf", "parent", "session:parent"); err != nil {
		t.Fatal(err)
	}
	if hooks.sessionDrivenByAutomation("sess-enf") || hooks.sessionDrivenByAutomation("missing") || NewHookHandler(nil, nil, nil).sessionDrivenByAutomation("sess-enf") {
		t.Fatal("only an automation client's session skips the push")
	}
}

func TestNotificationIsPermissionOnlyForThePermissionNotice(t *testing.T) {
	for _, tc := range []struct {
		event map[string]interface{}
		want  bool
	}{
		{map[string]interface{}{"message": "Claude needs your permission to use Bash"}, true},
		{map[string]interface{}{"notification_type": "permission_prompt", "message": "Claude needs your permission"}, true},
		{map[string]interface{}{"notification_type": "idle_prompt", "message": "Claude is waiting for your input"}, false},
		{map[string]interface{}{"message": "Claude is waiting for your input"}, false},
		{map[string]interface{}{"notification_type": "elicitation_dialog", "message": "needs your permission"}, false},
		{map[string]interface{}{}, false},
	} {
		if got := notificationIsPermission(tc.event); got != tc.want {
			t.Errorf("notificationIsPermission(%v) = %v, want %v", tc.event, got, tc.want)
		}
	}
}
