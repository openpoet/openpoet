package automation

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"strings"

	"openpoet/internal/database"
)

type ClientAuthenticator interface {
	GetAutomationClientByTokenPrefix(ctx context.Context, prefix string) (*database.AutomationClient, error)
}

type peerAddressContextKey struct{}

type peerMetadata struct {
	address       string
	tunnelRequest bool
}

// CapturePeerAddress must run before middleware.RealIP. It preserves the TCP
// peer used by the loopback policy instead of trusting forwarded headers.
func CapturePeerAddress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer := peerMetadata{
			address:       r.RemoteAddr,
			tunnelRequest: r.Header.Get("X-Tunnel-Request") == "true",
		}
		ctx := context.WithValue(r.Context(), peerAddressContextKey{}, peer)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

type Authenticator struct {
	store ClientAuthenticator
}

func NewAuthenticator(store ClientAuthenticator) *Authenticator {
	return &Authenticator{store: store}
}

func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" {
			writeError(w, http.StatusForbidden, "browser_origin_forbidden", "browser-originated automation requests are not allowed", false)
			return
		}
		if !requestCameFromLoopback(r) {
			writeError(w, http.StatusForbidden, "loopback_required", "automation API is restricted to the local machine", false)
			return
		}
		if a == nil || a.store == nil {
			writeError(w, http.StatusServiceUnavailable, "automation_auth_unavailable", "automation authentication is unavailable", true)
			return
		}

		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="openpoet-automation"`)
			writeError(w, http.StatusUnauthorized, "authentication_required", "a valid automation bearer token is required", false)
			return
		}
		actor, failure := a.authenticate(r.Context(), token)
		if failure != nil {
			writeError(w, failure.status, failure.code, failure.message, failure.retryable)
			return
		}
		ctx := context.WithValue(WithActor(r.Context(), actor), scopeRecheckContextKey{},
			scopeRecheck(func(ctx context.Context, scopes ...Scope) *commandFailure {
				current, failure := a.authenticate(ctx, token)
				if failure != nil {
					return failure
				}
				if !current.Scopes.HasAll(scopes...) {
					return errInsufficientScope
				}
				return nil
			}))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// authenticate returns the client a token belongs to, with the scopes it has
// now: they are read again on every call.
func (a *Authenticator) authenticate(ctx context.Context, token string) (Actor, *commandFailure) {
	invalid := &commandFailure{status: http.StatusUnauthorized, code: "invalid_token", message: "the automation bearer token is invalid"}
	prefix, ok := parseTokenPrefix(token)
	if !ok {
		return Actor{}, invalid
	}
	client, err := a.store.GetAutomationClientByTokenPrefix(ctx, prefix)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Actor{}, invalid
		}
		return Actor{}, &commandFailure{status: http.StatusServiceUnavailable, code: "automation_auth_unavailable", message: "automation authentication is unavailable", retryable: true}
	}
	hash := sha256.Sum256([]byte(token))
	if !client.Enabled || len(client.TokenHash) != sha256.Size ||
		subtle.ConstantTimeCompare(hash[:], client.TokenHash) != 1 {
		return Actor{}, invalid
	}
	scopes, err := ParseScopeSet(client.Scopes)
	if err != nil {
		return Actor{}, &commandFailure{status: http.StatusServiceUnavailable, code: "automation_auth_invalid", message: "automation client configuration is invalid"}
	}
	actor := Actor{
		Type:     "automation_client",
		ID:       client.ID,
		Name:     client.Name,
		Scopes:   scopes,
		ClientID: client.ID,
	}
	if client.ProjectFilter.Valid {
		actor.ProjectFilter = strings.TrimSpace(client.ProjectFilter.String)
	}
	return actor, nil
}

var errInsufficientScope = &commandFailure{status: http.StatusForbidden, code: "insufficient_scope", message: "the automation client lacks a required scope"}

type scopeRecheckContextKey struct{}

type scopeRecheck func(ctx context.Context, scopes ...Scope) *commandFailure

// recheckScopes tells a request that stays open whether its client still has
// the scopes: they can be removed while it waits. It returns nil when the
// client has them, or when the request has no client to check.
func recheckScopes(ctx context.Context, scopes ...Scope) *commandFailure {
	if check, ok := ctx.Value(scopeRecheckContextKey{}).(scopeRecheck); ok {
		return check(ctx, scopes...)
	}
	return nil
}

func RequireScopes(scopes ...Scope) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			actor, ok := ActorFromContext(r.Context())
			if !ok {
				writeError(w, http.StatusUnauthorized, "authentication_required", "automation actor is missing", false)
				return
			}
			if !actor.Scopes.HasAll(scopes...) {
				writeError(w, errInsufficientScope.status, errInsufficientScope.code, errInsufficientScope.message, false)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func BodyLimit(maxBytes int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if maxBytes > 0 && r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
			}
			next.ServeHTTP(w, r)
		})
	}
}

func bearerToken(header string) (string, bool) {
	if !strings.HasPrefix(header, "Bearer ") {
		return "", false
	}
	token := strings.TrimPrefix(header, "Bearer ")
	if token == "" || strings.TrimSpace(token) != token || strings.Contains(token, " ") {
		return "", false
	}
	return token, true
}

func requestCameFromLoopback(r *http.Request) bool {
	peer, _ := r.Context().Value(peerAddressContextKey{}).(peerMetadata)
	if peer.tunnelRequest {
		return false
	}
	address := peer.address
	if address == "" {
		address = r.RemoteAddr
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		host = address
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
