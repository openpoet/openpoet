package handlers

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/sessionprompt"
)

func decisionTestRouter(t *testing.T) (*API, http.Handler) {
	t.Helper()
	api, services := platformCompositionFixture(t)
	if err := api.ConfigurePlatformServices(services); err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Route("/api", func(r chi.Router) {
		r.Get("/decisions", api.ListDecisions)
		r.Post("/decisions", api.CreateDecision)
		r.Get("/decisions/desk", api.DecisionDesk)
		r.Post("/decisions/next", api.NextDecision)
		r.Get("/decisions/{ref}", api.GetDecision)
		r.Patch("/decisions/{ref}", api.UpdateDecision)
		r.Post("/decisions/{ref}/cancel", api.CancelDecision)
		r.Post("/decisions/{ref}/open", api.OpenDecision)
		r.Post("/decisions/{ref}/snooze", api.SnoozeDecision)
		r.Post("/decisions/{ref}/answer", api.AnswerDecision)
		r.Post("/decisions/{ref}/complement", api.ComplementDecision)
	})
	return api, router
}

func TestDecisionRoutesForSessionsAndThePerson(t *testing.T) {
	api, router := decisionTestRouter(t)
	ctx := context.Background()
	project := &database.Project{Name: "decisions", Path: "/tmp/decisions", Type: "local", Backend: "claude_code", BackendConfig: "{}"}
	if err := api.db.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	if err := api.db.CreateSession(ctx, &database.Session{ID: "sess-dec", ProjectID: project.ID, Status: "running", Name: "s", StartTime: time.Now()}); err != nil {
		t.Fatal(err)
	}
	session := application.Actor{Type: "session", ID: "sess-dec"}
	other := application.Actor{Type: "session", ID: "sess-other"}

	created, body := artifactRequest(t, router, http.MethodPost, "/api/decisions", map[string]any{
		"question": "Can I drop the legacy table?", "context": "The table has had no reads for 90 days and a backup exists.",
		"kind": "yes_no", "urgency": "today", "effort": "quick", "authorizes": "dropping that table only",
	}, &session)
	if created.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", created.Code, created.Body.String())
	}
	card := body["card"].(map[string]any)
	owner := card["owner"].(map[string]any)
	if owner["type"] != "session" || owner["id"] != "sess-dec" || card["project_id"] != float64(project.ID) || card["origin_ref"] != "session:sess-dec" {
		t.Fatalf("card = %v", card)
	}
	ref := card["ref"].(string)

	if response, _ := artifactRequest(t, router, http.MethodGet, "/api/decisions/"+ref, nil, &other); response.Code != http.StatusNotFound {
		t.Fatalf("another session read the card: %d", response.Code)
	}
	if _, listed := artifactRequest(t, router, http.MethodGet, "/api/decisions", nil, &other); len(listed["cards"].([]any)) != 0 {
		t.Fatalf("another session lists the card: %v", listed)
	}
	if response, body := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+ref+"/answer", map[string]any{"option": "sim"}, &session); response.Code != http.StatusForbidden || body["code"] != "decision_human_only" {
		t.Fatalf("session answered: %d %v", response.Code, body)
	}
	if response, _ := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+ref+"/cancel", map[string]any{"reason": "x"}, &other); response.Code != http.StatusBadRequest {
		t.Fatalf("another session cancelled: %d", response.Code)
	}

	next, desk := artifactRequest(t, router, http.MethodPost, "/api/decisions/next", map[string]any{}, nil)
	if next.Code != http.StatusOK || desk["card"].(map[string]any)["ref"] != ref {
		t.Fatalf("next = %d %v", next.Code, desk)
	}
	answered, body := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+ref+"/answer", map[string]any{"option": 1, "text": "go ahead"}, nil)
	if answered.Code != http.StatusOK || body["status"] != "answered" {
		t.Fatalf("answer = %d %v", answered.Code, body)
	}
	if again, body := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+ref+"/answer", map[string]any{"text": "no"}, nil); again.Code != http.StatusConflict || body["code"] != "decision_already_answered" {
		t.Fatalf("second answer = %d %v", again.Code, body)
	}
	if response, _ := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+ref+"/complement", map[string]any{"text": "and tell me"}, nil); response.Code != http.StatusOK {
		t.Fatalf("complement = %d", response.Code)
	}
	_, read := artifactRequest(t, router, http.MethodGet, "/api/decisions/"+ref, nil, &session)
	if answers, _ := read["answers"].([]any); len(answers) != 2 {
		t.Fatalf("session reads its answered card = %v", read)
	}
}

func TestDecisionPromptCardFromSessionQuestion(t *testing.T) {
	session := &database.Session{ID: "sess-q", ProjectID: 3, Name: "refactor"}
	q := &sessionprompt.Question{ID: "q-1", Kind: "permission", Text: "Allow Bash?", ToolName: "Bash", ToolInput: "rm -rf build",
		Options: []sessionprompt.Option{{Index: 1, Label: "Yes"}, {Index: 2, Label: "No", Description: "deny"}}}
	command, fits := decisionPromptCard(session, "web", q)
	if !fits || command.Kind != "choice" || command.DedupeKey != "prompt:q-1" || command.Source != decisionPromptSource {
		t.Fatalf("command = %+v fits=%v", command, fits)
	}
	if len(command.Options) != 2 || command.Options[1].ID != "2" || command.Options[1].Consequence != "deny" {
		t.Fatalf("options = %+v", command.Options)
	}
	if !strings.Contains(command.Context, "rm -rf build") || len([]rune(command.Context)) < 40 || command.Authorizes != "only this call of Bash" {
		t.Fatalf("context = %q authorizes=%q", command.Context, command.Authorizes)
	}
	multi := &sessionprompt.Question{ID: "q-2", Questions: []sessionprompt.SubQuestion{{Text: "a"}, {Text: "b"}}}
	if _, fits := decisionPromptCard(session, "web", multi); fits {
		t.Fatal("a multi-question prompt became a card")
	}
	long := strings.Repeat("a long question ", 20) + "the end?"
	cut := &sessionprompt.Question{ID: "q-4", Text: long, ToolName: "AskUserQuestion",
		Options: []sessionprompt.Option{{Index: 1, Label: "Yes"}, {Index: 2, Label: "No"}}}
	command, fits = decisionPromptCard(session, "web", cut)
	if !fits || !strings.HasSuffix(command.Question, "…") || len([]rune(command.Question)) != 200 {
		t.Fatalf("long question title = %q", command.Question)
	}
	// The web card shows the context's first paragraph as the full title.
	if !strings.HasPrefix(command.Context, oneLine(long)+"\n\nSession ") {
		t.Fatalf("long question context = %q", command.Context)
	}
	free := &sessionprompt.Question{ID: "q-3", Text: "What name?", AcceptsText: true}
	if command, fits := decisionPromptCard(session, "", free); !fits || command.Kind != "open" {
		t.Fatalf("free-text prompt = %+v %v", command, fits)
	}
}

type recordingDecisionInput struct {
	commands []application.SendSessionInputCommand
}

func (r *recordingDecisionInput) SendInput(_ context.Context, command application.SendSessionInputCommand) error {
	r.commands = append(r.commands, command)
	return nil
}

type recordingDecisionAnswerer struct {
	commands []application.AnswerSessionQuestionCommand
}

func (r *recordingDecisionAnswerer) Answer(_ context.Context, command application.AnswerSessionQuestionCommand) (*application.AnswerSessionQuestionResult, error) {
	r.commands = append(r.commands, command)
	return &application.AnswerSessionQuestionResult{}, nil
}

func TestDecisionAnswerIsDeliveredToTheOwningSession(t *testing.T) {
	input, answerer := &recordingDecisionInput{}, &recordingDecisionAnswerer{}
	effects := &decisionEffects{sessions: input, questions: answerer}
	card := application.DecisionCardView{Ref: "D-4", Question: "Drop it?", Authorizes: "dropping that table only",
		Owner: application.DecisionOwner{Type: "session", ID: "sess-a"}, Status: "answered"}
	effects.deliver(context.Background(), application.DecisionChange{Event: application.DecisionEventAnswered, Card: card,
		Answer: &application.DecisionAnswerView{OptionID: "sim", OptionLabel: "Sim", Text: "go"}})
	if len(input.commands) != 1 || input.commands[0].SessionID != "sess-a" || !input.commands[0].RejectIfAwaitingInput {
		t.Fatalf("input = %+v", input.commands)
	}
	text := input.commands[0].Text
	for _, want := range []string{"[OpenPoet decision D-4 answered]", `"Sim"`, `"go"`, "authorizes only: dropping that table only"} {
		if !strings.Contains(text, want) {
			t.Errorf("message lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "\n") {
		t.Errorf("message spans lines: %q", text)
	}

	prompt := card
	prompt.Source, prompt.DedupeKey = decisionPromptSource, "prompt:q-9"
	human := application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "ui"}, Reason: "r", Approved: true}
	effects.deliver(context.Background(), application.DecisionChange{Event: application.DecisionEventAnswered, Card: prompt,
		Answer: &application.DecisionAnswerView{OptionID: "2", OptionLabel: "No"}, Authorization: human})
	if len(answerer.commands) != 1 || answerer.commands[0].QuestionID != "q-9" || answerer.commands[0].Answer.Option != 2 || answerer.commands[0].Authorization.Actor.Type != "user" {
		t.Fatalf("prompt answer = %+v", answerer.commands)
	}
}
