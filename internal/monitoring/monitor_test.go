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

// fakeSender records publications as "[openpoet] ALERTA|NORMALIZOU|TESTE
// <component>: <summary>" lines, the way a reader of the channel sees them.
type fakeSender struct {
	mu        sync.Mutex
	subjects  []string
	incidents []Incident
	fail      error
}

func (f *fakeSender) Publish(kind string, inc Incident) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return f.fail
	}
	word := map[string]string{KindOpened: "ALERTA", KindResolved: "NORMALIZOU", KindTest: "TESTE"}[kind]
	f.subjects = append(f.subjects, "[openpoet] "+word+" "+inc.Component+": "+inc.Summary)
	f.incidents = append(f.incidents, inc)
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
	m := New(Config{Publisher: s, Now: clock.Now, StatePath: filepath.Join(t.TempDir(), "state.json"), Instance: "test"})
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
	m.Report(mcpEv("s2")) // repeat: counts, no new publication
	m.Evaluate()
	m.Report(mcpEv("s3"))
	clock.Add(time.Minute)
	m.Evaluate()
	got := s.sent()
	if len(got) != 1 || got[0] != "[openpoet] ALERTA mcp: MCP não carregado na sessão Antigravity: openpoet" {
		t.Fatalf("want exactly one ALERTA, got %v", got)
	}
	if s.incidents[0].Count != 2 {
		t.Fatalf("published count = %d, want 2", s.incidents[0].Count)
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
		t.Fatalf("extra publication after close: %v", s.sent())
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
		t.Fatalf("relapse produced a publication: %v", got)
	}
}

func TestHealedInsideGatherWindowIsSilent(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	m.Report(mcpEv("s1"))
	m.Resolve("mcp", "antigravity:4")
	clock.Add(time.Hour)
	m.Evaluate()
	if got := s.sent(); len(got) != 0 {
		t.Fatalf("silent heal published: %v", got)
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
	m.cfg.MaxAlertsPerHour = 2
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
	if len(got) != 2 || !strings.HasPrefix(got[0], "[openpoet] ALERTA sessão: sessão a") {
		t.Fatalf("budget of 2 not respected, or not oldest first: %v", got)
	}
	// The others wait for the budget, then go out.
	clock.Add(61 * time.Minute)
	m.Report(Event{Component: "login", Key: "y", Summary: "login y"}) // still happening
	m.Evaluate()
	if got := s.sent(); len(got) < 3 {
		t.Fatalf("held alert never published: %v", got)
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
		t.Fatalf("published=%v incidents=%d recent=%d", s.sent(), len(inc), len(recent))
	}
}

func TestFailedSendRetriesAndStatePersists(t *testing.T) {
	m, s, clock := newTestMonitor(t)
	s.fail = errors.New("outbox down")
	m.Report(mcpEv("s1"))
	clock.Add(time.Minute)
	m.Evaluate()
	s.fail = nil
	// A restart: a new monitor on the same state file keeps the incident.
	m2 := New(Config{Publisher: s, Now: clock.Now, StatePath: m.cfg.StatePath})
	clock.Add(time.Minute)
	m2.Evaluate()
	if got := s.sent(); len(got) != 0 {
		t.Fatalf("failed publication retried before the backoff: %v", got)
	}
	clock.Add(5 * time.Minute)
	m2.Evaluate()
	if got := s.sent(); len(got) != 1 {
		t.Fatalf("alert not retried after failure/restart: %v", got)
	}
	m3 := New(Config{Publisher: s, Now: clock.Now, StatePath: m.cfg.StatePath})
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
	if len(got) != 2 || got[0] != "[openpoet] TESTE monitoria: teste do canal de alertas: nota" || s.incidents[0].Severity != SeverityInfo {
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
		t.Fatalf("single lines published: %v", s.sent())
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

func TestOutboxPayload(t *testing.T) {
	first := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	inc := Incident{ID: "mcp:antigravity:4", Component: "mcp", Key: "antigravity:4", Severity: SeverityAlert,
		Summary: "MCP não carregado", Project: "demo", SessionID: "s1", Count: 3,
		FirstSeen: first, LastSeen: first.Add(time.Minute), ClosedAt: first.Add(time.Hour)}
	p := PayloadOf(KindResolved, inc, "host:8081")
	if p.Origin != "openpoet" || p.Kind != "resolved" || p.IncidentID != "mcp:antigravity:4" || p.Severity != "alert" ||
		p.ResolvedAt != "2026-12-17T11:00:00Z" || p.Count != 3 || p.Instance != "host:8081" {
		t.Fatalf("payload %+v", p)
	}
	if PayloadOf(KindOpened, inc, "").ResolvedAt != "" {
		t.Fatal("opened payload carries resolved_at")
	}
	var pub OutboxPublisher
	if err := pub.Publish(KindOpened, inc); err == nil {
		t.Fatal("publish without a database must fail (and be retried)")
	}
}
