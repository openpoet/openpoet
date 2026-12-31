package session

import (
	"bytes"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// inputStep is one write of an input operation and the pause after it.
type inputStep struct {
	data       []byte
	pause      time.Duration
	partOfLine bool
}

// writeSteps sends all steps to the agent the session has now, as one
// operation: no other writer comes in between, and if that agent is replaced
// or a switch begins, the rest is not sent to anybody. sent counts the steps
// that reached the agent. pinned, when set, is the only agent accepted.
// Steps marked partOfLine are worth nothing without the ones after them.
func (m *Manager) writeSteps(sessionID string, pinned *runningSession, steps []inputStep) (sent int, err error) {
	m.mu.RLock()
	rs, ok := m.sessions[sessionID]
	switching := m.switchingSessions[sessionID]
	m.mu.RUnlock()
	if switching {
		return 0, ErrSessionSwitching
	}
	if !ok {
		return 0, fmt.Errorf("session not found: %s", sessionID)
	}
	if pinned != nil && rs != pinned {
		return 0, ErrSessionSwitching
	}

	// Held across every step, pauses included.
	rs.inputMu.Lock()
	defer rs.inputMu.Unlock()
	for i, step := range steps {
		m.mu.RLock()
		replaced := m.switchingSessions[sessionID] || m.sessions[sessionID] != rs
		m.mu.RUnlock()
		if replaced {
			// If the agent stays after all, what was typed is still on its line.
			for _, typed := range steps[:i] {
				if typed.partOfLine {
					rs.staleLine += utf8.RuneCount(typed.data)
				}
			}
			return i, ErrSessionSwitching
		}
		if rs.staleLine > 0 {
			clear := []byte{0x15} // Ctrl+U
			if BackendType(rs.session.Backend) == BackendOpenCode {
				clear = bytes.Repeat([]byte{0x7f}, rs.staleLine)
			}
			rs.staleLine = 0
			if err := m.writeToRunnerLocked(sessionID, rs, clear); err != nil {
				return i, err
			}
			time.Sleep(50 * time.Millisecond)
		}
		if err := m.writeToRunnerLocked(sessionID, rs, step.data); err != nil {
			return i, err
		}
		if step.pause > 0 {
			time.Sleep(step.pause)
		}
	}
	return len(steps), nil
}

func (m *Manager) WriteToSession(sessionID string, data []byte) error {
	_, err := m.writeSteps(sessionID, nil, []inputStep{{data: data}})
	return err
}

// SubmitLineToSession sends a full prompt line as separate text and Enter writes.
// Some terminal TUIs need time to ingest pasted input before Enter arrives.
// Long or multi-line text goes as one bracketed paste (see bracketedPasteMinBytes).
func (m *Manager) SubmitLineToSession(sessionID string, text string, textToEnterDelay time.Duration) error {
	_, err := m.SubmitLine(sessionID, text, textToEnterDelay)
	return err
}

// SubmitLine is SubmitLineToSession, and reports whether a line that failed was
// typed in part. The next write to the session clears that part.
func (m *Manager) SubmitLine(sessionID string, text string, textToEnterDelay time.Duration) (cut bool, err error) {
	if strings.TrimSpace(text) == "" {
		return false, nil
	}
	m.mu.RLock()
	rs := m.sessions[sessionID]
	m.mu.RUnlock()
	sent, err := m.writeSteps(sessionID, rs, []inputStep{
		{data: submitLinePayload(rs, text), pause: textToEnterDelay, partOfLine: true},
		{data: []byte("\r")},
	})
	return err != nil && sent > 0, err
}

// TypeLine types text one character at a time, for programs that take a large
// write for a paste, and then sends Enter. cut is as in SubmitLine.
func (m *Manager) TypeLine(sessionID, text string) (cut bool, err error) {
	runes := []rune(text)
	steps := make([]inputStep, 0, len(runes)+1)
	for _, r := range runes {
		steps = append(steps, inputStep{data: []byte(string(r)), pause: time.Millisecond, partOfLine: true})
	}
	if len(steps) > 0 {
		steps[len(steps)-1].pause = 50 * time.Millisecond
	}
	sent, err := m.writeSteps(sessionID, nil, append(steps, inputStep{data: []byte("\r")}))
	return err != nil && sent > 0, err
}

// EditSessionLine erases the last characters of the agent's input line and
// types text. erased reports whether the characters are gone even though the
// operation failed.
func (m *Manager) EditSessionLine(sessionID string, backspaces int, text string) (erased bool, err error) {
	var steps []inputStep
	if backspaces > 0 {
		// Time for the agent to process them: 30 ms plus 1 ms each, up to 500 ms.
		steps = append(steps, inputStep{
			data:  []byte(strings.Repeat("\x7f", backspaces)),
			pause: time.Duration(min(30+backspaces, 500)) * time.Millisecond,
		})
	}
	if text != "" {
		steps = append(steps, inputStep{data: []byte(text)})
	}
	sent, err := m.writeSteps(sessionID, nil, steps)
	return backspaces > 0 && sent > 0, err
}

// PinInput returns a writer to the agent the session has now, for automation
// that types over several seconds. Once that agent is replaced every write
// fails, instead of reaching the next one.
func (m *Manager) PinInput(sessionID string) func(data []byte) error {
	m.mu.RLock()
	rs := m.sessions[sessionID]
	m.mu.RUnlock()
	return func(data []byte) error {
		if rs == nil {
			return fmt.Errorf("session not found: %s", sessionID)
		}
		_, err := m.writeSteps(sessionID, rs, []inputStep{{data: data}})
		return err
	}
}
