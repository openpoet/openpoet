package session

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"openpoet/internal/monitoring"
)

// Alerts for session lifecycle failures. Each function looks up the
// session's backend and project itself so call sites stay one line.

// MonitorScope resolves a session to its project and backend.
func (m *Manager) MonitorScope(ctx context.Context, sessionID string) (monitoring.SessionScope, bool) {
	if m == nil || m.db == nil || sessionID == "" {
		return monitoring.SessionScope{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	s, err := m.db.GetSession(ctx, sessionID)
	if err != nil || s == nil {
		return monitoring.SessionScope{}, false
	}
	sc := monitoring.SessionScope{ProjectID: strconv.FormatInt(s.ProjectID, 10), Backend: s.Backend}
	if p, err := m.db.GetProject(ctx, s.ProjectID); err == nil && p != nil {
		sc.ProjectName = p.Name
	}
	return sc, true
}

func backendLabel(b string) string {
	if b == "" {
		return "claude_code"
	}
	return b
}

func projectSuffix(sc monitoring.SessionScope) string {
	if sc.ProjectName == "" {
		return ""
	}
	return " (projeto " + sc.ProjectName + ")"
}

// monitorStartFailed: a session could not start. A sign-in failure is a
// login incident; anything else is a backend incident for backend+project.
func (m *Manager) monitorStartFailed(ctx context.Context, sessionID string, cause error) {
	if cause == nil || monitoring.Default() == nil {
		return
	}
	sc, _ := m.MonitorScope(ctx, sessionID)
	b := backendLabel(sc.Backend)
	text := cause.Error()
	if monitoring.LooksLikeLoginFailure(text) {
		monitoring.Report(monitoring.Event{
			Component: "login", Key: "cli:" + b, Severity: monitoring.SeverityAlert,
			Summary: fmt.Sprintf("login do CLI %s ausente ou expirado%s", b, projectSuffix(sc)),
			Detail:  text, SessionID: sessionID, Project: sc.ProjectName, ProjectID: sc.ProjectIDNumber(),
			Resolution: monitoring.ResolveOnSignal, Quiet: 2 * time.Hour,
		})
		return
	}
	monitoring.Report(monitoring.Event{
		Component: "backend", Key: "start:" + b + ":" + sc.ProjectID, Severity: monitoring.SeverityAlert,
		Summary: fmt.Sprintf("sessão %s não subiu%s", b, projectSuffix(sc)),
		Detail:  text, SessionID: sessionID, Project: sc.ProjectName, ProjectID: sc.ProjectIDNumber(),
		Resolution: monitoring.ResolveOnSignal,
	})
}

// monitorStarted: a session reached "running" — the healing signal for the
// backend's start failures in this project, its CLI sign-in, and (for
// Antigravity, whose MCP warning is logged during start) the MCP delivery.
func (m *Manager) monitorStarted(sessionID string) {
	if monitoring.Default() == nil {
		return
	}
	sc, ok := m.MonitorScope(context.Background(), sessionID)
	if !ok {
		return
	}
	b := backendLabel(sc.Backend)
	monitoring.Resolve("backend", "start:"+b+":"+sc.ProjectID)
	if BackendType(sc.Backend) == BackendAntigravity {
		// agy authenticates during start, so a start proves its sign-in.
		// Other CLIs start fine with an expired login; theirs ends quietly.
		monitoring.ResolveUnlessSession("login", "cli:"+b, sessionID)
		monitoring.ResolveUnlessSession("mcp", monitoring.MCPKey("antigravity", sc.ProjectID), sessionID)
	}
}

// monitorSessionError: a running session ended with an error (not stopped
// by the user, not a remote drop the reconnect handler took over).
func (m *Manager) monitorSessionError(sessionID, reason, tail string) {
	if monitoring.Default() == nil {
		return
	}
	sc, _ := m.MonitorScope(context.Background(), sessionID)
	b := backendLabel(sc.Backend)
	last := monitoring.TailLines(tail, 15)
	detail := strings.TrimSpace(reason + "\n\nFim da tela:\n" + last)
	if monitoring.LooksLikeLoginFailure(last) {
		monitoring.Report(monitoring.Event{
			Component: "login", Key: "cli:" + b, Severity: monitoring.SeverityAlert,
			Summary: fmt.Sprintf("login do CLI %s parece expirado: a sessão morreu pedindo login%s", b, projectSuffix(sc)),
			Detail:  detail, SessionID: sessionID, Project: sc.ProjectName, ProjectID: sc.ProjectIDNumber(),
			Resolution: monitoring.ResolveOnSignal, Quiet: 2 * time.Hour,
		})
		return
	}
	monitoring.Report(monitoring.Event{
		Component: "sessão", Key: "erro:" + b + ":" + sc.ProjectID, Severity: monitoring.SeverityAlert,
		Summary: fmt.Sprintf("sessão %s terminou com erro%s", b, projectSuffix(sc)),
		Detail:  detail, SessionID: sessionID, Project: sc.ProjectName, ProjectID: sc.ProjectIDNumber(),
		Resolution: monitoring.ResolveOnQuiet,
	})
}
