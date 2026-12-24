package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"openpoet/internal/access"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestOff(t *testing.T) {
	t.Setenv("OPENPOET_ACCESS_DEV", "1")
	t.Setenv("OPENPOET_ACCESS_MODE", "secret-manager")
	// newPilot is the only way to construct or consult a vault in this command.
	open := func(context.Context) (*pilot, error) {
		t.Fatal("opened database or vault")
		return nil, access.ErrDenied
	}
	listen := func(string, string) (net.Listener, error) { t.Fatal("opened listener"); return nil, access.ErrDenied }
	var out bytes.Buffer
	check(t, run(nil, nil, &out, open, listen))
	if out.Len() != 0 || run([]string{"-unknown"}, nil, &out, open, listen) != access.ErrDenied {
		t.Fatal("unexpected startup")
	}
}

// Re-exec the same entry point (also under -race), without a shell, user
// configuration or credentials. Only the parent controls the pipes.
func TestMain(m *testing.M) {
	if os.Getenv("OPENPOET_TEST_CHILD") == "access-lab" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func child(t *testing.T, args ...string) (*exec.Cmd, string) {
	t.Helper()
	tmp := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Dir = tmp
	cmd.Env = []string{"OPENPOET_TEST_CHILD=access-lab", "TMPDIR=" + tmp, "TMP=" + tmp, "TEMP=" + tmp, "HOME=" + tmp}
	return cmd, tmp
}

func empty(t *testing.T, dir string) {
	t.Helper()
	files, err := os.ReadDir(dir)
	check(t, err)
	if len(files) != 0 {
		t.Fatal("disposable state remained")
	}
}

func TestOffProcess(t *testing.T) {
	cmd, tmp := child(t)
	out, err := cmd.Output()
	check(t, err)
	if len(out) != 0 {
		t.Fatal("unexpected control traffic")
	}
	empty(t, tmp)
}

func TestPeerDevice(t *testing.T) {
	lab, err := access.NewLab(t.Context())
	check(t, err)
	defer lab.Close()
	if register(t.Context(), lab, []peer{{Fingerprint: [32]byte{1}, Role: "worker", Device: "second-device"}}, &sync.Map{}) != access.ErrDenied {
		t.Fatal("accepted device substitution")
	}
}

func TestAccessProcess(t *testing.T) {
	cmd, tmp := child(t, "-lab", "-rehearse")
	in, err := cmd.StdinPipe()
	check(t, err)
	out, err := cmd.StdoutPipe()
	check(t, err)
	check(t, cmd.Start())
	defer func() {
		in.Close()
		check(t, cmd.Wait())
		empty(t, tmp)
	}()
	enc, dec := json.NewEncoder(in), json.NewDecoder(out)
	var public ed25519.PublicKey
	check(t, dec.Decode(&public))
	files, err := filepath.Glob(filepath.Join(tmp, "access-lab-*", "lab.db"))
	check(t, err)
	if len(files) != 1 {
		t.Fatal("child did not create its private database")
	}

	// Only synthetic clients and an ephemeral test authority. The service
	// generates its own private key, which never enters the control pipe.
	now := time.Now()
	caPub, caKey, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	defer clear(caKey)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "lab"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, caPub, caKey)
	check(t, err)
	ca, err = x509.ParseCertificate(der)
	check(t, err)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	serial := int64(1)
	issue := func(pub ed25519.PublicKey, server, expired bool) []byte {
		serial++
		leaf := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		if server {
			leaf.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			leaf.IPAddresses = []net.IP{net.ParseIP("127.0.0.1")}
		}
		if expired {
			leaf.NotAfter = now.Add(-time.Minute)
		}
		b, err := x509.CreateCertificate(rand.Reader, leaf, ca, pub, caKey)
		check(t, err)
		return b
	}
	cfg := setup{CA: der, Server: issue(public, true, false)}
	clients := map[string]*http.Client{}
	ids := map[string][32]byte{}
	for _, c := range []struct{ name, role, device string }{
		{"none", "", ""}, {"unknown", "", ""}, {"expired", "worker", "sample-device"},
		{"owner", "owner", ""}, {"worker", "worker", "sample-device"}, {"other", "other", "second-device"},
		{"replacement", "second", "second-device"}, {"revoke", "worker", "sample-device"},
	} {
		tc := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
		if c.name != "none" {
			pub, key, err := ed25519.GenerateKey(rand.Reader)
			check(t, err)
			defer clear(key)
			leaf := issue(pub, false, c.name == "expired")
			tc.Certificates = []tls.Certificate{{Certificate: [][]byte{leaf}, PrivateKey: key}}
			if c.role != "" {
				ids[c.name] = sha256.Sum256(leaf)
				cfg.Peers = append(cfg.Peers, peer{ids[c.name], c.role, c.device})
			}
		}
		tr := &http.Transport{TLSClientConfig: tc}
		defer tr.CloseIdleConnections()
		clients[c.name] = &http.Client{Transport: tr, Timeout: 5 * time.Second}
	}
	check(t, enc.Encode(cfg))
	var live ready
	check(t, dec.Decode(&live))
	if !strings.HasPrefix(live.Address, "127.0.0.1:") {
		t.Fatal("non-loopback endpoint")
	}
	call := func(who, path string, body any, want int, result any) {
		t.Helper()
		data, err := json.Marshal(body)
		check(t, err)
		req, err := http.NewRequestWithContext(t.Context(), "POST", "https://"+live.Address+"/v1/"+path, bytes.NewReader(data))
		check(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Actor", "owner")
		reused := false
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotConn: func(c httptrace.GotConnInfo) { reused = c.Reused }}))
		resp, err := clients[who].Do(req)
		if err != nil && want == 0 {
			if !strings.Contains(err.Error(), "remote error: tls:") {
				t.Fatal("failure outside TLS")
			}
			return
		}
		check(t, err)
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s: got %d, want %d", who, path, resp.StatusCode, want)
		}
		if who == "revoke" && want == 401 && reused != (path == "uses") {
			t.Fatal("unexpected connection reuse during revocation")
		}
		if result != nil {
			check(t, json.NewDecoder(resp.Body).Decode(result))
		}
		_, err = io.Copy(io.Discard, resp.Body)
		check(t, err)
	}

	call("none", "access-requests", live.Request, 0, nil)
	call("expired", "access-requests", live.Request, 0, nil)
	call("unknown", "access-requests", live.Request, 401, nil)
	var d access.Decision
	call("worker", "access-requests", live.Request, 202, &d)
	path := "requests/" + d.ID + "/decision"
	call("worker", path, map[string]bool{"Approve": true}, 403, nil)
	call("owner", path, map[string]bool{"Approve": true}, 200, nil)
	use := access.Use{Scope: live.Request.Scope, GrantID: d.ID, RequestID: "first"}
	for _, field := range []string{"Agent", "Session", "Owner", "Device"} {
		body := map[string]any{}
		b, err := json.Marshal(use)
		check(t, err)
		check(t, json.Unmarshal(b, &body))
		body[field] = "owner"
		call("worker", "uses", body, 403, nil)
	}
	var r access.Receipt
	call("worker", "uses", use, 200, &r)
	if r.State != "completed" || r.Result != "1.0.3" {
		t.Fatal("missing synthetic result")
	}
	var same access.Receipt
	clients["worker"].CloseIdleConnections()
	call("worker", "uses", use, 200, &same)
	if r != same {
		t.Fatal("reconnect repeated dispatch")
	}
	call("other", "uses", use, 403, nil)

	use.RequestID = "before"
	call("revoke", "uses", use, 200, nil)
	check(t, enc.Encode(ids["revoke"]))
	var removed bool
	check(t, dec.Decode(&removed))
	if !removed {
		t.Fatal("missing certificate")
	}
	use.RequestID = "after"
	call("revoke", "uses", use, 401, nil)
	clients["revoke"].CloseIdleConnections()
	call("revoke", "access-requests", live.Request, 401, nil)

	call("owner", "revocations", access.Cut{Scope: "device", Target: "sample-device", Reason: "lost_device"}, 200, nil)
	call("worker", "uses", use, 403, nil)
	call("replacement", "uses", use, 200, nil)
	call("owner", "grants/"+d.ID+"/revoke", struct{}{}, 200, nil)
	use.RequestID = "retired"
	call("replacement", "uses", use, 403, nil)
	check(t, in.Close())
	var got report
	check(t, dec.Decode(&got))
	if got != (report{Reads: 3, Commands: 3, Revoked: 1, GrantCuts: 1, DeviceCuts: 1, Intents: 3}) {
		t.Fatalf("unexpected rehearsal counts %+v", got)
	}
}
