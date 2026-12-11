package deciqueuetest

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"openpoet/internal/deciqueue"
)

// App plays the DeciQueue app against a relay: it creates the mailbox and
// the link, reads what the client sends and sends actions.
type App struct {
	t     testing.TB
	relay string
	link  deciqueue.Link
	token string
	after int64
	seen  map[string]bool
	inbox []deciqueue.Envelope
}

// NewApp creates a mailbox and returns the app holding its link.
func NewApp(t testing.TB, relay *Relay) *App {
	t.Helper()
	key, pairing := deciqueue.NewLinkSecrets()
	link := deciqueue.Link{Relay: relay.URL, Key: key, Pairing: pairing}
	var created struct {
		Mailbox  string `json:"mailbox"`
		AppToken string `json:"app_token"`
	}
	raw, _ := json.Marshal(map[string]string{"pairing_hash": link.PairingHash()})
	res, err := http.Post(relay.URL+"/v1/mailboxes", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if err := json.NewDecoder(res.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	link.Mailbox = created.Mailbox
	return &App{t: t, relay: relay.URL, link: link, token: created.AppToken, seen: map[string]bool{}}
}

// Link is what the person pastes into the client.
func (a *App) Link() string { return a.link.String() }

// Receive waits up to wait for new messages from the client, decrypted.
func (a *App) Receive(wait time.Duration) []deciqueue.Envelope {
	a.t.Helper()
	url := fmt.Sprintf("%s/v1/mailboxes/%s/%s?after=%d&wait=%d", a.relay, a.link.Mailbox, deciqueue.ToApp, a.after, int(wait/time.Second))
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("Authorization", "Bearer "+a.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	var page struct {
		Messages []stored `json:"messages"`
	}
	if res.StatusCode != 200 {
		a.t.Fatalf("app read: %d", res.StatusCode)
	}
	_ = json.NewDecoder(res.Body).Decode(&page)
	out := []deciqueue.Envelope{}
	for _, m := range page.Messages {
		if m.Seq > a.after {
			a.after = m.Seq
		}
		plain, err := deciqueue.Open(a.link.Key, a.link.Mailbox, deciqueue.ToApp, m.Data)
		if err != nil {
			a.t.Fatalf("message %d does not decrypt: %v", m.Seq, err)
		}
		var e deciqueue.Envelope
		if err := json.Unmarshal(plain, &e); err != nil {
			a.t.Fatal(err)
		}
		if a.seen[e.ID] {
			continue
		}
		a.seen[e.ID] = true
		out = append(out, e)
	}
	return out
}

// WaitFor returns the first message of the given type that passes match,
// reading more until one arrives or failing the test. Messages it does not
// return stay for the next call.
func (a *App) WaitFor(messageType string, match func(json.RawMessage) bool) json.RawMessage {
	a.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for i, e := range a.inbox {
			if e.Type == messageType && (match == nil || match(e.Body)) {
				a.inbox = append(a.inbox[:i], a.inbox[i+1:]...)
				return e.Body
			}
		}
		if time.Now().After(deadline) {
			a.t.Fatalf("no %s message arrived", messageType)
			return nil
		}
		a.inbox = append(a.inbox, a.Receive(2*time.Second)...)
	}
}

// Act sends an action and returns its op_id.
func (a *App) Act(action deciqueue.Action) string {
	a.t.Helper()
	if action.OpID == "" {
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		action.OpID = hex.EncodeToString(b)
	}
	a.send(deciqueue.TypeAction, action)
	return action.OpID
}

func (a *App) send(messageType string, body any) {
	raw, _ := json.Marshal(body)
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	envelope, _ := json.Marshal(deciqueue.Envelope{V: 1, ID: hex.EncodeToString(b), Type: messageType, At: time.Now().UTC(), Body: raw})
	sealed, err := deciqueue.Seal(a.link.Key, a.link.Mailbox, deciqueue.ToClient, envelope)
	if err != nil {
		a.t.Fatal(err)
	}
	data, _ := json.Marshal(map[string]string{"data": sealed})
	req, _ := http.NewRequest(http.MethodPost, a.relay+"/v1/mailboxes/"+a.link.Mailbox+"/"+deciqueue.ToClient, bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+a.token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 201 {
		a.t.Fatalf("app send: %d", res.StatusCode)
	}
}

// Result waits for the result of op.
func (a *App) Result(op string) deciqueue.Result {
	a.t.Helper()
	var result deciqueue.Result
	raw := a.WaitFor(deciqueue.TypeResult, func(b json.RawMessage) bool {
		_ = json.Unmarshal(b, &result)
		return result.OpID == op
	})
	_ = json.Unmarshal(raw, &result)
	return result
}

// Int64 is a helper for optional fields.
func Int64(v int64) *int64 { return &v }

// Str is a helper for optional fields.
func Str(v string) *string { return &v }
