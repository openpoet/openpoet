package access

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"testing"
	"time"
)

func TestVerifiedClientsRechecksExpiry(t *testing.T) {
	now := time.Now()
	cert := &x509.Certificate{NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}
	r := &http.Request{TLS: &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{cert}}}}
	auth := VerifiedClients(func([32]byte) (Caller, bool) { return Caller{Owner: "owner"}, true })
	if _, ok := auth(r); !ok {
		t.Fatal("valid connection refused")
	}
	cert.NotAfter = now.Add(-time.Minute)
	if _, ok := auth(r); ok {
		t.Fatal("cached TLS verification accepted an expired peer")
	}
}
