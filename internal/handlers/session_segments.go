package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/jsonlview"
)

// readActiveSegmentTranscript reads only the currently active segment's raw
// transcript events (Claude JSONL or Codex/Antigravity rows strictly after
// activeSeg.CodexRowIDStart).
func (h *StructuredViewHandler) readActiveSegmentTranscript(
	ctx context.Context,
	sess *database.Session,
	activeSeg *database.SessionSegment,
) ([]*jsonlview.SessionEvent, string, error) {
	if sess == nil {
		return nil, "not_found", nil
	}
	if sess.Backend == "codex" || sess.Backend == "antigravity" {
		var afterRowID int64
		if activeSeg != nil {
			afterRowID = activeSeg.CodexRowIDStart
		}
		return h.readCodexTranscriptAfterRowID(ctx, sess, afterRowID)
	}

	source, reason := h.resolveJSONLSourceContext(ctx, sess.ID)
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
	readCtx, cancel := context.WithTimeout(ctx, remoteTranscriptTimeout)
	defer cancel()
	type readResult struct {
		events []*jsonlview.SessionEvent
		err    error
	}
	done := make(chan readResult, 1)
	go func() {
		events, err := h.readRemoteEvents(readCtx, source)
		done <- readResult{events, err}
	}()
	select {
	case res := <-done:
		if res.err == nil && res.events != nil {
			h.cacheEndedTranscript(source.endedKey, res.events)
		}
		return res.events, "", res.err
	case <-readCtx.Done():
		return nil, "", fmt.Errorf("reading the remote session transcript: %w", readCtx.Err())
	}
}

// ReadCurrentSegmentEvents returns only the outgoing/active segment's events
// (never prior frozen segments) so freezing a snapshot on harness switch never
// duplicates earlier segments.
func (h *StructuredViewHandler) ReadCurrentSegmentEvents(ctx context.Context, sessionID string) ([]*jsonlview.SessionEvent, string, error) {
	if h == nil || h.db == nil {
		return nil, "not_found", nil
	}
	sess, err := h.db.GetSession(ctx, sessionID)
	if err != nil {
		return nil, "not_found", nil
	}
	activeSeg, err := h.db.GetActiveSessionSegment(ctx, sessionID)
	if err != nil {
		// Without the segment, rows of earlier harnesses would pass as its own.
		return nil, "", fmt.Errorf("read active session segment: %w", err)
	}
	return h.readActiveSegmentTranscript(ctx, sess, activeSeg)
}

// readStitchedSessionTranscript stitches frozen segment snapshots (1..N-1),
// harness_switch boundary events between them, and the active segment N into
// one continuous chronological event slice. Unswitched sessions (0 rows in
// session_segments) take the zero-overhead fast path. When strictActive is
// true (used by harness switch / transcript consumers), a read failure on the
// active segment is propagated instead of silently dropping the active segment.
func (h *StructuredViewHandler) readStitchedSessionTranscript(ctx context.Context, sessionID string, strictActive bool) ([]*jsonlview.SessionEvent, string, error) {
	if h == nil || h.db == nil {
		return nil, "not_found", nil
	}
	sess, err := h.db.GetSession(ctx, sessionID)
	if err != nil {
		return nil, "not_found", nil
	}
	segs, segErr := h.db.ListSessionSegments(ctx, sessionID)
	if segErr != nil {
		return nil, "", fmt.Errorf("read session segments: %w", segErr)
	}
	if len(segs) == 0 {
		return h.readActiveSegmentTranscript(ctx, sess, nil)
	}

	var stitched []*jsonlview.SessionEvent
	for i := 0; i < len(segs)-1; i++ {
		seg := segs[i]
		next := segs[i+1]
		snap, snapErr := application.ParseSegmentSnapshotJSON(seg.TranscriptSnapshotJSON)
		if snapErr != nil {
			if strictActive {
				return nil, "", fmt.Errorf("segment %d: %w", seg.Seq, snapErr)
			}
			log.Printf("[StructuredView] Session %s segment %d: %v", sessionID, seg.Seq, snapErr)
			snap = []*jsonlview.SessionEvent{unreadableHistoryEvent(sessionID, seg)}
		}
		stitched = append(stitched, snap...)
		stitched = append(stitched, &jsonlview.SessionEvent{
			Type:      "harness_switch",
			UUID:      "harness-switch-" + strconv.Itoa(next.Seq),
			Timestamp: next.StartedAt,
			SessionID: sessionID,
			HarnessSwitch: &jsonlview.HarnessSwitchData{
				Seq:              next.Seq,
				FromBackend:      seg.Backend,
				FromHarness:      seg.Harness,
				FromModel:        seg.Model,
				FromEffort:       seg.Effort,
				ToBackend:        next.Backend,
				ToHarness:        next.Harness,
				ToModel:          next.Model,
				ToEffort:         next.Effort,
				Reason:           next.SwitchReason,
				SwitchedBy:       next.SwitchedBy,
				HandoffChars:     next.HandoffChars,
				HandoffMessages:  next.HandoffMessages,
				HandoffTruncated: next.HandoffTruncated,
				SwitchedAt:       next.StartedAt,
			},
		})
	}

	activeSeg := segs[len(segs)-1]
	activeEvents, reason, err := h.readActiveSegmentTranscript(ctx, sess, &activeSeg)
	if err != nil {
		if strictActive || len(stitched) == 0 {
			return nil, "", err
		}
		// The view still shows the earlier segments, and says that the current
		// one is missing instead of ending as if nothing had been said.
		log.Printf("[StructuredView] Session %s segment %d: %v", sessionID, activeSeg.Seq, err)
		return append(stitched, unreadableHistoryEvent(sessionID, activeSeg)), "", nil
	}
	if strictActive && reason != "" && reason != "unsupported_backend" {
		return nil, reason, nil
	}
	if reason == "" && len(activeEvents) > 0 {
		stitched = append(stitched, activeEvents...)
	}
	if len(stitched) == 0 && reason != "" {
		return nil, reason, nil
	}
	return stitched, "", nil
}

// unreadableHistoryEvent marks a segment whose history could not be read.
func unreadableHistoryEvent(sessionID string, seg database.SessionSegment) *jsonlview.SessionEvent {
	return &jsonlview.SessionEvent{
		Type:      "notice",
		Level:     "error",
		UUID:      "history-unreadable-" + strconv.Itoa(seg.Seq),
		Timestamp: seg.StartedAt,
		SessionID: sessionID,
		Title:     "History unavailable",
		Text:      "The history of this part of the session (" + seg.Backend + ") could not be read. Reload to try again.",
	}
}

// platformSessionSegmentTranscriptReader bridges StructuredViewHandler to
// application.SessionSegmentTranscriptReader.
type platformSessionSegmentTranscriptReader struct {
	handler *StructuredViewHandler
}

func (r platformSessionSegmentTranscriptReader) SessionTranscript(ctx context.Context, sessionID string) ([]*jsonlview.SessionEvent, string, error) {
	if r.handler == nil {
		return nil, "unavailable", nil
	}
	return r.handler.ReadSessionTranscript(ctx, sessionID)
}

func (r platformSessionSegmentTranscriptReader) CurrentSegmentTranscript(ctx context.Context, sessionID string) ([]*jsonlview.SessionEvent, string, error) {
	if r.handler == nil {
		return nil, "unavailable", nil
	}
	return r.handler.ReadCurrentSegmentEvents(ctx, sessionID)
}

// SwitchSessionHarness handles POST /api/sessions/{id}/switch-harness.
func (a *API) SwitchSessionHarness(w http.ResponseWriter, r *http.Request) {
	services, ok := requirePlatformApplicationServices(a, w)
	if !ok {
		return
	}
	sessionID := chi.URLParam(r, "id")

	var body struct {
		Backend                    string `json:"backend"`
		Model                      string `json:"model"`
		Effort                     string `json:"effort"`
		Prompt                     string `json:"prompt"`
		Reason                     string `json:"reason"`
		Force                      bool   `json:"force"`
		AllowMissingHistory        bool   `json:"allow_missing_history"`
		DangerouslySkipPermissions *bool  `json:"dangerously_skip_permissions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	authorization := platformUIAuthorization(r)
	if body.DangerouslySkipPermissions != nil && *body.DangerouslySkipPermissions {
		authorization.AllowUnsafePermissions = true
	}

	// If a running session calls this endpoint via MCP to switch itself,
	// closing the outgoing process cancels the HTTP request context mid-flight.
	// Detach cancellation so the atomic switch finishes cleanly.
	reqCtx := context.WithoutCancel(platformUIContext(r))

	res, err := services.Execution.Sessions.SwitchHarness(reqCtx, application.SwitchHarnessCommand{
		SessionID:                  sessionID,
		Backend:                    body.Backend,
		Model:                      body.Model,
		Effort:                     body.Effort,
		Prompt:                     body.Prompt,
		Reason:                     body.Reason,
		Force:                      body.Force,
		AllowMissingHistory:        body.AllowMissingHistory,
		DangerouslySkipPermissions: body.DangerouslySkipPermissions,
		Authorization:              authorization,
	})
	if err != nil {
		respondApplicationError(w, err)
		return
	}

	// Notify the Structured View watcher if it is actively watching this session
	// so Claude JSONL watchers rebind to the new provider session ID or pause
	// cleanly when switching to Codex/Antigravity.
	if a.structuredView != nil && res != nil && res.Session != nil {
		a.structuredView.HandleSessionSourceChange(sessionID, res.Session.ProviderSessionID)
	}

	respondJSON(w, http.StatusOK, res)
}

// ListSessionSegments handles GET /api/sessions/{id}/segments.
func (a *API) ListSessionSegments(w http.ResponseWriter, r *http.Request) {
	sessionID := chi.URLParam(r, "id")
	sess, err := a.db.GetSession(r.Context(), sessionID)
	if err != nil {
		respondError(w, http.StatusNotFound, "session not found")
		return
	}
	segs, err := a.db.ListSessionSegments(r.Context(), sessionID)
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if segs == nil {
		segs = []database.SessionSegment{}
	}
	if len(segs) > 0 && strings.TrimSpace(segs[len(segs)-1].ProviderSessionID) == "" && sess.ProviderSessionID != "" {
		segs[len(segs)-1].ProviderSessionID = sess.ProviderSessionID
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"session_id":      sess.ID,
		"current_backend": sess.Backend,
		"current_harness": sess.Harness,
		"current_model":   sess.Model,
		"current_effort":  sess.Effort,
		"segment_count":   max(1, len(segs)),
		"segments":        segs,
	})
}
