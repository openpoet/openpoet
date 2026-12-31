package session

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode/utf8"

	"openpoet/internal/database"
	"openpoet/internal/websocket"
)

// Terminal input, terminal output, state and transcript of the Antigravity
// ACP runner. The terminal mirrors CodexRunner's line editor: typed text is
// buffered locally and sent on Enter, ESC or Ctrl+C cancels the turn,
// bracketed paste keeps line breaks as text.

func (r *AntigravityACPRunner) Write(data []byte) (int, error) {
	for i := 0; i < len(data); {
		b := data[i]
		if b == 0x1b && bytes.HasPrefix(data[i:], []byte(bracketedPasteStart)) {
			i += len(bracketedPasteStart)
			r.mu.Lock()
			r.inputPasting = true
			r.mu.Unlock()
			continue
		}
		if b == 0x1b && bytes.HasPrefix(data[i:], []byte(bracketedPasteEnd)) {
			i += len(bracketedPasteEnd)
			r.mu.Lock()
			r.inputPasting = false
			r.mu.Unlock()
			continue
		}
		if b == 0x1b {
			next, bare := consumeCodexTerminalEscape(data, i)
			i = next
			if bare {
				r.clearInput("^ESC")
				go r.interruptTurn()
			}
			continue
		}
		var typed rune
		if b < utf8.RuneSelf {
			typed = rune(b)
			i++
		} else {
			ch, size := utf8.DecodeRune(data[i:])
			typed = ch
			i += size
		}

		var submit string
		r.terminalMu.Lock()
		r.mu.Lock()
		switch {
		case r.inputPasting && (b == '\r' || b == '\n'):
			if !(b == '\n' && i >= 2 && data[i-2] == '\r') {
				if !r.inputLineVisible {
					r.emitPromptLocked(true)
				}
				r.inputBuffer = append(r.inputBuffer, '\n')
				r.emit([]byte("\r\n"))
			}
		case b == 0x03: // Ctrl+C
			r.mu.Unlock()
			r.terminalMu.Unlock()
			r.clearInput("^C")
			go r.interruptTurn()
			continue
		case b == 0x15: // Ctrl+U
			r.inputBuffer = nil
			if r.inputLineVisible {
				r.emit([]byte(codexClearInputLine))
				r.inputLineVisible = false
			}
			r.emitPromptLocked(false)
		case b == 0x7f || b == 0x08:
			if len(r.inputBuffer) > 0 {
				r.inputBuffer = r.inputBuffer[:len(r.inputBuffer)-1]
				r.emit([]byte("\b \b"))
			}
		case b == '\r' || b == '\n':
			submit = strings.TrimSpace(string(r.inputBuffer))
			r.inputBuffer = nil
			r.inputLineVisible = false
			r.emit([]byte("\r\n"))
			if submit == "" {
				r.emitPromptLocked(false)
			}
		default:
			if typed >= 0x20 || typed == '\t' {
				if !r.inputLineVisible {
					r.emitPromptLocked(true)
				}
				r.inputBuffer = append(r.inputBuffer, typed)
				r.emit([]byte(string(typed)))
			}
		}
		r.mu.Unlock()
		r.terminalMu.Unlock()
		if submit != "" {
			go r.handleLine(submit)
		}
	}
	return len(data), nil
}

func (r *AntigravityACPRunner) clearInput(mark string) {
	r.terminalMu.Lock()
	r.mu.Lock()
	r.inputBuffer = nil
	r.inputLineVisible = false
	r.inputPasting = false
	r.emit([]byte(mark + "\r\n"))
	r.emitPromptLocked(false)
	r.mu.Unlock()
	r.terminalMu.Unlock()
}

// handleLine runs OpenPoet's own slash commands; any other line, agy's
// slash commands included, is a prompt (ACP runs commands sent as prompt
// text).
func (r *AntigravityACPRunner) handleLine(text string) {
	name, args := parseCodexSlashCommand(text)
	ctx, cancel := context.WithTimeout(context.Background(), r.callTimeout)
	defer cancel()
	report := func(err error, ok string) {
		if err != nil {
			r.writeWarning("/"+name, err.Error())
		} else {
			r.writeNote(ok)
		}
		r.writePrompt()
	}
	if strings.HasPrefix(text, "/") {
		switch name {
		case "help":
			r.writeHelp()
			r.writePrompt()
			return
		case "status":
			r.writeStatus()
			r.writePrompt()
			return
		case "model":
			if args == "" {
				r.writeModels()
				r.writePrompt()
				return
			}
			report(r.SetModel(ctx, args), "Model: "+args)
			return
		case "effort":
			if args == "" {
				_, effort, _ := r.currentSettings()
				report(nil, "Effort: "+displayCodexSlashValue(effort))
				return
			}
			report(r.SetEffort(ctx, args), "Effort: "+args)
			return
		case "mode":
			if args == "" {
				_, _, mode := r.currentSettings()
				report(nil, "Mode: "+displayCodexSlashValue(mode))
				return
			}
			report(r.SetMode(ctx, args), "Mode: "+NormalizeAntigravityMode(args))
			return
		case "stop", "cancel":
			go r.interruptTurn()
			return
		}
	}
	if err := r.submit(text); err != nil {
		r.writePrompt()
	}
}

func (r *AntigravityACPRunner) echoInput(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	echo := append([]byte("\r\n\x1b[36mYou:\x1b[0m "), codexTerminalTextBytes(text)...)
	r.write(append(echo, "\r\n"...))
}

func (r *AntigravityACPRunner) writeHelp() {
	var b strings.Builder
	b.WriteString("\r\n\x1b[1mOpenPoet commands\x1b[0m\r\n")
	b.WriteString("  /status            session, model, effort and mode\r\n")
	b.WriteString("  /model [id]        list or change the model\r\n")
	b.WriteString("  /effort [level]    show or change the thinking level\r\n")
	b.WriteString("  /mode [mode]       show or change the mode (default, accept-edits, plan, ...)\r\n")
	b.WriteString("  /stop              cancel the running turn (also ESC or Ctrl+C)\r\n")
	r.mu.Lock()
	cmds := append([]agyCommand(nil), r.commands...)
	r.mu.Unlock()
	if len(cmds) > 0 {
		b.WriteString("\x1b[1mAntigravity commands\x1b[0m\r\n")
		for _, c := range cmds {
			fmt.Fprintf(&b, "  /%-17s %s\r\n", c.Name, c.Description)
		}
	}
	r.write([]byte(b.String()))
}

func (r *AntigravityACPRunner) writeStatus() {
	s := r.stateSnapshot()
	r.write([]byte(fmt.Sprintf("\r\nConversation: %v\r\nagy: %v\r\nModel: %v\r\nEffort: %v\r\nMode: %v\r\nApprovals: %v\r\nContext: %.0f / %.0f\r\n",
		s["threadId"], s["agentVersion"], displayCodexSlashValue(fmt.Sprint(s["model"])), displayCodexSlashValue(fmt.Sprint(s["reasoningEffort"])),
		displayCodexSlashValue(fmt.Sprint(s["mode"])), s["approvalPolicy"], s["contextUsed"], s["contextSize"])))
}

func (r *AntigravityACPRunner) writeModels() {
	list := r.modelList()["data"].([]map[string]interface{})
	if len(list) == 0 {
		r.writeNote("agy did not list its models for this session.")
		return
	}
	var b strings.Builder
	b.WriteString("\r\n")
	for _, m := range list {
		mark := " "
		if m["isDefault"] == true {
			mark = "*"
		}
		fmt.Fprintf(&b, " %s %v  \x1b[90m%v\x1b[0m\r\n", mark, m["id"], m["displayName"])
	}
	r.write([]byte(b.String()))
}

func (r *AntigravityACPRunner) writeNote(text string) {
	r.write([]byte("\r\n\x1b[90m" + text + "\x1b[0m\r\n"))
}

func (r *AntigravityACPRunner) writeWarning(title, detail string) {
	msg := title
	if detail != "" {
		msg += ": " + detail
	}
	log.Printf("[antigravity] %s: %s", r.sessionLabel(), msg)
	r.addTranscriptBlock("status", msg, "Antigravity", "", "warning")
	r.write([]byte("\r\n\x1b[33m" + msg + "\x1b[0m\r\n"))
}

func (r *AntigravityACPRunner) writePrompt() {
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.emitPromptLocked(false)
}

func (r *AntigravityACPRunner) emitPromptLocked(newLine bool) {
	if r.inputLineVisible {
		return
	}
	if newLine {
		r.emit([]byte("\r\n"))
	}
	r.inputLineVisible = true
	r.emit([]byte(agyACPPromptANSI))
}

// write prints agent output above the line being typed.
func (r *AntigravityACPRunner) write(data []byte) {
	if len(data) == 0 {
		return
	}
	r.terminalMu.Lock()
	defer r.terminalMu.Unlock()
	r.mu.Lock()
	visible := r.inputLineVisible
	input := string(r.inputBuffer)
	r.mu.Unlock()
	if visible {
		r.emit([]byte(codexClearInputLine))
	}
	r.emit(data)
	if visible {
		if !codexTerminalBytesEndAtLineStart(data) {
			r.emit([]byte("\r\n"))
		}
		r.emit([]byte(agyACPPromptANSI + input))
	}
}

func (r *AntigravityACPRunner) emit(data []byte) {
	if r.outputHandler != nil && len(data) > 0 {
		r.outputHandler(data)
	}
}

// ---------------------------------------------------------------------------
// State

func (r *AntigravityACPRunner) setPhase(phase, detail string) {
	r.mu.Lock()
	if r.phase == phase && r.detail == detail {
		r.mu.Unlock()
		return
	}
	r.phase, r.detail = phase, detail
	r.mu.Unlock()
	r.publishState()
}

func (r *AntigravityACPRunner) publishState() {
	r.mu.Lock()
	muted := r.staging || r.transcriptRetired
	r.mu.Unlock()
	if muted || r.hub == nil || r.cfg == nil || r.cfg.SessionID == "" {
		return
	}
	r.hub.BroadcastToChannel("session:"+r.cfg.SessionID, &websocket.Message{
		Type: websocket.MsgTypeCodexState,
		Data: r.stateSnapshot(),
	})
}

func (r *AntigravityACPRunner) persistPlan(plan string) {
	if r.db != nil && r.cfg != nil {
		if err := r.db.UpdateSessionPlan(context.Background(), r.cfg.SessionID, plan); err != nil {
			log.Printf("[antigravity] %s: persist plan: %v", r.sessionLabel(), err)
		}
	}
	if r.hub != nil && r.cfg != nil {
		r.hub.BroadcastToChannel("session:"+r.cfg.SessionID, &websocket.Message{
			Type: websocket.MsgTypeSessionPlanUpdated,
			Data: map[string]interface{}{"session_id": r.cfg.SessionID, "plan": plan},
		})
	}
	out := append([]byte("\r\n\x1b[35mPlan updated:\x1b[0m\r\n"), codexTerminalTextBytes(plan)...)
	r.write(append(out, "\r\n"...))
}

// ---------------------------------------------------------------------------
// Transcript (codex_transcript_events, shared with the Codex runner)

func (r *AntigravityACPRunner) addTranscriptBlock(kind, text, title, command, status string) {
	event := codexTranscriptEvent{Kind: kind, Text: text, Title: title, Command: command, Status: status, CreatedAt: time.Now()}
	r.mu.Lock()
	r.transcriptSeq++
	event.ID = r.transcriptSeq
	r.appendTranscriptLocked(event)
	r.mu.Unlock()
	r.persistTranscriptEvent(event)
	r.publishTranscript(event)
}

// addTranscriptDelta appends streamed text to the event of its stream; a
// tool call between two chunks starts a new event.
func (r *AntigravityACPRunner) addTranscriptDelta(kind, stream, text string) {
	if text == "" {
		return
	}
	event := codexTranscriptEvent{Kind: kind, Text: text, CreatedAt: time.Now()}
	key := kind + ":" + stream
	r.mu.Lock()
	if r.transcriptStreams == nil {
		r.transcriptStreams = make(map[string]int)
	}
	if id, ok := r.transcriptStreams[key]; ok {
		event.ID, event.Append = id, true
	} else {
		r.transcriptSeq++
		r.transcriptStreams[key] = r.transcriptSeq
		event.ID = r.transcriptSeq
	}
	r.appendTranscriptLocked(event)
	r.mu.Unlock()
	r.persistTranscriptEvent(event)
	r.publishTranscript(event)
}

func (r *AntigravityACPRunner) resetStreams() {
	r.mu.Lock()
	r.transcriptStreams = nil
	r.lastStreamKind = ""
	r.mu.Unlock()
}

func (r *AntigravityACPRunner) appendTranscriptLocked(event codexTranscriptEvent) {
	r.transcript = append(r.transcript, event)
	const maxEvents = 2000
	if len(r.transcript) > maxEvents {
		copy(r.transcript, r.transcript[len(r.transcript)-maxEvents:])
		r.transcript = r.transcript[:maxEvents]
	}
}

func (r *AntigravityACPRunner) publishTranscript(event codexTranscriptEvent) {
	r.mu.Lock()
	staging := r.staging
	r.mu.Unlock()
	if staging || r.hub == nil || r.cfg == nil || r.cfg.SessionID == "" {
		return
	}
	r.hub.BroadcastToChannel("session:"+r.cfg.SessionID, &websocket.Message{
		Type: websocket.MsgTypeCodexTranscript,
		Data: event,
	})
}

func (r *AntigravityACPRunner) persistTranscriptEvent(event codexTranscriptEvent) {
	r.mu.Lock()
	if r.staging {
		r.stagingEvents = append(r.stagingEvents, event)
		r.mu.Unlock()
		return
	}
	retired := r.transcriptRetired
	r.mu.Unlock()
	if retired || r.db == nil || r.cfg == nil || r.cfg.SessionID == "" || event.ID <= 0 {
		return
	}
	err := r.db.InsertCodexTranscriptEvent(context.Background(), &database.CodexTranscriptEvent{
		SessionID: r.cfg.SessionID,
		EventID:   event.ID,
		Kind:      event.Kind,
		Text:      event.Text,
		Title:     event.Title,
		Command:   event.Command,
		Status:    event.Status,
		Append:    event.Append,
		CreatedAt: event.CreatedAt,
	})
	if err != nil {
		log.Printf("[antigravity] %s: persist transcript event: %v", r.sessionLabel(), err)
	}
}

func (r *AntigravityACPRunner) loadPersistedTranscript(ctx context.Context) {
	if r.db == nil || r.cfg == nil || r.cfg.SessionID == "" {
		return
	}
	var (
		events []database.CodexTranscriptEvent
		err    error
	)
	if r.cfg.TranscriptAfterRowID > 0 {
		events, err = r.db.ListCodexTranscriptEventsAfterRowID(ctx, r.cfg.SessionID, r.cfg.TranscriptAfterRowID, 4000)
	} else {
		events, err = r.db.ListCodexTranscriptEvents(ctx, r.cfg.SessionID, 4000)
	}
	if err != nil || len(events) == 0 {
		if err != nil {
			log.Printf("[antigravity] %s: load transcript: %v", r.sessionLabel(), err)
		}
		return
	}
	ids := make([]int, len(events))
	appends := make([]bool, len(events))
	for i, e := range events {
		ids[i], appends[i] = e.EventID, e.Append
	}
	ids = CodexTranscriptSequenceIDs(ids, appends)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.transcript = r.transcript[:0]
	for i, e := range events {
		r.appendTranscriptLocked(codexTranscriptEvent{
			ID: ids[i], Kind: e.Kind, Text: e.Text, Title: e.Title, Command: e.Command,
			Status: e.Status, Append: e.Append, CreatedAt: e.CreatedAt,
		})
		if ids[i] > r.transcriptSeq {
			r.transcriptSeq = ids[i]
		}
	}
	r.transcriptStreams = nil
}

func (r *AntigravityACPRunner) transcriptSnapshot() map[string]interface{} {
	r.mu.Lock()
	events := append([]codexTranscriptEvent(nil), r.transcript...)
	r.mu.Unlock()
	merged := mergeCodexTranscriptEvents(events)
	merged, truncated := capCodexTranscriptEvents(merged, codexTranscriptSnapshotMaxBytes, codexTranscriptSnapshotMaxItemBytes)
	return map[string]interface{}{"events": merged, "truncated": truncated}
}
