package access

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHTTPContract(t *testing.T) {
	f := setup(t)
	f.executor = exampleProbe{}
	check(t, f.mem.Put("v1", []byte{1}))
	for name, provider := range map[string]Provider{"broker": f.Broker, "independent": &sampleProvider{scope: f.g.Scope}} {
		t.Run(name, func(t *testing.T) { verifyContract(t, provider, f.g.Scope) })
	}
}

// Separate clients present expiring, independently generated certificates.
// Only the listener verifies identities. The HTTP body never sets a role.
func verifyContract(t *testing.T, provider Provider, scope Scope) {
	pub, priv, e := ed25519.GenerateKey(rand.Reader)
	check(t, e)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	raw, e := x509.CreateCertificate(rand.Reader, ca, ca, pub, priv)
	check(t, e)
	ca, e = x509.ParseCertificate(raw)
	check(t, e)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	registry := map[[32]byte]Caller{}
	certs := map[string]tls.Certificate{}
	roles := map[string]Caller{"reporter": {Reporter: "outsider"}, "agent": {Identity: Identity{"worker", "bridge", "first"}}, "owner": {Owner: "owner"}, "unknown": {}}
	for name, role := range roles {
		pub, key, e := ed25519.GenerateKey(rand.Reader)
		check(t, e)
		cert := &x509.Certificate{SerialNumber: big.NewInt(int64(len(certs) + 2)), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
		der, e := x509.CreateCertificate(rand.Reader, cert, ca, pub, priv)
		check(t, e)
		if name != "unknown" {
			registry[sha256.Sum256(der)] = role
		}
		certs[name] = tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
	}
	server := httptest.NewUnstartedServer(NewHandler(provider, VerifiedClients(func(id [32]byte) (Caller, bool) { c, ok := registry[id]; return c, ok })))
	server.TLS = &tls.Config{ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: roots, MinVersion: tls.VersionTLS13}
	server.StartTLS()
	defer server.Close()
	clients := map[string]*http.Client{"": server.Client()}
	for name, cert := range certs {
		tr := server.Client().Transport.(*http.Transport).Clone()
		tr.TLSClientConfig.Certificates = []tls.Certificate{cert}
		clients[name] = &http.Client{Transport: tr, Timeout: 5 * time.Second}
		defer tr.CloseIdleConnections()
	}
	caller := ""
	call := func(method, path, body string, status int) string {
		t.Helper()
		r, e := http.NewRequest(method, server.URL+"/v1/"+path, strings.NewReader(body))
		check(t, e)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Actor", "owner")
		resp, e := clients[caller].Do(r)
		check(t, e)
		defer resp.Body.Close()
		data, e := io.ReadAll(resp.Body)
		check(t, e)
		if resp.StatusCode != status || strings.Contains(string(data), "private-marker") {
			t.Fatalf("unexpected %s response %d", path, resp.StatusCode)
		}
		return string(data)
	}
	call("GET", "grants", "", 401)
	caller = "unknown"
	call("GET", "grants", "", 401)
	caller = "reporter"
	call("POST", "incidents", `{"Category":"login_required"}`, 200)
	call("GET", "grants", "", 403)
	call("GET", "targets", "", 403)
	caller = "agent"
	call("GET", "challenges", "", 403)
	call("GET", "inventory", "", 403)
	call("POST", "access-requests", `{"Agent":"private-marker"}`, 403)
	req, e := json.Marshal(Request{scope, "credential", "mediated"})
	check(t, e)
	var d Decision
	check(t, json.Unmarshal([]byte(call("POST", "access-requests", string(req), 202)), &d))
	path := "requests/" + d.ID + "/decision"
	call("POST", path, `{"Approve":true}`, 403)
	caller = "owner"
	call("POST", path, `{"Approve":true}`, 200)
	call("GET", "events", "", 200)
	call("GET", "challenges", "", 200)
	inv := call("GET", "inventory", "", 200)
	if !strings.Contains(inv, "tool") || strings.Contains(inv, "test-pin") {
		t.Fatal("unsafe inventory")
	}
	caller = "agent"
	call("GET", "targets", "", 200)
	data, e := json.Marshal(Use{scope, d.ID, "same"})
	check(t, e)
	first := call("POST", "uses", string(data), 200)
	var r Receipt
	check(t, json.Unmarshal([]byte(first), &r))
	if r.State != "completed" || first != call("POST", "uses", string(data), 200) || first != call("GET", "uses/"+r.ID, "", 200) {
		t.Fatal("non-idempotent receipt")
	}
	caller = "owner"
	call("POST", "grants/"+d.ID+"/revoke", "{}", 200)
	caller = "agent"
	call("POST", "uses", string(data), 403)
}
