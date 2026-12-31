package websocket

import (
	"errors"
	"testing"
	"time"
)

// The reader calls rejectInput: waiting there for room in the buffer would
// stop it from seeing anything else the client sends.
func TestRejectInputNeverBlocksTheReader(t *testing.T) {
	c := NewClient(NewHub(), nil)
	c.rejectInput("complex_edit", "op-7", "hello", true, &InputError{Code: "session_switching", Message: "wait"})
	msg := <-c.send
	if data := msg.Data.(map[string]interface{}); msg.Type != MsgTypeInputRejected || data["text"] != "hello" || data["id"] != "op-7" || data["erased"] != true || data["code"] != "session_switching" {
		t.Fatalf("rejection = %+v", msg)
	}

	for len(c.send) < cap(c.send) {
		c.send <- &Message{Type: MsgTypeSessionOutput}
	}
	returned := make(chan struct{})
	go func() {
		c.rejectInput("input", "", "x", false, errors.New("refused"))
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("rejectInput waits for room in the buffer")
	}
}
