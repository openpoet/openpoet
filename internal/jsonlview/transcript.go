package jsonlview

import (
	"bytes"
	"slices"
)

// Transcript is a transcript parsed up to a byte offset, extended later with
// only the bytes appended after it. A Transcript is never modified once
// built: Append returns a new one, so the events handed out stay stable while
// the session keeps writing.
type Transcript struct {
	events   []*SessionEvent
	msgIndex map[string]int // assistant message id → index in events
	offset   int64
}

// Events returns the parsed events. Callers must not modify them.
func (t *Transcript) Events() []*SessionEvent {
	if t == nil {
		return nil
	}
	return t.events
}

// Offset is the number of bytes of the file the transcript covers.
func (t *Transcript) Offset() int64 {
	if t == nil {
		return 0
	}
	return t.offset
}

// Append parses data, the bytes that follow Offset, and returns the extended
// transcript. A trailing line without its newline is still being written and
// is left for the next call, unless final is set (the file is complete).
// Assistant chunks are merged by message id as ParseReader does.
func (t *Transcript) Append(data []byte, final bool) (*Transcript, error) {
	consume := len(data)
	if !final {
		consume = bytes.LastIndexByte(data, '\n') + 1
	}
	if t != nil && consume == 0 {
		return t, nil
	}
	next := &Transcript{msgIndex: map[string]int{}}
	base := 0
	if t != nil {
		next.events = slices.Clone(t.events)
		next.msgIndex = make(map[string]int, len(t.msgIndex))
		for id, index := range t.msgIndex {
			next.msgIndex[id] = index
		}
		next.offset = t.offset
		base = len(t.events)
	}
	cloned := map[int]bool{}
	err := forEachJSONLLine(bytes.NewReader(data[:consume]), func(line []byte) {
		event, err := ParseLine(line)
		if err != nil || event == nil {
			return
		}
		if event.Type == "assistant" && event.Message != nil && event.Message.MessageID != "" {
			if index, exists := next.msgIndex[event.Message.MessageID]; exists {
				if index < base && !cloned[index] {
					// The previous Transcript still shares this event: merge into a copy.
					next.events[index] = cloneSessionEvent(next.events[index])
					cloned[index] = true
				}
				mergeAssistantMessage(next.events[index].Message, event.Message)
				return
			}
			next.msgIndex[event.Message.MessageID] = len(next.events)
		}
		next.events = append(next.events, event)
	})
	if err != nil {
		return nil, err
	}
	next.offset += int64(consume)
	return next, nil
}

func cloneSessionEvent(event *SessionEvent) *SessionEvent {
	copied := *event
	if event.Message != nil {
		message := *event.Message
		message.ContentBlocks = slices.Clone(message.ContentBlocks)
		copied.Message = &message
	}
	return &copied
}
