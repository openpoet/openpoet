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
		r.Post("/decisions/{ref}/decline", api.DeclineDecision)
		r.Post("/decisions/{ref}/open", api.OpenDecision)
		r.Post("/decisions/{ref}/snooze", api.SnoozeDecision)
		r.Post("/decisions/{ref}/answer", api.AnswerDecision)
		r.Post("/decisions/{ref}/complement", api.ComplementDecision)
		r.Post("/decisions/{ref}/request-context", api.RequestDecisionContext)
		r.Post("/decisions/{ref}/skip", api.SkipDecision)
		r.Post("/decisions/{ref}/mark", api.MarkDecision)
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
	// A tool permission is the operator's to answer: it never fits a card.
	permission := &sessionprompt.Question{ID: "q-0", Kind: sessionprompt.KindToolPermission, Text: "Allow Bash?", ToolName: "Bash", ToolInput: "rm -rf build",
		Options: []sessionprompt.Option{{Index: 1, Label: "Yes"}, {Index: 2, Label: "No", Description: "deny"}}}
	if _, fits := decisionPromptCard(session, "web", permission); fits {
		t.Fatal("a tool permission became a card")
	}
	q := &sessionprompt.Question{ID: "q-1", Kind: sessionprompt.KindAskUserQuestion, Text: "Drop the build directory?", ToolName: "AskUserQuestion", ToolInput: "rm -rf build",
		Options: []sessionprompt.Option{{Index: 1, Label: "Yes"}, {Index: 2, Label: "No", Description: "deny"}}}
	command, fits := decisionPromptCard(session, "web", q)
	if !fits || command.Kind != "choice" || command.DedupeKey != "prompt:q-1" || command.Source != decisionPromptSource {
		t.Fatalf("command = %+v fits=%v", command, fits)
	}
	if len(command.Options) != 2 || command.Options[1].ID != "2" || command.Options[1].Consequence != "deny" {
		t.Fatalf("options = %+v", command.Options)
	}
	if strings.Contains(command.Context, "rm -rf build") || len([]rune(command.Context)) < 40 || command.Authorizes != "só esta resposta à pergunta da sessão" {
		t.Fatalf("context = %q authorizes=%q", command.Context, command.Authorizes)
	}
	// A menu that takes no text is a strict choice; one that takes text is not.
	if command.AllowCustomAnswer == nil || *command.AllowCustomAnswer {
		t.Fatalf("a menu without text offers a custom answer: %v", command.AllowCustomAnswer)
	}
	texted := *q
	texted.AcceptsText = true
	if command, _ := decisionPromptCard(session, "web", &texted); command.AllowCustomAnswer == nil || !*command.AllowCustomAnswer {
		t.Fatalf("a question that takes text refuses a custom answer")
	}
	multi := &sessionprompt.Question{ID: "q-2", Kind: sessionprompt.KindAskUserQuestion, Questions: []sessionprompt.SubQuestion{{Text: "a"}, {Text: "b"}}}
	if _, fits := decisionPromptCard(session, "web", multi); fits {
		t.Fatal("a multi-question prompt became a card")
	}
	long := strings.Repeat("a long explanation ", 20) + "ends here. Go on?"
	cut := &sessionprompt.Question{ID: "q-4", Kind: sessionprompt.KindAskUserQuestion, Text: long, ToolName: "AskUserQuestion",
		Options: []sessionprompt.Option{{Index: 1, Label: "Yes"}, {Index: 2, Label: "No"}}}
	command, fits = decisionPromptCard(session, "web", cut)
	if !fits || command.Question != "Go on?" {
		t.Fatalf("long question title = %q", command.Question)
	}
	// The rest of a long question is in the context, whole and said once.
	if want := strings.TrimSuffix(long, " Go on?") + "\n\nA sessão está parada"; !strings.HasPrefix(command.Context, want) {
		t.Fatalf("long question context = %q", command.Context)
	}
	free := &sessionprompt.Question{ID: "q-3", Kind: sessionprompt.KindAskUserQuestion, Text: "What name?", AcceptsText: true}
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
	err      error
}

func (r *recordingDecisionAnswerer) Answer(_ context.Context, command application.AnswerSessionQuestionCommand) (*application.AnswerSessionQuestionResult, error) {
	r.commands = append(r.commands, command)
	if r.err != nil {
		return nil, r.err
	}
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
	// The card's text is a comment on the chosen option, never a reason to
	// refuse a menu that takes no text.
	if !answerer.commands[0].TextIsComment {
		t.Fatal("prompt answer does not mark the card text as a comment")
	}
}

type recordedDelivery struct {
	cardID   string
	delivery string
}

func TestDecisionContextRequestIsDeliveredAsNotAnAnswer(t *testing.T) {
	input, answerer := &recordingDecisionInput{}, &recordingDecisionAnswerer{}
	var deliveries []recordedDelivery
	effects := &decisionEffects{sessions: input, questions: answerer,
		recordDelivery: func(_ context.Context, cardID string, _ time.Time, delivery string) error {
			deliveries = append(deliveries, recordedDelivery{cardID, delivery})
			return nil
		}}
	requestedAt := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	card := application.DecisionCardView{ID: "dc_1", Ref: "D-40", Question: "Qual conta de faturamento?",
		Owner: application.DecisionOwner{Type: "session", ID: "sess-a"}, Status: "snoozed", AwaitingContext: true,
		ContextRequest: &application.DecisionContextRequestView{Text: "Me manda o link do console", RequestedAt: requestedAt}}
	effects.deliverContextRequest(context.Background(), application.DecisionChange{Event: application.DecisionEventContextRequested, Card: card})
	if len(input.commands) != 1 || !input.commands[0].RejectIfAwaitingInput || input.commands[0].SessionID != "sess-a" {
		t.Fatalf("input = %+v", input.commands)
	}
	text := input.commands[0].Text
	for _, want := range []string{"[OpenPoet decision D-40 needs context]", "did NOT decide", `"Me manda o link do console"`, "update_decision D-40 received=true", "authorizes nothing"} {
		if !strings.Contains(text, want) {
			t.Errorf("message lacks %q: %s", want, text)
		}
	}
	if strings.Contains(text, "answered]") || strings.Contains(text, "\n") {
		t.Errorf("message reads as an answer or spans lines: %q", text)
	}
	if len(deliveries) != 1 || deliveries[0].delivery != application.DecisionContextDelivered {
		t.Fatalf("deliveries = %+v", deliveries)
	}

	// A card made from the session's pending question answers it with text.
	prompt := card
	prompt.Source, prompt.DedupeKey = decisionPromptSource, "prompt:q-7"
	effects.deliverContextRequest(context.Background(), application.DecisionChange{Event: application.DecisionEventContextRequested, Card: prompt})
	if len(answerer.commands) != 1 || answerer.commands[0].QuestionID != "q-7" || answerer.commands[0].Answer.Option != 0 ||
		!strings.Contains(answerer.commands[0].Answer.Text, "NOT my answer") || !strings.Contains(answerer.commands[0].Answer.Text, "ask me the same question again") {
		t.Fatalf("prompt context request = %+v", answerer.commands)
	}
	answerer.err = context.DeadlineExceeded
	effects.deliverContextRequest(context.Background(), application.DecisionChange{Event: application.DecisionEventContextRequested, Card: prompt})
	if last := deliveries[len(deliveries)-1]; last.delivery != application.DecisionContextFailed {
		t.Fatalf("failed delivery recorded as %+v", last)
	}

	// An answer to a returned prompt card whose question is gone is typed.
	before := len(input.commands)
	prompt.Status = "answered"
	effects.deliver(context.Background(), application.DecisionChange{Event: application.DecisionEventAnswered, Card: prompt,
		Answer: &application.DecisionAnswerView{OptionID: "1", OptionLabel: "Sim"}})
	if len(input.commands) != before+1 || !strings.Contains(input.commands[before].Text, "[OpenPoet decision D-40 answered]") {
		t.Fatalf("fallback answer = %+v", input.commands[before:])
	}
}

func TestDecisionPromptTakesContextRequest(t *testing.T) {
	session := &database.Session{ID: "sess-q", ProjectID: 3, Name: "refactor"}
	ask := &sessionprompt.Question{ID: "q-1", Kind: sessionprompt.KindAskUserQuestion, Text: "Which DB?", AcceptsText: true,
		Options: []sessionprompt.Option{{Index: 1, Label: "Postgres"}, {Index: 2, Label: "SQLite"}}}
	if command, _ := decisionPromptCard(session, "web", ask); command.NoContextRequest {
		t.Fatal("AskUserQuestion does not take a context request")
	}
	plan := &sessionprompt.Question{ID: "q-2", Kind: sessionprompt.KindPlanApproval, Text: "The plan", AcceptsText: true,
		Options: []sessionprompt.Option{{Index: 1, Label: "Approve"}, {Index: 2, Label: "Keep planning"}}}
	if command, _ := decisionPromptCard(session, "web", plan); command.NoContextRequest {
		t.Fatal("a plan approval does not take a context request")
	}
	noText := &sessionprompt.Question{ID: "q-3", Kind: sessionprompt.KindAskUserQuestion, Text: "Which one?",
		Options: []sessionprompt.Option{{Index: 1, Label: "Yes"}, {Index: 2, Label: "No"}}}
	if command, _ := decisionPromptCard(session, "web", noText); !command.NoContextRequest {
		t.Fatal("a question without text takes a context request")
	}
}

func TestDecisionContextSkipAndMarkRoutes(t *testing.T) {
	api, router := decisionTestRouter(t)
	ctx := context.Background()
	project := &database.Project{Name: "decisions", Path: "/tmp/decisions", Type: "local", Backend: "claude_code", BackendConfig: "{}"}
	if err := api.db.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	if err := api.db.CreateSession(ctx, &database.Session{ID: "sess-ctx", ProjectID: project.ID, Status: "running", Name: "s", StartTime: time.Now()}); err != nil {
		t.Fatal(err)
	}
	session := application.Actor{Type: "session", ID: "sess-ctx"}
	refs := []string{}
	for _, question := range []string{"Which billing account?", "Which region?"} {
		created, body := artifactRequest(t, router, http.MethodPost, "/api/decisions", map[string]any{
			"question": question, "context": "Context long enough for the card, with what is at stake and the options.",
			"kind": "open", "urgency": "today", "effort": "quick", "dedupe_key": question,
		}, &session)
		if created.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", created.Code, created.Body.String())
		}
		refs = append(refs, body["card"].(map[string]any)["ref"].(string))
	}
	if response, body := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+refs[0]+"/request-context", map[string]any{"text": "link?"}, &session); response.Code != http.StatusForbidden || body["code"] != "decision_human_only" {
		t.Fatalf("session asked for context: %d %v", response.Code, body)
	}
	response, body := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+refs[0]+"/request-context", map[string]any{"text": "Send me the console link", "from_audio": true}, nil)
	if response.Code != http.StatusOK || body["status"] != "snoozed" || body["awaiting_context"] != true {
		t.Fatalf("request context = %d %v", response.Code, body)
	}
	received := true
	if response, body := artifactRequest(t, router, http.MethodPatch, "/api/decisions/"+refs[0], map[string]any{"received": received}, &session); response.Code != http.StatusOK || body["status"] != "snoozed" {
		t.Fatalf("received = %d %v", response.Code, body)
	}
	if response, body := artifactRequest(t, router, http.MethodPatch, "/api/decisions/"+refs[0], map[string]any{
		"link": "https://console.example.com/billing", "context_reply": "Here is the link; create the account and tell me its id.",
	}, &session); response.Code != http.StatusOK || body["status"] != "queued" || body["link"] != "https://console.example.com/billing" {
		t.Fatalf("returned = %d %v", response.Code, body)
	}
	if next, desk := artifactRequest(t, router, http.MethodPost, "/api/decisions/next", map[string]any{"deck": "all"}, nil); next.Code != http.StatusOK || desk["card"].(map[string]any)["ref"] != refs[0] {
		t.Fatalf("next = %d %v", next.Code, desk)
	}
	skipped, result := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+refs[0]+"/skip", map[string]any{}, nil)
	if skipped.Code != http.StatusOK || result["skipped"].(map[string]any)["skip_count"] != float64(1) ||
		result["desk"].(map[string]any)["card"].(map[string]any)["ref"] != refs[1] {
		t.Fatalf("skip = %d %v", skipped.Code, result)
	}
	if response, body := artifactRequest(t, router, http.MethodPost, "/api/decisions/"+refs[1]+"/mark", map[string]any{"important": true}, nil); response.Code != http.StatusOK || body["important"] != true {
		t.Fatalf("mark = %d %v", response.Code, body)
	}
	_, desk := artifactRequest(t, router, http.MethodGet, "/api/decisions/desk", nil, nil)
	if decks, _ := desk["decks"].([]any); len(decks) < 6 {
		t.Fatalf("decks = %v", desk["decks"])
	}
	if _, listed := artifactRequest(t, router, http.MethodGet, "/api/decisions?deck=skipped", nil, nil); len(listed["cards"].([]any)) != 1 {
		t.Fatalf("skipped deck = %v", listed)
	}
}
