package session

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"openpoet/internal/database"
	"openpoet/internal/monitoring"
)

type recordingSender struct {
	mu       sync.Mutex
	subjects []string
}

func (r *recordingSender) Publish(kind string, inc monitoring.Incident) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	word := map[string]string{monitoring.KindOpened: "ALERTA", monitoring.KindResolved: "NORMALIZOU"}[kind]
	r.subjects = append(r.subjects, "[openpoet] "+word+" "+inc.Component+": "+inc.Summary)
	return nil
}

func (r *recordingSender) sent() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.subjects...)
}

type erroringRunner struct {
	fakeRunner
	err error
}

func (e *erroringRunner) Wait() error { return e.err }

func installTestMonitor(t *testing.T) (*monitoring.Monitor, *recordingSender, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	s := &recordingSender{}
	m := monitoring.New(monitoring.Config{Publisher: s, Now: func() time.Time { return now }})
	monitoring.SetDefault(m)
	t.Cleanup(func() { monitoring.SetDefault(nil) })
	return m, s, &now
}

func newMonitoredSession(t *testing.T, m *Manager, db *database.DB, id string, backend BackendType) *database.Session {
	t.Helper()
	ctx := context.Background()
	project := &database.Project{Name: "demo-" + id, Path: "/home/dev/p", Type: "local", Backend: string(backend)}
	if err := db.CreateProject(ctx, project); err != nil {
		t.Fatal(err)
	}
	sess := &database.Session{ID: id, ProjectID: project.ID, Status: "starting", StartTime: time.Now(), Backend: string(backend)}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	return sess
}

// A session that cannot start was only an error row; now it is an alert,
// and a sign-in failure is filed under login.
func TestFailSessionRaisesBackendAndLoginAlerts(t *testing.T) {
	mon, sender, now := installTestMonitor(t)
	mgr, db := newExitTestManager(t)
	ctx := context.Background()

	a := newMonitoredSession(t, mgr, db, "start-fail", BackendCodex)
	_ = mgr.failSession(ctx, a.ID, errors.New("failed to start runner: failed to start command: EOF"))
	b := newMonitoredSession(t, mgr, db, "login-fail", BackendAntigravity)
	_ = mgr.failSession(ctx, b.ID, errors.New("failed to start remote runner: Antigravity is not signed in (acp error -32603)"))

	*now = now.Add(time.Minute)
	mon.Evaluate()
	got := strings.Join(sender.sent(), "\n")
	if !strings.Contains(got, "[openpoet] ALERTA backend: sessão codex não subiu (projeto demo-start-fail)") {
		t.Fatalf("no backend alert:\n%s", got)
	}
	if !strings.Contains(got, "[openpoet] ALERTA login: login do CLI antigravity ausente ou expirado (projeto demo-login-fail)") {
		t.Fatalf("no login alert:\n%s", got)
	}

	// The next session of the same backend and project that starts heals
	// the backend incident.
	c := newMonitoredSession(t, mgr, db, "start-ok", BackendCodex)
	c.ProjectID = a.ProjectID
	if _, err := db.ExecContext(ctx, "UPDATE sessions SET project_id = ? WHERE id = ?", a.ProjectID, c.ID); err != nil {
		t.Fatal(err)
	}
	mgr.monitorStarted(c.ID)
	*now = now.Add(6 * time.Minute)
	mon.Evaluate()
	if s := sender.sent(); !strings.HasPrefix(s[len(s)-1], "[openpoet] NORMALIZOU backend: ") {
		t.Fatalf("backend incident not normalized: %v", s)
	}
}

// A running session that dies with an error alerts; when its screen ends
// asking for a login, the alert is a login one.
func TestSessionErrorExitAlerts(t *testing.T) {
	mon, sender, now := installTestMonitor(t)
	mgr, db := newExitTestManager(t)

	sess := newMonitoredSession(t, mgr, db, "dies", BackendClaudeCode)
	rs := &runningSession{session: sess, runner: &erroringRunner{err: errors.New("exit status 1")}, cancel: func() {}}
	mgr.mu.Lock()
	mgr.sessions[sess.ID] = rs
	mgr.mu.Unlock()
	mgr.monitorSession(sess.ID, rs)

	login := newMonitoredSession(t, mgr, db, "needs-login", BackendClaudeCode)
	mgr.monitorSessionError(login.ID, "agent process exited: exit status 1", "some output\nInvalid API key · Please run /login\n")

	stopped := newMonitoredSession(t, mgr, db, "user-stop", BackendClaudeCode)
	rs2 := &runningSession{session: stopped, runner: &erroringRunner{err: errors.New("signal: killed")}, cancel: func() {}, userStopped: true}
	mgr.monitorSession(stopped.ID, rs2)

	*now = now.Add(time.Minute)
	mon.Evaluate()
	got := sender.sent()
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "[openpoet] ALERTA sessão: sessão claude_code terminou com erro (projeto demo-dies)") {
		t.Fatalf("no session alert: %v", got)
	}
	if !strings.Contains(joined, "[openpoet] ALERTA login: login do CLI claude_code parece expirado") {
		t.Fatalf("no login alert: %v", got)
	}
	if strings.Contains(joined, "user-stop") || len(got) != 2 {
		t.Fatalf("a user stop must not alert: %v", got)
	}
}

// Antigravity's MCP warning is matched in the log; a later session of the
// same project that started without it heals the incident, the session that
// reported it does not.
func TestAntigravityMCPIncidentHealsOnCleanStart(t *testing.T) {
	mon, sender, now := installTestMonitor(t)
	mgr, db := newExitTestManager(t)
	monitoring.SetSessionScope(func(id string) (monitoring.SessionScope, bool) {
		return mgr.MonitorScope(context.Background(), id)
	})
	t.Cleanup(func() {
		monitoring.SetSessionScope(func(string) (monitoring.SessionScope, bool) { return monitoring.SessionScope{}, false })
	})

	bad := newMonitoredSession(t, mgr, db, "agy-bad", BackendAntigravity)
	tap := &monitoring.LogTap{Monitor: monitoring.Default}
	tap.Classify("[antigravity] agy-bad: MCP servers agy acp cannot reach (HTTP, or local to OpenPoet on a remote project) were not passed: openpoet")
	mgr.monitorStarted(bad.ID)
	*now = now.Add(time.Minute)
	mon.Evaluate()
	if s := sender.sent(); len(s) != 1 || !strings.HasPrefix(s[0], "[openpoet] ALERTA mcp: MCP não carregado na sessão Antigravity: openpoet (projeto demo-agy-bad)") {
		t.Fatalf("got %v", s)
	}
	*now = now.Add(10 * time.Minute)
	mon.Evaluate()
	if s := sender.sent(); len(s) != 1 {
		t.Fatalf("the failing session healed its own incident: %v", s)
	}

	good := newMonitoredSession(t, mgr, db, "agy-good", BackendAntigravity)
	if _, err := db.ExecContext(context.Background(), "UPDATE sessions SET project_id = ? WHERE id = ?", bad.ProjectID, good.ID); err != nil {
		t.Fatal(err)
	}
	mgr.monitorStarted(good.ID)
	*now = now.Add(6 * time.Minute)
	mon.Evaluate()
	if s := sender.sent(); len(s) != 2 || !strings.HasPrefix(s[1], "[openpoet] NORMALIZOU mcp: ") {
		t.Fatalf("got %v", s)
	}
}
