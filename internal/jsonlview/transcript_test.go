package jsonlview

import (
	"bytes"
	"reflect"
	"testing"
)

func incrementalTranscriptData() string {
	return stringsJoinLines(
		`{"type":"user","uuid":"u1","timestamp":"2026-07-05T12:00:00Z","sessionId":"s1","message":{"role":"user","content":"hello"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-07-05T12:00:01Z","sessionId":"s1","message":{"role":"assistant","id":"m1","content":[{"type":"text","text":"hel"}]}}`,
		`{"type":"assistant","uuid":"a2","timestamp":"2026-07-05T12:00:02Z","sessionId":"s1","message":{"role":"assistant","id":"m1","content":[{"type":"text","text":"hello"},{"type":"tool_use","id":"tool-1","name":"Read","input":{"file_path":"a.go"}}],"stop_reason":"tool_use"}}`,
		`{"type":"user","uuid":"u2","timestamp":"2026-07-05T12:00:03Z","sessionId":"s1","message":{"role":"user","content":"again"}}`,
	)
}

// Every split point, mid-line included, must yield what a whole read yields.
func TestTranscriptAppendMatchesWholeParse(t *testing.T) {
	data := []byte(incrementalTranscriptData())
	want, err := ParseReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	whole, err := (*Transcript)(nil).Append(data, true)
	if err != nil {
		t.Fatal(err)
	}
	for split := 0; split <= len(data); split++ {
		first, err := (*Transcript)(nil).Append(data[:split], false)
		if err != nil {
			t.Fatal(err)
		}
		if got := first.Offset(); got > int64(split) || got > 0 && data[got-1] != '\n' {
			t.Fatalf("split %d: offset %d does not end a line", split, got)
		}
		second, err := first.Append(data[first.Offset():], true)
		if err != nil {
			t.Fatal(err)
		}
		if second.Offset() != int64(len(data)) {
			t.Fatalf("split %d: offset %d, want %d", split, second.Offset(), len(data))
		}
		if !reflect.DeepEqual(second.Events(), want) {
			t.Fatalf("split %d: incremental events differ from a whole parse", split)
		}
		if !bytes.Equal(second.Tail(), data[max(0, len(data)-transcriptTailBytes):]) || second.MemorySize() != whole.MemorySize() {
			t.Fatalf("split %d: tail of %d bytes, size %d, want size %d", split, len(second.Tail()), second.MemorySize(), whole.MemorySize())
		}
	}
}

func TestTranscriptAppendLeavesPartialLineUntilFinal(t *testing.T) {
	data := []byte(userLine + `{"type":"user","uuid":"u2"`)
	live, err := (*Transcript)(nil).Append(data, false)
	if err != nil {
		t.Fatal(err)
	}
	if live.Offset() != int64(len(userLine)) || len(live.Events()) != 1 {
		t.Fatalf("live: offset %d events %d", live.Offset(), len(live.Events()))
	}
	same, _ := live.Append(nil, false)
	if same != live {
		t.Fatal("appending nothing must return the same transcript")
	}
}

// Events handed out earlier must not change when a later chunk of the same
// assistant message is merged.
func TestTranscriptAppendDoesNotMutateEarlierSnapshot(t *testing.T) {
	data := []byte(incrementalTranscriptData())
	firstLines := bytes.SplitAfterN(data, []byte("\n"), 3)
	head := append(append([]byte{}, firstLines[0]...), firstLines[1]...)
	before, err := (*Transcript)(nil).Append(head, false)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := before.Events()
	after, err := before.Append(data[len(head):], false)
	if err != nil {
		t.Fatal(err)
	}
	if got := snapshot[1].Message.ContentBlocks; len(got) != 1 || got[0].Text != "hel" {
		t.Fatalf("earlier snapshot changed: %#v", got)
	}
	if got := after.Events()[1].Message.ContentBlocks; len(got) != 2 || got[0].Text != "hello" {
		t.Fatalf("merged message: %#v", got)
	}
	if len(snapshot) != 2 || len(after.Events()) != 3 {
		t.Fatalf("events before %d after %d", len(snapshot), len(after.Events()))
	}
}
