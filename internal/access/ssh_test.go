package access

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestPinnedSSHProbe(t *testing.T) {
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	signer, err := ssh.NewSignerFromKey(serverKey)
	check(t, err)
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	block, err := ssh.MarshalPrivateKey(key, "")
	check(t, err)
	expected, err := ssh.NewPublicKey(pub)
	check(t, err)
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(m ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if m.User() != "dev" || ssh.FingerprintSHA256(k) != ssh.FingerprintSHA256(expected) {
			return nil, ErrDenied
		}
		return nil, nil
	}}
	cfg.AddHostKey(signer)
	alternate, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(t, err)
	second, err := ssh.NewSignerFromKey(alternate)
	check(t, err)
	cfg.AddHostKey(second)
	for _, mode := range []string{"default", "verified", "wrong-pin"} {
		match := mode == "verified"
		server, err := net.Listen("tcp", "127.0.0.1:0")
		check(t, err)
		defer server.Close()
		done := make(chan error, 1)
		go func() { done <- serveProbe(server, cfg) }()
		probe := SSHProbe{Dial: func(ctx context.Context, addr string) (net.Conn, error) {
			if addr != "192.0.2.1:22" {
				return nil, ErrDenied
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", server.Addr().String())
		}}
		d := Destination{Address: "192.0.2.1", Port: 22, Login: "dev", Pin: ssh.FingerprintSHA256(signer.PublicKey())}
		if mode == "wrong-pin" {
			d.Pin = "unknown"
		}
		if mode != "default" {
			probe.HostKeyAlgorithm = map[string]string{d.Pin: ssh.KeyAlgoED25519}
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		version, err := probe.Probe(ctx, d, pem.EncodeToMemory(block))
		cancel()
		serverErr := <-done
		if match {
			check(t, serverErr)
			check(t, err)
			if version != "1.0.3" {
				t.Fatal("wrong version")
			}
		} else if err == nil || serverErr == nil {
			t.Fatal("pin mismatch accepted")
		}
	}
}
func serveProbe(l net.Listener, cfg *ssh.ServerConfig) error {
	c, err := l.Accept()
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(6 * time.Second))
	s, ch, req, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	go ssh.DiscardRequests(req)
	opening := <-ch
	if opening == nil || opening.ChannelType() != "session" {
		return ErrDenied
	}
	stream, requests, err := opening.Accept()
	if err != nil {
		return err
	}
	defer stream.Close()
	r := <-requests
	var data struct{ Command string }
	if r == nil || r.Type != "exec" || ssh.Unmarshal(r.Payload, &data) != nil || data.Command != "codex --version" {
		return ErrDenied
	}
	r.Reply(true, nil)
	io.WriteString(stream, "codex-cli 1.0.3\n")
	_, err = stream.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{0}))
	return err
}
