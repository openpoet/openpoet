package access

import (
	"crypto/sha256"
	"net/http"
	"time"
)

// VerifiedClients accepts only the leaf of a chain verified by the TLS
// listener. The installer supplies the identity registry. HTTP headers,
// unverified peer certificates and agent-provided labels carry no authority.
func VerifiedClients(lookup func([32]byte) (Caller, bool)) Authenticate {
	return func(r *http.Request) (Caller, bool) {
		if lookup == nil || r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
			return Caller{}, false
		}
		// TLS may have authenticated this connection long before this request.
		now := time.Now()
		for _, cert := range r.TLS.VerifiedChains[0] {
			if now.Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
				return Caller{}, false
			}
		}
		return lookup(sha256.Sum256(r.TLS.VerifiedChains[0][0].Raw))
	}
}
