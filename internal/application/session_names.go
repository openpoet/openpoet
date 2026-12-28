package application

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"openpoet/internal/database"
	"openpoet/internal/sessionname"
)

// SessionNameStore reads and writes session names under the precedence of
// package sessionname. Implemented by *database.DB.
type SessionNameStore interface {
	GetSession(context.Context, string) (*database.Session, error)
	GetTaskForSession(context.Context, string) (*database.ProjectTask, error)
	GetSessionName(context.Context, string) (sessionname.State, error)
	SetSessionName(context.Context, string, sessionname.Name) (sessionname.State, bool, error)
	ReleaseSessionName(context.Context, string) (sessionname.State, bool, error)
}

type SessionRenameEffects interface {
	PublishSessionRename(SessionRename)
}

// SessionNameService names sessions: on request of the person, of the session
// itself or of an automation client, and by itself from the first request and
// from the title the agent's program gives the conversation.
type SessionNameService struct {
	store   SessionNameStore
	effects SessionRenameEffects
}

func NewSessionNameService(store SessionNameStore, effects SessionRenameEffects) *SessionNameService {
	return &SessionNameService{store: store, effects: effects}
}

// SessionNameView is a session's name as callers see it.
type SessionNameView struct {
	SessionID string `json:"session_id"`
	Name      string `json:"name"`
	// Source is clock, request, earlier, program, session, external or user.
	Source string `json:"source"`
	// Locked is set while the name is the person's own choice.
	Locked bool `json:"locked"`
	// AutomaticName is what the session returns to when its name is released.
	AutomaticName string `json:"automatic_name"`
	Changed       bool   `json:"changed"`
}

func sessionNameView(sessionID string, state sessionname.State, changed bool) *SessionNameView {
	return &SessionNameView{
		SessionID: sessionID, Name: state.Shown.Text, Source: string(state.Shown.Source),
		Locked: state.Locked(), AutomaticName: state.Automatic.Text, Changed: changed,
	}
}

type RenameSessionCommand struct {
	SessionID string
	Name      string
	// Release drops the chosen name and returns to the automatic one. Only
	// the person can.
	Release       bool
	Authorization ActionAuthorization
}

func (s *SessionNameService) Get(ctx context.Context, sessionID string) (*SessionNameView, error) {
	state, err := s.store.GetSessionName(ctx, sessionID)
	if err != nil {
		return nil, sessionNameError(err)
	}
	return sessionNameView(sessionID, state, false), nil
}

func (s *SessionNameService) Rename(ctx context.Context, command RenameSessionCommand) (*SessionNameView, error) {
	actor := command.Authorization.Actor
	sessionID := strings.TrimSpace(command.SessionID)
	session, err := s.store.GetSession(ctx, sessionID)
	if err != nil {
		return nil, sessionNameError(err)
	}
	if actor.Type == "session" {
		if actor.ID != sessionID {
			return nil, validationError("session_name_not_own", "A session can only rename itself")
		}
		if !sessionname.FollowsRules(session.Backend) {
			return nil, conflictError("session_name_fixed", "Sessions of this agent keep the name OpenPoet gives them")
		}
	}
	var state sessionname.State
	var changed bool
	if command.Release {
		if actor.Type != "user" {
			return nil, validationError("session_name_release_forbidden", "Only the user can release a session name")
		}
		state, changed, err = s.store.ReleaseSessionName(ctx, sessionID)
	} else {
		var name sessionname.Name
		if name, err = chosenSessionName(command.Name, actor); err != nil {
			return nil, err
		}
		state, changed, err = s.store.SetSessionName(ctx, sessionID, name)
	}
	if err != nil {
		return nil, sessionNameError(err)
	}
	s.publish(sessionID, state, changed)
	return sessionNameView(sessionID, state, changed), nil
}

// ObserveRequest names a session after its first request when it still has
// only the project and the time.
func (s *SessionNameService) ObserveRequest(ctx context.Context, sessionID, request string) error {
	session, err := s.store.GetSession(ctx, sessionID)
	if err != nil || !sessionname.FollowsRules(session.Backend) {
		return err
	}
	state, err := s.store.GetSessionName(ctx, sessionID)
	if err != nil || state.Automatic.Source != sessionname.SourceClock {
		return err
	}
	taskTitle, standard := "", standardSessionRequest(request)
	if standard {
		task, err := s.store.GetTaskForSession(ctx, sessionID)
		if err != nil {
			return err
		}
		if task != nil {
			taskTitle = task.Title
		}
	}
	return s.propose(ctx, sessionID, sessionname.RequestName(redactName(request), redactName(taskTitle), standard), sessionname.SourceRequest)
}

// ObserveTitle takes the title the agent's program gave the conversation.
func (s *SessionNameService) ObserveTitle(ctx context.Context, sessionID, title string) error {
	session, err := s.store.GetSession(ctx, sessionID)
	if err != nil || !sessionname.FollowsRules(session.Backend) {
		return err
	}
	return s.propose(ctx, sessionID, sessionname.FromTitle(redactName(title)), sessionname.SourceProgram)
}

// AwaitsTitle says whether the session would still take a title from its
// program for lack of a better automatic name.
func (s *SessionNameService) AwaitsTitle(ctx context.Context, sessionID string) bool {
	session, err := s.store.GetSession(ctx, sessionID)
	if err != nil || !sessionname.FollowsRules(session.Backend) {
		return false
	}
	state, err := s.store.GetSessionName(ctx, sessionID)
	return err == nil && state.Automatic.Source != sessionname.SourceProgram
}

func (s *SessionNameService) propose(ctx context.Context, sessionID, name string, source sessionname.Source) error {
	if name == "" {
		return nil
	}
	state, changed, err := s.store.SetSessionName(ctx, sessionID, sessionname.Name{Text: name, Source: source})
	if err != nil {
		return err
	}
	s.publish(sessionID, state, changed)
	return nil
}

func (s *SessionNameService) publish(sessionID string, state sessionname.State, changed bool) {
	if changed && s.effects != nil {
		s.effects.PublishSessionRename(SessionRename{SessionID: sessionID, Name: state.Shown.Text})
	}
}

func sessionNameError(err error) error {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return notFoundError("session_not_found", "Session not found", err)
	case errors.Is(err, sessionname.ErrEmpty):
		return validationError("session_name_required", "The session name cannot be empty")
	case errors.Is(err, sessionname.ErrLocked):
		return conflictError("session_name_locked", "The user chose this session's name and locked it. Leave it as it is")
	}
	return err
}

// chosenSessionName validates a name somebody chose. Who asks decides its
// precedence: the person's name locks.
func chosenSessionName(text string, actor Actor) (sessionname.Name, error) {
	source := sessionname.SourceExternal
	switch actor.Type {
	case "user":
		source = sessionname.SourceUser
	case "session":
		source = sessionname.SourceSession
	}
	if source != sessionname.SourceUser {
		text = redactName(text)
	}
	text = sessionname.Clean(text, 0)
	if text == "" {
		return sessionname.Name{}, sessionNameError(sessionname.ErrEmpty)
	}
	if utf8.RuneCountInString(text) > sessionname.MaxLength {
		return sessionname.Name{}, validationError("session_name_too_long", fmt.Sprintf("The session name must not exceed %d characters", sessionname.MaxLength))
	}
	return sessionname.Name{Text: text, Source: source}, nil
}

// redactName hides credentials in a text about to become a name, which is
// shown in lists and sent in events. Nothing is left when nothing else was
// written.
func redactName(text string) string {
	text = redactSessionSuggestionValue(text)
	rest := strings.ReplaceAll(text, "[REDACTED]", "")
	if !strings.ContainsFunc(rest, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return ""
	}
	return text
}

// standardSessionRequest says whether a request is one OpenPoet writes to
// start a session on its task, which describes no work by itself.
func standardSessionRequest(request string) bool {
	request = strings.TrimSpace(request)
	return request == strings.TrimSpace(DefaultTaskStartPrompt) || request == strings.TrimSpace(PlanningTaskStartPrompt)
}

// firstSessionName is the name a session is created with.
func firstSessionName(project *database.Project, task *database.ProjectTask, request string, now time.Time) sessionname.State {
	beginning := sessionname.Beginning{
		Project: project.Name, Request: redactName(request), Standard: standardSessionRequest(request), At: now,
	}
	if task != nil {
		beginning.TaskTitle = task.Title
	}
	name := sessionname.First(project.Backend, beginning)
	return sessionname.State{Shown: name, Automatic: name}
}
