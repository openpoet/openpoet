package handlers

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/deciqueue"
)

// Every card says where it comes from, from OpenPoet's records: an agent of an
// automation client by the name kept for it (editable), a session by its
// project, its title (a date when nobody named it) and its task, an artifact
// question by its artifact, and a card whose session is gone by the copy kept
// while it existed. Never an id.
func TestDeciQueueCardOrigin(t *testing.T) {
	t.Setenv(application.PublicBaseURLEnv, "https://openpoet.example.com")
	api, _ := deciqueueTestRouter(t)
	ctx := context.Background()
	service := api.deciqueueDecisions()
	project := &database.Project{Name: "Site", Path: t.TempDir(), Type: "local"}
	if err := api.db.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 12, 15, 36, 51, 0, time.Local)
	if err := api.db.CreateSession(ctx, &database.Session{ID: "sess-plain", ProjectID: project.ID, Status: "running", Name: "Site (15:36:51)", StartTime: start}); err != nil {
		t.Fatal(err)
	}
	task := &database.ProjectTask{ProjectID: project.ID, Title: "Login com Google", Status: "in_progress", Priority: "medium"}
	if err := api.db.CreateTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := api.db.CreateSession(ctx, &database.Session{ID: "sess-task", ProjectID: project.ID, Status: "running", Name: "Task: Login com Google",
		TaskID: sql.NullInt64{Int64: task.ID, Valid: true}, StartTime: start}); err != nil {
		t.Fatal(err)
	}
	if err := api.db.CreateSession(ctx, &database.Session{ID: "sess-gone", ProjectID: project.ID, Status: "running", Name: "Revisão do contrato", StartTime: start}); err != nil {
		t.Fatal(err)
	}
	if err := api.db.CreateArtifact(ctx, &database.Artifact{ID: "a1b2c3d4", SessionID: "sess-plain", Title: "Plano de publicação", CreatedBy: "session:sess-plain"},
		&database.ArtifactVersion{Format: "html", Content: "<p>plano</p>", CreatedBy: "session:sess-plain"}); err != nil {
		t.Fatal(err)
	}

	auth := application.ActionAuthorization{Actor: application.Actor{Type: "user", ID: "local"}, Reason: "test", Approved: true, ApprovedBy: "local"}
	create := func(owner application.DecisionOwner, extra func(*application.CreateDecisionCommand)) application.DecisionCardView {
		t.Helper()
		command := application.CreateDecisionCommand{
			Owner: owner, Question: "Sigo com o plano?", Context: "O plano está escrito e revisado; falta só a sua confirmação.",
			Kind: "yes_no", Urgency: "whenever", Effort: "quick", Authorization: auth,
		}
		if extra != nil {
			extra(&command)
		}
		result, err := service.Create(ctx, command)
		if err != nil {
			t.Fatal(err)
		}
		return result.Card
	}
	origin := func(view application.DecisionCardView) deciqueue.Card {
		t.Helper()
		got, err := service.Get(ctx, application.DecisionRef{ID: view.ID})
		if err != nil {
			t.Fatal(err)
		}
		return api.deciqueueCardOf(ctx, *got)
	}

	// An agent of an automation client: its slug with a capital, kept and editable.
	ana := origin(create(application.DecisionOwner{Type: application.DecisionOwnerAutomationClient, ID: "client-a", Agent: "ana"}, nil))
	if o := ana.Origin; o == nil || o.Kind != "agent" || o.Agent != "Ana" || o.Project != "" || ana.Owner != "Ana" {
		t.Fatalf("agent origin = %+v owner %q", ana.Origin, ana.Owner)
	}
	// The client announces "João"; a person later edits it, and an announcement no longer replaces that.
	joao := create(application.DecisionOwner{Type: application.DecisionOwnerAutomationClient, ID: "client-a", Agent: "joao"}, func(c *application.CreateDecisionCommand) {
		c.AgentName, c.OriginLabel, c.OriginRef = "João", "Task do cliente: revisar contratos", "session:sess-task:q1"
	})
	if o := origin(joao).Origin; o.Agent != "João" || o.Label != "Task do cliente: revisar contratos" ||
		o.Project != "Site" || o.Task != "Login com Google" || o.Session != "" || o.URL != "https://openpoet.example.com/app/session/sess-task" {
		t.Fatalf("agent on a session = %+v", o)
	}
	if err := api.db.SetDecisionAgentName(ctx, "client-a", "joao", "João Pedro"); err != nil {
		t.Fatal(err)
	}
	create(application.DecisionOwner{Type: application.DecisionOwnerAutomationClient, ID: "client-a", Agent: "joao"}, func(c *application.CreateDecisionCommand) {
		c.AgentName, c.Question = "Joao", "Outra pergunta?"
	})
	if o := origin(joao).Origin; o.Agent != "João Pedro" {
		t.Fatalf("an edited name was replaced: %+v", o)
	}

	// A session nobody named: the project and the date; its artifact question names the artifact.
	plain := origin(create(application.DecisionOwner{Type: application.DecisionOwnerSession, ID: "sess-plain"}, func(c *application.CreateDecisionCommand) {
		c.Kind, c.ArtifactID, c.ReadMinutes = "read", "a1b2c3d4", 3
	}))
	// The last day the clock said 15:36:51 before the card, whatever today is.
	last := time.Now()
	if at := time.Date(last.Year(), last.Month(), last.Day(), 15, 36, 51, 0, time.Local); at.After(last) {
		last = last.AddDate(0, 0, -1)
	}
	wantSession := "Sessão de " + last.Format("02/01") + ", 15:36"
	if o := plain.Origin; o.Kind != "session" || o.Project != "Site" || o.Session != wantSession || o.Artifact != "Plano de publicação" || plain.Owner != "Site" {
		t.Fatalf("session origin = %+v owner %q", plain.Origin, plain.Owner)
	}

	// A session whose card outlives it: the copy says where it came from.
	gone := create(application.DecisionOwner{Type: application.DecisionOwnerSession, ID: "sess-gone"}, nil)
	if o := origin(gone).Origin; o.Session != "Revisão do contrato" {
		t.Fatalf("named session = %+v", o)
	}
	if _, err := api.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = 'sess-gone'`); err != nil {
		t.Fatal(err)
	}
	if o := origin(gone).Origin; o.Project != "Site" || o.Session != "Revisão do contrato" || o.URL != "" {
		t.Fatalf("session gone = %+v", o)
	}

	// A person's card: a person, no id anywhere.
	mine := origin(create(application.DecisionOwner{Type: application.DecisionOwnerUser, ID: "local"}, nil))
	if mine.Origin.Kind != "person" || mine.Owner != "" {
		t.Fatalf("person origin = %+v owner %q", mine.Origin, mine.Owner)
	}

	// The names can be listed and edited over the API; only a person edits them.
	listed := httptestCall(t, api.ListDecisionAgentNames, http.MethodGet, nil, nil)
	if listed.Code != http.StatusOK {
		t.Fatalf("list = %d", listed.Code)
	}
	if denied := httptestCall(t, api.SetDecisionAgentName, http.MethodPut, map[string]any{"owner_id": "client-a", "slug": "ana", "display_name": "Lena"},
		&application.Actor{Type: "session", ID: "sess-plain"}); denied.Code != http.StatusForbidden {
		t.Fatalf("a session edited a name: %d", denied.Code)
	}
	if ok := httptestCall(t, api.SetDecisionAgentName, http.MethodPut, map[string]any{"owner_id": "client-a", "slug": "ana", "display_name": "Ana Souza"},
		&application.Actor{Type: "user", ID: platformUIActorID}); ok.Code != http.StatusNoContent {
		t.Fatalf("edit = %d %s", ok.Code, ok.Body.String())
	}
	if name, _ := api.db.DecisionAgentDisplayName(ctx, "client-a", "ana"); name != "Ana Souza" {
		t.Fatalf("edited name = %q", name)
	}
}

func TestSessionTitle(t *testing.T) {
	start := time.Date(2026, 12, 12, 15, 36, 0, 0, time.Local)
	for _, c := range []struct{ name, task, want string }{
		{"OpenPoet (15:36:51)", "", "Sessão de 12/12, 15:36"},
		{"", "", "Sessão de 12/12, 15:36"},
		{"OpenPoet · 12/12 15:36", "", "Sessão de 12/12, 15:36"},
		{"Task: Login", "Login", ""},
		{"Revisão do contrato", "", "Revisão do contrato"},
		{"Revisão do contrato", "Login", "Revisão do contrato"},
	} {
		if got := sessionTitle(c.name, start, c.task); got != c.want {
			t.Errorf("sessionTitle(%q, %q) = %q, want %q", c.name, c.task, got, c.want)
		}
	}
	if got := sessionStarted("Loja · 31/12 22:14", start, time.Date(2027, 1, 2, 9, 0, 0, 0, time.Local)); !got.Equal(time.Date(2026, 12, 31, 22, 14, 0, 0, time.Local)) {
		t.Errorf("sessionStarted (last year) = %v", got)
	}
	// A resumed session's start_time is the restart; the name keeps when it began.
	restart := time.Date(2026, 12, 13, 13, 12, 0, 0, time.Local)
	cardMade := time.Date(2026, 12, 13, 1, 20, 0, 0, time.Local)
	if got := sessionStarted("Loja (22:14:00)", restart, cardMade); !got.Equal(time.Date(2026, 12, 12, 22, 14, 0, 0, time.Local)) {
		t.Errorf("sessionStarted (before midnight) = %v", got)
	}
	if got := sessionStarted("Loja (00:30:05)", restart, cardMade); !got.Equal(time.Date(2026, 12, 13, 0, 30, 5, 0, time.Local)) {
		t.Errorf("sessionStarted (same day) = %v", got)
	}
	if got := sessionStarted("Revisão", restart, cardMade); !got.Equal(restart) {
		t.Errorf("a named session keeps start_time: %v", got)
	}
	if got := sessionOfOriginRef("session:abc-1:q2"); got != "abc-1" {
		t.Errorf("sessionOfOriginRef = %q", got)
	}
	if got := sessionOfOriginRef("ain:4634"); got != "" {
		t.Errorf("sessionOfOriginRef(ain) = %q", got)
	}
}

func httptestCall(t *testing.T, handler http.HandlerFunc, method string, body any, actor *application.Actor) *httptest.ResponseRecorder {
	t.Helper()
	recorder, _ := artifactRequest(t, handler, method, "/api/decisions/agent-names", body, actor)
	return recorder
}
