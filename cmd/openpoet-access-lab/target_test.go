package main

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"openpoet/internal/access"
)

func TestLabSSH(t *testing.T) {
	host, err := newTarget()
	check(t, err)
	defer host.close()
	probe := host.executor()
	d := access.Destination{Address: "192.0.2.1", Port: 22, Login: "dev", Pin: host.pin}
	ctx := t.Context()
	for _, field := range []string{"address", "login", "pin", "port"} {
		bad := d
		switch field {
		case "address":
			bad.Address = "192.0.2.2"
		case "login":
			bad.Login = "other"
		case "pin":
			bad.Pin = "unknown"
		case "port":
			bad.Port++
		}
		if _, e := probe.Probe(ctx, bad, host.manager.material); e == nil {
			t.Fatal("accepted changed destination", field)
		}
	}
	raw, err := host.dial(ctx, "192.0.2.1:22")
	check(t, err)
	defer raw.Close()
	signer, err := ssh.ParsePrivateKey(host.manager.material)
	check(t, err)
	conn, chs, req, err := ssh.NewClientConn(raw, "fixture", &ssh.ClientConfig{User: "dev", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.FixedHostKey(host.serverPublicKey(t))})
	check(t, err)
	client := ssh.NewClient(conn, chs, req)
	defer client.Close()
	session, err := client.NewSession()
	check(t, err)
	defer session.Close()
	if session.Run("other") == nil || host.commands.Load() != 0 {
		t.Fatal("server accepted a different command")
	}
	for _, response := range []string{"invalid", "codex-cli 1.2.3\nextra", strings.Repeat("x", 65)} {
		host.reply = func(ch ssh.Channel) { io.WriteString(ch, response) }
		if v, e := probe.Probe(ctx, d, host.manager.material); e == nil || v != "" {
			t.Fatal("unchecked remote output")
		}
		host.peers.Wait()
	}
	start := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	host.reply = func(ch ssh.Channel) { close(start); <-release }
	op, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, e := probe.Probe(op, d, host.manager.material); done <- e }()
	select {
	case <-start:
	case <-time.After(5 * time.Second):
		t.Fatal("probe never started")
	}
	cancel()
	select {
	case e := <-done:
		if e == nil {
			t.Fatal("cancelled probe succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SSH connection survived cancellation")
	}
}
func (h *target) serverPublicKey(t *testing.T) ssh.PublicKey {
	key, err := ssh.NewPublicKey(h.host.Public())
	check(t, err)
	return key
}
