package handlers

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"strconv"
	"strings"

	"openpoet/internal/database"
	"openpoet/internal/jsonlview"
	"openpoet/internal/session"
)

// codexTranscriptReadLimit bounds the rows read for one codex transcript. Each
// streamed delta is a row, and the retention job keeps at most
// DefaultCodexTranscriptMaxEvents per session; a running session may briefly
// hold more until the next cleanup.
const codexTranscriptReadLimit = 2 * database.DefaultCodexTranscriptMaxEvents

// readCodexTranscript builds a session's conversation from the transcript the
// Codex app-server runner persists (codex_transcript_events). Codex writes no
// Claude-style JSONL, so this table is its structured transcript. The
// Antigravity ACP runner persists its transcript to the same table (an older
// session recorded as antigravity/cli runs over ACP too). The Codex TUI
// records nothing there: reason is unsupported_backend for it.
func (h *StructuredViewHandler) readCodexTranscript(ctx context.Context, sess *database.Session) ([]*jsonlview.SessionEvent, string, error) {
	return h.readCodexTranscriptAfterRowID(ctx, sess, 0)
}

func (h *StructuredViewHandler) readCodexTranscriptAfterRowID(ctx context.Context, sess *database.Session, afterRowID int64) ([]*jsonlview.SessionEvent, string, error) {
	if strings.EqualFold(strings.TrimSpace(sess.Harness), "codex/tui") {
		return nil, "unsupported_backend", nil
	}
	var (
		rows []database.CodexTranscriptEvent
		err  error
	)
	if afterRowID > 0 {
		rows, err = h.db.ListCodexTranscriptEventsAfterRowID(ctx, sess.ID, afterRowID, codexTranscriptReadLimit)
	} else {
		rows, err = h.db.ListCodexTranscriptEvents(ctx, sess.ID, codexTranscriptReadLimit)
	}
	if err != nil {
		return nil, "", err
	}
	return codexTranscriptSessionEvents(sess.ID, rows), "", nil
}

// codexTranscriptSessionEvents merges streamed chunks (same event id, append
// set) into normalized SessionEvents for timeline rendering, frozen segment
// snapshots, and handoff activity extraction. User/assistant messages carry
// "text" blocks; commands/files carry tool_use+tool_result blocks; reasoning
// carries "thinking" blocks; errors carry "notice" events. Plain conversation
// readers (sessions.messages) inspect only "text" blocks on user/assistant
// events, so non-prose items never pollute message listings.
func codexTranscriptSessionEvents(sessionID string, rows []database.CodexTranscriptEvent) []*jsonlview.SessionEvent {
	type merged struct {
		firstRowID int64
		kind       string
		title      string
		command    string
		status     string
		text       strings.Builder
		row        database.CodexTranscriptEvent
	}
	ids := make([]int, len(rows))
	appends := make([]bool, len(rows))
	for i, row := range rows {
		ids[i], appends[i] = row.EventID, row.Append
	}
	// A runner that started without the saved history numbered from 1 again;
	// those events must not merge into the older ones with the same number.
	ids = session.CodexTranscriptSequenceIDs(ids, appends)
	order := make([]*merged, 0, len(rows))
	byID := make(map[int]*merged, len(rows))
	for i, row := range rows {
		row.EventID = ids[i]
		item, ok := byID[row.EventID]
		if !ok {
			item = &merged{
				firstRowID: row.ID,
				kind:       row.Kind,
				title:      row.Title,
				command:    row.Command,
				status:     row.Status,
				row:        row,
			}
			byID[row.EventID] = item
			order = append(order, item)
		} else if !row.Append {
			item.text.Reset()
		}
		if row.Kind != "" {
			item.kind = row.Kind
		}
		if row.Title != "" {
			item.title = row.Title
		}
		if row.Command != "" {
			item.command = row.Command
		}
		if row.Status != "" {
			item.status = row.Status
		}
		item.text.WriteString(row.Text)
	}
	events := make([]*jsonlview.SessionEvent, 0, len(order))
	for _, item := range order {
		uuid := codexTranscriptMessageUUID(sessionID, item.firstRowID, item.row.EventID)
		text := item.text.String()
		switch item.kind {
		case "user", "assistant":
			if strings.TrimSpace(text) == "" {
				continue
			}
			events = append(events, &jsonlview.SessionEvent{
				Type:      item.kind,
				UUID:      uuid,
				Timestamp: item.row.CreatedAt,
				SessionID: sessionID,
				Message: &jsonlview.EventMessage{
					Role:          item.kind,
					MessageID:     "codex-msg-" + uuid,
					StopReason:    "end_turn",
					ContentBlocks: []jsonlview.ContentBlock{{Type: "text", Text: text}},
				},
			})
		case "reasoning", "thinking":
			if strings.TrimSpace(text) == "" {
				continue
			}
			events = append(events, &jsonlview.SessionEvent{
				Type:      "assistant",
				UUID:      uuid,
				Timestamp: item.row.CreatedAt,
				SessionID: sessionID,
				Message: &jsonlview.EventMessage{
					Role:          "assistant",
					MessageID:     "codex-msg-" + uuid,
					StopReason:    "end_turn",
					ContentBlocks: []jsonlview.ContentBlock{{Type: "thinking", Text: text}},
				},
			})
		case "command", "file":
			cmd := strings.TrimSpace(item.command)
			if cmd == "" {
				cmd = strings.TrimSpace(item.title)
			}
			if cmd == "" && strings.TrimSpace(text) == "" {
				continue
			}
			toolID := "codex-tool-" + uuid
			toolName := "Bash"
			toolInput := map[string]any{"command": cmd}
			if item.kind == "file" {
				toolName = "Edit"
				toolInput = map[string]any{"file_path": cmd}
				if item.status != "" {
					toolInput["status"] = item.status
				}
			}
			blocks := []jsonlview.ContentBlock{{
				Type:      "tool_use",
				ToolID:    toolID,
				ToolName:  toolName,
				ToolInput: toolInput,
			}}
			if strings.TrimSpace(text) != "" || item.status == "failed" || item.status == "error" {
				blocks = append(blocks, jsonlview.ContentBlock{
					Type:    "tool_result",
					ToolID:  toolID,
					Content: text,
					IsError: item.status == "failed" || item.status == "error",
				})
			}
			events = append(events, &jsonlview.SessionEvent{
				Type:      "assistant",
				UUID:      uuid,
				Timestamp: item.row.CreatedAt,
				SessionID: sessionID,
				Message: &jsonlview.EventMessage{
					Role:          "assistant",
					MessageID:     "codex-msg-" + uuid,
					StopReason:    "end_turn",
					ContentBlocks: blocks,
				},
			})
		case "error":
			msgText := strings.TrimSpace(text)
			if msgText == "" {
				msgText = strings.TrimSpace(item.title)
			}
			if msgText == "" {
				continue
			}
			title := strings.TrimSpace(item.title)
			if title == msgText {
				title = ""
			}
			events = append(events, &jsonlview.SessionEvent{
				Type:      "notice",
				UUID:      uuid,
				Timestamp: item.row.CreatedAt,
				SessionID: sessionID,
				Level:     "error",
				Title:     title,
				Text:      msgText,
			})
		}
	}
	return events
}

// codexTranscriptMessageUUID derives a stable message id from the session,
// first persisted database row id (when available, preventing collisions across
// restarted/switched segments whose event ids restart at 1), and event id.
func codexTranscriptMessageUUID(sessionID string, firstRowID int64, eventID int) string {
	key := sessionID + ":" + strconv.Itoa(eventID)
	if firstRowID > 0 {
		key = sessionID + ":r" + strconv.FormatInt(firstRowID, 10) + ":" + strconv.Itoa(eventID)
	}
	sum := sha1.Sum([]byte(key))
	return hex.EncodeToString(sum[:16])
}
