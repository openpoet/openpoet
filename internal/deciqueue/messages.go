package deciqueue

import (
	"encoding/json"
	"time"
)

// Message types (contract §3-§5).
const (
	TypeHello    = "hello"
	TypeCard     = "card"
	TypeCardGone = "card_gone"
	TypeQueue    = "queue"
	TypeResult   = "result"
	TypeGoodbye  = "goodbye"
	TypeAction   = "action"
)

// Envelope wraps every message.
type Envelope struct {
	V    int             `json:"v"`
	ID   string          `json:"id"`
	Type string          `json:"type"`
	At   time.Time       `json:"at"`
	Body json.RawMessage `json:"body"`
}

type Hello struct {
	Name     string   `json:"name"`
	Contract int      `json:"contract"`
	Actions  []string `json:"actions"`
}

type CardOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Consequence string `json:"consequence,omitempty"`
	Recommended bool   `json:"recommended"`
}

type CardLink struct {
	URL         string `json:"url"`
	Label       string `json:"label,omitempty"`
	ReadMinutes int    `json:"read_minutes,omitempty"`
	Protected   bool   `json:"protected"`
}

type ContextRequest struct {
	Text  string     `json:"text"`
	At    *time.Time `json:"at,omitempty"`
	State string     `json:"state"`
	Reply string     `json:"reply,omitempty"`
}

type CardAnswer struct {
	OptionID    string    `json:"option_id,omitempty"`
	OptionLabel string    `json:"option_label,omitempty"`
	Text        string    `json:"text,omitempty"`
	FromAudio   bool      `json:"from_audio"`
	Channel     string    `json:"channel,omitempty"`
	At          time.Time `json:"at"`
}

// Card is contract §4.2.
type Card struct {
	ID                string       `json:"id"`
	Ref               string       `json:"ref"`
	Owner             string       `json:"owner,omitempty"`
	Front             string       `json:"front,omitempty"`
	Question          string       `json:"question"`
	Context           string       `json:"context,omitempty"`
	Kind              string       `json:"kind"`
	Options           []CardOption `json:"options"`
	Link              *CardLink    `json:"link,omitempty"`
	Urgency           string       `json:"urgency"`
	Effort            string       `json:"effort"`
	DueAt             *time.Time   `json:"due_at,omitempty"`
	Overdue           bool         `json:"overdue"`
	Blocks            string       `json:"blocks,omitempty"`
	Authorizes        string       `json:"authorizes,omitempty"`
	Important         bool         `json:"important"`
	Skipped           bool         `json:"skipped"`
	Status            string       `json:"status"`
	SnoozedUntil      *time.Time   `json:"snoozed_until,omitempty"`
	CanRequestContext bool         `json:"can_request_context"`
	// CustomAnswer: the person may answer with their own text instead of an
	// option (absent means true in the contract; OpenPoet always sends it).
	CustomAnswer    bool            `json:"custom_answer"`
	ContextRequest  *ContextRequest `json:"context_request,omitempty"`
	ComplementUntil *time.Time      `json:"complement_until,omitempty"`
	Answers         []CardAnswer    `json:"answers"`
	Origin          *CardOrigin     `json:"origin,omitempty"`
	Version         int64           `json:"version"`
}

// CardOrigin is where a card comes from (§4.2), filled by the client from its
// own records, never from the text of whoever asked.
type CardOrigin struct {
	Kind     string `json:"kind"`
	Agent    string `json:"agent,omitempty"`
	System   string `json:"system,omitempty"`
	Project  string `json:"project,omitempty"`
	Session  string `json:"session,omitempty"`
	Task     string `json:"task,omitempty"`
	Artifact string `json:"artifact,omitempty"`
	Label    string `json:"label,omitempty"`
	URL      string `json:"url,omitempty"`
}

type CardGone struct {
	ID     string `json:"id"`
	Reason string `json:"reason,omitempty"`
}

type QueueDeck struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Count int    `json:"count"`
	Flow  bool   `json:"flow"`
}

// Queue is contract §4.4.
type Queue struct {
	Order  []string       `json:"order"`
	OnDesk string         `json:"on_desk,omitempty"`
	Decks  []QueueDeck    `json:"decks"`
	Counts map[string]int `json:"counts"`
}

type ResultError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Result is contract §4.5.
type Result struct {
	OpID  string       `json:"op_id"`
	OK    bool         `json:"ok"`
	Card  *Card        `json:"card,omitempty"`
	URL   string       `json:"url,omitempty"`
	Error *ResultError `json:"error,omitempty"`
}

type Goodbye struct {
	Reason string `json:"reason,omitempty"`
}

// Action is contract §5.
type Action struct {
	OpID      string  `json:"op_id"`
	CardID    string  `json:"card_id,omitempty"`
	Action    string  `json:"action"`
	Version   *int64  `json:"version,omitempty"`
	OptionID  *string `json:"option_id,omitempty"`
	Text      *string `json:"text,omitempty"`
	FromAudio *bool   `json:"from_audio,omitempty"`
	Minutes   *int    `json:"minutes,omitempty"`
	Deck      string  `json:"deck,omitempty"`
	Important *bool   `json:"important,omitempty"`
}
