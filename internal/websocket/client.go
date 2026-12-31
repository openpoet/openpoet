package websocket

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
)

const (
	writeWait      = 10 * time.Second
	pongWait       = 60 * time.Second
	maxMessageSize = 512 * 1024 // 512KB
)

type Client struct {
	ID   string
	hub  *Hub
	conn *websocket.Conn
	send chan *Message

	mu                sync.Mutex
	channels          map[string]bool
	inputHandler      func(data []byte) error
	lineHandler       func(LineInput) (erased bool, err error)
	codexCommand      func(ctx context.Context, data json.RawMessage) (interface{}, error)
	resizeHandler     func(rows, cols uint16)
	resizeRelease     func()
	disconnectHandler func()
}

func NewClient(hub *Hub, conn *websocket.Conn) *Client {
	return &Client{
		ID:       uuid.New().String(),
		hub:      hub,
		conn:     conn,
		send:     make(chan *Message, 2048),
		channels: make(map[string]bool),
	}
}

// InputError is a refusal of terminal input the client can act on.
type InputError struct {
	Code    string
	Message string
}

func (e *InputError) Error() string { return e.Message }

// rejectInput tells the client that a message it sent did not reach the agent,
// with the message's id and text so the user does not lose it. erased is what
// the line handler reported (see SetLineHandler). It runs in the reader,
// so it never waits: a client too far behind to take it gets only the log.
func (c *Client) rejectInput(kind, id, text string, erased bool, err error) {
	code := "input_failed"
	var inputErr *InputError
	if errors.As(err, &inputErr) {
		code = inputErr.Code
	}
	select {
	case c.send <- &Message{Type: MsgTypeInputRejected, Data: map[string]interface{}{
		"kind": kind, "id": id, "text": text, "erased": erased, "code": code, "message": err.Error(),
	}, Timestamp: time.Now()}:
	default:
		log.Printf("WebSocket client %s: buffer full, refusal of %s (%s) not delivered", c.ID[:8], kind, code)
	}
}

// LineInput is a message that takes several writes to the terminal: a line and
// its Enter, or an edit that erases before it types.
type LineInput struct {
	Kind       string // submit_line, type_line or complex_edit
	Text       string
	Backspaces int
}

// SetLineHandler sets what receives those messages, whole: the receiver must
// give all of it to the same agent. When it returns an error the client is told.
// erased reports what the failed message did to the prompt all the same: the
// backspaces of an edit were applied, or a line was typed in part and the next
// write clears the prompt.
func (c *Client) SetLineHandler(handler func(LineInput) (erased bool, err error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lineHandler = handler
}

// SetInputHandler sets what receives raw terminal input. When it returns an
// error the client is told.
func (c *Client) SetInputHandler(handler func(data []byte) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inputHandler = handler
}

func (c *Client) SetCodexCommandHandler(handler func(ctx context.Context, data json.RawMessage) (interface{}, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.codexCommand = handler
}

func (c *Client) SetResizeHandler(handler func(rows, cols uint16)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resizeHandler = handler
}

func (c *Client) SetResizeReleaseHandler(handler func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resizeRelease = handler
}

func (c *Client) SetDisconnectHandler(handler func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disconnectHandler = handler
}

func (c *Client) Subscribe(channelID string) {
	c.mu.Lock()
	c.channels[channelID] = true
	c.mu.Unlock()
	c.hub.Subscribe(c.ID, channelID)
}

func (c *Client) Unsubscribe(channelID string) {
	c.mu.Lock()
	delete(c.channels, channelID)
	c.mu.Unlock()
	c.hub.Unsubscribe(c.ID, channelID)
}

func (c *Client) ReadPump(ctx context.Context) {
	defer func() {
		c.mu.Lock()
		handler := c.disconnectHandler
		c.mu.Unlock()
		if handler != nil {
			handler()
		}
		c.hub.Unregister(c)
		c.conn.Close(websocket.StatusNormalClosure, "")
	}()

	c.conn.SetReadLimit(maxMessageSize)

	for {
		// Enforce a read deadline so half-open connections (laptop sleep,
		// network drop, mobile backgrounding) are detected. The server pings
		// every 30s; healthy clients reply "pong" (or send any message),
		// which resets this deadline. A client silent for pongWait is
		// considered dead and evicted, firing the disconnect handler — this
		// releases its stale terminal size, which would otherwise pin the
		// shared PTY to the minimum across clients.
		readCtx, cancel := context.WithTimeout(ctx, pongWait)
		_, data, err := c.conn.Read(readCtx)
		timedOut := readCtx.Err() == context.DeadlineExceeded
		cancel()
		if err != nil {
			switch {
			case ctx.Err() != nil:
				// Parent context canceled (server shutdown) — quiet.
			case timedOut:
				log.Printf("WebSocket client %s evicted: no pong within %s (dead connection)", c.ID[:8], pongWait)
			case websocket.CloseStatus(err) != websocket.StatusNormalClosure:
				log.Printf("WebSocket read error: %v", err)
			}
			return
		}

		// Parse message
		var msg struct {
			Type    string          `json:"type"`
			ID      string          `json:"id,omitempty"`
			Channel string          `json:"channel,omitempty"`
			Data    json.RawMessage `json:"data,omitempty"`
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			log.Printf("Failed to parse WebSocket message: %v", err)
			continue
		}

		switch msg.Type {
		case "subscribe":
			if msg.Channel != "" {
				c.Subscribe(msg.Channel)
			}
		case "unsubscribe":
			if msg.Channel != "" {
				c.Unsubscribe(msg.Channel)
			}
		case "pong":
			// Client responded to ping
		case "input":
			// Terminal input from client
			c.mu.Lock()
			handler := c.inputHandler
			c.mu.Unlock()
			if handler != nil && msg.Data != nil {
				var input string
				if err := json.Unmarshal(msg.Data, &input); err == nil {
					input = sanitizeTerminalClientInput(input)
					if input != "" {
						if err := handler([]byte(input)); err != nil {
							c.rejectInput(msg.Type, msg.ID, input, false, err)
						}
					}
				}
			}
		case "complex_edit", "submit_line", "type_line":
			c.mu.Lock()
			handler := c.lineHandler
			c.mu.Unlock()
			if handler == nil || msg.Data == nil {
				continue
			}
			line := LineInput{Kind: msg.Type}
			if msg.Type == "complex_edit" {
				var edit struct {
					Backspaces int    `json:"backspaces"`
					Text       string `json:"text"`
				}
				if err := json.Unmarshal(msg.Data, &edit); err != nil {
					continue
				}
				line.Text, line.Backspaces = edit.Text, edit.Backspaces
			} else if err := json.Unmarshal(msg.Data, &line.Text); err != nil {
				continue
			}
			line.Text = sanitizeTerminalClientInput(line.Text)
			if erased, err := handler(line); err != nil {
				c.rejectInput(msg.Type, msg.ID, line.Text, erased, err)
			}
		case "codex_command":
			c.mu.Lock()
			handler := c.codexCommand
			c.mu.Unlock()
			if handler != nil && msg.Data != nil {
				var req struct {
					ID string `json:"id"`
				}
				_ = json.Unmarshal(msg.Data, &req)
				go func(requestID string, data json.RawMessage) {
					result, err := handler(ctx, data)
					response := map[string]interface{}{
						"id": requestID,
						"ok": err == nil,
					}
					if err != nil {
						response["error"] = err.Error()
					} else {
						response["result"] = result
					}
					select {
					case c.send <- &Message{Type: MsgTypeCodexCommandResult, Data: response, Timestamp: time.Now()}:
					case <-ctx.Done():
					}
				}(req.ID, msg.Data)
			}
		case "resize":
			c.mu.Lock()
			handler := c.resizeHandler
			c.mu.Unlock()
			if handler != nil && msg.Data != nil {
				var size struct {
					Cols uint16 `json:"cols"`
					Rows uint16 `json:"rows"`
				}
				if err := json.Unmarshal(msg.Data, &size); err == nil && size.Cols > 0 && size.Rows > 0 {
					handler(size.Rows, size.Cols)
				}
			}
		case "resize_release":
			c.mu.Lock()
			handler := c.resizeRelease
			c.mu.Unlock()
			if handler != nil {
				handler()
			}
		}
	}
}

func (c *Client) WritePump(ctx context.Context) {
	defer func() {
		c.conn.Close(websocket.StatusNormalClosure, "")
	}()

	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-c.send:
			if !ok {
				c.conn.Close(websocket.StatusNormalClosure, "")
				return
			}

			// Drain all pending messages from the channel to batch them
			batch := []*Message{msg}
		drain:
			for {
				select {
				case next, ok := <-c.send:
					if !ok {
						break drain
					}
					batch = append(batch, next)
				default:
					break drain
				}
			}

			// Coalesce consecutive session_output messages to reduce WebSocket frames
			coalesced := coalesceMessages(batch)

			// Write all coalesced messages
			for _, m := range coalesced {
				wctx, cancel := context.WithTimeout(ctx, writeWait)
				data, err := json.Marshal(m)
				if err != nil {
					cancel()
					log.Printf("Failed to marshal message: %v", err)
					continue
				}

				if err := c.conn.Write(wctx, websocket.MessageText, data); err != nil {
					cancel()
					log.Printf("WebSocket write error: %v", err)
					return
				}
				cancel()
			}
		}
	}
}

// coalesceMessages merges consecutive session_output messages with the same
// ChannelID into a single message by concatenating their Data strings.
// Non-session_output messages and messages with different channels act as
// boundaries, preserving message ordering.
func coalesceMessages(msgs []*Message) []*Message {
	if len(msgs) <= 1 {
		return msgs
	}

	result := make([]*Message, 0, len(msgs))
	var acc *Message // accumulator for session_output coalescing

	for _, m := range msgs {
		if m.Type == MsgTypeSessionOutput {
			if acc != nil && acc.ChannelID == m.ChannelID {
				// Same type+channel: concatenate data strings
				accStr, _ := acc.Data.(string)
				mStr, _ := m.Data.(string)
				acc.Data = accStr + mStr
			} else {
				// Different channel or first output msg: flush previous, start new
				if acc != nil {
					result = append(result, acc)
				}
				cpy := *m
				acc = &cpy
			}
		} else {
			// Non-output message: flush accumulator, pass through
			if acc != nil {
				result = append(result, acc)
				acc = nil
			}
			result = append(result, m)
		}
	}
	if acc != nil {
		result = append(result, acc)
	}
	return result
}

func (c *Client) Send(msg *Message) {
	select {
	case c.send <- msg:
	default:
		// Buffer full
	}
}

// UpgradeAndServe upgrades an HTTP connection to WebSocket and starts the client
func UpgradeAndServe(hub *Hub, w http.ResponseWriter, r *http.Request) (*Client, error) {
	// Origin is enforced by handlers.HostOriginGuard before the upgrade: local
	// pages must match the Host, and tunnel pages legitimately carry the relay's
	// origin, which the library's same-host check would reject.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		OriginPatterns: []string{"*"},
	})
	if err != nil {
		return nil, err
	}

	client := NewClient(hub, conn)
	hub.Register(client)

	// Use background context - not r.Context() which closes when handler returns
	ctx := context.Background()
	go client.ReadPump(ctx)
	go client.WritePump(ctx)

	return client, nil
}
