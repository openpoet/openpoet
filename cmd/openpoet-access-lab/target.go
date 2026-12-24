package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"hash/crc32"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
	"openpoet/internal/access"
)

// The simulated manager is an in-memory HTTP transport. It never resolves
// names or forwards requests. Each target owns a new, unshared key pair.
type simulatedManager struct {
	material []byte
	reads    atomic.Int32
}

func (m *simulatedManager) RoundTrip(r *http.Request) (*http.Response, error) {
	const name = "projects/123456/secrets/openpoet-pilot-codex-version/versions/7"
	if r.Method != "GET" || r.URL.String() != "https://secretmanager.googleapis.com/v1/"+name+":access" || r.Context().Err() != nil {
		return nil, access.ErrDenied
	}
	m.reads.Add(1)
	body, err := json.Marshal(map[string]any{"name": name, "payload": map[string]any{
		"data": m.material, "dataCrc32c": strconv.FormatUint(uint64(crc32.Checksum(m.material, crc32.MakeTable(crc32.Castagnoli))), 10),
	}})
	if err != nil {
		return nil, access.ErrUnavailable
	}
	return &http.Response{StatusCode: 200, Body: &labBody{bytes.NewReader(body), body}}, nil
}

type labBody struct {
	*bytes.Reader
	raw []byte
}

func (b *labBody) Close() error { clear(b.raw); return nil }

type target struct {
	manager  simulatedManager
	host     ed25519.PrivateKey
	server   ssh.ServerConfig
	pin      string
	commands atomic.Int32
	peers    sync.WaitGroup
	reply    func(ssh.Channel)
}

func newTarget() (*target, error) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, access.ErrUnavailable
	}
	defer clear(key)
	client, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, access.ErrUnavailable
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		return nil, access.ErrUnavailable
	}
	defer clear(block.Bytes)
	_, host, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, access.ErrUnavailable
	}
	signer, err := ssh.NewSignerFromKey(host)
	if err != nil {
		clear(host)
		return nil, access.ErrUnavailable
	}
	t := &target{host: host, pin: ssh.FingerprintSHA256(signer.PublicKey())}
	t.manager.material = pem.EncodeToMemory(block)
	t.server.PublicKeyCallback = func(m ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if m.User() != "dev" || !bytes.Equal(k.Marshal(), client.Marshal()) {
			return nil, access.ErrDenied
		}
		return nil, nil
	}
	t.server.AddHostKey(signer)
	t.reply = func(ch ssh.Channel) { io.WriteString(ch, "codex-cli 1.0.3\n") }
	return t, nil
}

func (t *target) close() {
	t.peers.Wait()
	clear(t.manager.material)
	clear(t.host)
}

func (t *target) executor() access.SSHProbe {
	return access.SSHProbe{HostKeyAlgorithm: map[string]string{t.pin: ssh.KeyAlgoED25519}, Dial: t.dial}
}

// The inventory uses a documentation address. Only the freshly allocated
// loopback listener is dialed, even if the inventory is modified.
func (t *target) dial(ctx context.Context, address string) (net.Conn, error) {
	if address != "192.0.2.1:22" {
		return nil, access.ErrDenied
	}
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	defer l.Close()
	c, err := (&net.Dialer{}).DialContext(ctx, "tcp4", l.Addr().String())
	if err != nil {
		return nil, err
	}
	l.SetDeadline(time.Now().Add(5 * time.Second))
	peer, err := l.Accept()
	if err != nil {
		c.Close()
		return nil, err
	}
	if peer.RemoteAddr().String() != c.LocalAddr().String() {
		peer.Close()
		c.Close()
		return nil, access.ErrDenied
	}
	t.peers.Go(func() { t.serve(peer) })
	return c, nil
}

func (t *target) serve(conn net.Conn) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	s, channels, requests, err := ssh.NewServerConn(conn, &t.server)
	if err != nil {
		return
	}
	defer s.Close()
	go ssh.DiscardRequests(requests)
	open := <-channels
	if open == nil || open.ChannelType() != "session" {
		return
	}
	ch, in, err := open.Accept()
	if err != nil {
		return
	}
	defer ch.Close()
	r := <-in
	var command struct{ Command string }
	if r == nil || r.Type != "exec" || ssh.Unmarshal(r.Payload, &command) != nil || command.Command != "codex --version" {
		if r != nil {
			r.Reply(false, nil)
		}
		return
	}
	if r.Reply(true, nil) != nil {
		return
	}
	t.commands.Add(1)
	t.reply(ch)
	ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
}
