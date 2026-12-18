package monitoring

import (
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
)

// SessionScope describes the session a failure belongs to.
type SessionScope struct {
	ProjectID   string
	ProjectName string
	Backend     string
}

var sessionScope atomic.Pointer[func(sessionID string) (SessionScope, bool)]

// ProjectIDNumber is ProjectID as a number (0 when unknown).
func (s SessionScope) ProjectIDNumber() int64 {
	n, _ := strconv.ParseInt(s.ProjectID, 10, 64)
	return n
}

// SetSessionScope installs the lookup the log rules use to put a session's
// failure under its project.
func SetSessionScope(f func(sessionID string) (SessionScope, bool)) {
	sessionScope.Store(&f)
}

func lookupSession(sessionID string) SessionScope {
	if p := sessionScope.Load(); p != nil {
		if s, ok := (*p)(sessionID); ok {
			return s
		}
	}
	return SessionScope{ProjectID: "?"}
}

// MCPKey is the dedupe key of "an MCP server was not delivered to sessions
// of this backend in this project".
func MCPKey(backend, projectID string) string { return backend + ":" + projectID }

// ResolveUnlessSession signals healing for component+key unless the open
// incident was last reported by sessionID itself (a session that started
// with the failure does not heal it).
func (m *Monitor) ResolveUnlessSession(component, key, sessionID string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	inc := m.incidents[incidentID(component, key)]
	same := inc != nil && inc.SessionID == sessionID
	m.mu.Unlock()
	if !same {
		m.Resolve(component, key)
	}
}

// ResolveUnlessSession on the process-wide monitor.
func ResolveUnlessSession(component, key, sessionID string) {
	std.Load().ResolveUnlessSession(component, key, sessionID)
}

// logRule turns one known log line into an alert event.
type logRule struct {
	re    *regexp.Regexp
	event func(sm []string) Event
}

// knownLogRules are degradations that are written only to the log (and to a
// session's terminal) at their source. Matching them here keeps the alert
// independent of the code that writes them.
var knownLogRules = []logRule{
	{
		// session/antigravity_acp_runner.go mcpServers: servers agy acp
		// cannot reach are dropped from the session.
		re: regexp.MustCompile(`^\[antigravity\] (\S+): MCP servers agy acp cannot reach.*were not passed: (.+)$`),
		event: func(sm []string) Event {
			sc := lookupSession(sm[1])
			return mcpEvent(sm[1], sc, "MCP não carregado na sessão Antigravity: "+strings.TrimSpace(sm[2]), sm[0])
		},
	},
	{
		re: regexp.MustCompile(`^\[antigravity\] (\S+): MCP config ignored: (.+)$`),
		event: func(sm []string) Event {
			sc := lookupSession(sm[1])
			return mcpEvent(sm[1], sc, "configuração MCP ignorada na sessão Antigravity", sm[0])
		},
	},
}

func mcpEvent(sessionID string, sc SessionScope, what, line string) Event {
	summary := what
	if sc.ProjectName != "" {
		summary += " (projeto " + sc.ProjectName + ")"
	}
	return Event{
		Component: "mcp", Key: MCPKey("antigravity", sc.ProjectID), Severity: SeverityAlert,
		Summary: summary, Detail: line, SessionID: sessionID, Project: sc.ProjectName,
		ProjectID: sc.ProjectIDNumber(), Resolution: ResolveOnSignal,
	}
}
