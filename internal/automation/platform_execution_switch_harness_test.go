package automation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/jsonlview"
	runtime "openpoet/internal/session"
)

type switchExecStore struct {
	proj    *database.Project
	session *database.Session
	segs    []database.SessionSegment
}

func (s *switchExecStore) ListSessions(_ context.Context) ([]database.Session, error) {
	if s.session == nil {
		return nil, nil
	}
	return []database.Session{*s.session}, nil
}
func (s *switchExecStore) GetSession(_ context.Context, id string) (*database.Session, error) {
	if s.session != nil && s.session.ID == id {
		cp := *s.session
		return &cp, nil
	}
	return nil, errors.New("not found")
}
func (s *switchExecStore) GetProject(_ context.Context, id int64) (*database.Project, error) {
	if s.proj != nil && s.proj.ID == id {
		cp := *s.proj
		return &cp, nil
	}
	return nil, errors.New("not found")
}
func (s *switchExecStore) GetTask(_ context.Context, _ int64) (*database.ProjectTask, error) {
	return nil, nil
}
func (s *switchExecStore) GetTaskForSession(_ context.Context, _ string) (*database.ProjectTask, error) {
	return nil, nil
}
func (s *switchExecStore) EndSession(_ context.Context, _, _ string) error                { return nil }
func (s *switchExecStore) UpdateSessionLineage(_ context.Context, _, _, _ string) error   { return nil }
func (s *switchExecStore) UpdateSessionWorkspace(_ context.Context, _, _, _ string) error { return nil }
func (s *switchExecStore) SessionWriteFootprint(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}
func (s *switchExecStore) ProjectIDsForTags(_ context.Context, _ []int64) ([]int64, error) {
	return nil, nil
}
func (s *switchExecStore) ListSessionSegments(_ context.Context, _ string) ([]database.SessionSegment, error) {
	return s.segs, nil
}
func (s *switchExecStore) GetActiveSessionSegment(_ context.Context, _ string) (*database.SessionSegment, error) {
	if len(s.segs) == 0 {
		return nil, nil
	}
	cp := s.segs[len(s.segs)-1]
	return &cp, nil
}
func (s *switchExecStore) GetMaxCodexTranscriptRowID(_ context.Context, _ string) (int64, error) {
	return 0, nil
}
func (s *switchExecStore) CountSessionSegments(_ context.Context, _ string) (int, error) {
	return len(s.segs), nil
}

type switchExecManager struct {
	store *switchExecStore
	busy  bool
	err   error
}

func (m *switchExecManager) StartSession(_ context.Context, _ *database.Project, _ map[string]string) (*database.Session, error) {
	return nil, nil
}
func (m *switchExecManager) StartRemoteSession(_ context.Context, _ *database.Project, _ map[string]string, _ func(string, string) (string, error)) (*database.Session, error) {
	return nil, nil
}
func (m *switchExecManager) ReopenSession(_ context.Context, _ *database.Session, _ *database.Project, _ map[string]string, _ func(string, string) (string, error)) error {
	return nil
}
func (m *switchExecManager) StopSession(_ context.Context, _ string) error { return nil }
func (m *switchExecManager) IsSessionRunning(_ string) bool                { return true }
func (m *switchExecManager) WriteToSession(_ string, _ []byte) error       { return nil }
func (m *switchExecManager) GetSessionOutput(_ string) ([]byte, error)     { return nil, nil }
func (m *switchExecManager) IsSessionBusy(_ string) bool                   { return m.busy }
func (m *switchExecManager) CheckSwitchTarget(_ context.Context, _ *database.Project, _, _ string) (runtime.SwitchTargetSettings, error) {
	return runtime.SwitchTargetSettings{}, nil
}
func (m *switchExecManager) InterruptForSwitch(_ context.Context, _ string) error {
	m.busy = false
	return nil
}
func (m *switchExecManager) AbandonSwitch(_ context.Context, _ string, cause error) error {
	return fmt.Errorf("%w: %w", runtime.ErrSwitchStoppedPrevious, cause)
}
func (m *switchExecManager) SwitchSessionHarness(_ context.Context, req runtime.SwitchHarnessManagerRequest) (*runtime.SwitchHarnessManagerResult, error) {
	if m.busy {
		return nil, runtime.ErrSessionBusy
	}
	if m.err != nil {
		return nil, m.err
	}
	updated := *req.Session
	updated.Backend = req.TargetBackend
	updated.Harness = req.TargetBackend
	if req.TargetBackend == "codex" {
		updated.Harness = "codex/app-server"
	}
	updated.Model = req.TargetModel
	m.store.session = &updated
	closed := &database.SessionSegment{Seq: 1, Backend: req.Session.Backend, Model: req.Session.Model}
	opened := &database.SessionSegment{Seq: 2, Backend: updated.Backend, Harness: updated.Harness, Model: updated.Model}
	m.store.segs = []database.SessionSegment{*closed, *opened}
	return &runtime.SwitchHarnessManagerResult{Session: &updated, ClosedSegment: closed, OpenedSegment: opened}, nil
}

type switchExecTranscript struct{}

func (switchExecTranscript) SessionTranscript(_ context.Context, _ string) ([]*jsonlview.SessionEvent, string, error) {
	return nil, "", nil
}
func (switchExecTranscript) CurrentSegmentTranscript(_ context.Context, _ string) ([]*jsonlview.SessionEvent, string, error) {
	return nil, "", nil
}

func TestAutomationSessionsSwitchHarnessCapabilityRiskAndBusyGuard(t *testing.T) {
	// Verify D3: sessions.switch_harness is registered as R2 (sessions:write, no destructive/approval-required risk).
	var found *PlatformCapabilityDefinition
	for _, def := range sessionPlatformDefinitions() {
		if def.Name == "sessions.switch_harness" {
			cp := def
			found = &cp
			break
		}
	}
	if found == nil {
		t.Fatalf("sessions.switch_harness capability not registered")
	}
	if found.Risk != application.CapabilityRiskWrite || found.Approval != application.ApprovalByPolicy {
		t.Fatalf("D3 violation: expected write/policy (R2), got risk=%q approval=%q", found.Risk, found.Approval)
	}

	workDir := t.TempDir()
	store := &switchExecStore{
		proj: &database.Project{ID: 1, Name: "demo", Path: workDir, Type: "local", Backend: "claude_code"},
		session: &database.Session{
			ID: "s-auto-1", ProjectID: 1, Status: "running", Backend: "claude_code",
			Harness: "claude_code", Model: "opus", WorkDir: workDir, StartTime: time.Now(),
		},
	}
	mgr := &switchExecManager{store: store, busy: true}
	svc := application.NewSessionService(store, mgr, nil, nil, nil, nil, nil, nil)
	svc.SetHarnessSwitchSupport(mgr, store, switchExecTranscript{})
	exec := &sessionPlatformExecutor{service: svc, queries: store, runtime: mgr}

	auth := application.ActionAuthorization{Actor: application.Actor{Type: "automation", ID: "client-1"}}
	cmd, err := exec.Validate(context.Background(), PlatformExecutionInput{
		Handler: "sessions.switch_harness",
		Target:  json.RawMessage(`{"id":"s-auto-1"}`),
		Payload: json.RawMessage(`{"backend":"antigravity","model":"gemini-4-neon","effort":"high"}`),
	})
	if err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	// Busy without force -> session_busy conflict error
	_, err = cmd.Execute(context.Background(), auth)
	var appErr *application.Error
	if !errors.As(err, &appErr) || appErr.Kind != application.ErrorConflict || appErr.Code != "session_busy" {
		t.Fatalf("expected conflict session_busy error, got %v", err)
	}

	// Idle -> succeeds and reports segment_count = 2 on the returned view.
	mgr.busy = false
	out, err := cmd.Execute(context.Background(), auth)
	if err != nil {
		t.Fatalf("Execute idle switch failed: %v", err)
	}
	resMap, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("unexpected output type: %T", out)
	}
	view, ok := resMap["session"].(SessionAutomationView)
	if !ok || view.Backend != "antigravity" || view.SegmentCount != 2 {
		t.Fatalf("unexpected session view after switch: %+v", resMap["session"])
	}

	// Item 14: Automation API rejects opencode, copilot, and acp as switch targets.
	for _, disabled := range []string{"opencode", "copilot", "acp"} {
		_, err := exec.Validate(context.Background(), PlatformExecutionInput{
			Handler: "sessions.switch_harness",
			Target:  json.RawMessage(`{"id":"s-auto-1"}`),
			Payload: json.RawMessage(`{"backend":"` + disabled + `"}`),
		})
		if err == nil || !strings.Contains(err.Error(), "disabled in this version") {
			t.Fatalf("expected disabled target refusal for %q in automation API, got %v", disabled, err)
		}
	}
}
