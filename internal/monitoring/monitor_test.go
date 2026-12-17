package monitoring

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type fakeSender struct {
	mu       sync.Mutex
	subjects []string
	bodies   []string
	fail     error
}

func (f *fakeSender) Send(subject, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	f.subjects = append(f.subjects, subject)
	f.bodies = append(f.bodies, body)
	return nil
}

func (f *fakeSender) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.subjects...)
}

func newTestMonitor(t *testing.T) (*Monitor, *fakeSender, *fakeClock) {
	t.Helper()
	clock := &fakeClock{t: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)}
	s := &fakeSender{}
	m := New(Config{Sender: s, Now: clock.Now, StatePath: filepath.Join(t.TempDir(), "state.json"), Instance: "test"})
	return m, s, clock
}

func mcpEv(session string) Event {
	return Event{Component: "mcp", Key: "antigravity:4", Severity: SeverityAlert,
		Summary: "MCP não carregado na sessão Antigravity: openpoet", SessionID: session, Resolution: ResolveOnSignal}
}

func TestAlertOnceThenNormalizedAfterSignal(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	m.Report(mcpEv("s1"))
	m.Evaluate()
	if len(s.sent()) != 0 {
		t.Fatalf("alert sent inside the gather window: %v", s.sent())
	}
	clock.Add(21 * time.Second)
	m.Report(mcpEv("s2")) // repeat: counts, no new mail
	m.Evaluate()
	m.Report(mcpEv("s3"))
	clock.Add(time.Minute)
	m.Evaluate()
	got := s.sent()
	if len(got) != 1 || got[0] != "[openpoet] ALERTA mcp: MCP não carregado na sessão Antigravity: openpoet" {
		t.Fatalf("want exactly one ALERTA, got %v", got)
	}
	if !strings.Contains(s.bodies[0], "ocorrências: 2") {
		t.Fatalf("body lacks the count: %s", s.bodies[0])
	}

	m.ResolveUnlessSession("mcp", "antigravity:4", "s3") // the failing session itself heals nothing
	clock.Add(10 * time.Minute)
	m.Evaluate()
	if len(s.sent()) != 1 {
		t.Fatalf("resolved by the session that reported it: %v", s.sent())
	}
	m.ResolveUnlessSession("mcp", "antigravity:4", "s4")
	clock.Add(4 * time.Minute)
	m.Evaluate()
	if len(s.sent()) != 1 {
		t.Fatalf("NORMALIZOU before the hold window: %v", s.sent())
	}
	clock.Add(2 * time.Minute)
	m.Evaluate()
	got = s.sent()
	if len(got) != 2 || !strings.HasPrefix(got[1], "[openpoet] NORMALIZOU mcp: ") {
		t.Fatalf("want NORMALIZOU, got %v", got)
	}
	clock.Add(time.Hour)
	m.Evaluate()
	if len(s.sent()) != 2 {
		t.Fatalf("extra mail after close: %v", s.sent())
	}
}

func TestRelapseWhileResolvingSendsNothing(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	m.Report(mcpEv("s1"))
	clock.Add(30 * time.Second)
	m.Evaluate()
	m.Resolve("mcp", "antigravity:4")
	clock.Add(time.Minute)
	m.Report(mcpEv("s2"))
	clock.Add(10 * time.Minute)
	m.Evaluate()
	if got := s.sent(); len(got) != 1 {
		t.Fatalf("relapse produced mail: %v", got)
	}
}

func TestHealedInsideGatherWindowIsSilent(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	m.Report(mcpEv("s1"))
	m.Resolve("mcp", "antigravity:4")
	clock.Add(time.Hour)
	m.Evaluate()
	if got := s.sent(); len(got) != 0 {
		t.Fatalf("silent heal sent mail: %v", got)
	}
}

func TestQuietIncidentNormalizes(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	m.Report(Event{Component: "http", Key: "5xx:GET /api/x", Summary: "3 respostas 5xx"})
	clock.Add(time.Minute)
	m.Evaluate()
	clock.Add(28 * time.Minute)
	m.Evaluate()
	if len(s.sent()) != 1 {
		t.Fatalf("closed before quiet window: %v", s.sent())
	}
	clock.Add(time.Minute)
	m.Evaluate()
	got := s.sent()
	if len(got) != 2 || got[1] != "[openpoet] NORMALIZOU http: 3 respostas 5xx" {
		t.Fatalf("got %v", got)
	}
}

func TestGroupingAndHourlyBudget(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	m.cfg.MaxMailsPerHour = 2
	for i, k := range []string{"a", "b", "c"} {
		m.Report(Event{Component: "sessão", Key: k, Summary: "sessão " + k})
		_ = i
	}
	clock.Add(time.Second) // the session incidents came first
	m.Report(Event{Component: "backend", Key: "x", Summary: "backend x"})
	m.Report(Event{Component: "login", Key: "y", Summary: "login y"})
	clock.Add(time.Minute)
	m.Evaluate()
	got := s.sent()
	if len(got) != 2 {
		t.Fatalf("budget of 2 not respected: %v", got)
	}
	grouped := false
	for _, g := range got {
		if strings.HasPrefix(g, "[openpoet] ALERTA sessão: 3 incidentes") {
			grouped = true
		}
	}
	if !grouped {
		t.Fatalf("three incidents of one component not grouped: %v", got)
	}
	// The third component waits for the budget, then goes out.
	clock.Add(61 * time.Minute)
	m.Report(Event{Component: "login", Key: "y", Summary: "login y"}) // still happening
	m.Evaluate()
	if got := s.sent(); len(got) < 3 {
		t.Fatalf("held alert never sent: %v", got)
	}
}

func TestLowSeverityOnlyRecorded(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	m.Report(Event{Component: "log", Severity: SeverityError, Summary: "x failed"})
	m.Report(Event{Component: "log", Severity: SeverityWarning, Summary: "y warning"})
	clock.Add(time.Hour)
	m.Evaluate()
	inc, recent := m.Snapshot()
	if len(s.sent()) != 0 || len(inc) != 0 || len(recent) != 2 {
		t.Fatalf("mails=%v incidents=%d recent=%d", s.sent(), len(inc), len(recent))
	}
}

func TestFailedSendRetriesAndStatePersists(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	s.fail = errors.New("smtp down")
	m.Report(mcpEv("s1"))
	clock.Add(time.Minute)
	m.Evaluate()
	s.fail = nil
	// A restart: a new monitor on the same state file keeps the incident.
	m2 := New(Config{Sender: s, Now: clock.Now, StatePath: m.cfg.StatePath})
	clock.Add(time.Minute)
	m2.Evaluate()
	if got := s.sent(); len(got) != 0 {
		t.Fatalf("failed mail retried before the backoff: %v", got)
	}
	clock.Add(5 * time.Minute)
	m2.Evaluate()
	if got := s.sent(); len(got) != 1 {
		t.Fatalf("alert not retried after failure/restart: %v", got)
	}
	m3 := New(Config{Sender: s, Now: clock.Now, StatePath: m.cfg.StatePath})
	m3.Report(mcpEv("s2"))
	clock.Add(time.Minute)
	m3.Evaluate()
	if got := s.sent(); len(got) != 1 {
		t.Fatalf("restart re-alerted an open incident: %v", got)
	}
}

func TestSendTestBypassesDedupe(t *testing.T) {
	m, s, _ := newTestMonitor(t)
	for i := 0; i < 2; i++ {
		if err := m.SendTest("nota"); err != nil {
			t.Fatal(err)
		}
	}
	got := s.sent()
	if len(got) != 2 || !strings.HasPrefix(got[0], "[openpoet] TESTE ") {
		t.Fatalf("got %v", got)
	}
}

func TestLogTapKnownMCPRule(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	SetSessionScope(func(id string) (SessionScope, bool) {
		return SessionScope{ProjectID: "4", ProjectName: "demo", Backend: "antigravity"}, id == "abc"
	})
	defer SetSessionScope(func(string) (SessionScope, bool) { return SessionScope{}, false })
	tap := &LogTap{Monitor: func() *Monitor { return m }, Now: clock.Now}
	tap.Classify("2026/12/17 10:00:00 [antigravity] abc: MCP servers agy acp cannot reach (HTTP, or local to OpenPoet on a remote project) were not passed: openpoet")
	clock.Add(time.Minute)
	m.Evaluate()
	got := s.sent()
	if len(got) != 1 || got[0] != "[openpoet] ALERTA mcp: MCP não carregado na sessão Antigravity: openpoet (projeto demo)" {
		t.Fatalf("got %v", got)
	}
	inc, _ := m.Snapshot()
	if inc[0].ID != "mcp:antigravity:4" || inc[0].SessionID != "abc" {
		t.Fatalf("incident %+v", inc[0])
	}
}

func TestLogTapClassifiesAndBursts(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	tap := &LogTap{Monitor: func() *Monitor { return m }, Now: clock.Now, BurstCount: 3}
	tap.Classify("2026/12/17 10:00:00 [Session] failed to persist workspace for 1234abcd: disk full")
	tap.Classify("2026/12/17 10:00:00 Warning: something odd")
	tap.Classify("2026/12/17 10:00:00 [DB] Migration v76: sessions: add error_reason so an errored session explains itself - OK")
	tap.Classify("2026/12/17 10:00:00 [NotifService] Send called: body=\"the agent said panic: no\"")
	clock.Add(time.Minute)
	m.Evaluate()
	if len(s.sent()) != 0 {
		t.Fatalf("single lines mailed: %v", s.sent())
	}
	_, recent := m.Snapshot()
	if len(recent) != 2 || recent[0].Severity != SeverityError || recent[0].Component != "log/session" || recent[1].Severity != SeverityWarning {
		t.Fatalf("recent %+v", recent)
	}
	tap.Classify("[Session] failed to persist workspace for 99999999: disk full")
	tap.Classify("[Session] failed to persist workspace for 77777777: disk full")
	clock.Add(time.Minute)
	m.Evaluate()
	if got := s.sent(); len(got) != 1 || !strings.HasPrefix(got[0], "[openpoet] ALERTA log: erro repetido 3 vezes") {
		t.Fatalf("burst: %v", got)
	}
	tap.Classify("panic: runtime error: index out of range")
	clock.Add(time.Minute)
	m.Evaluate()
	if got := s.sent(); len(got) != 2 || !strings.HasPrefix(got[1], "[openpoet] ALERTA servidor: panic no log") {
		t.Fatalf("panic: %v", got)
	}
}

func TestLogTapWriteIsAsync(t *testing.T) {
	m, _, _ := newTestMonitor(t)
	tap := &LogTap{Monitor: func() *Monitor { return m }}
	if _, err := tap.Write([]byte("[x] failed one\n[x] fai")); err != nil {
		t.Fatal(err)
	}
	tap.Write([]byte("led two\n"))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, r := m.Snapshot(); len(r) == 2 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, r := m.Snapshot()
	t.Fatalf("lines not classified: %+v", r)
}

func TestHTTPWatchPanicAnd5xxBurst(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	h := &HTTPWatch{Monitor: func() *Monitor { return m }, Now: clock.Now}
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	r.Use(h.Middleware)
	r.Get("/boom", func(http.ResponseWriter, *http.Request) { panic("kaput") })
	r.Get("/items/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	r.Get("/ok", func(w http.ResponseWriter, _ *http.Request) {})

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest("GET", "/boom", nil))
	if rec.Code != 500 {
		t.Fatalf("Recoverer did not answer 500: %d", rec.Code)
	}
	for i := 0; i < 2; i++ {
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/items/"+string(rune('1'+i)), nil))
	}
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/ok", nil))
	clock.Add(time.Minute)
	m.Evaluate()
	if got := s.sent(); len(got) != 1 || !strings.Contains(got[0], "ALERTA http: panic em GET /boom: kaput") {
		t.Fatalf("after panic and two 5xx: %v", got)
	}
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/items/9", nil))
	clock.Add(time.Minute)
	m.Evaluate()
	got := s.sent()
	if len(got) != 2 || got[1] != "[openpoet] ALERTA http: 3 respostas 5xx em 5m0s em GET /items/{id}" {
		t.Fatalf("burst on one route pattern: %v", got)
	}
}

func TestCheckPreviousRun(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	marker := filepath.Join(t.TempDir(), "x.db-running")
	CheckPreviousRun(m, marker, clock.Now()) // first start: no marker
	CheckPreviousRun(m, marker, clock.Now()) // marker left: previous run died
	clock.Add(time.Minute)
	m.Evaluate()
	if got := s.sent(); len(got) != 1 || !strings.HasPrefix(got[0], "[openpoet] ALERTA servidor: o processo anterior terminou sem parada limpa") {
		t.Fatalf("got %v", got)
	}
}

func TestLoginPatterns(t *testing.T) {
	for _, s := range []string{
		"Invalid API key · Please run /login",
		"OAuth token has expired",
		"Antigravity is not signed in (acp error -32603)",
		"API Error: 401 Unauthorized",
	} {
		if !LooksLikeLoginFailure(s) {
			t.Errorf("missed %q", s)
		}
	}
	for _, s := range []string{"failed to connect to SSH server: i/o timeout", "Process exited with status 1"} {
		if LooksLikeLoginFailure(s) {
			t.Errorf("false positive %q", s)
		}
	}
}

func TestBuildMessageEncodesSubject(t *testing.T) {
	msg := string(BuildMessage("a@example.com", "b@example.com", "[openpoet] ALERTA sessão: x", "linha 1\nlinha 2", time.Unix(0, 0)))
	if !strings.Contains(msg, "Subject: =?utf-8?q?") || !strings.Contains(msg, "linha 1\r\nlinha 2\r\n") {
		t.Fatalf("message:\n%s", msg)
	}
}

func TestAppNotifiedOnceWithoutMailAndNormalizationRetried(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)}
	var app []string
	var logs []string
	m := New(Config{Now: clock.Now, Notify: func(title, _ string) { app = append(app, title) },
		Logf: func(f string, a ...any) { logs = append(logs, f) }})
	m.Report(mcpEv("s1"))
	for i := 0; i < 20; i++ { // 20 minutes of evaluations every minute
		clock.Add(time.Minute)
		m.Evaluate()
	}
	if len(app) != 1 || !strings.HasPrefix(app[0], "[openpoet] ALERTA mcp: ") {
		t.Fatalf("in-app notifications: %v", app)
	}
	if len(logs) > 5 {
		t.Fatalf("mail failure logged on every tick: %d lines", len(logs))
	}
	m.Resolve("mcp", "antigravity:4")
	clock.Add(6 * time.Minute)
	m.Evaluate()
	if len(app) != 2 || !strings.HasPrefix(app[1], "[openpoet] NORMALIZOU mcp: ") {
		t.Fatalf("in-app normalization: %v", app)
	}

	// SMTP down when the incident normalizes: NORMALIZOU is retried.
	m2, s, clock2 := newTestMonitor(t)
	m2.Report(mcpEv("s1"))
	clock2.Add(time.Minute)
	m2.Evaluate()
	s.fail = errors.New("smtp down")
	m2.Resolve("mcp", "antigravity:4")
	clock2.Add(6 * time.Minute)
	m2.Evaluate()
	s.fail = nil
	clock2.Add(time.Minute)
	m2.Evaluate()
	if got := s.sent(); len(got) != 1 {
		t.Fatalf("normalization retried before backoff: %v", got)
	}
	clock2.Add(5 * time.Minute)
	m2.Evaluate()
	if got := s.sent(); len(got) != 2 || !strings.HasPrefix(got[1], "[openpoet] NORMALIZOU mcp: ") {
		t.Fatalf("normalization not retried: %v", got)
	}
	clock2.Add(time.Hour)
	m2.Evaluate()
	if got := s.sent(); len(got) != 2 {
		t.Fatalf("normalization sent twice: %v", got)
	}
}
