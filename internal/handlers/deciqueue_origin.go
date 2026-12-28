package handlers

import (
	"context"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/deciqueue"
)

// defaultSessionName is the name OpenPoet gives a session nobody named:
// "<project> (15:36:51)", the clock time it was created.
var defaultSessionName = regexp.MustCompile(`^.* \((\d{2}):(\d{2}):(\d{2})\)$`)

// clockSessionName is the same for a session named by package sessionname:
// "<project> · 24/12 15:15".
var clockSessionName = regexp.MustCompile(`^.* · (\d{2})/(\d{2}) (\d{2}):(\d{2})$`)

// clockNameTime reads the day and time in such a name. The year is the last
// one in which that moment came before the card was made.
func clockNameTime(name string, cardMade time.Time) (time.Time, bool) {
	m := clockSessionName.FindStringSubmatch(strings.TrimSpace(name))
	if m == nil || cardMade.IsZero() {
		return time.Time{}, false
	}
	day, _ := strconv.Atoi(m[1])
	month, _ := strconv.Atoi(m[2])
	h, _ := strconv.Atoi(m[3])
	mi, _ := strconv.Atoi(m[4])
	made := cardMade.In(time.Local)
	at := time.Date(made.Year(), time.Month(month), day, h, mi, 0, 0, time.Local)
	if at.After(made) {
		at = at.AddDate(-1, 0, 0)
	}
	return at, true
}

// sessionStarted is when a session began. start_time moves each time the
// session is resumed (a restart resumes them all), so for a session nobody
// named it is the clock time in its name, on the last day that time came
// before the card was made.
func sessionStarted(name string, start, cardMade time.Time) time.Time {
	if at, ok := clockNameTime(name, cardMade); ok {
		return at
	}
	m := defaultSessionName.FindStringSubmatch(strings.TrimSpace(name))
	if m == nil || cardMade.IsZero() {
		return start
	}
	h, _ := strconv.Atoi(m[1])
	mi, _ := strconv.Atoi(m[2])
	sec, _ := strconv.Atoi(m[3])
	made := cardMade.In(time.Local)
	at := time.Date(made.Year(), made.Month(), made.Day(), h, mi, sec, 0, time.Local)
	if at.After(made) {
		at = at.AddDate(0, 0, -1)
	}
	return at
}

// deciqueueOriginOf says where a card comes from (contract §4.2 origin),
// from OpenPoet's own records and never from the text of whoever asked: the
// agent of an automation client by the name kept for it, and the project,
// session, task and artifact behind the card. What was derived is kept, so a
// card whose session is gone still says where it came from.
func (a *API) deciqueueOriginOf(ctx context.Context, view application.DecisionCardView) *deciqueue.CardOrigin {
	stored, err := a.db.GetDecisionCardOrigin(ctx, view.ID)
	if err != nil {
		stored = database.DecisionCardOrigin{CardID: view.ID}
	}
	origin := &deciqueue.CardOrigin{Label: stored.Label}
	sessionID := ""
	switch view.Owner.Type {
	case application.DecisionOwnerAutomationClient:
		origin.Kind = "agent"
		origin.Agent = a.decisionAgentName(ctx, view.Owner.ID, view.Owner.Agent)
		sessionID = sessionOfOriginRef(view.OriginRef)
	case application.DecisionOwnerSession:
		origin.Kind = "session"
		sessionID = view.Owner.ID
	default:
		origin.Kind = "person"
	}

	derived := database.DecisionCardOrigin{CardID: view.ID}
	if sessionID != "" {
		if session, err := a.db.GetSession(ctx, sessionID); err == nil && session != nil {
			derived.SessionID = session.ID
			if project, err := a.db.GetProject(ctx, session.ProjectID); err == nil && project != nil {
				derived.Project = project.Name
			}
			if session.TaskID.Valid {
				if task, err := a.db.GetTask(ctx, session.TaskID.Int64); err == nil && task != nil {
					derived.Task = task.Title
				}
			}
			derived.Session = sessionTitle(session.Name, sessionStarted(session.Name, session.StartTime, view.CreatedAt), derived.Task)
		}
	}
	if derived.Project == "" && view.ProjectID != nil {
		if project, err := a.db.GetProject(ctx, *view.ProjectID); err == nil && project != nil {
			derived.Project = project.Name
		}
	}
	if view.ArtifactID != "" {
		if artifact, err := a.db.GetArtifact(ctx, view.ArtifactID); err == nil && artifact != nil {
			derived.Artifact = artifact.Title
		}
	}
	if derived.SessionID == "" && stored.SessionID != "" && stored.SessionID == sessionID {
		// The session is gone: the copy made while it existed tells where the card came from.
		derived.SessionID, derived.Session, derived.Task = stored.SessionID, stored.Session, stored.Task
		if derived.Project == "" {
			derived.Project = stored.Project
		}
	}
	if derived.Artifact == "" {
		derived.Artifact = stored.Artifact
	}
	if derived.Project != stored.Project || derived.Session != stored.Session || derived.Task != stored.Task ||
		derived.Artifact != stored.Artifact || derived.SessionID != stored.SessionID {
		_ = a.db.SaveDecisionCardOrigin(ctx, derived)
	}
	origin.Project, origin.Session, origin.Task, origin.Artifact = derived.Project, derived.Session, derived.Task, derived.Artifact
	if derived.SessionID != "" && derived.SessionID == sessionID {
		if session, err := a.db.GetSession(ctx, derived.SessionID); err == nil && session != nil {
			origin.URL = a.Links().Absolute(ctx, "/app/session/"+derived.SessionID)
		}
	}
	return origin
}

// decisionAgentName is the name shown for an agent: the one kept for it, or
// its slug with a capital, kept the first time it is seen (and editable).
func (a *API) decisionAgentName(ctx context.Context, ownerID, slug string) string {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return ""
	}
	if name, err := a.db.DecisionAgentDisplayName(ctx, ownerID, slug); err == nil && name != "" {
		return name
	}
	name := capitalize(slug)
	_ = a.db.SeedDecisionAgentName(ctx, ownerID, slug, name, false)
	return name
}

// sessionOfOriginRef reads the OpenPoet session of an origin_ref
// "session:<id>" or "session:<id>:<question>".
func sessionOfOriginRef(ref string) string {
	rest, ok := strings.CutPrefix(strings.TrimSpace(ref), "session:")
	if !ok {
		return ""
	}
	id, _, _ := strings.Cut(rest, ":")
	return strings.TrimSpace(id)
}

// sessionTitle is the session's name, "Sessão de 12/12, 15:36" for a session
// nobody named, and nothing when the name only repeats the task ("Task: …").
func sessionTitle(name string, start time.Time, task string) string {
	name = strings.TrimSpace(name)
	if task != "" && (name == "Task: "+task || name == task) {
		return ""
	}
	if name == "" || defaultSessionName.MatchString(name) || clockSessionName.MatchString(name) {
		if start.IsZero() {
			return ""
		}
		return "Sessão de " + start.In(time.Local).Format("02/01, 15:04")
	}
	return name
}

func capitalize(s string) string {
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		return s
	}
	return string(unicode.ToUpper(r)) + s[size:]
}

// ListDecisionAgentNames handles GET /api/decisions/agent-names: the name
// shown for each agent on its cards.
func (a *API) ListDecisionAgentNames(w http.ResponseWriter, r *http.Request) {
	names, err := a.db.ListDecisionAgentNames(r.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not list the agent names")
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"names": names})
}

// SetDecisionAgentName handles PUT /api/decisions/agent-names: a person names
// an agent ({owner_id, slug, display_name}); the cards say it from then on.
func (a *API) SetDecisionAgentName(w http.ResponseWriter, r *http.Request) {
	if !requireDecisionHuman(w, platformUIAuthorization(r)) {
		return
	}
	var input struct {
		OwnerID     string `json:"owner_id"`
		Slug        string `json:"slug"`
		DisplayName string `json:"display_name"`
	}
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	input.OwnerID, input.Slug, input.DisplayName = strings.TrimSpace(input.OwnerID), strings.TrimSpace(input.Slug), strings.TrimSpace(input.DisplayName)
	if input.OwnerID == "" || input.Slug == "" || input.DisplayName == "" || utf8.RuneCountInString(input.DisplayName) > 60 {
		respondError(w, http.StatusBadRequest, "owner_id, slug and display_name (up to 60 characters) are required")
		return
	}
	if err := a.db.SetDecisionAgentName(r.Context(), input.OwnerID, input.Slug, input.DisplayName); err != nil {
		respondError(w, http.StatusInternalServerError, "could not save the name")
		return
	}
	a.deciqueueNotify(r.Context(), application.DecisionChange{})
	w.WriteHeader(http.StatusNoContent)
}
