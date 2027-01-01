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
	tail     []byte // the last bytes before offset
	memory   int64  // estimate for events
}

// transcriptTailBytes is long enough to hold the unique ids and timestamp that
// Claude Code writes on each line.
const transcriptTailBytes = 1024

// Events returns the parsed events. Callers must not modify them.
func (t *Transcript) Events() []*SessionEvent {
	if t == nil {
		return nil
	}
	return slices.Clip(t.events) // appending to it must not reach other readers
}

// Offset is the number of bytes of the file the transcript covers.
func (t *Transcript) Offset() int64 {
	if t == nil {
		return 0
	}
	return t.offset
}

// Tail returns the last bytes of the file that the transcript covers, which
// tell whether a file is still the one it was read from.
func (t *Transcript) Tail() []byte {
	if t == nil {
		return nil
	}
	return t.tail
}

// MemorySize estimates the bytes of memory the transcript holds.
func (t *Transcript) MemorySize() int64 {
	if t == nil {
		return 0
	}
	return int64(256+len(t.tail)) + t.memory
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
		next.tail = t.tail
		next.memory = t.memory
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
				next.memory -= eventMemorySize(next.events[index])
				mergeAssistantMessage(next.events[index].Message, event.Message)
				next.memory += eventMemorySize(next.events[index])
				return
			}
			next.msgIndex[event.Message.MessageID] = len(next.events)
		}
		next.events = append(next.events, event)
		next.memory += eventMemorySize(event)
	})
	if err != nil {
		return nil, err
	}
	next.offset += int64(consume)
	last := data[max(0, consume-transcriptTailBytes):consume]
	keep := next.tail[max(0, len(next.tail)+len(last)-transcriptTailBytes):]
	next.tail = slices.Concat(keep, last) // a copy: data can be large
	return next, nil
}

// eventMemorySize estimates the memory of an event: its strings plus the fixed
// cost of its structures.
func eventMemorySize(event *SessionEvent) int64 {
	size := int64(512 + len(event.UUID) + len(event.ParentUUID) + len(event.SessionID))
	if event.Progress != nil {
		size += int64(64 + len(event.Progress.HookEvent) + len(event.Progress.HookName) + len(event.Progress.Command))
	}
	if event.Message == nil {
		return size
	}
	size += int64(256 + len(event.Message.MessageID))
	for i := range event.Message.ContentBlocks {
		block := &event.Message.ContentBlocks[i]
		size += int64(128+len(block.Text)+len(block.Content)+len(block.ToolID)+len(block.ToolName)) + jsonMemorySize(block.ToolInput)
	}
	return size
}

func jsonMemorySize(value any) int64 {
	size := int64(16)
	switch v := value.(type) {
	case string:
		size += int64(len(v))
	case []any:
		for _, item := range v {
			size += jsonMemorySize(item)
		}
	case map[string]any:
		size += 256
		for key, item := range v {
			size += int64(32+len(key)) + jsonMemorySize(item)
		}
	}
	return size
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
