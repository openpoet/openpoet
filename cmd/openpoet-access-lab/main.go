// Command openpoet-access-lab runs a disposable, synthetic Access service.
// Only the parent process provisions peers. It cannot select a real vault,
// database, network interface or SSH destination.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"openpoet/internal/access"
)

type peer struct {
	Fingerprint  [32]byte
	Role, Device string
}

type setup struct {
	CA, Server []byte
	Peers      []peer
}

type ready struct {
	Address string
	Request access.Request
}

func main() {
	if run(os.Args[1:], os.Stdin, os.Stdout, newPilot, net.Listen) != nil {
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out io.Writer, open func(context.Context) (*pilot, error), listen func(string, string) (net.Listener, error)) error {
	if len(args) == 0 {
		return nil
	}
	rehearse := len(args) == 2 && args[1] == "-rehearse"
	if args[0] != "-lab" || (len(args) != 1 && !rehearse) {
		return access.ErrDenied
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lab, err := open(ctx)
	if err != nil {
		return access.ErrUnavailable
	}
	defer lab.Close()

	// Send only the ephemeral public key. The parent signs it and returns
	// certificates and a closed list of fingerprints over inherited pipes.
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return access.ErrUnavailable
	}
	defer clear(key)
	enc, dec := json.NewEncoder(out), json.NewDecoder(in)
	var cfg setup
	if enc.Encode(pub) != nil || dec.Decode(&cfg) != nil {
		return access.ErrDenied
	}
	ca, err := x509.ParseCertificate(cfg.CA)
	if err != nil || !ca.IsCA {
		return access.ErrDenied
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	server, err := x509.ParseCertificate(cfg.Server)
	if err != nil || !pub.Equal(server.PublicKey) {
		return access.ErrDenied
	}
	if _, err = server.Verify(x509.VerifyOptions{Roots: roots, DNSName: "127.0.0.1"}); err != nil {
		return access.ErrDenied
	}
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots,
		Certificates: []tls.Certificate{{Certificate: [][]byte{cfg.Server}, PrivateKey: key}},
	}
	var registry sync.Map
	if err := register(ctx, lab.Lab, cfg.Peers, &registry); err != nil {
		return err
	}
	auth := access.VerifiedClients(func(id [32]byte) (access.Caller, bool) {
		entry, ok := registry.Load(id)
		if !ok {
			return access.Caller{}, false
		}
		return entry.(access.Caller), true
	})
	srv := &http.Server{
		Handler: access.NewHandler(lab, auth), ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second,
		IdleTimeout: 30 * time.Second, ErrorLog: log.New(io.Discard, "", 0),
	}
	ln, err := listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return access.ErrUnavailable
	}
	defer ln.Close()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(tls.NewListener(ln, tlsCfg)) }()
	defer func() {
		stop, finish := context.WithTimeout(context.Background(), 10*time.Second)
		defer finish()
		if srv.Shutdown(stop) != nil {
			srv.Close()
		}
		<-done
	}()
	if enc.Encode(ready{ln.Addr().String(), lab.RequestData}) != nil {
		return access.ErrUnavailable
	}
	// The control channel can only revoke, never add identities. Look up
	// every request, including on existing keep-alive connections.
	for {
		var id [32]byte
		err := dec.Decode(&id)
		if err == io.EOF {
			if !rehearse {
				return nil
			}
			offline, stop := context.WithTimeout(ctx, 15*time.Second)
			defer stop()
			if srv.Shutdown(offline) != nil {
				return access.ErrUnavailable
			}
			result, e := lab.rehearse(offline)
			if e != nil || enc.Encode(result) != nil {
				return access.ErrUnavailable
			}
			return nil
		}
		if err != nil {
			return access.ErrDenied
		}
		_, removed := registry.LoadAndDelete(id)
		if enc.Encode(removed) != nil {
			return access.ErrUnavailable
		}
	}
}

// Both agents have permission to request the same operation. Only an
// approved consumer may use a grant, on a separately bound session/device.
func register(ctx context.Context, lab *access.Lab, peers []peer, registry *sync.Map) error {
	worker := lab.Session
	next := access.Identity{Agent: worker.Agent, Client: worker.Client, Session: "second"}
	other := access.Identity{Agent: "other", Client: worker.Client, Session: "third"}
	s := lab.RequestData.Scope
	if err := lab.Enroll(ctx, access.Enrollment{
		Principals: []access.Principal{
			{ID: "second-device", Kind: "device", Issuer: "example.com", Subject: "second-device"},
			{ID: next.Session, Kind: "session", Issuer: "example.com", Subject: next.Session},
			{ID: other.Session, Kind: "session", Issuer: "example.com", Subject: other.Session},
			{ID: other.Agent, Kind: "agent", Issuer: "example.com", Subject: other.Agent},
		},
		Bindings:    []access.Binding{{Identity: next, Project: s.Project}, {Identity: other, Project: s.Project}},
		Permissions: []access.Permission{{Principal: other.Agent, Service: s.Service, Operation: s.Operation}},
	}); err != nil {
		return err
	}
	for _, id := range []access.Identity{next, other} {
		if err := lab.BindDevice(ctx, "owner", id.Session, "second-device"); err != nil {
			return err
		}
	}
	roles := map[string]struct {
		caller access.Caller
		device string
	}{
		"owner":  {access.Caller{Owner: "owner"}, ""},
		"worker": {access.Caller{Identity: worker}, "sample-device"},
		"second": {access.Caller{Identity: next}, "second-device"},
		"other":  {access.Caller{Identity: other}, "second-device"},
	}
	for _, p := range peers {
		role, ok := roles[p.Role]
		if !ok || role.device != p.Device || p.Fingerprint == ([32]byte{}) {
			return access.ErrDenied
		}
		if _, exists := registry.LoadOrStore(p.Fingerprint, role.caller); exists {
			return access.ErrDenied
		}
	}
	return nil
}
