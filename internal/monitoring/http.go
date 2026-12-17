package monitoring

import (
	"encoding/json"
	"fmt"
	"net/http"
	"runtime/debug"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// HTTPWatch reports handler panics (critical) and bursts of 5xx answers on
// one route (alert). Mount it inside middleware.Recoverer, so the panic it
// re-raises still becomes a 500.
type HTTPWatch struct {
	Monitor     func() *Monitor
	BurstCount  int           // 5xx answers on one route that make an alert (default 3)
	BurstWindow time.Duration // default 5 minutes
	Now         func() time.Time

	mu   sync.Mutex
	hits map[string][]time.Time
}

func (h *HTTPWatch) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// Middleware is the chi middleware.
func (h *HTTPWatch) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		defer func() {
			if rec := recover(); rec != nil {
				if rec != http.ErrAbortHandler {
					route := routeOf(r)
					h.Monitor().Report(Event{
						Component: "http", Key: "panic:" + r.Method + " " + route, Severity: SeverityCritical,
						Summary: fmt.Sprintf("panic em %s %s: %v", r.Method, route, rec),
						Detail:  fmt.Sprintf("%v\n\n%s", rec, TailLines(string(debug.Stack()), 40)),
					})
				}
				panic(rec)
			}
		}()
		next.ServeHTTP(ww, r)
		if status := ww.Status(); status >= 500 {
			h.record5xx(r, status)
		}
	})
}

func routeOf(r *http.Request) string {
	if rc := chi.RouteContext(r.Context()); rc != nil {
		if p := rc.RoutePattern(); p != "" {
			return p
		}
	}
	return r.URL.Path
}

func (h *HTTPWatch) record5xx(r *http.Request, status int) {
	m := h.Monitor()
	if m == nil {
		return
	}
	count, window := h.BurstCount, h.BurstWindow
	if count <= 0 {
		count = 3
	}
	if window <= 0 {
		window = 5 * time.Minute
	}
	route := r.Method + " " + routeOf(r)
	now := h.now()
	h.mu.Lock()
	if h.hits == nil {
		h.hits = map[string][]time.Time{}
	}
	cut := now.Add(-window)
	ts := h.hits[route]
	i := 0
	for i < len(ts) && !ts[i].After(cut) {
		i++
	}
	ts = append(ts[i:], now)
	h.hits[route] = ts
	n := len(ts)
	h.mu.Unlock()
	m.Report(Event{Component: "http", Severity: SeverityError, Summary: fmt.Sprintf("%d em %s", status, route)})
	if n >= count {
		m.Report(Event{
			Component: "http", Key: "5xx:" + route, Severity: SeverityAlert,
			Summary: fmt.Sprintf("%d respostas 5xx em %s em %s", n, window, route),
			Detail:  fmt.Sprintf("último status %d em %s", status, r.URL.Path),
		})
	}
}

// IncidentsHandler answers GET with the incidents and recent events.
func IncidentsHandler(w http.ResponseWriter, r *http.Request) {
	m := Default()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if m == nil {
		_ = json.NewEncoder(w).Encode(map[string]any{"enabled": false})
		return
	}
	incidents, recent := m.Snapshot()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"enabled":       true,
		"email_enabled": m.cfg.Sender != nil,
		"incidents":     incidents,
		"recent":        recent,
	})
}

// TestHandler answers POST by sending a "[openpoet] TESTE" message.
func TestHandler(w http.ResponseWriter, r *http.Request) {
	m := Default()
	w.Header().Set("Content-Type", "application/json")
	if m == nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "monitoring is not running"})
		return
	}
	var req struct {
		Note string `json:"note"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req)
	if err := m.SendTest(req.Note); err != nil {
		// 502, not 5xx-from-us semantics: the mail relay failed. Still a 5xx,
		// which is right: the alert channel is broken.
		w.WriteHeader(http.StatusBadGateway)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"status": "sent"})
}
