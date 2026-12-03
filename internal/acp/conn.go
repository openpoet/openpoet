// Package acp is a client for the Agent Client Protocol: JSON-RPC 2.0 over
// newline-delimited JSON on an agent's stdio (https://agentclientprotocol.com).
//
// It is agent-agnostic. The rules that keep it robust come from bugs other
// ACP clients hit and fixed (t3code, pingdotgg/t3code):
//
//   - blank lines are skipped and a last line without a newline is still read
//     (db0ae7b6e1, 6d80df55bb);
//   - one undecodable message is dropped instead of ending the connection
//     (559c4b1f21);
//   - when the agent's stdout ends, every pending call fails at once
//     (82503ccf2e);
//   - request ids are small integers (fbe670c66a: ids past int32 broke agents);
//   - every call has a deadline: an agent that stays alive but never answers
//     must not hang the session (2f19cec079).
package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strconv"
	"sync"
)

// ErrClosed is returned by calls pending or made after the agent's output
// ended.
var ErrClosed = errors.New("acp: connection closed")

// RPCError is a JSON-RPC error answered by the agent.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("acp error %d: %s", e.Code, e.Message)
}

// Message is one JSON-RPC message in either direction.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

func (m *Message) isRequest() bool      { return m.Method != "" && hasID(m.ID) }
func (m *Message) isNotification() bool { return m.Method != "" && !hasID(m.ID) }
func (m *Message) isResponse() bool     { return m.Method == "" && hasID(m.ID) }

func hasID(id json.RawMessage) bool {
	trimmed := bytes.TrimSpace(id)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// Handler receives what the agent sends on its own.
type Handler struct {
	// Notification receives notifications (session/update, ...).
	Notification func(method string, params json.RawMessage)
	// Request receives requests (session/request_permission, fs/read_text_file,
	// ...). It must answer through Conn.Respond or Conn.RespondError, from any
	// goroutine; it is called on its own goroutine so it may block.
	Request func(id json.RawMessage, method string, params json.RawMessage)
}

// Conn is one ACP connection.
type Conn struct {
	w       io.Writer
	handler Handler

	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[string]chan *Message
	closed  bool
	err     error
	done    chan struct{}
}

// NewConn starts reading r (the agent's stdout) and writes to w (its stdin).
func NewConn(r io.Reader, w io.Writer, handler Handler) *Conn {
	c := &Conn{w: w, handler: handler, pending: map[string]chan *Message{}, done: make(chan struct{})}
	go c.readLoop(r)
	return c
}

// Done is closed when the agent's output ends.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Err is why the connection ended (nil while it is open, ErrClosed on EOF).
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *Conn) readLoop(r io.Reader) {
	reader := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := reader.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			c.dispatch(trimmed)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				c.close(fmt.Errorf("%w: %v", ErrClosed, err))
			} else {
				c.close(ErrClosed)
			}
			return
		}
	}
}

func (c *Conn) dispatch(line []byte) {
	var msg Message
	if err := json.Unmarshal(line, &msg); err != nil {
		log.Printf("[acp] dropped undecodable message (%d bytes): %v", len(line), err)
		return
	}
	switch {
	case msg.isResponse():
		key := idKey(msg.ID)
		c.mu.Lock()
		ch, ok := c.pending[key]
		delete(c.pending, key)
		c.mu.Unlock()
		if ok {
			ch <- &msg
		}
	case msg.isRequest():
		if c.handler.Request == nil {
			_ = c.RespondError(msg.ID, -32601, "method not found: "+msg.Method)
			return
		}
		go c.handler.Request(msg.ID, msg.Method, msg.Params)
	case msg.isNotification():
		if c.handler.Notification != nil {
			c.handler.Notification(msg.Method, msg.Params)
		}
	}
}

func (c *Conn) close(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.err = err
	pending := c.pending
	c.pending = map[string]chan *Message{}
	c.mu.Unlock()
	for _, ch := range pending {
		ch <- &Message{Error: &RPCError{Code: -32099, Message: err.Error()}}
	}
	close(c.done)
}

// idKey normalizes an id for the pending map (numbers and strings).
func idKey(id json.RawMessage) string {
	trimmed := bytes.TrimSpace(id)
	var n json.Number
	if err := json.Unmarshal(trimmed, &n); err == nil {
		return "n:" + n.String()
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return "s:" + s
	}
	return "r:" + string(trimmed)
}

func (c *Conn) write(v interface{}) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.w.Write(data)
	return err
}

// Call sends a request and waits for its answer, or for ctx. A JSON-RPC
// error comes back as *RPCError; a closed connection as ErrClosed.
func (c *Conn) Call(ctx context.Context, method string, params, result interface{}) error {
	c.mu.Lock()
	if c.closed {
		err := c.err
		c.mu.Unlock()
		return err
	}
	c.nextID++
	id := c.nextID
	ch := make(chan *Message, 1)
	key := "n:" + strconv.FormatInt(id, 10)
	c.pending[key] = ch
	c.mu.Unlock()

	req := map[string]interface{}{"jsonrpc": "2.0", "id": id, "method": method}
	if params != nil {
		req["params"] = params
	}
	if err := c.write(req); err != nil {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return fmt.Errorf("acp: write %s: %w", method, err)
	}

	select {
	case msg := <-ch:
		if msg.Error != nil {
			if msg.Error.Code == -32099 {
				return c.Err()
			}
			return msg.Error
		}
		if result != nil && len(msg.Result) > 0 {
			if err := json.Unmarshal(msg.Result, result); err != nil {
				return fmt.Errorf("acp: decode %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
		return fmt.Errorf("acp: %s: %w", method, ctx.Err())
	}
}

// Notify sends a notification.
func (c *Conn) Notify(method string, params interface{}) error {
	msg := map[string]interface{}{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	return c.write(msg)
}

// Respond answers a request of the agent.
func (c *Conn) Respond(id json.RawMessage, result interface{}) error {
	if result == nil {
		result = map[string]interface{}{}
	}
	return c.write(map[string]interface{}{"jsonrpc": "2.0", "id": id, "result": result})
}

// RespondError answers a request of the agent with an error.
func (c *Conn) RespondError(id json.RawMessage, code int, message string) error {
	return c.write(map[string]interface{}{"jsonrpc": "2.0", "id": id, "error": map[string]interface{}{"code": code, "message": message}})
}
