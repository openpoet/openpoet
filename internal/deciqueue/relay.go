package deciqueue

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RelayError is an error answered by the relay (contract §6).
type RelayError struct {
	Status  int
	Code    string
	Message string
}

func (e *RelayError) Error() string {
	return fmt.Sprintf("relay %d %s: %s", e.Status, e.Code, e.Message)
}

// Gone reports that the mailbox no longer exists (deleted by the app) or the
// token was revoked: the connection is over.
func (e *RelayError) Gone() bool {
	return e.Status == http.StatusNotFound || e.Status == http.StatusUnauthorized
}

// Stored is one message read from the relay.
type Stored struct {
	Seq  int64  `json:"seq"`
	Data string `json:"data"`
}

// Mailbox is the client's side of a mailbox: it writes to-app and reads to-client.
type Mailbox struct {
	Relay string
	ID    string
	Key   []byte
	Token string
	HTTP  *http.Client
}

// Claim exchanges the link's pairing code for the client token (contract §6.2).
func Claim(ctx context.Context, client *http.Client, link Link) (*Mailbox, error) {
	var out struct {
		ClientToken string `json:"client_token"`
	}
	m := &Mailbox{Relay: link.Relay, ID: link.Mailbox, Key: link.Key, HTTP: client}
	if err := m.call(ctx, http.MethodPost, "/claim", map[string]string{"pairing": link.Pairing}, &out, false); err != nil {
		return nil, err
	}
	if out.ClientToken == "" {
		return nil, &RelayError{Status: 502, Code: "bad_relay", Message: "the relay answered no token"}
	}
	m.Token = out.ClientToken
	return m, nil
}

// Send seals and posts an envelope to the app.
func (m *Mailbox) Send(ctx context.Context, messageType string, body any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	id := make([]byte, 12)
	_, _ = rand.Read(id)
	envelope, err := json.Marshal(Envelope{V: 1, ID: hex.EncodeToString(id), Type: messageType, At: time.Now().UTC(), Body: raw})
	if err != nil {
		return err
	}
	sealed, err := Seal(m.Key, m.ID, ToApp, envelope)
	if err != nil {
		return err
	}
	return m.call(ctx, http.MethodPost, "/"+ToApp, map[string]string{"data": sealed}, nil, true)
}

// Receive reads the messages for the client after seq, waiting up to wait for
// one. Messages that do not decrypt are dropped. It returns the last seq seen.
func (m *Mailbox) Receive(ctx context.Context, after int64, wait time.Duration) ([]Envelope, int64, error) {
	var page struct {
		Messages []Stored `json:"messages"`
	}
	path := "/" + ToClient + "?after=" + strconv.FormatInt(after, 10) + "&wait=" + strconv.Itoa(int(wait/time.Second))
	if err := m.call(ctx, http.MethodGet, path, nil, &page, true); err != nil {
		return nil, after, err
	}
	last := after
	envelopes := make([]Envelope, 0, len(page.Messages))
	for _, s := range page.Messages {
		if s.Seq > last {
			last = s.Seq
		}
		plain, err := Open(m.Key, m.ID, ToClient, s.Data)
		if err != nil {
			continue
		}
		var e Envelope
		if json.Unmarshal(plain, &e) == nil {
			envelopes = append(envelopes, e)
		}
	}
	return envelopes, last, nil
}

// Ack lets the relay delete the client's messages up to seq.
func (m *Mailbox) Ack(ctx context.Context, through int64) error {
	return m.call(ctx, http.MethodDelete, "/"+ToClient+"?through="+strconv.FormatInt(through, 10), nil, nil, true)
}

// Delete ends the mailbox for both sides.
func (m *Mailbox) Delete(ctx context.Context) error {
	return m.call(ctx, http.MethodDelete, "", nil, nil, true)
}

func (m *Mailbox) call(ctx context.Context, method, path string, body any, out any, auth bool) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(m.Relay, "/")+"/v1/mailboxes/"+m.ID+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+m.Token)
	}
	client := m.HTTP
	if client == nil {
		client = &http.Client{Timeout: 40 * time.Second}
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode >= 300 {
		var e struct {
			Error struct{ Code, Message string } `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error.Code == "" {
			e.Error.Code = "http_" + strconv.Itoa(res.StatusCode)
		}
		return &RelayError{Status: res.StatusCode, Code: e.Error.Code, Message: e.Error.Message}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}
