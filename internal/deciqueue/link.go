// Package deciqueue is OpenPoet's side of the DeciQueue contract, version 1
// (github.com/miqueiasdernier/deciqueue, spec/deciqueue-v1.md): the app owns
// the contract and OpenPoet is one of its clients. The person creates a
// connection link in the app and pastes it here; from then on cards and
// answers travel as encrypted messages through a mailbox on the app's relay.
// Neither side calls the other, and the relay never sees a key.
package deciqueue

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var (
	b64             = base64.RawURLEncoding
	mailboxPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	pairingPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{16,64}$`)
	ErrInvalidLink  = errors.New("not a DeciQueue connection link")
	ErrInsecureLink = errors.New("the relay must use https")
)

// Link is a parsed connection link: https://<relay>/c/<mailbox>#k=<key>&p=<pairing>.
type Link struct {
	Relay   string
	Mailbox string
	Key     []byte
	Pairing string
}

// String rebuilds the link.
func (l Link) String() string {
	return l.Relay + "/c/" + l.Mailbox + "#k=" + b64.EncodeToString(l.Key) + "&p=" + l.Pairing
}

// PairingHash is what the app registers with the relay for the pairing code.
func (l Link) PairingHash() string {
	sum := sha256.Sum256([]byte(l.Pairing))
	return b64.EncodeToString(sum[:])
}

// ParseLink parses a connection link. Plain HTTP is accepted only on loopback.
func ParseLink(text string) (Link, error) {
	u, err := url.Parse(strings.TrimSpace(text))
	if err != nil || u.Host == "" {
		return Link{}, ErrInvalidLink
	}
	switch u.Scheme {
	case "https":
	case "http":
		if h := u.Hostname(); h != "127.0.0.1" && h != "localhost" && h != "::1" {
			return Link{}, ErrInsecureLink
		}
	default:
		return Link{}, ErrInvalidLink
	}
	i := strings.LastIndex(u.EscapedPath(), "/c/")
	if i < 0 {
		return Link{}, ErrInvalidLink
	}
	mailbox := u.EscapedPath()[i+3:]
	if !mailboxPattern.MatchString(mailbox) {
		return Link{}, ErrInvalidLink
	}
	fragment, err := url.ParseQuery(u.EscapedFragment())
	if err != nil {
		return Link{}, ErrInvalidLink
	}
	key, err := b64.DecodeString(fragment.Get("k"))
	if err != nil || len(key) != 32 {
		return Link{}, ErrInvalidLink
	}
	pairing := fragment.Get("p")
	if !pairingPattern.MatchString(pairing) {
		return Link{}, ErrInvalidLink
	}
	relay := u.Scheme + "://" + u.Host + u.EscapedPath()[:i]
	return Link{Relay: relay, Mailbox: mailbox, Key: key, Pairing: pairing}, nil
}

// NewLinkSecrets returns a fresh key and pairing code (used by tests, which
// play the app).
func NewLinkSecrets() ([]byte, string) {
	key := make([]byte, 32)
	pairing := make([]byte, 16)
	if _, err := rand.Read(key); err != nil {
		panic(fmt.Sprintf("deciqueue: crypto/rand: %v", err))
	}
	if _, err := rand.Read(pairing); err != nil {
		panic(fmt.Sprintf("deciqueue: crypto/rand: %v", err))
	}
	return key, b64.EncodeToString(pairing)
}
