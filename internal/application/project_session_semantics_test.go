package application

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"openpoet/internal/database"
	runtime "openpoet/internal/session"
	"openpoet/internal/sessionname"
)

type semanticPathValidator struct{ calls []string }

func (v *semanticPathValidator) ValidateProjectPath(_ context.Context, path, projectType string) error {
	v.calls = append(v.calls, projectType+":"+path)
	if projectType == "local" && path == "/definitely/not/present" {
		return errors.New("directory does not exist")
	}
	return nil
}

func TestProjectServiceAppliesSharedPathValidationToLocalAndRemoteInputs(t *testing.T) {
	store := newFakeProjectStore()
	paths := &semanticPathValidator{}
	service := NewProjectService(store, fakeEncryptor{}, nil, paths)
	if _, err := service.Create(context.Background(), database.ProjectInput{
		Name: "missing", Path: "/definitely/not/present", Type: "local", Backend: "claude_code",
	}); !ErrorIsKind(err, ErrorValidation) {
		t.Fatalf("local nonexistent path must be rejected, got %v", err)
	}
	remote, err := service.Create(context.Background(), database.ProjectInput{
		Name: "remote", Path: "/definitely/not/present", Type: "remote", Backend: "claude_code",
		SSHHost: "host", SSHPort: 22, SSHUser: "user", SSHAuthType: "password", SSHCredential: "secret",
	})
	if err != nil || remote == nil {
		t.Fatalf("remote path must not require a local directory: project=%v err=%v", remote, err)
	}
	if len(paths.calls) != 2 {
		t.Fatalf("path validator calls = %v", paths.calls)
	}
}

func TestProjectServiceUpdateRevalidatesPathOnlyWhenTheLocationChanges(t *testing.T) {
	paths := &semanticPathValidator{}
	service := NewProjectService(nil, nil, nil, paths)
	current := &database.Project{
		ID: 9, Name: "Gone", Path: "/definitely/not/present", Type: "local", Backend: "codex",
		BackendConfig: `{"runtime":"app-server"}`,
	}
	updated, err := service.projectFromInput(context.Background(), database.ProjectInput{
		Name: current.Name, Path: current.Path, Type: current.Type, Backend: current.Backend,
		BackendConfig: `{"runtime":"app-server","model":"gpt-6-astra","reasoning_effort":"high"}`,
	}, current)
	if err != nil {
		t.Fatalf("model/effort update of a project whose directory is gone must succeed, got %v", err)
	}
	if updated.BackendConfig != `{"runtime":"app-server","model":"gpt-6-astra","reasoning_effort":"high"}` {
		t.Fatalf("backend config = %q", updated.BackendConfig)
	}
	if len(paths.calls) != 0 {
		t.Fatalf("unchanged path must not be validated again, calls = %v", paths.calls)
	}

	moved := &database.Project{ID: 9, Name: "Gone", Path: "/somewhere/else", Type: "local", Backend: "codex"}
	if _, err := service.projectFromInput(context.Background(), database.ProjectInput{
		Name: moved.Name, Path: "/definitely/not/present", Type: "local", Backend: "codex",
	}, moved); !ErrorIsKind(err, ErrorValidation) {
		t.Fatalf("moving a project to a missing directory must be rejected, got %v", err)
	}

	remote := &database.Project{
		ID: 10, Name: "Remote", Path: "/srv/app", Type: "remote", Backend: "codex",
		SSHHost: sql.NullString{String: "old.example.com", Valid: true},
		SSHPort: sql.NullInt64{Int64: 22, Valid: true}, SSHUser: sql.NullString{String: "dev", Valid: true},
	}
	paths.calls = nil
	if _, err := service.projectFromInput(context.Background(), database.ProjectInput{
		Name: remote.Name, Path: remote.Path, Type: "remote", Backend: "codex",
		SSHHost: "new.example.com", SSHPort: 22, SSHUser: "dev", SSHAuthType: "key",
	}, remote); err != nil {
		t.Fatal(err)
	}
	if len(paths.calls) != 1 {
		t.Fatalf("a new SSH host must revalidate the path, calls = %v", paths.calls)
	}
}

func TestProjectServiceClearsBackendConfigWhenBackendChanges(t *testing.T) {
	service := NewProjectService(nil, nil, nil)
	current := &database.Project{
		ID: 7, Name: "Switched", Path: t.TempDir(), Type: "local", Backend: "codex",
		BackendConfig: `{"model":"gpt-5.6-sol","reasoning_effort":"xhigh"}`,
	}
	updated, err := service.projectFromInput(context.Background(), database.ProjectInput{
		Name: current.Name, Path: current.Path, Type: current.Type, Backend: "claude_code",
	}, current)
	if err != nil {
		t.Fatal(err)
	}
	if updated.BackendConfig != "{}" {
		t.Fatalf("backend config = %q, want cleared object", updated.BackendConfig)
	}

	updated, err = service.projectFromInput(context.Background(), database.ProjectInput{
		Name: current.Name, Path: current.Path, Type: current.Type, Backend: "claude_code",
		BackendConfig: `{"model":"gpt-5.6-sol","reasoning_effort":"xhigh"}`,
	}, current)
	if err != nil {
		t.Fatal(err)
	}
	if updated.BackendConfig != "{}" {
		t.Fatalf("explicit foreign backend config = %q, want cleared object", updated.BackendConfig)
	}
}

func TestProjectServiceDuplicateClearsConfigWhenBackendChanges(t *testing.T) {
	store := newFakeProjectStore()
	service := NewProjectService(store, fakeEncryptor{}, nil)
	original, err := service.Create(context.Background(), database.ProjectInput{
		Name: "Codex", Path: t.TempDir(), Type: "local", Backend: "codex",
		BackendConfig: `{"model":"gpt-5.6-sol","reasoning_effort":"xhigh"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	duplicate, err := service.Duplicate(context.Background(), DuplicateProjectCommand{
		ProjectID: original.ID,
		Overrides: database.ProjectInput{Name: "Claude", Backend: "claude_code"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if duplicate.BackendConfig != "{}" {
		t.Fatalf("duplicate backend config = %q, want cleared object", duplicate.BackendConfig)
	}
}

type semanticSessionStore struct {
	project *database.Project
	task    *database.ProjectTask
	ended   string
}

func (s *semanticSessionStore) GetProject(context.Context, int64) (*database.Project, error) {
	copy := *s.project
	return &copy, nil
}
func (s *semanticSessionStore) GetSession(context.Context, string) (*database.Session, error) {
	return nil, sql.ErrNoRows
}
func (s *semanticSessionStore) GetTask(context.Context, int64) (*database.ProjectTask, error) {
	if s.task == nil {
		return nil, sql.ErrNoRows
	}
	copy := *s.task
	return &copy, nil
}
func (s *semanticSessionStore) GetTaskForSession(context.Context, string) (*database.ProjectTask, error) {
	return nil, sql.ErrNoRows
}
func (s *semanticSessionStore) ProjectIDsForTags(_ context.Context, _ []int64) ([]int64, error) {
	return nil, nil
}

func (s *semanticSessionStore) UpdateSessionWorkspace(_ context.Context, _, _, _ string) error {
	return nil
}

func (s *semanticSessionStore) SessionWriteFootprint(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (s *semanticSessionStore) UpdateSessionLineage(_ context.Context, _, _, _ string) error {
	return nil
}

func (s *semanticSessionStore) EndSession(_ context.Context, _ string, status string) error {
	s.ended = status
	return nil
}

type semanticSessionManager struct {
	starts      int
	environment map[string]string
	writes      [][]byte
}

func (m *semanticSessionManager) StartSession(_ context.Context, project *database.Project, environment map[string]string) (*database.Session, error) {
	m.starts++
	m.environment = environment
	return &database.Session{ID: "session-1", ProjectID: project.ID, Status: "running"}, nil
}
func (m *semanticSessionManager) StartRemoteSession(ctx context.Context, project *database.Project, environment map[string]string, _ func(string, string) (string, error)) (*database.Session, error) {
	return m.StartSession(ctx, project, environment)
}
func (*semanticSessionManager) ReopenSession(context.Context, *database.Session, *database.Project, map[string]string, func(string, string) (string, error)) error {
	return nil
}
func (*semanticSessionManager) StopSession(context.Context, string) error { return nil }
func (*semanticSessionManager) IsSessionRunning(string) bool              { return false }
func (m *semanticSessionManager) WriteToSession(_ string, value []byte) error {
	m.writes = append(m.writes, append([]byte(nil), value...))
	return nil
}
func (*semanticSessionManager) GetSessionOutput(string) ([]byte, error) { return nil, nil }

type semanticSessionEnvironment struct{ values map[string]string }

func (p semanticSessionEnvironment) SessionEnvironment(context.Context, *database.Project) (map[string]string, error) {
	return p.values, nil
}

type semanticTaskLinker struct{ task *database.ProjectTask }

func (l semanticTaskLinker) LinkSession(context.Context, LinkSessionTaskCommand) (*LinkSessionTaskResult, error) {
	return &LinkSessionTaskResult{Task: l.task, SessionName: l.task.Title}, nil
}

type semanticTaskNotifier struct {
	session string
	task    int64
}

func (n *semanticTaskNotifier) NotifyTaskLoaded(_ context.Context, session string, task *database.ProjectTask) error {
	n.session, n.task = session, task.ID
	return nil
}

type semanticSyncer struct{ err error }

func (s semanticSyncer) SyncToProject(context.Context, *database.Project) error { return s.err }

func TestSessionServiceCreateOwnsProviderEnvironmentNamingAndTaskNotification(t *testing.T) {
	project := &database.Project{ID: 7, Name: "OpenPoet", Type: "local", Backend: "claude_code"}
	task := &database.ProjectTask{ID: 9, ProjectID: 7, Title: "Integrate the client", Description: "full integration"}
	store := &semanticSessionStore{project: project, task: task}
	manager := &semanticSessionManager{}
	notifier := &semanticTaskNotifier{}
	effects := &phase3SessionEffects{}
	service := NewSessionService(store, manager, semanticSyncer{}, semanticTaskLinker{task: task}, nil, nil, nil, effects, SessionCreationCollaborators{
		Environment: semanticSessionEnvironment{values: map[string]string{"ANTHROPIC_API_KEY": "runtime-secret"}},
		Tasks:       notifier, Now: func() time.Time { return time.Date(2026, 7, 9, 14, 5, 6, 0, time.UTC) },
	})

	taskID := task.ID
	created, err := service.Create(context.Background(), CreateSessionCommand{ProjectID: project.ID, TaskID: &taskID, Authorization: phase3Actor})
	if err != nil {
		t.Fatal(err)
	}
	if created.Name != task.Title || manager.environment["ANTHROPIC_API_KEY"] != "runtime-secret" {
		t.Fatalf("session=%+v environment=%v", created, manager.environment)
	}
	if notifier.session != created.ID || notifier.task != task.ID {
		t.Fatalf("task notification = %+v", notifier)
	}
	effectJSON, _ := json.Marshal(effects.changes)
	if string(effectJSON) == "" || containsBytes(effectJSON, []byte("runtime-secret")) {
		t.Fatalf("provider secret crossed effect boundary: %s", effectJSON)
	}

	store.task = nil
	created, err = service.Create(context.Background(), CreateSessionCommand{ProjectID: project.ID, Authorization: phase3Actor})
	if err != nil {
		t.Fatal(err)
	}
	if created.Name != "OpenPoet · 09/07 14:05" || startedAs(manager) != (sessionname.Name{Text: created.Name, Source: sessionname.SourceClock}) {
		t.Fatalf("automatic name not handed to the manager: session=%+v name=%+v", created, startedAs(manager))
	}
}

// startedAs is the name the manager was told to write with the session's row.
func startedAs(manager *semanticSessionManager) sessionname.Name {
	return sessionname.Decode(manager.environment[runtime.RequestNameEnv]).Shown
}

func TestSessionServiceCreateNamesTheSessionBeforeItStarts(t *testing.T) {
	task := &database.ProjectTask{ID: 9, ProjectID: 7, Title: "Fix login"}
	for _, tc := range []struct {
		what, backend string
		command       CreateSessionCommand
		actor         Actor
		want          sessionname.Name
	}{
		{"request", "claude_code", CreateSessionCommand{CustomPrompt: "Study the login"}, phase3Actor.Actor, sessionname.Name{Text: "Study the login", Source: sessionname.SourceRequest}},
		{"standard request", "claude_code", CreateSessionCommand{TaskID: &task.ID, AutoStartTaskPrompt: true}, phase3Actor.Actor, sessionname.Name{Text: "Fix login", Source: sessionname.SourceRequest}},
		{"secret in the request", "claude_code", CreateSessionCommand{CustomPrompt: "use password=" + strings.Repeat("x", 12)}, phase3Actor.Actor, sessionname.Name{Text: "use [REDACTED]", Source: sessionname.SourceRequest}},
		{"named by a client", "claude_code", CreateSessionCommand{Name: " Login ", CustomPrompt: "Study"}, Actor{Type: "automation_client", ID: "c"}, sessionname.Name{Text: "Login", Source: sessionname.SourceExternal}},
		{"named by a parent session", "claude_code", CreateSessionCommand{Name: "Login"}, Actor{Type: "session", ID: "s"}, sessionname.Name{Text: "Login", Source: sessionname.SourceSession}},
		{"codex", "codex", CreateSessionCommand{CustomPrompt: "Study the login"}, phase3Actor.Actor, sessionname.Name{Text: "OpenPoet (14:05:06)", Source: sessionname.SourceEarlier}},
		{"codex on a task", "codex", CreateSessionCommand{TaskID: &task.ID, AutoStartTaskPrompt: true}, phase3Actor.Actor, sessionname.Name{Text: "Task: Fix login", Source: sessionname.SourceEarlier}},
	} {
		manager := &semanticSessionManager{}
		service := NewSessionService(
			&semanticSessionStore{project: &database.Project{ID: 7, Name: "OpenPoet", Type: "local", Backend: tc.backend}, task: task},
			manager, semanticSyncer{}, semanticTaskLinker{task: task}, nil, nil, nil, nil, SessionCreationCollaborators{
				Now: func() time.Time { return time.Date(2026, 7, 9, 14, 5, 6, 0, time.UTC) },
			})
		tc.command.ProjectID, tc.command.Authorization = 7, phase3Actor
		tc.command.Authorization.Actor = tc.actor
		if _, err := service.Create(context.Background(), tc.command); err != nil {
			t.Fatalf("%s: %v", tc.what, err)
		}
		if got := startedAs(manager); got != tc.want {
			t.Errorf("%s: started as %+v, want %+v", tc.what, got, tc.want)
		}
	}
}

func TestMergeTrustedSessionEnvironmentAllowsRemoteProviderTunnelMarker(t *testing.T) {
	destination := map[string]string{}
	if err := mergeTrustedSessionEnvironment(destination, map[string]string{
		"OPENPOET_REMOTE_PROVIDER_TUNNEL": "1",
	}); err != nil {
		t.Fatalf("trusted tunnel marker must be accepted: %v", err)
	}
	if destination["OPENPOET_REMOTE_PROVIDER_TUNNEL"] != "1" {
		t.Fatalf("tunnel marker not merged: %v", destination)
	}
}

func TestMergeTrustedSessionEnvironmentRejectsUnknownOpenPoetKey(t *testing.T) {
	err := mergeTrustedSessionEnvironment(map[string]string{}, map[string]string{
		"OPENPOET_UNTRUSTED": "1",
	})
	if !ErrorIsKind(err, ErrorValidation) {
		t.Fatalf("unknown OPENPOET_ key must be rejected, got %v", err)
	}
}

func TestSessionServiceCreateTreatsConfigurationSyncFailureAsBestEffort(t *testing.T) {
	manager := &semanticSessionManager{}
	service := NewSessionService(
		&semanticSessionStore{project: &database.Project{ID: 7, Name: "OpenPoet", Type: "local", Backend: "claude_code"}},
		manager, semanticSyncer{err: errors.New("sync failed")}, nil, nil, nil, nil, nil,
	)
	if _, err := service.Create(context.Background(), CreateSessionCommand{ProjectID: 7, Authorization: phase3Actor}); err != nil {
		t.Fatalf("configuration sync failure must not abort session creation: %v", err)
	}
	if manager.starts != 1 {
		t.Fatalf("manager should start despite sync failure: %d", manager.starts)
	}
}

func containsBytes(value, target []byte) bool {
	if len(target) == 0 || len(value) < len(target) {
		return false
	}
	for i := 0; i <= len(value)-len(target); i++ {
		matched := true
		for j := range target {
			if value[i+j] != target[j] {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}
