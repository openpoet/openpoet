// Package deciqueuetest is an in-memory relay and a scripted app for tests of
// a DeciQueue client. They follow the contract (spec/deciqueue-v1.md §6);
// the DeciQueue repository's conformance suite checks the real ones.
package deciqueuetest

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"openpoet/internal/deciqueue"
)

type stored struct {
	Seq  int64  `json:"seq"`
	Data string `json:"data"`
}

type mailbox struct {
	pairingHash string
	appToken    string
	clientToken string
	next        map[string]int64
	messages    map[string][]stored
}

// Relay is an in-memory relay served by httptest.
type Relay struct {
	*httptest.Server
	mu        sync.Mutex
	cond      *sync.Cond
	mailboxes map[string]*mailbox
}

// NewRelay starts a relay that stops with the test.
func NewRelay(t testing.TB) *Relay {
	r := &Relay{mailboxes: map[string]*mailbox{}}
	r.cond = sync.NewCond(&r.mu)
	r.Server = httptest.NewServer(http.HandlerFunc(r.serve))
	t.Cleanup(r.Close)
	return r
}

func token() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": code}})
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (r *Relay) serve(w http.ResponseWriter, req *http.Request) {
	parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
	if len(parts) < 2 || parts[0] != "v1" || parts[1] != "mailboxes" {
		fail(w, 404, "not_found")
		return
	}
	var body map[string]string
	_ = json.NewDecoder(req.Body).Decode(&body)
	auth := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(parts) == 2 && req.Method == http.MethodPost {
		id := token()[:16]
		box := &mailbox{pairingHash: body["pairing_hash"], appToken: token(), next: map[string]int64{}, messages: map[string][]stored{}}
		r.mailboxes[id] = box
		reply(w, 201, map[string]string{"mailbox": id, "app_token": box.appToken})
		return
	}
	box := r.mailboxes[parts[2]]
	if box == nil {
		fail(w, 404, "not_found")
		return
	}
	if len(parts) == 3 && req.Method == http.MethodDelete {
		if auth != box.appToken && auth != box.clientToken {
			fail(w, 401, "unauthenticated")
			return
		}
		delete(r.mailboxes, parts[2])
		r.cond.Broadcast()
		w.WriteHeader(204)
		return
	}
	if len(parts) != 4 {
		fail(w, 404, "not_found")
		return
	}
	direction := parts[3]
	if direction == "claim" {
		sum := sha256.Sum256([]byte(body["pairing"]))
		switch {
		case box.clientToken != "":
			fail(w, 410, "pairing_used")
		case base64.RawURLEncoding.EncodeToString(sum[:]) != box.pairingHash:
			fail(w, 403, "wrong_pairing")
		default:
			box.clientToken = token()
			reply(w, 201, map[string]string{"client_token": box.clientToken})
		}
		return
	}
	if direction != deciqueue.ToApp && direction != deciqueue.ToClient {
		fail(w, 404, "not_found")
		return
	}
	writing := req.Method == http.MethodPost
	appSide := (direction == deciqueue.ToClient) == writing
	want := box.clientToken
	if appSide {
		want = box.appToken
	}
	if auth == "" || auth != want {
		fail(w, 401, "unauthenticated")
		return
	}
	switch req.Method {
	case http.MethodPost:
		box.next[direction]++
		box.messages[direction] = append(box.messages[direction], stored{Seq: box.next[direction], Data: body["data"]})
		r.cond.Broadcast()
		reply(w, 201, map[string]int64{"seq": box.next[direction]})
	case http.MethodGet:
		after, _ := strconv.ParseInt(req.URL.Query().Get("after"), 10, 64)
		wait, _ := strconv.Atoi(req.URL.Query().Get("wait"))
		deadline := time.Now().Add(time.Duration(wait) * time.Second)
		for {
			out := []stored{}
			for _, m := range box.messages[direction] {
				if m.Seq > after {
					out = append(out, m)
				}
			}
			if len(out) > 0 || time.Now().After(deadline) || r.mailboxes[parts[2]] == nil {
				reply(w, 200, map[string]any{"messages": out, "last": box.next[direction]})
				return
			}
			timer := time.AfterFunc(time.Until(deadline), func() { r.mu.Lock(); r.cond.Broadcast(); r.mu.Unlock() })
			r.cond.Wait()
			timer.Stop()
		}
	case http.MethodDelete:
		through, _ := strconv.ParseInt(req.URL.Query().Get("through"), 10, 64)
		kept := box.messages[direction][:0]
		for _, m := range box.messages[direction] {
			if m.Seq > through {
				kept = append(kept, m)
			}
		}
		box.messages[direction] = kept
		w.WriteHeader(204)
	default:
		fail(w, 405, "method_not_allowed")
	}
}
