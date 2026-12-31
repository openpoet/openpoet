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
// with the message's text so the user does not lose it. It runs in the reader,
// so it never waits: a client too far behind to take it gets only the log.
func (c *Client) rejectInput(kind, text string, err error) {
	code := "input_failed"
	var inputErr *InputError
	if errors.As(err, &inputErr) {
		code = inputErr.Code
	}
	select {
	case c.send <- &Message{Type: MsgTypeInputRejected, Data: map[string]string{
		"kind": kind, "text": text, "code": code, "message": err.Error(),
	}, Timestamp: time.Now()}:
	default:
		log.Printf("WebSocket client %s: buffer full, refusal of %s (%s) not delivered", c.ID[:8], kind, code)
	}
}

// SetInputHandler sets what receives terminal input. When it returns an error
// the rest of the message (the Enter of a line, for one) is not sent and the
// client is told.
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
							c.rejectInput(msg.Type, input, err)
						}
					}
				}
			}
		case "complex_edit":
			// Backspaces to clear terminal input, then retype new text.
			// Sends all backspaces as a single PTY write, waits for processing, then sends text.
			c.mu.Lock()
			handler := c.inputHandler
			c.mu.Unlock()
			if handler != nil && msg.Data != nil {
				var edit struct {
					Backspaces int    `json:"backspaces"`
					Text       string `json:"text"`
				}
				if err := json.Unmarshal(msg.Data, &edit); err == nil {
					if edit.Backspaces > 0 {
						// Send all backspaces as one write
						bs := make([]byte, edit.Backspaces)
						for i := range bs {
							bs[i] = 0x7f
						}
						if err := handler(bs); err != nil {
							c.rejectInput(msg.Type, edit.Text, err)
							continue
						}
						// Wait proportional to count: base 30ms + 1ms per backspace (cap at 500ms)
						wait := 30 + edit.Backspaces
						if wait > 500 {
							wait = 500
						}
						time.Sleep(time.Duration(wait) * time.Millisecond)
					}
					if len(edit.Text) > 0 {
						if text := sanitizeTerminalClientInput(edit.Text); text != "" {
							if err := handler([]byte(text)); err != nil {
								c.rejectInput(msg.Type, text, err)
							}
						}
					}
				}
			}
		case "submit_line":
			// Bulk write text to PTY, sleep, then write \r separately.
			c.mu.Lock()
			handler := c.inputHandler
			c.mu.Unlock()
			if handler != nil && msg.Data != nil {
				var input string
				if err := json.Unmarshal(msg.Data, &input); err == nil {
					input = sanitizeTerminalClientInput(input)
					if len(input) > 0 {
						if err := handler([]byte(input)); err != nil {
							c.rejectInput(msg.Type, input, err)
							continue
						}
						time.Sleep(150 * time.Millisecond)
					}
					if err := handler([]byte("\r")); err != nil {
						c.rejectInput(msg.Type, input, err)
					}
				}
			}
		case "type_line":
			// Write text char-by-char (mimics typing to avoid readline paste
			// detection), then write \r after a pause.
			c.mu.Lock()
			handler := c.inputHandler
			c.mu.Unlock()
			if handler != nil && msg.Data != nil {
				var input string
				if err := json.Unmarshal(msg.Data, &input); err == nil {
					input = sanitizeTerminalClientInput(input)
					if len(input) > 0 {
						runes := []rune(input)
						var typeErr error
						for i, r := range runes {
							if typeErr = handler([]byte(string(r))); typeErr != nil {
								break
							}
							if i < len(runes)-1 {
								time.Sleep(1 * time.Millisecond)
							}
						}
						if typeErr != nil {
							c.rejectInput(msg.Type, input, typeErr)
							continue
						}
						time.Sleep(50 * time.Millisecond)
					}
					if err := handler([]byte("\r")); err != nil {
						c.rejectInput(msg.Type, input, err)
					}
				}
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
