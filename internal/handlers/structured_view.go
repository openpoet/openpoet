package handlers

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"openpoet/internal/database"
	"openpoet/internal/files"
	"openpoet/internal/jsonlview"
	"openpoet/internal/websocket"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// StructuredViewHandler manages JSONL file watchers for the structured view.
type StructuredViewHandler struct {
	db                   *database.DB
	hub                  *websocket.Hub
	decryptFunc          func(string, string) (string, error)
	recordEffectiveModel func(context.Context, string, string) error
	recordTitle          func(context.Context, string, string) error
	awaitsTitle          func(context.Context, string) bool
	titleWatched         sync.Map // session ids WatchForTitle already followed

	mu                    sync.Mutex
	watchers              map[string]*watcherEntry // sessionID → watcher
	nextWatcherGeneration uint64

	// endedTranscripts caches the parsed transcripts of ended remote
	// sessions: they no longer change, and each read otherwise costs an SSH
	// connection plus the whole file.
	transcriptMu     sync.Mutex
	endedTranscripts []endedTranscript
	// liveTranscripts keeps what was already parsed of running remote
	// sessions, so the next read fetches only the bytes appended since.
	liveTranscripts []liveTranscript
}

type liveTranscript struct {
	key        string // session id | provider session id
	remotePath string
	transcript *jsonlview.Transcript
}

type endedTranscript struct {
	key    string
	events []*jsonlview.SessionEvent
}

const (
	// remoteTranscriptTimeout bounds one remote transcript read, so a slow or
	// unreachable host fails the caller in time instead of holding it for minutes.
	remoteTranscriptTimeout = 20 * time.Second
	maxEndedTranscripts     = 4
	maxLiveTranscripts      = 8
)

func (h *StructuredViewHandler) SetEffectiveModelRecorder(recorder func(context.Context, string, string) error) {
	h.recordEffectiveModel = recorder
}

type watcherEntry struct {
	stopFunc   func()
	generation uint64
}

// jsonlSource describes where the JSONL file for a session lives.
type jsonlSource struct {
	isRemote  bool
	localPath string            // set when isRemote=false
	project   *database.Project // set when isRemote=true
	sessionID string
	// endedKey identifies the finished transcript of an ended session (empty
	// while the session can still write to it).
	endedKey string
	// liveKey identifies the transcript of a remote session for incremental reads.
	liveKey string
}

func NewStructuredViewHandler(db *database.DB, hub *websocket.Hub, decryptFunc func(string, string) (string, error)) *StructuredViewHandler {
	return &StructuredViewHandler{
		db:          db,
		hub:         hub,
		decryptFunc: decryptFunc,
		watchers:    make(map[string]*watcherEntry),
	}
}

// GetSessionEvents returns parsed JSONL events for a session's structured view.
func (h *StructuredViewHandler) GetSessionEvents(w http.ResponseWriter, r *http.Request) {
	sessionID := chi.URLParam(r, "id")

	source, reason := h.resolveJSONLSource(r, sessionID)
	if reason != "" {
		respondJSON(w, http.StatusOK, map[string]any{
			"events": []any{},
			"reason": reason,
		})
		return
	}

	var events []*jsonlview.SessionEvent
	var err error

	if source.isRemote {
		events, err = h.readRemoteEvents(r.Context(), source)
	} else {
		events, err = jsonlview.ParseFile(source.localPath)
	}

	if err != nil {
		log.Printf("[StructuredView] Error reading events for session %s: %v", sessionID, err)
		respondJSON(w, http.StatusOK, []any{})
		return
	}
	if events == nil {
		events = []*jsonlview.SessionEvent{}
	}
	h.recordLatestEffectiveModel(r.Context(), sessionID, events)

	respondJSON(w, http.StatusOK, events)
}

// ReconcileEffectiveModel reads the trusted transcript source for a session and
// records the latest main-agent assistant model. It is invoked after Stop hooks
// so /model changes are reflected even when Structured View is closed.
//
// The same read yields the title the program gave the conversation, so a
// remote session needs no second connection for it.
func (h *StructuredViewHandler) ReconcileEffectiveModel(ctx context.Context, sessionID string) {
	if h.recordEffectiveModel == nil {
		return
	}
	source, reason := h.resolveJSONLSourceContext(ctx, sessionID)
	if reason != "" {
		return
	}
	tail, err := h.readTranscriptTail(source, effectiveModelTranscriptTailBytes)
	if err != nil {
		log.Printf("[StructuredView] Failed to reconcile model for session %s: %v", sessionID, err)
		return
	}
	h.recordLatestTitle(ctx, sessionID, tail)
	events, _, err := jsonlview.ParseReaderFromOffset(bytes.NewReader(tail), int64(len(tail)), 0)
	if err != nil {
		log.Printf("[StructuredView] Failed to reconcile model for session %s: %v", sessionID, err)
		return
	}
	h.recordLatestEffectiveModel(ctx, sessionID, events)
}

// SetTitleRecorder receives the title found in a session's transcript;
// awaits says whether a session still has no title worth waiting for.
func (h *StructuredViewHandler) SetTitleRecorder(record func(ctx context.Context, sessionID, title string) error, awaits func(ctx context.Context, sessionID string) bool) {
	h.recordTitle, h.awaitsTitle = record, awaits
}

// titleWatchDelays is when, after a session's first request, its transcript is
// read for a title. Claude Code writes it seconds after the request, while
// the read at the end of the turn may be an hour away.
var titleWatchDelays = []time.Duration{20 * time.Second, 70 * time.Second}

const titleTranscriptTailBytes int64 = 256 * 1024

// WatchForTitle looks for the title of a session that just took a request,
// without waiting for the turn to end. It does so once per session: later
// titles are read when each turn ends.
func (h *StructuredViewHandler) WatchForTitle(sessionID string) {
	if h.recordTitle == nil || h.awaitsTitle == nil {
		return
	}
	if _, seen := h.titleWatched.LoadOrStore(sessionID, struct{}{}); seen {
		return
	}
	go func() {
		for _, delay := range titleWatchDelays {
			time.Sleep(delay)
			ctx, cancel := context.WithTimeout(context.Background(), remoteTranscriptTimeout)
			done := !h.awaitsTitle(ctx, sessionID)
			if !done {
				h.readTitle(ctx, sessionID)
			}
			cancel()
			if done {
				return
			}
		}
	}()
}

func (h *StructuredViewHandler) readTitle(ctx context.Context, sessionID string) {
	source, reason := h.resolveJSONLSourceContext(ctx, sessionID)
	if reason != "" {
		return
	}
	tail, err := h.readTranscriptTail(source, titleTranscriptTailBytes)
	if err != nil {
		log.Printf("[StructuredView] Failed to read the title of session %s: %v", sessionID, err)
		return
	}
	h.recordLatestTitle(ctx, sessionID, tail)
}

func (h *StructuredViewHandler) recordLatestTitle(ctx context.Context, sessionID string, tail []byte) {
	if h.recordTitle == nil {
		return
	}
	title := jsonlview.LatestTitle(tail)
	if title == "" {
		return
	}
	if err := h.recordTitle(ctx, sessionID, title); err != nil {
		log.Printf("[StructuredView] Failed to record the title of session %s: %v", sessionID, err)
	}
}

const effectiveModelTranscriptTailBytes int64 = 4 * 1024 * 1024

// readTranscriptTail returns the last limit bytes of a transcript, which may
// begin in the middle of a line.
func (h *StructuredViewHandler) readTranscriptTail(source *jsonlSource, limit int64) ([]byte, error) {
	if !source.isRemote {
		file, err := os.Open(source.localPath)
		if err != nil {
			if os.IsNotExist(err) {
				return nil, nil
			}
			return nil, err
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return nil, err
		}
		return readTail(file, info.Size(), limit)
	}

	fm := files.NewRemoteFileManager(source.project, h.decryptFunc)
	connector := fm.NewSFTPConnector()
	sshClient, sftpClient, err := connector.Connect()
	if err != nil {
		return nil, err
	}
	defer sftpClient.Close()
	defer sshClient.Close()
	remotePath, err := remoteJSONLPath(sshClient, sftpClient, source)
	if err != nil {
		return nil, err
	}
	file, err := sftpClient.Open(remotePath)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	return readTail(file, info.Size(), limit)
}

func readTail(reader io.ReadSeeker, size, limit int64) ([]byte, error) {
	if size > limit {
		if _, err := reader.Seek(size-limit, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(reader)
}

func (h *StructuredViewHandler) recordLatestEffectiveModel(ctx context.Context, sessionID string, events []*jsonlview.SessionEvent) {
	if h.recordEffectiveModel == nil {
		return
	}
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if event == nil || event.IsSidechain || event.Type != "assistant" || event.Message == nil || strings.TrimSpace(event.Message.Model) == "" {
			continue
		}
		if err := h.recordEffectiveModel(ctx, sessionID, event.Message.Model); err != nil {
			log.Printf("[StructuredView] Failed to persist effective model for session %s: %v", sessionID, err)
		}
		return
	}
}

// StartWatching begins streaming new JSONL events for a session via WebSocket.
func (h *StructuredViewHandler) StartWatching(w http.ResponseWriter, r *http.Request) {
	sessionID := chi.URLParam(r, "id")

	h.mu.Lock()
	if _, exists := h.watchers[sessionID]; exists {
		h.mu.Unlock()
		respondJSON(w, http.StatusOK, map[string]string{"status": "already_watching"})
		return
	}
	h.mu.Unlock()

	source, reason := h.resolveJSONLSource(r, sessionID)
	if reason != "" {
		respondJSON(w, http.StatusOK, map[string]any{
			"status": "unavailable",
			"reason": reason,
		})
		return
	}

	if source.isRemote {
		h.startRemoteWatching(sessionID, source)
	} else {
		h.startLocalWatching(sessionID, source.localPath)
	}

	log.Printf("[StructuredView] Started watching session %s (remote=%v)", sessionID, source.isRemote)
	respondJSON(w, http.StatusOK, map[string]string{"status": "watching"})
}

// StopWatching stops the JSONL file watcher for a session.
func (h *StructuredViewHandler) StopWatching(w http.ResponseWriter, r *http.Request) {
	sessionID := chi.URLParam(r, "id")
	h.stopWatcher(sessionID)
	respondJSON(w, http.StatusOK, map[string]string{"status": "stopped"})
}

// StopSessionWatcher stops the watcher for a specific session (called on session end).
func (h *StructuredViewHandler) StopSessionWatcher(sessionID string) {
	h.stopWatcher(sessionID)
}

// HandleSessionSourceChange follows a Claude Code transcript switch (notably
// /resume) without requiring the user to close or reopen Structured View. If a
// watcher is active, the replacement watcher replays the resumed JSONL from the
// beginning after telling connected clients to reset their rendered timeline.
func (h *StructuredViewHandler) HandleSessionSourceChange(sessionID, providerSessionID string) {
	source, reason := h.resolveJSONLSourceContext(context.Background(), sessionID)
	if reason != "" {
		return
	}

	wasWatching := h.stopWatcher(sessionID)
	broadcastReset := func(replaying bool) {
		h.hub.BroadcastToChannel("session:"+sessionID, &websocket.Message{
			Type: websocket.MsgTypeStructuredViewSourceChanged,
			Data: map[string]interface{}{
				"session_id":          sessionID,
				"provider_session_id": providerSessionID,
				"replaying":           replaying,
			},
		})
	}

	if !wasWatching {
		// A client may have loaded the view while watching was unavailable. It
		// can refetch the now-correct source when it receives this notification.
		broadcastReset(false)
		return
	}

	var started bool
	if source.isRemote {
		started = h.startRemoteWatchingAtOffset(sessionID, source, 0, func() { broadcastReset(true) })
	} else {
		started = h.startLocalWatchingAtOffset(sessionID, source.localPath, 0, func() { broadcastReset(true) })
	}
	if !started {
		broadcastReset(false)
		return
	}
	log.Printf("[StructuredView] Switched session %s to Claude transcript %s", sessionID, source.sessionID)
}

// StopAllWatchers stops all active watchers (called on shutdown).
func (h *StructuredViewHandler) StopAllWatchers() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for sid, entry := range h.watchers {
		entry.stopFunc()
		delete(h.watchers, sid)
	}
}

func (h *StructuredViewHandler) stopWatcher(sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if entry, exists := h.watchers[sessionID]; exists {
		entry.stopFunc()
		delete(h.watchers, sessionID)
		log.Printf("[StructuredView] Stopped watching session %s", sessionID)
		return true
	}
	return false
}

// resolveJSONLSource resolves where the JSONL file lives for a session.
// Returns (source, "") on success, or (nil, reason) on failure.
func (h *StructuredViewHandler) resolveJSONLSource(r *http.Request, sessionID string) (*jsonlSource, string) {
	return h.resolveJSONLSourceContext(r.Context(), sessionID)
}

func (h *StructuredViewHandler) resolveJSONLSourceContext(ctx context.Context, sessionID string) (*jsonlSource, string) {
	sess, err := h.db.GetSession(ctx, sessionID)
	if err != nil {
		return nil, "not_found"
	}

	project, err := h.db.GetProject(ctx, sess.ProjectID)
	if err != nil {
		return nil, "not_found"
	}

	// Codex and Antigravity write no Claude-style JSONL; Antigravity's own
	// conversation store is a private SQLite file.
	if sess.Backend == "copilot" || sess.Backend == "codex" || sess.Backend == "opencode" || sess.Backend == "antigravity" {
		return nil, "unsupported_backend"
	}
	providerSessionID := strings.TrimSpace(sess.ProviderSessionID)
	if providerSessionID == "" {
		providerSessionID = sessionID
	}

	if project.Type == "local" {
		// Workspace sessions run in a lane, and Claude Code keys transcript
		// dirs by cwd — resolve against the dir the session actually ran in.
		transcriptRoot := project.Path
		if sess.WorkDir != "" {
			transcriptRoot = sess.WorkDir
		}
		return &jsonlSource{
			isRemote:  false,
			localPath: jsonlview.ResolveJSONLPath(transcriptRoot, providerSessionID),
			sessionID: providerSessionID,
		}, ""
	}

	// Remote project
	source := &jsonlSource{
		isRemote:  true,
		project:   project,
		sessionID: providerSessionID,
		liveKey:   sessionID + "|" + providerSessionID,
	}
	if sess.EndTime.Valid && sess.Status != "running" && sess.Status != "starting" {
		source.endedKey = sessionID + "|" + providerSessionID + "|" + strconv.FormatInt(sess.EndTime.Time.UnixNano(), 10)
	}
	return source, ""
}

// ReadSessionTranscript parses a session's complete transcript, locally or
// over SFTP. reason is set (not_found, unsupported_backend) when the session
// has no transcript to read; a transcript not written yet yields no events.
func (h *StructuredViewHandler) ReadSessionTranscript(ctx context.Context, sessionID string) ([]*jsonlview.SessionEvent, string, error) {
	source, reason := h.resolveJSONLSourceContext(ctx, sessionID)
	if reason == "unsupported_backend" {
		if sess, err := h.db.GetSession(ctx, sessionID); err == nil && (sess.Backend == "codex" || sess.Backend == "antigravity") {
			return h.readCodexTranscript(ctx, sess)
		}
	}
	if reason != "" {
		return nil, reason, nil
	}
	if !source.isRemote {
		events, err := jsonlview.ParseFile(source.localPath)
		return events, "", err
	}
	if events, ok := h.cachedEndedTranscript(source.endedKey); ok {
		return events, "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, remoteTranscriptTimeout)
	defer cancel()
	type read struct {
		events []*jsonlview.SessionEvent
		err    error
	}
	done := make(chan read, 1)
	go func() {
		events, err := h.readRemoteEvents(ctx, source)
		done <- read{events, err}
	}()
	select {
	case result := <-done:
		if result.err == nil && result.events != nil {
			h.cacheEndedTranscript(source.endedKey, result.events)
		}
		return result.events, "", result.err
	case <-ctx.Done():
		// The SSH dial cannot be interrupted; readRemoteEvents closes the
		// connection as soon as it is made.
		return nil, "", fmt.Errorf("reading the remote session transcript: %w", ctx.Err())
	}
}

func (h *StructuredViewHandler) cachedEndedTranscript(key string) ([]*jsonlview.SessionEvent, bool) {
	if key == "" {
		return nil, false
	}
	h.transcriptMu.Lock()
	defer h.transcriptMu.Unlock()
	for _, entry := range h.endedTranscripts {
		if entry.key == key {
			return entry.events, true
		}
	}
	return nil, false
}

func (h *StructuredViewHandler) cacheEndedTranscript(key string, events []*jsonlview.SessionEvent) {
	if key == "" {
		return
	}
	h.transcriptMu.Lock()
	defer h.transcriptMu.Unlock()
	for _, entry := range h.endedTranscripts {
		if entry.key == key {
			return
		}
	}
	if len(h.endedTranscripts) >= maxEndedTranscripts {
		h.endedTranscripts = h.endedTranscripts[1:]
	}
	h.endedTranscripts = append(h.endedTranscripts, endedTranscript{key: key, events: events})
}

// readRemoteEvents reads the session's JSONL from a remote host via SFTP,
// fetching only the bytes appended since the previous read of the session.
// Canceling ctx closes the connection, aborting the transfer.
func (h *StructuredViewHandler) readRemoteEvents(ctx context.Context, source *jsonlSource) ([]*jsonlview.SessionEvent, error) {
	fm := files.NewRemoteFileManager(source.project, h.decryptFunc)
	connector := fm.NewSFTPConnector()

	sshClient, sftpClient, err := connector.Connect()
	if err != nil {
		return nil, err
	}
	defer sftpClient.Close()
	defer sshClient.Close()
	stop := context.AfterFunc(ctx, func() { _ = sshClient.Close() })
	defer stop()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	remotePath, err := remoteJSONLPath(sshClient, sftpClient, source)
	if err != nil {
		return nil, err
	}

	file, err := sftpClient.Open(remotePath)
	if err != nil {
		log.Printf("[StructuredView] No transcript yet for session %s at %s: %v", source.sessionID, remotePath, err)
		return nil, nil // File doesn't exist yet
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}

	final := source.endedKey != ""
	transcript, err := readTranscriptIncrement(file, info.Size(), h.cachedLiveTranscript(source.liveKey, remotePath), final)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr // a cut-off transfer is never a complete transcript
	}
	if err != nil {
		return nil, err
	}
	if final {
		h.dropLiveTranscript(source.liveKey) // the ended cache takes over
	} else {
		h.cacheLiveTranscript(source.liveKey, remotePath, transcript)
	}
	return transcript.Events(), nil
}

// readTranscriptIncrement brings prev up to the first size bytes of file,
// reading only what follows prev's offset. The range is fetched with a single
// ReadAt, which the SFTP client splits into concurrent requests: reading the
// file through a small buffer costs one network round trip per buffer and is
// an order of magnitude slower on long transcripts. A file that shrank or no
// longer ends a line where prev stopped was rewritten and is read whole.
func readTranscriptIncrement(file io.ReaderAt, size int64, prev *jsonlview.Transcript, final bool) (*jsonlview.Transcript, error) {
	start := prev.Offset()
	if prev != nil && (size < start || start > 0 && !byteAtIs(file, start-1, '\n')) {
		prev, start = nil, 0
	}
	if size == start {
		if final && prev == nil {
			return (*jsonlview.Transcript)(nil).Append(nil, true)
		}
		return prev, nil
	}
	data := make([]byte, size-start)
	n, err := file.ReadAt(data, start)
	if n < len(data) {
		if err == nil || err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return prev.Append(data, final)
}

func byteAtIs(file io.ReaderAt, offset int64, want byte) bool {
	var b [1]byte
	n, _ := file.ReadAt(b[:], offset)
	return n == 1 && b[0] == want
}

func (h *StructuredViewHandler) cachedLiveTranscript(key, remotePath string) *jsonlview.Transcript {
	h.transcriptMu.Lock()
	defer h.transcriptMu.Unlock()
	for _, entry := range h.liveTranscripts {
		if entry.key == key && entry.remotePath == remotePath {
			return entry.transcript
		}
	}
	return nil
}

// cacheLiveTranscript stores transcript unless a concurrent read already
// stored a longer one; the most recently stored entries are kept.
func (h *StructuredViewHandler) cacheLiveTranscript(key, remotePath string, transcript *jsonlview.Transcript) {
	if key == "" || transcript == nil {
		return
	}
	h.transcriptMu.Lock()
	defer h.transcriptMu.Unlock()
	for i, entry := range h.liveTranscripts {
		if entry.key != key {
			continue
		}
		if entry.remotePath == remotePath && entry.transcript.Offset() > transcript.Offset() {
			return
		}
		h.liveTranscripts = append(h.liveTranscripts[:i], h.liveTranscripts[i+1:]...)
		break
	}
	if len(h.liveTranscripts) >= maxLiveTranscripts {
		h.liveTranscripts = h.liveTranscripts[1:]
	}
	h.liveTranscripts = append(h.liveTranscripts, liveTranscript{key: key, remotePath: remotePath, transcript: transcript})
}

func (h *StructuredViewHandler) dropLiveTranscript(key string) {
	h.transcriptMu.Lock()
	defer h.transcriptMu.Unlock()
	for i, entry := range h.liveTranscripts {
		if entry.key == key {
			h.liveTranscripts = append(h.liveTranscripts[:i], h.liveTranscripts[i+1:]...)
			return
		}
	}
}

// remoteJSONLPath resolves the session transcript path on the remote host,
// under the Claude config root that SSH sessions there actually use.
func remoteJSONLPath(sshClient *ssh.Client, sftpClient *sftp.Client, source *jsonlSource) (string, error) {
	homeDir, err := sftpClient.Getwd()
	if err != nil {
		return "", err
	}
	configDir := jsonlview.ClaudeConfigDir(homeDir, remoteClaudeConfigDirEnv(sshClient))
	return jsonlview.ResolveRemoteJSONLPath(source.project.Path, source.sessionID, configDir), nil
}

const remoteConfigDirMarker = "__OPENPOET_CLAUDE_CONFIG_DIR__"

// remoteClaudeConfigDirEnv reads CLAUDE_CONFIG_DIR as a login shell on the
// remote host sees it (/etc/environment and /etc/profile.d both apply), since
// that is the environment the Claude session was launched with. Returns ""
// when unset or when the host has no POSIX shell (e.g. Windows).
func remoteClaudeConfigDirEnv(sshClient *ssh.Client) string {
	sess, err := sshClient.NewSession()
	if err != nil {
		return ""
	}
	defer sess.Close()
	out, err := sess.Output(`sh -lc 'printf "\n` + remoteConfigDirMarker + `%s" "$CLAUDE_CONFIG_DIR"'`)
	if err != nil {
		return ""
	}
	// Profile scripts may print noise; the value follows the last marker.
	idx := strings.LastIndex(string(out), remoteConfigDirMarker)
	if idx < 0 {
		return ""
	}
	return strings.TrimSpace(string(out[idx+len(remoteConfigDirMarker):]))
}

// startLocalWatching starts a local file watcher for a session.
func (h *StructuredViewHandler) startLocalWatching(sessionID, jsonlPath string) {
	var offset int64
	if info, err := os.Stat(jsonlPath); err == nil {
		offset = info.Size()
	}
	h.startLocalWatchingAtOffset(sessionID, jsonlPath, offset, nil)
}

func (h *StructuredViewHandler) startLocalWatchingAtOffset(sessionID, jsonlPath string, offset int64, beforeStart func()) bool {
	watcher := jsonlview.NewWatcher(jsonlPath, offset)
	stopCh := make(chan struct{})
	generation := h.registerWatcher(sessionID, &watcherEntry{
		stopFunc: func() {
			watcher.Stop()
			close(stopCh)
		},
	})
	if beforeStart != nil {
		beforeStart()
	}
	go h.forwardEvents(sessionID, generation, watcher.Events(), stopCh)
	watcher.Start()
	return true
}

// startRemoteWatching starts an SFTP-based remote watcher for a session.
func (h *StructuredViewHandler) startRemoteWatching(sessionID string, source *jsonlSource) {
	h.startRemoteWatchingAtOffset(sessionID, source, -1, nil)
}

func (h *StructuredViewHandler) startRemoteWatchingAtOffset(sessionID string, source *jsonlSource, requestedOffset int64, beforeStart func()) bool {
	fm := files.NewRemoteFileManager(source.project, h.decryptFunc)
	connector := fm.NewSFTPConnector()

	// Resolve remote JSONL path (need home dir from a one-shot connection)
	sshClient, sftpClient, err := connector.Connect()
	if err != nil {
		log.Printf("[StructuredView] Failed to connect for remote session %s: %v", sessionID, err)
		return false
	}

	remotePath, err := remoteJSONLPath(sshClient, sftpClient, source)
	if err != nil {
		sftpClient.Close()
		sshClient.Close()
		log.Printf("[StructuredView] Failed to resolve remote transcript for session %s: %v", sessionID, err)
		return false
	}

	// Get initial file size for offset
	offset := requestedOffset
	if offset < 0 {
		offset = 0
		if info, err := sftpClient.Stat(remotePath); err == nil {
			offset = info.Size()
		}
	}

	sftpClient.Close()
	sshClient.Close()

	rw := jsonlview.NewRemoteWatcher(connector, remotePath, offset)
	stopCh := make(chan struct{})
	generation := h.registerWatcher(sessionID, &watcherEntry{
		stopFunc: func() {
			rw.Stop()
			close(stopCh)
		},
	})
	if beforeStart != nil {
		beforeStart()
	}
	go h.forwardEvents(sessionID, generation, rw.Events(), stopCh)
	rw.Start()
	return true
}

// forwardEvents reads events from either watcher type and broadcasts them via WebSocket.
func (h *StructuredViewHandler) forwardEvents(sessionID string, generation uint64, eventsCh <-chan []*jsonlview.SessionEvent, stopCh <-chan struct{}) {
	for {
		select {
		case <-stopCh:
			return
		case events, ok := <-eventsCh:
			if !ok {
				return
			}
			for _, event := range events {
				if !h.isCurrentWatcher(sessionID, generation) {
					return
				}
				h.recordLatestEffectiveModel(context.Background(), sessionID, []*jsonlview.SessionEvent{event})
				h.hub.BroadcastToChannel("session:"+sessionID, &websocket.Message{
					Type: websocket.MsgTypeSessionEvent,
					Data: event,
				})
			}
		}
	}
}

func (h *StructuredViewHandler) registerWatcher(sessionID string, entry *watcherEntry) uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextWatcherGeneration++
	entry.generation = h.nextWatcherGeneration
	h.watchers[sessionID] = entry
	return entry.generation
}

func (h *StructuredViewHandler) isCurrentWatcher(sessionID string, generation uint64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry, ok := h.watchers[sessionID]
	return ok && entry.generation == generation
}
