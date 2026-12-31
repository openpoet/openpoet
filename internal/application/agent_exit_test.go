package application

import (
	"context"
	"errors"
	"testing"

	"openpoet/internal/database"
	runtime "openpoet/internal/session"
)

// A step after the start fails and the agent just started ignores the stop: it
// is still in its lane, so neither the lane nor the row may be let go.
func TestFailedCreateKeepsTheLaneOfAnAgentThatDoesNotExit(t *testing.T) {
	for _, exits := range []bool{true, false} {
		root := t.TempDir()
		store := &phase3Store{
			project: &database.Project{ID: 7, Path: root, Type: "local", Backend: "claude_code"},
			session: &database.Session{ID: "created", ProjectID: 7, Status: "running"},
			task:    &database.ProjectTask{ID: 3, ProjectID: 7, Title: "demo", Status: "in_progress"},
		}
		lanes := &isolateWorkspaces{lane: &database.Workspace{ID: "ws-1", ProjectID: 7, Path: root, Status: "ready"}}
		manager := &phase3SessionManager{running: true}
		if !exits {
			manager.stopErr = runtime.ErrAgentDidNotExit
		}
		service := NewSessionService(store, manager, nil, nil, nil, nil, nil, &phase3SessionEffects{}, SessionCreationCollaborators{Workspaces: lanes})
		task := int64(3)
		_, err := service.Create(context.Background(), CreateSessionCommand{ // without a task linker the link fails
			ProjectID: 7, TaskID: &task, WorkspaceID: "ws-1", Model: "opus", Effort: "high", Authorization: isolateApproval(),
		})
		if ErrorCode(err) != "session_task_linker_unavailable" {
			t.Fatalf("create = %v", err)
		}
		if lanes.bound != "ws-1:created" {
			t.Fatalf("agent exits=%v: the lane was left under its reservation (bound %q)", exits, lanes.bound)
		}
		if want := map[bool]string{true: "error", false: "running"}[exits]; store.session.Status != want {
			t.Fatalf("agent exits=%v: row %q, want %q", exits, store.session.Status, want)
		}
	}
}

func TestStopReportsAnAgentThatDoesNotExit(t *testing.T) {
	store := &phase3Store{
		project: &database.Project{ID: 7, Path: t.TempDir(), Type: "local", Backend: "claude_code"},
		session: &database.Session{ID: "s1", ProjectID: 7, Status: "running"},
	}
	manager := &phase3SessionManager{running: true, stopErr: errors.Join(errors.New("session s1"), runtime.ErrAgentDidNotExit)}
	service := NewSessionService(store, manager, nil, nil, nil, nil, nil, &phase3SessionEffects{}, SessionCreationCollaborators{})
	_, err := service.Stop(context.Background(), StopSessionCommand{SessionID: "s1", Authorization: isolateApproval()})
	if ErrorCode(err) != "agent_did_not_exit" || store.session.Status != "running" {
		t.Fatalf("stop = %v, row %q", err, store.session.Status)
	}
}
