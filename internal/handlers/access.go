package handlers

import (
	"encoding/json"
	"net/http"
	"openpoet/internal/access"
	"openpoet/web"
)

// Mount only the synthetic lab, behind the existing UI actor and origin
// middleware. A device, unauthenticated read or automation client may not
// acquire the owner's role just by visiting a page.
func AccessLab(lab *access.Lab) http.Handler {
	api := access.NewHandler(lab.Broker, func(*http.Request) (access.Caller, bool) { return access.Caller{Owner: "owner"}, true })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info, ok := resolvedActorFromContext(r.Context())
		if !ok || !info.approved || info.actor.Type != "user" || info.actor.ID != platformUIActorID || !requestFromLoopback(r) {
			http.Error(w, "forbidden", 403)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		switch {
		case r.Method == "GET" && r.URL.Path == "/":
			page, err := web.FS.ReadFile("templates/access.html")
			if err != nil {
				http.Error(w, "unavailable", 503)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Write(page)
		case r.Method == "POST" && (r.URL.Path == "/simulate" || r.URL.Path == "/delivery"):
			if r.Header.Get("Content-Type") != "application/json" {
				w.WriteHeader(415)
				return
			}
			req := lab.RequestData
			if r.URL.Path == "/delivery" {
				req.Credential, req.Delivery, req.Operation, req.Purpose = "sample-input", "isolated", "service.deliver", "demo"
			}
			d, err := lab.Request(r.Context(), lab.Session, req)
			if err != nil {
				w.WriteHeader(403)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if d.State != "approved" {
				json.NewEncoder(w).Encode(d)
				return
			}
			u, err := lab.Use(r.Context(), lab.Session, access.Use{Scope: req.Scope, GrantID: d.ID, RequestID: r.Header.Get("Idempotency-Key")})
			if err != nil {
				w.WriteHeader(409)
				return
			}
			json.NewEncoder(w).Encode(u)
		default:
			api.ServeHTTP(w, r)
		}
	})
}
