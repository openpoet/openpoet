package handlers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/database"
)

// One-time links (contract v1 §5, open_link). A card whose link needs the
// owner signed in (an artifact) is opened from the DeciQueue app through a
// URL that works once, for a few minutes, and shows the artifact read-only.
// It grants no session: the browser that opens it can read that one
// document, once, and nothing else. The ticket travels only inside the
// encrypted mailbox; only its hash is kept, in memory (a restart voids the
// tickets in flight, and the app can ask for another).

const (
	deciqueueOnceTTL   = 5 * time.Minute
	deciqueueOnceLimit = 500
	deciqueueOncePath  = "/o/"
)

type deciqueueOnceTicket struct {
	artifactID string
	expires    time.Time
}

type deciqueueOnceStore struct {
	mu      sync.Mutex
	tickets map[string]deciqueueOnceTicket
}

func deciqueueOnceHash(ticket string) string {
	sum := sha256.Sum256([]byte(ticket))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// issue returns a new ticket for artifactID.
func (s *deciqueueOnceStore) issue(artifactID string, now time.Time) (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	ticket := base64.RawURLEncoding.EncodeToString(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tickets == nil {
		s.tickets = map[string]deciqueueOnceTicket{}
	}
	for hash, t := range s.tickets {
		if now.After(t.expires) {
			delete(s.tickets, hash)
		}
	}
	if len(s.tickets) >= deciqueueOnceLimit {
		// Drop the oldest: a flood of open_link must not grow the map.
		var oldest string
		for hash, t := range s.tickets {
			if oldest == "" || t.expires.Before(s.tickets[oldest].expires) {
				oldest = hash
			}
		}
		delete(s.tickets, oldest)
	}
	s.tickets[deciqueueOnceHash(ticket)] = deciqueueOnceTicket{artifactID: artifactID, expires: now.Add(deciqueueOnceTTL)}
	return ticket, nil
}

// redeem consumes a ticket: it works once, before it expires.
func (s *deciqueueOnceStore) redeem(ticket string, now time.Time) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	hash := deciqueueOnceHash(ticket)
	t, ok := s.tickets[hash]
	delete(s.tickets, hash)
	if !ok || now.After(t.expires) {
		return "", false
	}
	return t.artifactID, true
}

func (a *API) deciqueueLinks() *deciqueueOnceStore {
	a.deciqueueOnceInit.Do(func() { a.deciqueueOnceTickets = &deciqueueOnceStore{} })
	return a.deciqueueOnceTickets
}

// OpenDeciQueueOnce handles GET /o/{ticket}: the artifact, read-only, once.
// It sits outside /api and outside the tunnel's cookie check; the ticket is
// the only credential, and it is gone after this request.
func (a *API) OpenDeciQueueOnce(w http.ResponseWriter, r *http.Request) {
	setArtifactRenderHeaders(w, false)
	fail := func(status int, message string) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(message))
	}
	artifactID, ok := a.deciqueueLinks().redeem(chi.URLParam(r, "ticket"), time.Now())
	if !ok {
		fail(http.StatusGone, "This link was already used or has expired. Open it again from the DeciQueue app.")
		return
	}
	services, ready := a.platformApplicationServices()
	if !ready || services.Collaboration.Artifacts == nil {
		fail(http.StatusServiceUnavailable, "artifact service is unavailable")
		return
	}
	view, err := services.Collaboration.Artifacts.GetVersion(platformUIContext(r), artifactID, 0)
	if err != nil {
		fail(http.StatusNotFound, "artifact not available")
		return
	}
	document := view.Content
	if view.Format == database.ArtifactFormatMarkdown {
		title := ""
		if artifact, err := a.db.GetArtifact(r.Context(), view.ArtifactID); err == nil && artifact != nil {
			title = artifact.Title
		}
		document = artifactMarkdownDocument(title, view.Content, false)
	}
	// Read-only: the guard runs first, and there is no annotation bridge.
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(injectAfterDoctype(document, artifactScriptBlock("data-openpoet-guard", artifactGuardScript))))
}

// RegisterDeciQueueRoutes mounts the one-time links outside /api and prunes
// the op_id ledger now and then.
func (a *API) RegisterDeciQueueRoutes(r chi.Router) {
	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			_ = a.db.PruneDQOps(context.Background(), time.Now(), deciqueueOpRetention)
			<-ticker.C
		}
	}()
	r.Get(deciqueueOncePath+"{ticket}", a.OpenDeciQueueOnce)
}
