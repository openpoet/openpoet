package application

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"openpoet/internal/database"
	"openpoet/internal/jsonlview"
	runtime "openpoet/internal/session"
)

type fakeSwitchStore struct {
	mu       sync.Mutex
	projects map[int64]*database.Project
	sessions map[string]*database.Session
	tasks    map[string]*database.ProjectTask
	segments map[string][]database.SessionSegment
	maxRowID int64
	written  []string
}

func newFakeSwitchStore() *fakeSwitchStore {
	return &fakeSwitchStore{
		projects: map[int64]*database.Project{},
		sessions: map[string]*database.Session{},
		tasks:    map[string]*database.ProjectTask{},
		segments: map[string][]database.SessionSegment{},
	}
}

func (s *fakeSwitchStore) GetProject(_ context.Context, id int64) (*database.Project, error) {
	if p, ok := s.projects[id]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, sql.ErrNoRows
}
func (s *fakeSwitchStore) GetSession(_ context.Context, id string) (*database.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess, ok := s.sessions[id]; ok {
		cp := *sess
		return &cp, nil
	}
	return nil, sql.ErrNoRows
}
func (s *fakeSwitchStore) GetTask(_ context.Context, id int64) (*database.ProjectTask, error) {
	return nil, sql.ErrNoRows
}
func (s *fakeSwitchStore) GetTaskForSession(_ context.Context, id string) (*database.ProjectTask, error) {
	return s.tasks[id], nil
}
func (s *fakeSwitchStore) EndSession(_ context.Context, id, status string) error { return nil }
func (s *fakeSwitchStore) UpdateSessionLineage(_ context.Context, _, _, _ string) error {
	return nil
}
func (s *fakeSwitchStore) UpdateSessionWorkspace(_ context.Context, _, _, _ string) error {
	return nil
}
func (s *fakeSwitchStore) SessionWriteFootprint(_ context.Context, _ string) ([]string, error) {
	return s.written, nil
}
func (s *fakeSwitchStore) ProjectIDsForTags(_ context.Context, _ []int64) ([]int64, error) {
	return nil, nil
}
func (s *fakeSwitchStore) ListSessionSegments(_ context.Context, id string) ([]database.SessionSegment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]database.SessionSegment(nil), s.segments[id]...), nil
}
func (s *fakeSwitchStore) GetActiveSessionSegment(_ context.Context, id string) (*database.SessionSegment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	segs := s.segments[id]
	if len(segs) == 0 {
		return nil, nil
	}
	cp := segs[len(segs)-1]
	return &cp, nil
}
func (s *fakeSwitchStore) GetMaxCodexTranscriptRowID(_ context.Context, _ string) (int64, error) {
	return s.maxRowID, nil
}

type fakeSwitchMgr struct {
	mu           sync.Mutex
	store        *fakeSwitchStore
	running      map[string]bool
	busy         bool
	switchErr    error
	lastReq      *runtime.SwitchHarnessManagerRequest
	calls        int
	seqBySession map[string]int
}

func (m *fakeSwitchMgr) StartSession(_ context.Context, _ *database.Project, _ map[string]string) (*database.Session, error) {
	return nil, nil
}
func (m *fakeSwitchMgr) StartRemoteSession(_ context.Context, _ *database.Project, _ map[string]string, _ func(string, string) (string, error)) (*database.Session, error) {
	return nil, nil
}
func (m *fakeSwitchMgr) ReopenSession(_ context.Context, _ *database.Session, _ *database.Project, _ map[string]string, _ func(string, string) (string, error)) error {
	return nil
}
func (m *fakeSwitchMgr) StopSession(_ context.Context, _ string) error { return nil }
func (m *fakeSwitchMgr) IsSessionRunning(id string) bool               { return m.running[id] }
func (m *fakeSwitchMgr) WriteToSession(_ string, _ []byte) error       { return nil }
func (m *fakeSwitchMgr) GetSessionOutput(_ string) ([]byte, error)     { return nil, nil }
func (m *fakeSwitchMgr) IsSessionBusy(_ string) bool                   { return m.busy }
func (m *fakeSwitchMgr) CheckSwitchTarget(_ context.Context, _ *database.Project, _, _ string) (runtime.SwitchTargetSettings, error) {
	return runtime.SwitchTargetSettings{}, nil
}
func (m *fakeSwitchMgr) InterruptForSwitch(_ context.Context, _ string) error {
	m.busy = false
	return nil
}
func (m *fakeSwitchMgr) AbandonSwitch(_ context.Context, _ string, cause error) error {
	return fmt.Errorf("%w: %w", runtime.ErrSwitchStoppedPrevious, cause)
}

func (m *fakeSwitchMgr) SwitchSessionHarness(_ context.Context, req runtime.SwitchHarnessManagerRequest) (*runtime.SwitchHarnessManagerResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	cp := req
	m.lastReq = &cp
	if m.busy {
		return nil, runtime.ErrSessionBusy
	}
	if m.switchErr != nil {
		return nil, m.switchErr
	}
	if m.seqBySession == nil {
		m.seqBySession = map[string]int{}
	}
	prevSeq := m.seqBySession[req.Session.ID]
	if prevSeq == 0 {
		prevSeq = 1
	}
	nextSeq := prevSeq + 1
	m.seqBySession[req.Session.ID] = nextSeq

	now := time.Now()
	closed := &database.SessionSegment{
		SessionID:              req.Session.ID,
		Seq:                    prevSeq,
		Backend:                req.Session.Backend,
		Harness:                req.Session.Harness,
		ProviderSessionID:      req.Session.ProviderSessionID,
		Model:                  req.Session.Model,
		Effort:                 req.Session.Effort,
		StartedAt:              req.Session.StartTime,
		EndedAt:                sql.NullTime{Time: now, Valid: true},
		TranscriptSnapshotJSON: req.OutgoingSnapshotJSON,
	}
	harness := req.TargetBackend
	if req.TargetBackend == "codex" {
		harness = "codex/app-server"
	}
	opened := &database.SessionSegment{
		SessionID:         req.Session.ID,
		Seq:               nextSeq,
		Backend:           req.TargetBackend,
		Harness:           harness,
		ProviderSessionID: fmt.Sprintf("%s-native-%d", req.TargetBackend, nextSeq),
		Model:             req.TargetModel,
		RequestedModel:    req.TargetModel,
		Effort:            req.TargetEffort,
		StartedAt:         now,
		SwitchReason:      req.Reason,
		SwitchedBy:        req.SwitchedBy,
		HandoffChars:      req.HandoffChars,
		HandoffMessages:   req.HandoffMessages,
		HandoffTruncated:  req.HandoffTruncated,
	}
	updated := *req.Session
	updated.Backend = req.TargetBackend
	updated.Harness = harness
	updated.ProviderSessionID = opened.ProviderSessionID
	updated.Model = req.TargetModel
	updated.RequestedModel = req.TargetModel
	updated.Effort = req.TargetEffort
	updated.Status = "running"

	m.store.mu.Lock()
	m.store.sessions[updated.ID] = &updated
	segs := m.store.segments[updated.ID]
	if len(segs) == 0 {
		segs = append(segs, *closed)
	} else {
		segs[len(segs)-1] = *closed
	}
	segs = append(segs, *opened)
	m.store.segments[updated.ID] = segs
	m.store.mu.Unlock()
	m.running[updated.ID] = true

	return &runtime.SwitchHarnessManagerResult{
		Session:       &updated,
		ClosedSegment: closed,
		OpenedSegment: opened,
	}, nil
}

type fakeSwitchTranscriptReader struct {
	full          []*jsonlview.SessionEvent
	fullReason    string
	fullErr       error
	current       []*jsonlview.SessionEvent
	currentReason string
	currentErr    error
}

func (f *fakeSwitchTranscriptReader) SessionTranscript(_ context.Context, _ string) ([]*jsonlview.SessionEvent, string, error) {
	return f.full, f.fullReason, f.fullErr
}
func (f *fakeSwitchTranscriptReader) CurrentSegmentTranscript(_ context.Context, _ string) ([]*jsonlview.SessionEvent, string, error) {
	return f.current, f.currentReason, f.currentErr
}

type recordingSwitchEffects struct {
	changes []SessionChange
	records []SessionHarnessSwitchRecord
}

func (r *recordingSwitchEffects) PublishSessionChange(_ context.Context, change SessionChange) {
	r.changes = append(r.changes, change)
}
func (r *recordingSwitchEffects) RecordSessionHarnessSwitch(_ context.Context, rec SessionHarnessSwitchRecord) {
	r.records = append(r.records, rec)
}

type fakeInitialInputCapture struct {
	mu      sync.Mutex
	prompts []string
	ch      chan string
}

func (f *fakeInitialInputCapture) SubmitInitialSessionPrompt(_ context.Context, _ string, prompt string) error {
	f.mu.Lock()
	f.prompts = append(f.prompts, prompt)
	f.mu.Unlock()
	if f.ch != nil {
		f.ch <- prompt
	}
	return nil
}

func TestSwitchHarnessBidirectionalAllPairsClaudeAntigravityCodex(t *testing.T) {
	pairs := [][2]string{
		{"claude_code", "antigravity"},
		{"antigravity", "claude_code"},
		{"claude_code", "codex"},
		{"codex", "claude_code"},
		{"antigravity", "codex"},
		{"codex", "antigravity"},
	}

	for _, pair := range pairs {
		from, to := pair[0], pair[1]
		t.Run(from+"_to_"+to, func(t *testing.T) {
			store := newFakeSwitchStore()
			workDir := t.TempDir()
			store.projects[1] = &database.Project{ID: 1, Name: "demo", Path: workDir, Type: "local", Backend: from}
			store.sessions["s-1"] = &database.Session{
				ID: "s-1", ProjectID: 1, Status: "running", Backend: from, Harness: from,
				ProviderSessionID: from + "-orig", Model: "model-a", Effort: "high",
				WorkDir: workDir, StartTime: time.Now().Add(-time.Hour),
			}
			store.tasks["s-1"] = &database.ProjectTask{ID: 7, Title: "Test bidirectional", Status: "in_progress"}

			mgr := &fakeSwitchMgr{store: store, running: map[string]bool{"s-1": true}}
			effects := &recordingSwitchEffects{}
			initInput := &fakeInitialInputCapture{ch: make(chan string, 2)}
			reader := &fakeSwitchTranscriptReader{
				full: []*jsonlview.SessionEvent{
					makeTextEvent("u1111111", "user", "", "Check /plan and implement handler", time.Now().Add(-5*time.Minute)),
					makeTextEvent("a1111111", "assistant", "model-a", "Implemented initial handler.", time.Now().Add(-4*time.Minute)),
				},
			}
			reader.current = reader.full

			svc := NewSessionService(store, mgr, nil, nil, nil, nil, nil, effects, SessionCreationCollaborators{
				InitialInput: initInput,
			})
			svc.SetHarnessSwitchSupport(mgr, store, reader)

			res, err := svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
				SessionID:     "s-1",
				Backend:       to,
				Model:         "model-b",
				Effort:        "medium",
				Reason:        "testing " + from + " to " + to,
				Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
			})
			if err != nil {
				t.Fatalf("SwitchHarness(%s -> %s): %v", from, to, err)
			}
			if res.Session.ID != "s-1" || res.From.Backend != from || res.To.Backend != to {
				t.Fatalf("unexpected switch result: from=%+v to=%+v", res.From, res.To)
			}
			if to == "codex" && res.To.Harness != "codex/app-server" {
				t.Fatalf("codex target must always use codex/app-server, got %q", res.To.Harness)
			}
			if !strings.Contains(mgr.lastReq.HandoffPrompt, "Implemented initial handler.") {
				t.Fatalf("handoff did not carry conversation history")
			}
			if to == "antigravity" && !strings.Contains(mgr.lastReq.HandoffPrompt, "/\u2060plan") {
				t.Fatalf("antigravity handoff must neutralize /plan with word joiner")
			}
			// D1: idle_with_optional_prompt must NOT auto-deliver any prompt when Prompt == "".
			time.Sleep(30 * time.Millisecond)
			initInput.mu.Lock()
			sent := len(initInput.prompts)
			initInput.mu.Unlock()
			if sent != 0 {
				t.Fatalf("D1 violation: auto-sent %d prompt(s) when none requested", sent)
			}
			if len(effects.records) != 1 || effects.records[0].ToBackend != to {
				t.Fatalf("expected harness switch audit record, got %+v", effects.records)
			}
		})
	}
}

func TestSwitchHarnessBusyReturnsConflict409AndForceSucceeds(t *testing.T) {
	store := newFakeSwitchStore()
	workDir := t.TempDir()
	store.projects[1] = &database.Project{ID: 1, Name: "demo", Path: workDir, Type: "local", Backend: "claude_code"}
	store.sessions["s-busy"] = &database.Session{
		ID: "s-busy", ProjectID: 1, Status: "running", Backend: "claude_code", Harness: "claude_code",
		WorkDir: workDir, StartTime: time.Now(),
	}
	mgr := &fakeSwitchMgr{store: store, running: map[string]bool{"s-busy": true}, busy: true}
	svc := NewSessionService(store, mgr, nil, nil, nil, nil, nil, &recordingSwitchEffects{})
	svc.SetHarnessSwitchSupport(mgr, store, &fakeSwitchTranscriptReader{})

	_, err := svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:     "s-busy",
		Backend:       "antigravity",
		Model:         "gemini-4-neon",
		Effort:        "high",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Kind != ErrorConflict || appErr.Code != "session_busy" {
		t.Fatalf("expected Conflict session_busy error, got %v", err)
	}
	if mgr.calls != 0 {
		t.Fatalf("expected preflight busy rejection before calling SwitchSessionHarness, calls=%d", mgr.calls)
	}

	// Passing Force=true overrides the busy guard.
	res, err := svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:     "s-busy",
		Backend:       "antigravity",
		Model:         "gemini-4-neon",
		Effort:        "high",
		Force:         true,
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	if err != nil || res.To.Backend != "antigravity" {
		t.Fatalf("expected forced switch to succeed, res=%+v err=%v", res, err)
	}
}

func TestSwitchHarnessBootFailurePreservesSessionAndHistory(t *testing.T) {
	store := newFakeSwitchStore()
	workDir := t.TempDir()
	store.projects[1] = &database.Project{ID: 1, Name: "demo", Path: workDir, Type: "local", Backend: "claude_code"}
	store.sessions["s-fail"] = &database.Session{
		ID: "s-fail", ProjectID: 1, Status: "running", Backend: "claude_code", Harness: "claude_code",
		ProviderSessionID: "orig-claude-id", Model: "opus", WorkDir: workDir, StartTime: time.Now(),
	}
	mgr := &fakeSwitchMgr{
		store:     store,
		running:   map[string]bool{"s-fail": true},
		switchErr: errors.New("target CLI failed to authenticate"),
	}
	effects := &recordingSwitchEffects{}
	svc := NewSessionService(store, mgr, nil, nil, nil, nil, nil, effects)
	svc.SetHarnessSwitchSupport(mgr, store, &fakeSwitchTranscriptReader{})

	_, err := svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:     "s-fail",
		Backend:       "codex",
		Model:         "gpt-5.3-codex",
		Effort:        "high",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	if err == nil || !strings.Contains(err.Error(), "previous session and history left intact") {
		t.Fatalf("expected safe failure error, got %v", err)
	}
	sess, _ := store.GetSession(context.Background(), "s-fail")
	if sess.Backend != "claude_code" || sess.ProviderSessionID != "orig-claude-id" {
		t.Fatalf("session was mutated on boot failure: %+v", sess)
	}
	if len(effects.records) != 0 {
		t.Fatalf("no switch audit should be recorded on failed switch")
	}
}

func TestSwitchHarnessUnansweredQuotaMessageAndOptionalPromptDelivery(t *testing.T) {
	store := newFakeSwitchStore()
	workDir := t.TempDir()
	store.projects[1] = &database.Project{ID: 1, Name: "demo", Path: workDir, Type: "local", Backend: "claude_code"}
	store.sessions["s-quota"] = &database.Session{
		ID: "s-quota", ProjectID: 1, Status: "error", ErrorReason: "usage limit reached",
		Backend: "claude_code", Harness: "claude_code", WorkDir: workDir, StartTime: time.Now(),
	}
	mgr := &fakeSwitchMgr{store: store, running: map[string]bool{}}
	initInput := &fakeInitialInputCapture{ch: make(chan string, 1)}
	reader := &fakeSwitchTranscriptReader{
		full: []*jsonlview.SessionEvent{
			makeTextEvent("u0000001", "user", "", "Run migration audit", time.Now().Add(-3*time.Minute)),
			makeTextEvent("a0000002", "assistant", "claude-opus-4-6", "Audit passed.", time.Now().Add(-2*time.Minute)),
			makeTextEvent("u0000003", "user", "", "NOW_APPLY_FINAL_PATCH: update billing retries", time.Now().Add(-time.Minute)),
		},
	}
	reader.current = reader.full

	svc := NewSessionService(store, mgr, nil, nil, nil, nil, nil, &recordingSwitchEffects{}, SessionCreationCollaborators{
		InitialInput: initInput,
	})
	svc.SetHarnessSwitchSupport(mgr, store, reader)

	res, err := svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:     "s-quota",
		Backend:       "antigravity",
		Model:         "gemini-4-neon",
		Effort:        "high",
		Prompt:        "Please pick up the pending billing retry patch.",
		Reason:        "claude quota exhausted",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	if err != nil {
		t.Fatalf("SwitchHarness on quota-errored session failed: %v", err)
	}
	if !strings.Contains(res.Handoff.UnansweredUserPrompt, "NOW_APPLY_FINAL_PATCH") {
		t.Fatalf("expected unanswered prompt surfaced in result, got %q", res.Handoff.UnansweredUserPrompt)
	}
	if !strings.Contains(mgr.lastReq.HandoffPrompt, "## Pending Unanswered User Request") {
		t.Fatalf("expected pending unanswered request section in handoff prompt")
	}

	select {
	case delivered := <-initInput.ch:
		if delivered != "Please pick up the pending billing retry patch." {
			t.Fatalf("unexpected optional prompt delivered: %q", delivered)
		}
	case <-time.After(time.Second):
		t.Fatalf("expected explicit optional prompt to be delivered")
	}
}

func TestSwitchHarnessDisablesTier2TargetsAndAllowsExitingLegacyTier2(t *testing.T) {
	store := newFakeSwitchStore()
	workDir := t.TempDir()
	store.projects[1] = &database.Project{ID: 1, Name: "demo", Path: workDir, Type: "local", Backend: "claude_code"}
	store.sessions["s-t2"] = &database.Session{
		ID: "s-t2", ProjectID: 1, Status: "running", Backend: "claude_code", Harness: "claude_code",
		WorkDir: workDir, StartTime: time.Now(),
	}
	mgr := &fakeSwitchMgr{store: store, running: map[string]bool{"s-t2": true}}
	svc := NewSessionService(store, mgr, nil, nil, nil, nil, nil, &recordingSwitchEffects{})
	svc.SetHarnessSwitchSupport(mgr, store, &fakeSwitchTranscriptReader{})

	// Item 14: opencode, copilot, and acp are disabled as switch targets with clear reasons.
	for _, disabled := range []string{"opencode", "copilot", "acp"} {
		_, err := svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
			SessionID: "s-t2", Backend: disabled, Model: "default", Effort: "medium",
			Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
		})
		var appErr *Error
		if !errors.As(err, &appErr) || appErr.Code != "unsupported_switch_target" {
			t.Fatalf("expected unsupported_switch_target for %q, got %v", disabled, err)
		}
		if mgr.calls != 0 {
			t.Fatalf("disabled target %q must not invoke manager", disabled)
		}
	}

	// Exiting a legacy session that already ran on opencode -> claude_code still works with a gap warning.
	store.sessions["s-legacy-oc"] = &database.Session{
		ID: "s-legacy-oc", ProjectID: 1, Status: "running", Backend: "opencode", Harness: "opencode",
		WorkDir: workDir, StartTime: time.Now(),
	}
	mgr.running["s-legacy-oc"] = true
	reader := &fakeSwitchTranscriptReader{currentReason: "unsupported_backend", fullReason: "unsupported_backend"}
	svc.SetHarnessSwitchSupport(mgr, store, reader)
	res, err := svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID: "s-legacy-oc", Backend: "claude_code", Model: "opus", Effort: "high",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	if err != nil {
		t.Fatalf("exiting legacy opencode failed: %v", err)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "Previous segment ran on opencode") {
		t.Fatalf("expected legacy Tier 2 exit gap warning, got %+v", res.Warnings)
	}
}

func TestSwitchHarnessRefusesClaudeOnRemoteWindows(t *testing.T) {
	store := newFakeSwitchStore()
	store.projects[1] = &database.Project{
		ID: 1, Name: "win-remote", Path: `C:\Users\dev\repo`, Type: "remote", Backend: "codex",
	}
	store.sessions["s-win"] = &database.Session{
		ID: "s-win", ProjectID: 1, Status: "running", Backend: "codex", Harness: "codex/app-server",
		WorkDir: `C:\Users\dev\repo`, StartTime: time.Now(),
	}
	mgr := &fakeSwitchMgr{store: store, running: map[string]bool{"s-win": true}}
	decrypt := func(s, _ string) (string, error) { return s, nil }
	svc := NewSessionService(store, mgr, nil, nil, nil, nil, decrypt, &recordingSwitchEffects{})
	svc.SetHarnessSwitchSupport(mgr, store, &fakeSwitchTranscriptReader{})

	_, err := svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:     "s-win",
		Backend:       "claude_code",
		Model:         "opus",
		Effort:        "high",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "unsupported_target" {
		t.Fatalf("expected unsupported_target for remote Windows claude_code, got %v", err)
	}
	if mgr.calls != 0 {
		t.Fatalf("must refuse remote Windows claude_code before touching active runner, calls=%d", mgr.calls)
	}
}

func TestSwitchHarnessSkipPermissionsConsultsProjectAndEndedRequiresApproval(t *testing.T) {
	store := newFakeSwitchStore()
	workDir := t.TempDir()
	// Project initially DISABLES DangerouslySkipPermissions even though the session previously had it on.
	store.projects[1] = &database.Project{
		ID: 1, Name: "demo", Path: workDir, Type: "local", Backend: "claude_code",
		DangerouslySkipPermissions: false,
	}
	store.sessions["s-perm"] = &database.Session{
		ID: "s-perm", ProjectID: 1, Status: "running", Backend: "claude_code", Harness: "claude_code",
		SkipPermissions: true, WorkDir: workDir, StartTime: time.Now(),
	}
	mgr := &fakeSwitchMgr{store: store, running: map[string]bool{"s-perm": true}}
	svc := NewSessionService(store, mgr, nil, nil, nil, nil, nil, &recordingSwitchEffects{})
	svc.SetHarnessSwitchSupport(mgr, store, &fakeSwitchTranscriptReader{})

	// 1. Live session, project revoked skip-permissions -> MUST NOT inherit.
	res1, err := svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:     "s-perm",
		Backend:       "antigravity",
		Model:         "gemini-4-neon",
		Effort:        "high",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	if err != nil {
		t.Fatalf("live switch when project revoked skip-permissions failed: %v", err)
	}
	if mgr.lastReq.SkipPermissions == nil || *mgr.lastReq.SkipPermissions {
		t.Fatalf("expected SkipPermissions=false when project disallows it, got %v", mgr.lastReq.SkipPermissions)
	}
	if len(res1.Warnings) == 0 {
		t.Fatalf("expected warning when skip-permissions could not be inherited")
	}

	// 2. Live session, project allows skip-permissions -> inherits true.
	store.projects[1].DangerouslySkipPermissions = true
	store.sessions["s-perm"].SkipPermissions = true
	_, err = svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:     "s-perm",
		Backend:       "claude_code",
		Model:         "opus",
		Effort:        "high",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	if err != nil {
		t.Fatalf("live switch when project allows skip-permissions failed: %v", err)
	}
	if mgr.lastReq.SkipPermissions == nil || !*mgr.lastReq.SkipPermissions {
		t.Fatalf("expected live switch to inherit SkipPermissions=true when project allows it")
	}

	// 3. Ended session with SkipPermissions=true and omitted override -> MUST NOT silently re-enable.
	mgr.running["s-perm"] = false
	store.sessions["s-perm"].Status = "stopped"
	store.sessions["s-perm"].SkipPermissions = true
	_, err = svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:     "s-perm",
		Backend:       "codex",
		Model:         "gpt-5.3-codex",
		Effort:        "high",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	if err != nil {
		t.Fatalf("ended session switch with default permissions failed: %v", err)
	}
	if mgr.lastReq.SkipPermissions == nil || *mgr.lastReq.SkipPermissions {
		t.Fatalf("ended session must NOT silently inherit SkipPermissions=true without explicit approval")
	}

	// 4. Ended session explicitly requesting SkipPermissions=true without explicit approval -> refused.
	mgr.running["s-perm"] = false
	store.sessions["s-perm"].Status = "stopped"
	yes := true
	_, err = svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:                  "s-perm",
		Backend:                    "antigravity",
		Model:                      "gemini-4-neon",
		Effort:                     "high",
		DangerouslySkipPermissions: &yes,
		Authorization: ActionAuthorization{
			Actor:                  Actor{Type: "automation", ID: "bot"},
			AllowUnsafePermissions: true,
			Approved:               false,
		},
	})
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "action_approval_required" {
		t.Fatalf("expected action_approval_required when ended session requests skip-permissions without approval, got %v", err)
	}

	// 5. Ended session explicitly requesting SkipPermissions=true WITH explicit approval -> succeeds with true.
	_, err = svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:                  "s-perm",
		Backend:                    "antigravity",
		Model:                      "gemini-4-neon",
		Effort:                     "high",
		DangerouslySkipPermissions: &yes,
		Authorization: ActionAuthorization{
			Actor:                  Actor{Type: "automation", ID: "bot"},
			AllowUnsafePermissions: true,
			Approved:               true,
			ApprovedBy:             "owner",
			Reason:                 "re-approved skip permissions on switch",
		},
	})
	if err != nil {
		t.Fatalf("expected explicitly approved ended-session skip-permissions switch to succeed, got %v", err)
	}
	if mgr.lastReq.SkipPermissions == nil || !*mgr.lastReq.SkipPermissions {
		t.Fatalf("expected SkipPermissions=true when explicitly approved")
	}
}

func TestSwitchHarnessRefusesWhenTranscriptReadFails(t *testing.T) {
	store := newFakeSwitchStore()
	workDir := t.TempDir()
	store.projects[1] = &database.Project{ID: 1, Name: "demo", Path: workDir, Type: "local", Backend: "claude_code"}
	store.sessions["s-read-err"] = &database.Session{
		ID: "s-read-err", ProjectID: 1, Status: "running", Backend: "claude_code", Harness: "claude_code",
		WorkDir: workDir, StartTime: time.Now(),
	}
	mgr := &fakeSwitchMgr{store: store, running: map[string]bool{"s-read-err": true}}
	reader := &fakeSwitchTranscriptReader{
		fullErr: errors.New("sftp read timeout"),
	}
	svc := NewSessionService(store, mgr, nil, nil, nil, nil, nil, &recordingSwitchEffects{})
	svc.SetHarnessSwitchSupport(mgr, store, reader)

	_, err := svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:     "s-read-err",
		Backend:       "antigravity",
		Model:         "gemini-4-neon",
		Effort:        "high",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	if err == nil {
		t.Fatalf("expected switch to be refused when transcript read fails")
	}
	var appErr *Error
	if !errors.As(err, &appErr) || appErr.Code != "transcript_read_failed" {
		t.Fatalf("expected transcript_read_failed error, got %v", err)
	}
	if mgr.calls != 0 {
		t.Fatalf("manager must not be invoked when transcript read fails, calls=%d", mgr.calls)
	}

	// Current segment read failure must also refuse the switch.
	reader.fullErr = nil
	reader.currentErr = errors.New("disk I/O error")
	_, err = svc.SwitchHarness(context.Background(), SwitchHarnessCommand{
		SessionID:     "s-read-err",
		Backend:       "antigravity",
		Model:         "gemini-4-neon",
		Effort:        "high",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	if err == nil || mgr.calls != 0 {
		t.Fatalf("expected current-segment read error to refuse switch, err=%v calls=%d", err, mgr.calls)
	}
}

type simApplicationRunner struct {
	mu         sync.Mutex
	startHook  func(context.Context) error
	startErr   error
	providerID string
	staging    bool
	stopped    bool
	done       chan struct{}
	closeOnce  sync.Once
}

func newSimApplicationRunner(providerID string, staging bool) *simApplicationRunner {
	return &simApplicationRunner{
		providerID: providerID,
		staging:    staging,
		done:       make(chan struct{}),
	}
}

func (r *simApplicationRunner) Start(ctx context.Context) error {
	r.mu.Lock()
	hook := r.startHook
	r.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.startErr
}
func (r *simApplicationRunner) Stop() error {
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
	r.closeOnce.Do(func() { close(r.done) })
	return nil
}
func (r *simApplicationRunner) Write(b []byte) (int, error)    { return len(b), nil }
func (r *simApplicationRunner) Resize(rows, cols uint16) error { return nil }
func (r *simApplicationRunner) Wait() error                    { <-r.done; return nil }
func (r *simApplicationRunner) PID() int                       { return 9001 }
func (r *simApplicationRunner) Done() <-chan struct{}          { return r.done }
func (r *simApplicationRunner) IsTurnActive() bool             { return false }
func (r *simApplicationRunner) ProviderSessionID() string      { return r.providerID }
func (r *simApplicationRunner) CommitStaging()                 { r.mu.Lock(); r.staging = false; r.mu.Unlock() }

func TestSwitchHarnessRealManagerBootFailureAndConcurrency(t *testing.T) {
	db, err := database.New(t.TempDir() + "/real-mgr.db")
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	workDir := t.TempDir()
	proj := &database.Project{
		Name:          "real-mgr-demo",
		Path:          workDir,
		Type:          "local",
		Backend:       "claude_code",
		BackendConfig: `{"model":"opus","reasoning_effort":"high"}`,
	}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	sess := &database.Session{
		ID:                "sess-real-mgr-1",
		ProjectID:         proj.ID,
		Name:              "Real Manager Switch",
		Status:            "running",
		Backend:           "claude_code",
		Harness:           "claude_code",
		ProviderSessionID: "orig-claude-real-1",
		Model:             "opus",
		RequestedModel:    "opus",
		Effort:            "high",
		WorkDir:           workDir,
		StartTime:         time.Now().Add(-time.Minute),
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := db.UpdateSessionProviderSessionID(ctx, sess.ID, "orig-claude-real-1"); err != nil {
		t.Fatalf("UpdateSessionProviderSessionID: %v", err)
	}

	mgr := runtime.NewManager(db, nil, "127.0.0.1:0")
	origRunner := newSimApplicationRunner("orig-claude-real-1", false)
	mgr.RegisterRunningRunnerForTest(sess, origRunner)

	reader := &fakeSwitchTranscriptReader{
		full: []*jsonlview.SessionEvent{
			makeTextEvent("u-real-1", "user", "", "Keep this history intact", time.Now().Add(-30*time.Second)),
			makeTextEvent("a-real-1", "assistant", "claude-opus-4-6", "Confirmed.", time.Now().Add(-20*time.Second)),
		},
	}
	reader.current = reader.full
	effects := &recordingSwitchEffects{}
	svc := NewSessionService(db, mgr, nil, nil, nil, nil, nil, effects)
	svc.SetHarnessSwitchSupport(mgr, db, reader)

	// 1. BootFailurePreservesSessionAndHistory with REAL Manager + simulated failing runner.
	mgr.SetSwitchRunnerFactory(func(p *database.Project, b runtime.BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *runtime.SessionConfig, _ func(string, string) (string, error)) (runtime.Runner, error) {
		r := newSimApplicationRunner("", cfg.Staging)
		r.startErr = errors.New("simulated CLI boot failure")
		return r, nil
	}, -1)

	_, err = svc.SwitchHarness(ctx, SwitchHarnessCommand{
		SessionID:     sess.ID,
		Backend:       "antigravity",
		Model:         "gemini-4-neon",
		Effort:        "high",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	if err == nil || !strings.Contains(err.Error(), "previous session and history left intact") {
		t.Fatalf("expected safe cross-backend failure error, got %v", err)
	}
	if origRunner.stopped {
		t.Fatalf("original live runner was stopped on cross-backend boot failure")
	}
	stored, _ := db.GetSession(ctx, sess.ID)
	if stored.Backend != "claude_code" || stored.ProviderSessionID != "orig-claude-real-1" || stored.Status != "running" {
		t.Fatalf("DB mutated on real-manager boot failure: %+v", stored)
	}
	segs, _ := db.ListSessionSegments(ctx, sess.ID)
	if len(segs) != 0 {
		t.Fatalf("expected 0 segments after boot failure, got %d", len(segs))
	}

	// 2. Concurrent SwitchHarness + SendInputWithAck + second SwitchHarness on real Manager:
	// - Input during switch fails with 409 session_switching.
	// - Second concurrent switch blocks until first commits, then switches FROM the first
	//   switch's new backend/segment (no mixed ID/model/history).
	enteredFirst := make(chan struct{})
	releaseFirst := make(chan struct{})
	var callNum int
	var callMu sync.Mutex
	mgr.SetSwitchRunnerFactory(func(p *database.Project, b runtime.BackendStrategy, env map[string]string, out func([]byte), args []string, cfg *runtime.SessionConfig, _ func(string, string) (string, error)) (runtime.Runner, error) {
		callMu.Lock()
		callNum++
		n := callNum
		callMu.Unlock()
		r := newSimApplicationRunner(fmt.Sprintf("%s-native-%d", b.Type(), n), cfg.Staging)
		if n == 1 {
			r.startHook = func(context.Context) error {
				close(enteredFirst)
				<-releaseFirst
				return nil
			}
		}
		return r, nil
	}, -1)

	res1Ch := make(chan *SwitchHarnessResult, 1)
	err1Ch := make(chan error, 1)
	go func() {
		res, serr := svc.SwitchHarness(ctx, SwitchHarnessCommand{
			SessionID:     sess.ID,
			Backend:       "antigravity",
			Model:         "gemini-4-neon",
			Effort:        "high",
			Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
		})
		res1Ch <- res
		err1Ch <- serr
	}()

	<-enteredFirst

	// Concurrent SendInputWithAck during switch must be rejected with conflict (session_switching or session_busy).
	_, sendErr := svc.SendInputWithAck(ctx, SendSessionInputCommand{
		SessionID:     sess.ID,
		Text:          "must not vanish during switch",
		Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
	})
	var sendAppErr *Error
	if !errors.As(sendErr, &sendAppErr) || sendAppErr.Kind != ErrorConflict {
		t.Fatalf("expected conflict error sending input during switch, got %v", sendErr)
	}

	// Second concurrent switch must wait on lifecycle lock and switch antigravity -> codex cleanly.
	res2Ch := make(chan *SwitchHarnessResult, 1)
	err2Ch := make(chan error, 1)
	go func() {
		res, serr := svc.SwitchHarness(ctx, SwitchHarnessCommand{
			SessionID:     sess.ID,
			Backend:       "codex",
			Model:         "gpt-5.3-codex",
			Effort:        "high",
			Authorization: ActionAuthorization{Actor: Actor{Type: "user", ID: "dev"}},
		})
		res2Ch <- res
		err2Ch <- serr
	}()

	close(releaseFirst)
	if serr := <-err1Ch; serr != nil {
		t.Fatalf("first concurrent switch failed: %v", serr)
	}
	res1 := <-res1Ch
	if serr := <-err2Ch; serr != nil {
		t.Fatalf("second concurrent switch failed: %v", serr)
	}
	res2 := <-res2Ch
	if res1.From.Backend != "claude_code" || res1.To.Backend != "antigravity" {
		t.Fatalf("unexpected first switch endpoints: %+v -> %+v", res1.From, res1.To)
	}
	if res2.From.Backend != "antigravity" || res2.From.ProviderSessionID != res1.To.ProviderSessionID || res2.To.Backend != "codex" {
		t.Fatalf("second concurrent switch mixed state! first.To=%+v second.From=%+v second.To=%+v", res1.To, res2.From, res2.To)
	}
	finalSegs, _ := db.ListSessionSegments(ctx, sess.ID)
	if len(finalSegs) != 3 {
		t.Fatalf("expected 3 cleanly chained segments after serialized concurrent switches, got %d", len(finalSegs))
	}
}
