// Package monitoring turns OpenPoet's failures into incidents and alerts.
//
// Sources report events (Report) and, for degradations that have a healing
// signal, the healing itself (Resolve). Events of severity alert or critical
// open an incident keyed by component and key; repeats of an open incident
// only count. A new incident is published once ("opened"), after a short
// gather window, and its end once ("resolved") after it stays quiet; the
// publisher turns them into events of the automation feed, which myLifeOS's
// alert central reads. The in-app notification groups a component's
// incidents ("[openpoet] ALERTA <component>: <summary>", "NORMALIZOU").
// Lower severities are kept in a ring of recent events, without any message.
//
// The monitor must never call log while holding its lock: the log tap feeds
// it, and a log call under the lock would deadlock.
package monitoring

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Severity of an event.
type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityAlert    Severity = "alert"
	SeverityError    Severity = "error"
	SeverityWarning  Severity = "warning"
	SeverityInfo     Severity = "info" // only the channel test
)

func (s Severity) opensIncident() bool { return s == SeverityCritical || s == SeverityAlert }

// Resolution says how an incident ends.
type Resolution string

const (
	// ResolveOnQuiet ends the incident when no new event arrived for its
	// quiet window (event-like failures: 5xx bursts, panics, dead sessions).
	ResolveOnQuiet Resolution = "quiet"
	// ResolveOnSignal ends the incident when Resolve is called for it and no
	// new event arrives for the hold window (degradations with a healing
	// signal: the MCP was passed, the backend started). A quiet window still
	// applies as a fallback, so an incident whose signal never comes does
	// not stay open forever.
	ResolveOnSignal Resolution = "signal"
)

// Event is one reported failure.
type Event struct {
	Component  string // short name in the subject: mcp, backend, sessão, login, http, servidor, log
	Key        string // dedupe key within the component (scope: project, backend, route)
	Severity   Severity
	Summary    string // one line, goes to the subject
	Detail     string // free text, goes to the body
	SessionID  string
	Project    string
	ProjectID  int64
	Resolution Resolution
	// Quiet overrides the monitor's quiet window for this incident.
	Quiet time.Duration
}

// Incident is the state kept for one component+key.
type Incident struct {
	ID           string     `json:"id"`
	Component    string     `json:"component"`
	Key          string     `json:"key"`
	Severity     Severity   `json:"severity"`
	Summary      string     `json:"summary"`
	Detail       string     `json:"detail,omitempty"`
	SessionID    string     `json:"session_id,omitempty"`
	Project      string     `json:"project,omitempty"`
	ProjectID    int64      `json:"project_id,omitempty"`
	Resolution   Resolution `json:"resolution"`
	QuietSeconds int64      `json:"quiet_seconds,omitempty"`
	FirstSeen    time.Time  `json:"first_seen"`
	LastSeen     time.Time  `json:"last_seen"`
	Count        int        `json:"count"`
	State        string     `json:"state"` // open, resolving, closed
	// AlertSent: the "opened" event was published.
	AlertSent      bool      `json:"alert_sent"`
	AlertedAt      time.Time `json:"alerted_at,omitempty"`
	ResolvingSince time.Time `json:"resolving_since,omitempty"`
	ClosedAt       time.Time `json:"closed_at,omitempty"`
	// NormalizedSent: the "resolved" event was published.
	NormalizedSent bool `json:"normalized_sent"`
	// AppNotified: the in-app notification went out (once per incident,
	// whatever happens to the publication).
	AppNotified bool `json:"app_notified"`
	// AppNormalized: the in-app "normalized" notification went out.
	AppNormalized bool `json:"app_normalized"`
	// RetryAt: a failed publication is tried again from this time on.
	RetryAt time.Time `json:"retry_at,omitempty"`
}

// publishRetry is the wait after a failed publication before trying again.
const publishRetry = 5 * time.Minute

// Publication kinds.
const (
	KindOpened   = "opened"
	KindResolved = "resolved"
	KindTest     = "test"
)

const (
	stateOpen      = "open"
	stateResolving = "resolving"
	stateClosed    = "closed"
)

// RecentEvent is a low-severity event kept for inspection.
type RecentEvent struct {
	At        time.Time `json:"at"`
	Component string    `json:"component"`
	Severity  Severity  `json:"severity"`
	Summary   string    `json:"summary"`
}

// Publisher delivers one incident change (KindOpened, KindResolved or
// KindTest) to the alert channel.
type Publisher interface {
	Publish(kind string, inc Incident) error
}

// Config of a Monitor. Zero durations take the defaults.
type Config struct {
	Publisher        Publisher
	Notify           func(title, body string) // optional in-app notification
	Logf             func(format string, args ...any)
	StatePath        string // JSON file; empty keeps state in memory only
	Instance         string // shown in notifications and events (host, port)
	Gather           time.Duration
	Hold             time.Duration
	Quiet            time.Duration
	MaxAlertsPerHour int
	Now              func() time.Time
}

// Monitor holds incidents and sends their messages.
type Monitor struct {
	cfg Config

	mu        sync.Mutex
	incidents map[string]*Incident
	recent    []RecentEvent
	sentAt    []time.Time // "opened" publications in the last hour
	dirty     bool

	sendMu sync.Mutex // one evaluation (and its publications) at a time
}

const recentCap = 200

// New builds a monitor and loads its saved state.
func New(cfg Config) *Monitor {
	if cfg.Gather <= 0 {
		cfg.Gather = 20 * time.Second
	}
	if cfg.Hold <= 0 {
		cfg.Hold = 5 * time.Minute
	}
	if cfg.Quiet <= 0 {
		cfg.Quiet = 30 * time.Minute
	}
	if cfg.MaxAlertsPerHour <= 0 {
		cfg.MaxAlertsPerHour = 10
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	m := &Monitor{cfg: cfg, incidents: map[string]*Incident{}}
	m.load()
	return m
}

func incidentID(component, key string) string { return component + ":" + key }

// Report records one event.
func (m *Monitor) Report(ev Event) {
	if m == nil {
		return
	}
	ev.Component = strings.TrimSpace(ev.Component)
	if ev.Component == "" {
		ev.Component = "openpoet"
	}
	if ev.Severity == "" {
		ev.Severity = SeverityAlert
	}
	if ev.Resolution == "" {
		ev.Resolution = ResolveOnQuiet
	}
	if ev.Key == "" {
		ev.Key = NormalizeKey(ev.Summary)
	}
	ev.Summary = oneLine(ev.Summary, 160)
	ev.Detail = clip(ev.Detail, 4000)
	now := m.cfg.Now()

	m.mu.Lock()
	defer m.mu.Unlock()
	if !ev.Severity.opensIncident() {
		m.recent = append(m.recent, RecentEvent{At: now, Component: ev.Component, Severity: ev.Severity, Summary: ev.Summary})
		if len(m.recent) > recentCap {
			m.recent = append([]RecentEvent(nil), m.recent[len(m.recent)-recentCap:]...)
		}
		return
	}
	id := incidentID(ev.Component, ev.Key)
	inc := m.incidents[id]
	if inc == nil || inc.State == stateClosed {
		inc = &Incident{ID: id, Component: ev.Component, Key: ev.Key, FirstSeen: now, State: stateOpen}
		m.incidents[id] = inc
	}
	inc.Severity = maxSeverity(inc.Severity, ev.Severity)
	inc.Summary = ev.Summary
	if ev.Detail != "" {
		inc.Detail = ev.Detail
	}
	if ev.SessionID != "" {
		inc.SessionID = ev.SessionID
	}
	if ev.Project != "" {
		inc.Project = ev.Project
	}
	if ev.ProjectID > 0 {
		inc.ProjectID = ev.ProjectID
	}
	inc.Resolution = ev.Resolution
	if ev.Quiet > 0 {
		inc.QuietSeconds = int64(ev.Quiet / time.Second)
	}
	inc.LastSeen = now
	inc.Count++
	// A relapse while resolving reopens it without a new alert.
	inc.State = stateOpen
	inc.ResolvingSince = time.Time{}
	m.dirty = true
}

// Resolve signals that the degradation behind component+key healed.
func (m *Monitor) Resolve(component, key string) {
	if m == nil {
		return
	}
	now := m.cfg.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	inc := m.incidents[incidentID(component, key)]
	if inc == nil || inc.State != stateOpen {
		return
	}
	if !inc.AlertSent && !inc.AppNotified {
		// Healed inside the gather window: nobody was told, nobody needs to be.
		inc.State = stateClosed
		inc.ClosedAt = now
	} else {
		inc.State = stateResolving
		inc.ResolvingSince = now
	}
	m.dirty = true
}

func (m *Monitor) quietFor(inc *Incident) time.Duration {
	if inc.QuietSeconds > 0 {
		return time.Duration(inc.QuietSeconds) * time.Second
	}
	return m.cfg.Quiet
}

// Evaluate advances every incident and sends what is due. Run calls it on a
// ticker; tests call it directly.
func (m *Monitor) Evaluate() {
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	now := m.cfg.Now()

	m.mu.Lock()
	var toAlert, toNormalize []*Incident
	for id, inc := range m.incidents {
		switch inc.State {
		case stateOpen:
			if now.Sub(inc.LastSeen) >= m.quietFor(inc) {
				m.closeLocked(inc, now, &toNormalize)
				continue
			}
			if !inc.AlertSent && now.Sub(inc.FirstSeen) >= m.cfg.Gather && !now.Before(inc.RetryAt) {
				toAlert = append(toAlert, inc)
			}
		case stateResolving:
			if now.Sub(inc.ResolvingSince) >= m.cfg.Hold {
				m.closeLocked(inc, now, &toNormalize)
			}
		case stateClosed:
			if inc.AlertSent && !inc.NormalizedSent && !inc.RetryAt.IsZero() && !now.Before(inc.RetryAt) {
				toNormalize = append(toNormalize, inc) // a failed "resolved", again
			}
			if now.Sub(inc.ClosedAt) >= 24*time.Hour {
				delete(m.incidents, id)
				m.dirty = true
			}
		}
	}
	// Budget for "opened" publications.
	cut := now.Add(-time.Hour)
	kept := m.sentAt[:0]
	for _, t := range m.sentAt {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	m.sentAt = kept
	budget := m.cfg.MaxAlertsPerHour - len(m.sentAt)
	m.mu.Unlock()

	alertGroups := groupByComponent(toAlert)
	normGroups := groupByComponent(toNormalize)
	var logs []string

	for _, g := range alertGroups {
		subject, body := m.compose("ALERTA", g)
		m.notifyApp(g, subject, body)
		for _, inc := range g {
			if budget <= 0 {
				logs = append(logs, fmt.Sprintf("alert budget of %d/h spent; %s waits", m.cfg.MaxAlertsPerHour, inc.ID))
				continue
			}
			if err := m.publish(KindOpened, inc); err != nil {
				m.mu.Lock()
				inc.RetryAt = now.Add(publishRetry)
				m.dirty = true
				m.mu.Unlock()
				logs = append(logs, fmt.Sprintf("alert %s not published, retry in %s: %v", inc.ID, publishRetry, err))
				continue
			}
			budget--
			m.mu.Lock()
			m.sentAt = append(m.sentAt, now)
			inc.AlertSent = true
			inc.AlertedAt = now
			inc.RetryAt = time.Time{}
			m.dirty = true
			m.mu.Unlock()
			logs = append(logs, "published opened: "+inc.ID)
		}
	}
	for _, g := range normGroups {
		m.mu.Lock()
		var appNorm []*Incident
		for _, inc := range g {
			if inc.AppNotified && !inc.AppNormalized {
				inc.AppNormalized = true
				appNorm = append(appNorm, inc)
			}
		}
		m.mu.Unlock()
		if len(appNorm) > 0 && m.cfg.Notify != nil {
			subject, body := m.compose("NORMALIZOU", appNorm)
			m.cfg.Notify(subject, firstLines(body, 6))
		}
		for _, inc := range g {
			if !inc.AlertSent {
				continue
			}
			if err := m.publish(KindResolved, inc); err != nil {
				m.mu.Lock()
				inc.RetryAt = now.Add(publishRetry)
				m.dirty = true
				m.mu.Unlock()
				logs = append(logs, fmt.Sprintf("resolution of %s not published, retry in %s: %v", inc.ID, publishRetry, err))
				continue
			}
			m.mu.Lock()
			inc.NormalizedSent = true
			inc.RetryAt = time.Time{}
			m.dirty = true
			m.mu.Unlock()
			logs = append(logs, "published resolved: "+inc.ID)
		}
	}
	m.save()
	for _, l := range logs {
		m.cfg.Logf("[monitoring] %s", l)
	}
}

func (m *Monitor) closeLocked(inc *Incident, now time.Time, toNormalize *[]*Incident) {
	inc.State = stateClosed
	inc.ClosedAt = now
	m.dirty = true
	if (inc.AlertSent || inc.AppNotified) && !inc.NormalizedSent {
		*toNormalize = append(*toNormalize, inc)
	}
}

// notifyApp sends one in-app notification for the incidents of g not yet
// notified.
func (m *Monitor) notifyApp(g []*Incident, subject, body string) {
	if m.cfg.Notify == nil {
		return
	}
	m.mu.Lock()
	fresh := false
	for _, inc := range g {
		if !inc.AppNotified {
			inc.AppNotified = true
			fresh = true
		}
	}
	if fresh {
		m.dirty = true
	}
	m.mu.Unlock()
	if fresh {
		m.cfg.Notify(subject, firstLines(body, 6))
	}
}

// publish hands a copy of inc to the publisher.
func (m *Monitor) publish(kind string, inc *Incident) error {
	if m.cfg.Publisher == nil {
		return fmt.Errorf("no alert publisher configured")
	}
	m.mu.Lock()
	c := *inc
	m.mu.Unlock()
	return m.cfg.Publisher.Publish(kind, c)
}

// SendTest publishes a test alert right away, outside dedupe and the hourly
// budget. It reaches the channel as severity "info".
func (m *Monitor) SendTest(note string) error {
	now := m.cfg.Now()
	summary := "teste do canal de alertas"
	if note = strings.TrimSpace(note); note != "" {
		summary += ": " + oneLine(note, 120)
	}
	inc := Incident{
		ID: "monitoria:teste:" + now.UTC().Format("20060102T150405"), Component: "monitoria", Key: "teste",
		Severity: SeverityInfo, Summary: summary, Detail: "Instância: " + m.cfg.Instance,
		FirstSeen: now, LastSeen: now, Count: 1, State: stateClosed,
	}
	if m.cfg.Publisher == nil {
		return fmt.Errorf("no alert publisher configured")
	}
	err := m.cfg.Publisher.Publish(KindTest, inc)
	if err == nil {
		m.cfg.Logf("[monitoring] published test: %s", inc.ID)
	}
	return err
}

// Instance names this OpenPoet in what it publishes.
func (m *Monitor) Instance() string { return m.cfg.Instance }

func (m *Monitor) compose(kind string, g []*Incident) (string, string) {
	sort.Slice(g, func(i, j int) bool { return g[i].FirstSeen.Before(g[j].FirstSeen) })
	comp := g[0].Component
	summary := g[0].Summary
	if len(g) > 1 {
		summary = fmt.Sprintf("%d incidentes (%s; ...)", len(g), g[0].Summary)
	}
	subject := fmt.Sprintf("[openpoet] %s %s: %s", kind, comp, summary)
	var b strings.Builder
	if kind == "ALERTA" {
		b.WriteString("A monitoria do OpenPoet abriu incidente(s). Repetições só somam a contagem; o fim vem como NORMALIZOU.\n")
	} else {
		b.WriteString("Os incidentes abaixo pararam de ocorrer.\n")
	}
	fmt.Fprintf(&b, "Instância: %s\n\n", m.cfg.Instance)
	const tf = "2006-01-02 15:04:05 -0700"
	for _, inc := range g {
		fmt.Fprintf(&b, "■ [%s] %s\n", strings.ToUpper(string(inc.Severity)), inc.Summary)
		fmt.Fprintf(&b, "  chave: %s\n", inc.ID)
		if inc.Project != "" {
			fmt.Fprintf(&b, "  projeto: %s\n", inc.Project)
		}
		if inc.SessionID != "" {
			fmt.Fprintf(&b, "  sessão: %s\n", inc.SessionID)
		}
		fmt.Fprintf(&b, "  ocorrências: %d (primeira %s, última %s)\n", inc.Count, inc.FirstSeen.Format(tf), inc.LastSeen.Format(tf))
		if kind == "NORMALIZOU" {
			fmt.Fprintf(&b, "  normalizou: %s\n", inc.ClosedAt.Format(tf))
		}
		if kind == "ALERTA" && inc.Detail != "" {
			b.WriteString("  detalhe:\n")
			for _, line := range strings.Split(inc.Detail, "\n") {
				b.WriteString("    " + line + "\n")
			}
		}
		b.WriteString("\n")
	}
	return subject, b.String()
}

// Snapshot returns the incidents (most recent first) and the recent
// low-severity events.
func (m *Monitor) Snapshot() ([]Incident, []RecentEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Incident, 0, len(m.incidents))
	for _, inc := range m.incidents {
		out = append(out, *inc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out, append([]RecentEvent(nil), m.recent...)
}

// Run evaluates every interval until stop is closed.
func (m *Monitor) Run(stop <-chan struct{}, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			m.Evaluate()
		}
	}
}

type savedState struct {
	Incidents []*Incident `json:"incidents"`
	SentAt    []time.Time `json:"sent_at"`
}

func (m *Monitor) load() {
	if m.cfg.StatePath == "" {
		return
	}
	data, err := os.ReadFile(m.cfg.StatePath)
	if err != nil {
		return
	}
	var st savedState
	if json.Unmarshal(data, &st) != nil {
		return
	}
	for _, inc := range st.Incidents {
		if inc != nil && inc.ID != "" {
			m.incidents[inc.ID] = inc
		}
	}
	m.sentAt = st.SentAt
}

func (m *Monitor) save() {
	m.mu.Lock()
	if !m.dirty || m.cfg.StatePath == "" {
		m.mu.Unlock()
		return
	}
	st := savedState{SentAt: append([]time.Time(nil), m.sentAt...)}
	for _, inc := range m.incidents {
		c := *inc
		st.Incidents = append(st.Incidents, &c)
	}
	m.dirty = false
	m.mu.Unlock()
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := m.cfg.StatePath + ".tmp"
	if err := os.MkdirAll(filepath.Dir(m.cfg.StatePath), 0o700); err != nil {
		return
	}
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, m.cfg.StatePath)
}

func groupByComponent(list []*Incident) [][]*Incident {
	idx := map[string]int{}
	var out [][]*Incident
	sort.Slice(list, func(i, j int) bool {
		if !list[i].FirstSeen.Equal(list[j].FirstSeen) {
			return list[i].FirstSeen.Before(list[j].FirstSeen)
		}
		return list[i].ID < list[j].ID
	})
	for _, inc := range list {
		i, ok := idx[inc.Component]
		if !ok {
			i = len(out)
			idx[inc.Component] = i
			out = append(out, nil)
		}
		out[i] = append(out[i], inc)
	}
	return out
}

func maxSeverity(a, b Severity) Severity {
	rank := map[Severity]int{SeverityWarning: 1, SeverityError: 2, SeverityAlert: 3, SeverityCritical: 4}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	return clip(s, max)
}

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "") + "…"
}

func firstLines(s string, n int) string {
	lines := strings.SplitN(s, "\n", n+1)
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
