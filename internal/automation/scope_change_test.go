package automation

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/database"
)

func TestScopeCatalogDescribesEveryScopeOnce(t *testing.T) {
	seen := map[Scope]bool{}
	for _, info := range ScopeCatalog() {
		if seen[info.Name] {
			t.Errorf("scope described twice: %s", info.Name)
		}
		seen[info.Name] = true
		if info.Group == "" || info.Description == "" {
			t.Errorf("scope without group or description: %+v", info)
		}
	}
	for _, scope := range coordinatorScopes {
		if !seen[scope] {
			t.Errorf("scope in use is not in the catalog: %s", scope)
		}
	}
}

// TestCapabilityScopesAreGrantable keeps the catalog in step with the scopes
// the capabilities ask for.
func TestCapabilityScopesAreGrantable(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") || file == "scope_catalog.go" {
			continue
		}
		for _, name := range declaredScopeNames(t, file) {
			found++
			if _, ok := knownScopes[Scope(name)]; !ok {
				t.Errorf("%s uses scope %q, which cannot be granted", file, name)
			}
		}
	}
	if found < len(knownScopes) {
		t.Fatalf("found only %d scope names in the source", found)
	}
}

var scopeNamePattern = regexp.MustCompile(`"([a-z_]+:(?:read|write|control|unsafe|ack|grant|self|waived|use|respond|manage|execute|policy|admin|answer))"`)

func declaredScopeNames(t *testing.T, file string) []string {
	t.Helper()
	source, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, match := range scopeNamePattern.FindAllStringSubmatch(string(source), -1) {
		names = append(names, match[1])
	}
	return names
}

func setTestScopes(t *testing.T, db *database.DB, client *database.AutomationClient, scopes ...Scope) {
	t.Helper()
	current, err := db.GetAutomationClient(context.Background(), client.ID)
	if err != nil || current == nil {
		t.Fatalf("client=%v err=%v", current, err)
	}
	set, err := NewScopeSet(scopes...)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := set.MarshalJSON()
	if err := db.ChangeAutomationClientScopes(context.Background(), database.AutomationClientScopeChange{
		ClientID: client.ID, ClientName: client.Name, ActorType: "user", ActorID: "test",
		ScopesBefore: current.Scopes, ScopesAfter: string(after),
	}); err != nil {
		t.Fatal(err)
	}
}

func appendTestEvent(t *testing.T, db *database.DB, id string) {
	t.Helper()
	tx, err := db.BeginTxx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := database.AppendEventOutbox(context.Background(), tx, database.EventOutboxAppend{
		EventID: id, EventType: "test.happened", AggregateType: "task", AggregateID: "1",
		Actor: "user:test", SchemaVersion: 1, PayloadJSON: `{"n":1}`, OccurredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	db.NotifyOutboxAppended()
}

// syncRecorder is a response that can be read while the handler writes it.
type syncRecorder struct {
	http.ResponseWriter
	ctx   context.Context
	wrote chan string
}

func (r *syncRecorder) Write(p []byte) (int, error) {
	select {
	case r.wrote <- string(p):
		return len(p), nil
	case <-r.ctx.Done():
		return 0, r.ctx.Err()
	}
}
func (r *syncRecorder) Flush() {}

func openTestRequest(t *testing.T, handler http.Handler, token, path string) (chan string, chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	request := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	request.RemoteAddr = "127.0.0.1:4000"
	request.Header.Set("Authorization", "Bearer "+token)
	recorder := &syncRecorder{ResponseWriter: httptest.NewRecorder(), ctx: ctx, wrote: make(chan string, 64)}
	done := make(chan struct{})
	go func() { defer close(done); handler.ServeHTTP(recorder, request) }()
	t.Cleanup(func() { // the handler ends before the database closes
		cancel()
		<-done
	})
	return recorder.wrote, done
}

func waitForText(t *testing.T, wrote chan string, want string) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case text := <-wrote:
			if strings.Contains(text, want) {
				return
			}
		case <-timeout:
			t.Fatalf("%q was not written", want)
		}
	}
}

func TestOpenEventStreamEndsWhenScopeIsRemoved(t *testing.T) {
	db := automationTestDB(t)
	provisioned := provisionTestClient(t, db, ScopeEventsRead)
	wrote, done := openTestRequest(t, NewHandler(db), provisioned.Token, "/events/stream")
	waitForText(t, wrote, ": ok")
	appendTestEvent(t, db, "allowed-event")
	waitForText(t, wrote, "allowed-event")

	setTestScopes(t, db, provisioned.Client)
	appendTestEvent(t, db, "refused-event")
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the stream stayed open without the scope")
	}
	close(wrote)
	for text := range wrote {
		if strings.Contains(text, "refused-event") {
			t.Fatalf("event sent without the scope: %s", text)
		}
	}
}

func TestEventLongPollRefusesWhenScopeIsRemovedWhileWaiting(t *testing.T) {
	for name, query := range map[string]string{
		"an event arrives":  "timeout=15",
		"the time runs out": "timeout=3&filter=nothing.",
	} {
		t.Run(name, func(t *testing.T) { testEventLongPollRefusal(t, query) })
	}
}

func testEventLongPollRefusal(t *testing.T, query string) {
	db := automationTestDB(t)
	provisioned := provisionTestClient(t, db, ScopeEventsRead)
	wrote, _ := openTestRequest(t, NewHandler(db), provisioned.Token, "/events/await?"+query)
	// The request is waiting once its consumer cursor exists.
	deadline := time.Now().Add(10 * time.Second)
	for {
		var cursors int
		if err := db.Get(&cursors, "SELECT COUNT(*) FROM event_outbox_consumers"); err != nil {
			t.Fatal(err)
		}
		if cursors > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the long poll did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	setTestScopes(t, db, provisioned.Client)
	appendTestEvent(t, db, "refused-event")
	select {
	case text := <-wrote:
		if !strings.Contains(text, "insufficient_scope") || strings.Contains(text, "refused-event") {
			t.Fatalf("unexpected answer: %s", text)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the long poll did not answer")
	}
}

func TestSessionWaitRefusesWhenScopeIsRemovedWhileWaiting(t *testing.T) {
	db := automationTestDB(t)
	ctx := context.Background()
	provisioned := provisionTestClient(t, db, ScopeSessionsRead)
	project := &database.Project{Name: "p", Path: "/tmp/p", Type: "local"}
	if err := db.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateSession(ctx, &database.Session{ID: "waited-session", ProjectID: project.ID, Status: "running"}); err != nil {
		t.Fatal(err)
	}
	for _, scoped := range []bool{true, false} {
		if !scoped {
			setTestScopes(t, db, provisioned.Client)
		}
		// Straight to the handler: the scope was there when the request came in.
		handler := NewAuthenticator(db).Middleware(http.HandlerFunc((&commandAPI{sessions: db, events: db, waiter: db}).waitForSession))
		request := httptest.NewRequest(http.MethodGet, "/sessions/waited-session/wait?timeout=1", nil)
		routing := chi.NewRouteContext()
		routing.URLParams.Add("id", "waited-session")
		request = request.WithContext(context.WithValue(request.Context(), chi.RouteCtxKey, routing))
		request.RemoteAddr = "127.0.0.1:4000"
		request.Header.Set("Authorization", "Bearer "+provisioned.Token)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if want := map[bool]int{true: http.StatusOK, false: http.StatusForbidden}[scoped]; recorder.Code != want {
			t.Fatalf("scoped=%v: %d %s", scoped, recorder.Code, recorder.Body)
		}
	}
}

// brokenReopenStore fails to reopen a refused command.
type brokenReopenStore struct{ *database.DB }

func (brokenReopenStore) ReopenRefusedAutomationCommand(context.Context, string, int, []byte) (bool, error) {
	return false, errors.New("database is locked")
}

func TestRefusedCommandAsksForARetryWhenItCannotBeReopened(t *testing.T) {
	db := automationTestDB(t)
	provisioned := provisionTestClient(t, db, ScopeTasksRead)
	handler := NewIdempotency(brokenReopenStore{db}, IdempotencyOptions{}).Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusForbidden, "insufficient_scope", "refused", false)
	}))
	for _, want := range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		request := httptest.NewRequest(http.MethodPost, "/commands", strings.NewReader(`{"command_id":"c"}`))
		request.Header.Set("Idempotency-Key", "k1")
		request = request.WithContext(WithActor(request.Context(), Actor{Type: "automation_client", ID: provisioned.Client.ID, ClientID: provisioned.Client.ID}))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != want || strings.Contains(recorder.Body.String(), `"retryable":true`) != (want == http.StatusServiceUnavailable) {
			t.Fatalf("got %d %s, want %d", recorder.Code, recorder.Body, want)
		}
	}
}

func TestCommandRefusedForScopeRunsWithTheSameKeyOnceGranted(t *testing.T) {
	db := automationTestDB(t)
	provisioned := provisionTestClient(t, db, ScopeTasksRead)
	var granted atomic.Bool
	var calls atomic.Int32
	refusal := "insufficient_scope"
	handler := NewIdempotency(db, IdempotencyOptions{}).Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if !granted.Load() {
			writeError(w, http.StatusForbidden, refusal, "refused", false)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "done"})
	}))
	call := func(key string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/commands", bytes.NewReader([]byte(`{"command_id":"c"}`)))
		request.Header.Set("Idempotency-Key", key)
		request = request.WithContext(WithActor(request.Context(), Actor{Type: "automation_client", ID: provisioned.Client.ID, ClientID: provisioned.Client.ID}))
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	if first := call("k1"); first.Code != http.StatusForbidden {
		t.Fatalf("first=%d", first.Code)
	}
	granted.Store(true)
	if second := call("k1"); second.Code != http.StatusOK {
		t.Fatalf("after the grant=%d %s", second.Code, second.Body)
	}
	// A command that ran is still never run again.
	if third := call("k1"); third.Code != http.StatusOK || third.Header().Get("Idempotency-Replayed") != "true" || calls.Load() != 2 {
		t.Fatalf("replay=%d calls=%d", third.Code, calls.Load())
	}
	// Any other refusal keeps its recorded answer.
	granted.Store(false)
	refusal = "project_out_of_scope"
	call("k2")
	granted.Store(true)
	if again := call("k2"); again.Code != http.StatusForbidden || calls.Load() != 3 {
		t.Fatalf("other refusal ran again: %d calls=%d", again.Code, calls.Load())
	}
}
