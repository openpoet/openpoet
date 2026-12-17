// Package monitoring turns OpenPoet's failures into incidents and alerts.
//
// Sources report events (Report) and, for degradations that have a healing
// signal, the healing itself (Resolve). Events of severity alert or critical
// open an incident keyed by component and key; repeats of an open incident
// only count. A new incident is announced once, after a short gather window
// that groups the incidents of one component in one message
// ("[openpoet] ALERTA <component>: <summary>"); its end is announced once
// ("[openpoet] NORMALIZOU ...") after it stays quiet. Lower severities are
// kept in a ring of recent events for inspection, without any message.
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
	Resolution Resolution
	// Quiet overrides the monitor's quiet window for this incident.
	Quiet time.Duration
}

// Incident is the state kept for one component+key.
type Incident struct {
	ID             string     `json:"id"`
	Component      string     `json:"component"`
	Key            string     `json:"key"`
	Severity       Severity   `json:"severity"`
	Summary        string     `json:"summary"`
	Detail         string     `json:"detail,omitempty"`
	SessionID      string     `json:"session_id,omitempty"`
	Project        string     `json:"project,omitempty"`
	Resolution     Resolution `json:"resolution"`
	QuietSeconds   int64      `json:"quiet_seconds,omitempty"`
	FirstSeen      time.Time  `json:"first_seen"`
	LastSeen       time.Time  `json:"last_seen"`
	Count          int        `json:"count"`
	State          string     `json:"state"` // open, resolving, closed
	AlertSent      bool       `json:"alert_sent"`
	AlertedAt      time.Time  `json:"alerted_at,omitempty"`
	ResolvingSince time.Time  `json:"resolving_since,omitempty"`
	ClosedAt       time.Time  `json:"closed_at,omitempty"`
	NormalizedSent bool       `json:"normalized_sent"`
	// AppNotified: the in-app notification went out (once per incident,
	// whatever happens to the mail).
	AppNotified bool `json:"app_notified"`
	// AppNormalized: the in-app "normalized" notification went out.
	AppNormalized bool `json:"app_normalized"`
	// RetryAt: a failed mail is tried again from this time on.
	RetryAt time.Time `json:"retry_at,omitempty"`
}

// mailRetry is the wait after a failed mail before trying again.
const mailRetry = 5 * time.Minute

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

// Sender delivers one message.
type Sender interface {
	Send(subject, body string) error
}

// Config of a Monitor. Zero durations take the defaults.
type Config struct {
	Sender          Sender
	Notify          func(title, body string) // optional in-app notification
	Logf            func(format string, args ...any)
	StatePath       string // JSON file; empty keeps state in memory only
	Instance        string // shown in message bodies (host, port)
	Gather          time.Duration
	Hold            time.Duration
	Quiet           time.Duration
	MaxMailsPerHour int
	Now             func() time.Time
}

// Monitor holds incidents and sends their messages.
type Monitor struct {
	cfg Config

	mu        sync.Mutex
	incidents map[string]*Incident
	recent    []RecentEvent
	sentAt    []time.Time // alert mails in the last hour
	dirty     bool

	sendMu sync.Mutex // one evaluation (and its mails) at a time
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
	if cfg.MaxMailsPerHour <= 0 {
		cfg.MaxMailsPerHour = 10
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
				toNormalize = append(toNormalize, inc) // a failed NORMALIZOU, again
			}
			if now.Sub(inc.ClosedAt) >= 24*time.Hour {
				delete(m.incidents, id)
				m.dirty = true
			}
		}
	}
	// Budget for alert mails.
	cut := now.Add(-time.Hour)
	kept := m.sentAt[:0]
	for _, t := range m.sentAt {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	m.sentAt = kept
	budget := m.cfg.MaxMailsPerHour - len(m.sentAt)
	m.mu.Unlock()

	alertGroups := groupByComponent(toAlert)
	normGroups := groupByComponent(toNormalize)
	var logs []string

	for _, g := range alertGroups {
		subject, body := m.compose("ALERTA", g)
		m.notifyApp(g, subject, body)
		if budget <= 0 {
			logs = append(logs, fmt.Sprintf("alert budget of %d/h spent; %d incident(s) of %s wait", m.cfg.MaxMailsPerHour, len(g), g[0].Component))
			continue
		}
		if err := m.mail(subject, body); err != nil {
			m.mu.Lock()
			for _, inc := range g {
				inc.RetryAt = now.Add(mailRetry)
			}
			m.dirty = true
			m.mu.Unlock()
			logs = append(logs, fmt.Sprintf("alert not sent, retry in %s (%s): %v", mailRetry, subject, err))
			continue
		}
		budget--
		m.mu.Lock()
		m.sentAt = append(m.sentAt, now)
		for _, inc := range g {
			inc.AlertSent = true
			inc.AlertedAt = now
			inc.RetryAt = time.Time{}
		}
		m.dirty = true
		m.mu.Unlock()
		logs = append(logs, "sent: "+subject)
	}
	for _, g := range normGroups {
		subject, body := m.compose("NORMALIZOU", g)
		m.mu.Lock()
		appNorm := false
		for _, inc := range g {
			if inc.AppNotified && !inc.AppNormalized {
				inc.AppNormalized = true
				appNorm = true
			}
		}
		m.mu.Unlock()
		if appNorm && m.cfg.Notify != nil {
			m.cfg.Notify(subject, firstLines(body, 6))
		}
		var mailed []*Incident
		for _, inc := range g {
			if inc.AlertSent {
				mailed = append(mailed, inc)
			}
		}
		if len(mailed) == 0 {
			continue
		}
		subject, body = m.compose("NORMALIZOU", mailed)
		if err := m.mail(subject, body); err != nil {
			m.mu.Lock()
			for _, inc := range mailed {
				inc.RetryAt = now.Add(mailRetry)
			}
			m.dirty = true
			m.mu.Unlock()
			logs = append(logs, fmt.Sprintf("normalization not sent, retry in %s (%s): %v", mailRetry, subject, err))
			continue
		}
		m.mu.Lock()
		for _, inc := range mailed {
			inc.NormalizedSent = true
			inc.RetryAt = time.Time{}
		}
		m.dirty = true
		m.mu.Unlock()
		logs = append(logs, "sent: "+subject)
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

func (m *Monitor) mail(subject, body string) error {
	if m.cfg.Sender == nil {
		return fmt.Errorf("no e-mail sender configured")
	}
	return m.cfg.Sender.Send(subject, body)
}

// SendTest sends a "[openpoet] TESTE" message right away, outside dedupe and
// the hourly budget.
func (m *Monitor) SendTest(note string) error {
	subject := "[openpoet] TESTE monitoria: canal de alerta funcionando"
	body := fmt.Sprintf("Mensagem de teste da monitoria do OpenPoet.\n\nInstância: %s\nQuando: %s\n",
		m.cfg.Instance, m.cfg.Now().Format("2006-01-02 15:04:05 -0700"))
	if note = strings.TrimSpace(note); note != "" {
		body += "Nota: " + clip(note, 500) + "\n"
	}
	if m.cfg.Sender == nil {
		return fmt.Errorf("no e-mail sender configured")
	}
	err := m.cfg.Sender.Send(subject, body)
	if err == nil {
		m.cfg.Logf("[monitoring] sent: %s", subject)
	}
	return err
}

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
		b.WriteString("A monitoria do OpenPoet abriu incidente(s). Repetições não geram novo e-mail; o fim vem como NORMALIZOU.\n")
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
