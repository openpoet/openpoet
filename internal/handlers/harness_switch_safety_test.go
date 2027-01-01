package handlers

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"openpoet/internal/database"
	"openpoet/internal/jsonlview"
	"openpoet/internal/session"
	"openpoet/internal/sessiontoken"
	"openpoet/internal/websocket"
)

// recordingRunner is a live agent that records what is typed into it.
type recordingRunner struct {
	mu      sync.Mutex
	written strings.Builder
	done    chan struct{}
	once    sync.Once
}

func (r *recordingRunner) Start(context.Context) error { return nil }
func (r *recordingRunner) Stop() error                 { r.once.Do(func() { close(r.done) }); return nil }
func (r *recordingRunner) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.written.Write(b)
}
func (r *recordingRunner) Resize(uint16, uint16) error { return nil }
func (r *recordingRunner) Wait() error                 { <-r.done; return nil }
func (r *recordingRunner) PID() int                    { return 1 }
func (r *recordingRunner) Done() <-chan struct{}       { return r.done }
func (r *recordingRunner) text() string                { r.mu.Lock(); defer r.mu.Unlock(); return r.written.String() }

type switchFixture struct {
	db     *database.DB
	hub    *websocket.Hub
	mgr    *session.Manager
	api    *API
	sess   *database.Session
	runner *recordingRunner
}

func newSwitchFixture(t *testing.T) *switchFixture {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "switch.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	hub := websocket.NewHub()
	go hub.Run()
	t.Cleanup(hub.Stop)
	ctx := context.Background()
	dir := t.TempDir()
	proj := &database.Project{Name: "demo", Path: dir, Type: "local", Backend: "claude_code"}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	sess := &database.Session{
		ID: "sess-switching", ProjectID: proj.ID, Status: "running", Backend: "claude_code", Harness: "claude_code",
		ProviderSessionID: "claude-1", Model: "opus", RequestedModel: "opus", Effort: "high", WorkDir: dir, StartTime: time.Now(),
	}
	if err := db.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	mgr := session.NewManager(db, hub, "127.0.0.1:0")
	f := &switchFixture{db: db, hub: hub, mgr: mgr, sess: sess, api: &API{db: db, sessionMgr: mgr}, runner: &recordingRunner{done: make(chan struct{})}}
	return f
}

func (f *switchFixture) goLive(t *testing.T) {
	t.Helper()
	f.mgr.RegisterRunningRunnerForTest(f.sess, f.runner)
	t.Cleanup(func() { _ = f.runner.Stop() })
}

type wsMessage struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

func (f *switchFixture) dial(t *testing.T) (send func(kind string, data any), next func(kind string) wsMessage) {
	t.Helper()
	router := chi.NewRouter()
	router.Get("/ws/{id}", NewWebSocketHandler(f.hub, f.api, nil).HandleSessionWS)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	conn, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws/"+f.sess.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	send = func(kind string, data any) {
		raw, _ := json.Marshal(map[string]any{"type": kind, "data": data})
		if err := conn.Write(ctx, coderws.MessageText, raw); err != nil {
			t.Fatal(err)
		}
	}
	next = func(kind string) wsMessage {
		t.Helper()
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("waiting for %s: %v", kind, err)
			}
			var msg wsMessage
			if json.Unmarshal(raw, &msg) == nil && msg.Type == kind {
				return msg
			}
		}
	}
	return send, next
}

func (f *switchFixture) row(t *testing.T) *database.Session {
	t.Helper()
	row, err := f.db.GetSession(context.Background(), f.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// The restore after a restart works from a list read earlier; by its turn the
// session may be running again.
func TestAutoRestoreLeavesRunningSessionAlone(t *testing.T) {
	f := newSwitchFixture(t)
	stale := f.row(t)
	f.goLive(t)
	if err := f.api.AutoRestoreSession(context.Background(), stale); err != nil {
		t.Fatalf("restore = %v", err)
	}
	// A restore that fails before reaching the runner used to end the row too.
	stale.ProjectID = 9999
	if err := f.api.AutoRestoreSession(context.Background(), stale); err != nil {
		t.Fatalf("restore = %v", err)
	}
	r := NewRemoteReconnector(f.api, f.db, f.mgr.IsSessionRunning)
	if err := r.endSession(context.Background(), f.sess.ID, "error"); err != nil {
		t.Fatal(err)
	}
	if got := f.row(t).Status; got != "running" || !f.mgr.IsSessionRunning(f.sess.ID) {
		t.Fatalf("live session ended: status = %q", got)
	}
}

func TestAutoRestoreDoesNotBringBackTheReplacedAgent(t *testing.T) {
	f := newSwitchFixture(t)
	stale := f.row(t)
	f.commitSwitch(t, "antigravity", `[]`)
	err := f.api.AutoRestoreSession(context.Background(), stale)
	if !errors.Is(err, session.ErrSessionChanged) || IsRestoreReopenError(err) {
		t.Fatalf("restore = %v", err)
	}
	if row := f.row(t); row.Backend != "antigravity" || f.mgr.IsSessionRunning(f.sess.ID) {
		t.Fatalf("backend = %q, running = %v", row.Backend, f.mgr.IsSessionRunning(f.sess.ID))
	}
}

// A restore that arrives after a switch owns neither the row nor the lane.
func TestAutoRestoreOfASwitchedSessionTouchesNothing(t *testing.T) {
	f := newSwitchFixture(t)
	ctx := context.Background()
	ws := &database.Workspace{ProjectID: f.sess.ProjectID, Kind: "worktree", Name: "lane", Path: t.TempDir(), Status: "ready"}
	if err := f.db.CreateWorkspace(ctx, ws, "test"); err != nil {
		t.Fatal(err)
	}
	if err := f.db.LeaseWorkspaceForSession(ctx, ws.ID, f.sess.ID); err != nil {
		t.Fatal(err)
	}
	leasedBy := func() string {
		got, err := f.db.GetWorkspace(ctx, ws.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.LeasedBySessionID.String
	}
	stale := f.row(t)
	f.commitSwitch(t, "antigravity", `[]`)
	if err := f.api.AutoRestoreSession(ctx, stale); !errors.Is(err, session.ErrSessionChanged) {
		t.Fatalf("restore = %v", err)
	}
	if row := f.row(t); row.Status != "running" || leasedBy() != f.sess.ID {
		t.Fatalf("status = %q, lane leased by %q", row.Status, leasedBy())
	}
	// Already ended: the lane the restore itself took goes back, the status stays.
	if err := f.db.EndSession(ctx, f.sess.ID, "completed"); err != nil {
		t.Fatal(err)
	}
	if err := f.api.AutoRestoreSession(ctx, stale); !errors.Is(err, session.ErrSessionChanged) {
		t.Fatalf("restore = %v", err)
	}
	if row := f.row(t); row.Status != "completed" || leasedBy() != "" {
		t.Fatalf("status = %q, lane leased by %q", row.Status, leasedBy())
	}
}

func TestRemoteReconnectLeavesSwitchedSessionAlone(t *testing.T) {
	h := newReconnectHarness()
	h.status["s"] = "running"
	h.restore = func(time.Duration, *database.Session) error {
		return errors.Join(errors.New("not restoring"), session.ErrSessionChanged)
	}
	h.r.Dropped("s")
	h.r.wg.Wait()
	if len(h.attempts) != 1 || len(h.ends) != 0 {
		t.Fatalf("attempts=%d ends=%v", len(h.attempts), h.ends)
	}
}

func (f *switchFixture) commitSwitch(t *testing.T, target, snapshot string) {
	t.Helper()
	if _, _, err := f.db.CommitHarnessSwitch(context.Background(), database.HarnessSwitchCommitParams{
		SessionID:      f.sess.ID,
		ClosingSegment: database.SessionSegment{Backend: "claude_code", Harness: "claude_code", ProviderSessionID: "claude-1", TranscriptSnapshotJSON: snapshot},
		OpeningSegment: database.SessionSegment{Backend: target, Harness: target, ProviderSessionID: "new-1"},
		SessionUpdate:  database.SessionHarnessSwitchUpdate{Backend: target, Harness: target, ProviderSessionID: "new-1", Status: "running"},
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *switchFixture) events(t *testing.T) (events []*jsonlview.SessionEvent, reason string) {
	t.Helper()
	router := chi.NewRouter()
	router.Get("/{id}", NewStructuredViewHandler(f.db, f.hub, nil).GetSessionEvents)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/"+f.sess.ID, nil))
	if json.Unmarshal(rec.Body.Bytes(), &events) == nil {
		return events, ""
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body = %s", rec.Body.String())
	}
	return nil, body.Reason
}

func TestDamagedSnapshotIsAnErrorNotAnEmptySegment(t *testing.T) {
	f := newSwitchFixture(t)
	f.commitSwitch(t, "antigravity", `[{"type":"user"`)
	h := NewStructuredViewHandler(f.db, f.hub, nil)
	if _, _, err := h.readStitchedSessionTranscript(context.Background(), f.sess.ID, true); err == nil {
		t.Fatal("a switch would hand over a history with a hole in it")
	}
	events, _ := f.events(t)
	for _, ev := range events {
		if ev.Type == "notice" && ev.Level == "error" && strings.HasPrefix(ev.UUID, "history-unreadable-") {
			return
		}
	}
	t.Fatalf("the view hides that a segment could not be read: %d events", len(events))
}

func TestUnreadableTranscriptIsNotAnEmptyOne(t *testing.T) {
	f := newSwitchFixture(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	h := NewStructuredViewHandler(f.db, f.hub, nil)
	source, reason := h.resolveJSONLSourceContext(context.Background(), f.sess.ID)
	if reason != "" || !strings.HasPrefix(source.localPath, home) {
		t.Fatalf("source = %+v, %q", source, reason)
	}
	if events, reason := f.events(t); reason != "" || len(events) != 0 {
		t.Fatalf("no transcript yet: %d events, reason %q", len(events), reason)
	}
	if err := os.MkdirAll(source.localPath, 0o755); err != nil { // exists, cannot be read
		t.Fatal(err)
	}
	if _, reason := f.events(t); reason != "read_failed" {
		t.Fatalf("reason = %q", reason)
	}
	if _, _, err := h.ReadCurrentSegmentEvents(context.Background(), f.sess.ID); err == nil {
		t.Fatal("the switch would treat it as an empty conversation")
	}
	if _, err := f.db.ExecContext(context.Background(), `ALTER TABLE session_segments RENAME TO session_segments_gone`); err != nil {
		t.Fatal(err)
	}
	if _, reason := f.events(t); reason != "read_failed" {
		t.Fatalf("segments unreadable: reason = %q", reason)
	}
	if _, _, err := h.ReadCurrentSegmentEvents(context.Background(), f.sess.ID); err == nil || !strings.Contains(err.Error(), "segment") {
		t.Fatalf("segments unreadable: %v", err)
	}
}

type failingSFTPRead struct{ err error }

func (f failingSFTPRead) Fileread(*sftp.Request) (io.ReaderAt, error) { return nil, f.err }

// startFailingSFTP serves an SFTP host where opening any file fails with err.
func startFailingSFTP(t *testing.T, err error) *net.TCPAddr {
	t.Helper()
	handlers := sftp.InMemHandler()
	handlers.FileGet = failingSFTPRead{err}
	return startSFTP(t, handlers)
}

func startSFTP(t *testing.T, handlers sftp.Handlers) *net.TCPAddr {
	t.Helper()
	_, key, kerr := ed25519.GenerateKey(rand.Reader)
	if kerr != nil {
		t.Fatal(kerr)
	}
	signer, kerr := ssh.NewSignerFromKey(key)
	if kerr != nil {
		t.Fatal(kerr)
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	ln, kerr := net.Listen("tcp", "127.0.0.1:0")
	if kerr != nil {
		t.Fatal(kerr)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			tcp, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func() {
				defer tcp.Close()
				_, chans, reqs, serr := ssh.NewServerConn(tcp, cfg)
				if serr != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, chReqs, cerr := nc.Accept()
					if cerr != nil {
						return
					}
					go func() {
						for req := range chReqs {
							isSFTP := req.Type == "subsystem"
							_ = req.Reply(isSFTP, nil)
							if isSFTP {
								go func() { _ = sftp.NewRequestServer(ch, handlers).Serve() }()
							}
						}
					}()
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr)
}

// Permission denied, a dropped connection and the like used to read as "this
// session has no conversation yet".
func TestRemoteTranscriptOpenErrorIsNotAMissingFile(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		fail bool
	}{"missing": {os.ErrNotExist, false}, "denied": {os.ErrPermission, true}} {
		t.Run(name, func(t *testing.T) {
			addr := startFailingSFTP(t, tc.err)
			db, sess := newRemoteTranscriptTest(t)
			h := NewStructuredViewHandler(db, nil, nil)
			source, _ := h.resolveJSONLSourceContext(context.Background(), sess.ID)
			source.project.SSHHost = sql.NullString{String: addr.IP.String(), Valid: true}
			source.project.SSHPort = sql.NullInt64{Int64: int64(addr.Port), Valid: true}
			source.project.SSHUser = sql.NullString{String: "dev", Valid: true}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			events, err := h.readRemoteEvents(ctx, source)
			if (err != nil) != tc.fail || len(events) != 0 {
				t.Fatalf("read = %d events, %v", len(events), err)
			}
			if tc.fail && !strings.Contains(err.Error(), "open remote transcript") {
				t.Fatalf("failed before the open: %v", err)
			}
		})
	}
}

// The handler has accepted the token by the time it first reads the body.
type pausedHookBody struct {
	io.Reader
	reading, resume chan struct{}
	once            sync.Once
}

func (b *pausedHookBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.reading); <-b.resume })
	return b.Reader.Read(p)
}

func TestClaudeHookCannotRenameAnotherLaunchAfterSwitch(t *testing.T) {
	f := newSwitchFixture(t)
	f.goLive(t)
	ctx := context.Background()
	token, hash, err := sessiontoken.NewHookToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.UpdateSessionTokenHashes(ctx, f.sess.ID, "", hash); err != nil {
		t.Fatal(err)
	}
	h := NewHookHandler(f.hub, nil, f.mgr)
	body := &pausedHookBody{Reader: strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"claude-old"}`), reading: make(chan struct{}), resume: make(chan struct{})}
	req := httptest.NewRequest(http.MethodPost, "/api/hooks/event", body)
	req.Header.Set("X-Session-ID", f.sess.ID)
	req.Header.Set("X-Hook-Token", token)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); h.HandleEvent(w, req) }()
	select {
	case <-body.reading:
	case <-done:
		t.Fatalf("hook rejected before reading: %d", w.Code)
	}
	proj, err := f.db.GetProject(ctx, f.sess.ProjectID)
	if err != nil {
		close(body.resume)
		t.Fatal(err)
	}
	f.mgr.SetSwitchRunnerFactory(func(*database.Project, session.BackendStrategy, map[string]string, func([]byte), []string, *session.SessionConfig, func(string, string) (string, error)) (session.Runner, error) {
		return &recordingRunner{done: make(chan struct{})}, nil
	}, -1)
	sw, err := f.mgr.SwitchSessionHarness(ctx, session.SwitchHarnessManagerRequest{Session: f.sess, Project: proj, TargetBackend: "claude_code", TargetModel: "opus", TargetEffort: "high"})
	close(body.resume)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	defer f.mgr.StopSession(ctx, f.sess.ID)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("late request status = %d", w.Code)
	}
	// Even an event that got past the body check immediately before the
	// switch cannot update the row after it, or notify source watchers.
	f.mgr.OnProviderSessionIDChange = func(string, string) { t.Error("stale launch notified watchers") }
	f.mgr.PersistHookProviderSessionID(ctx, f.sess.ID, "claude-raced", "Claude", hash)
	row, err := f.db.GetSession(ctx, f.sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row.ProviderSessionID == "" || row.ProviderSessionID != sw.OpenedSegment.ProviderSessionID {
		t.Fatalf("hook HTTP %d: got %q, want new UUID %q", w.Code, row.ProviderSessionID, sw.OpenedSegment.ProviderSessionID)
	}
}

func TestEndedSessionRejectsRevokedAndMissingHookToken(t *testing.T) {
	f := newSwitchFixture(t)
	ctx := context.Background()
	token, hash, err := sessiontoken.NewHookToken()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.UpdateSessionTokenHashes(ctx, f.sess.ID, "", hash); err != nil {
		t.Fatal(err)
	}
	if err := f.db.EndSession(ctx, f.sess.ID, "stopped"); err != nil {
		t.Fatal(err)
	}
	h := NewHookHandler(f.hub, nil, f.mgr)
	for _, value := range []string{token, ""} {
		req := httptest.NewRequest(http.MethodPost, "/api/hooks/event", strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"revoked"}`))
		req.Header.Set("X-Session-ID", f.sess.ID)
		req.Header.Set("X-Hook-Token", value)
		w := httptest.NewRecorder()
		h.HandleEvent(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("ended session: HTTP %d", w.Code)
		}
	}
	if updated, err := f.db.UpdateLaunchProviderSessionID(ctx, f.sess.ID, "revoked", ""); err != nil || updated {
		t.Fatalf("revoked update = %v, %v", updated, err)
	}
}
