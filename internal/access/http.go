package access

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
)

// Provider is the adapter boundary. No session transport, vault or database
// types cross it. Callers may substitute a remote implementation.
type Provider interface {
	Inventory(context.Context, string) ([]Destination, error)
	Targets(context.Context, Identity) ([]Capability, error)
	Request(context.Context, Identity, Request) (Decision, error)
	Incident(context.Context, string, string) error
	Use(context.Context, Identity, Use) (Receipt, error)
	Receipt(context.Context, Identity, string) (Receipt, error)
	List(context.Context, string, Identity) ([]AccessRow, error)
	Challenges(context.Context, string) ([]Challenge, error)
	History(context.Context, string, int64) ([]Event, error)
	Decide(context.Context, string, string, bool) error
	Cut(context.Context, string, Cut) (int, error)
}

type Caller struct {
	// Exactly one of the roles is set by the authenticated adapter.
	Identity                  Identity
	Owner, Operator, Reporter string
}
type Authenticate func(*http.Request) (Caller, bool)

type cutReport struct{ Pending int }

func NewHandler(p Provider, auth Authenticate) http.Handler {
	mux := http.NewServeMux()
	type action func(Caller, *http.Request) (any, error)
	route := func(pattern string, f action) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json")
			c, ok := auth(r)
			roles := 0
			for _, v := range []bool{c.Identity.valid(), c.Owner != "", c.Operator != "", c.Reporter != ""} {
				if v {
					roles++
				}
			}
			if !ok || roles != 1 {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 4096)
			value, err := f(c, r)
			status := http.StatusOK
			switch {
			case err == nil:
				if d, ok := value.(Decision); ok && d.State == "pending" {
					status = http.StatusAccepted
				}
			case errors.Is(err, ErrDenied):
				status = http.StatusForbidden
				value = "denied"
			case errors.Is(err, ErrCursor):
				status = http.StatusConflict
				value = "invalid_cursor"
			case errors.Is(err, ErrConflict):
				status = http.StatusConflict
				value = "conflict"
			case errors.Is(err, ErrRenew):
				status = http.StatusConflict
				value = "reauth_required"
			default:
				status = http.StatusServiceUnavailable
				if report, ok := value.(cutReport); !ok || report.Pending == 0 {
					value = "unavailable"
				}
			}
			w.WriteHeader(status)
			json.NewEncoder(w).Encode(value)
		})
	}
	route("GET /v1/capabilities", func(c Caller, r *http.Request) (any, error) {
		if c.Reporter != "" {
			return []string{"incidents"}, nil
		}
		if c.Operator != "" {
			return []string{"emergency.revoke"}, nil
		}
		if c.Owner != "" {
			return []string{"decide", "revoke", "events", "challenges", "inventory", "revocations"}, nil
		}
		return []string{"access-requests", "uses"}, nil
	})
	route("POST /v1/incidents", func(c Caller, r *http.Request) (any, error) {
		var in struct{ Category string }
		if c.Reporter == "" || !decode(r, &in) {
			return nil, ErrDenied
		}
		return Decision{State: "accepted"}, p.Incident(r.Context(), c.Reporter, in.Category)
	})
	route("POST /v1/access-requests", func(c Caller, r *http.Request) (any, error) {
		var in Request
		if !c.Identity.valid() || !decode(r, &in) {
			return nil, ErrDenied
		}
		return p.Request(r.Context(), c.Identity, in)
	})
	route("POST /v1/uses", func(c Caller, r *http.Request) (any, error) {
		var in Use
		if !c.Identity.valid() || !decode(r, &in) {
			return nil, ErrDenied
		}
		return p.Use(r.Context(), c.Identity, in)
	})
	route("GET /v1/uses/{id}", func(c Caller, r *http.Request) (any, error) {
		if !c.Identity.valid() {
			return nil, ErrDenied
		}
		return p.Receipt(r.Context(), c.Identity, r.PathValue("id"))
	})
	route("GET /v1/inventory", func(c Caller, r *http.Request) (any, error) {
		if c.Owner == "" {
			return nil, ErrDenied
		}
		rows, err := p.Inventory(r.Context(), c.Owner)
		if err != nil {
			return nil, err
		}
		type entry struct {
			Host, Environment, OS, Target, Account, Service, Executor, Revision string
			Project                                                             int64
		}
		out := make([]entry, 0, len(rows))
		for _, d := range rows {
			out = append(out, entry{d.Host, d.Environment, d.OS, d.Target, d.Account, d.Service, d.Executor, d.Revision, d.Project})
		}
		return out, nil
	})
	route("GET /v1/targets", func(c Caller, r *http.Request) (any, error) {
		if !c.Identity.valid() {
			return nil, ErrDenied
		}
		return p.Targets(r.Context(), c.Identity)
	})
	route("GET /v1/requests/{id}", func(c Caller, r *http.Request) (any, error) {
		if !c.Identity.valid() && c.Owner == "" {
			return nil, ErrDenied
		}
		rows, err := p.List(r.Context(), c.Owner, c.Identity)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.ID == r.PathValue("id") {
				return Decision{row.ID, row.State}, nil
			}
		}
		return nil, ErrDenied
	})
	route("GET /v1/grants", func(c Caller, r *http.Request) (any, error) {
		if c.Owner == "" && !c.Identity.valid() {
			return nil, ErrDenied
		}
		return p.List(r.Context(), c.Owner, c.Identity)
	})
	route("GET /v1/challenges", func(c Caller, r *http.Request) (any, error) {
		if c.Owner == "" {
			return nil, ErrDenied
		}
		return p.Challenges(r.Context(), c.Owner)
	})
	route("GET /v1/events", func(c Caller, r *http.Request) (any, error) {
		if c.Owner == "" {
			return nil, ErrDenied
		}
		after := int64(0)
		if v := r.URL.Query().Get("after"); v != "" {
			n, e := strconv.ParseInt(v, 10, 64)
			if e != nil || n < 0 {
				return nil, ErrDenied
			}
			after = n
		}
		return p.History(r.Context(), c.Owner, after)
	})
	route("POST /v1/requests/{id}/decision", func(c Caller, r *http.Request) (any, error) {
		var in struct{ Approve *bool }
		if c.Owner == "" || !decode(r, &in) || in.Approve == nil {
			return nil, ErrDenied
		}
		return "recorded", p.Decide(r.Context(), c.Owner, r.PathValue("id"), *in.Approve)
	})
	route("POST /v1/grants/{id}/revoke", func(c Caller, r *http.Request) (any, error) {
		actor := c.Owner
		if actor == "" {
			actor = c.Operator
		}
		var in struct{ Reason string }
		if actor == "" || !decode(r, &in) || (c.Operator != "" && in.Reason == "") {
			return nil, ErrDenied
		}
		if in.Reason == "" {
			in.Reason = "requested"
		}
		n, err := p.Cut(r.Context(), actor, Cut{"grant", r.PathValue("id"), in.Reason})
		return cutReport{n}, err
	})
	route("POST /v1/revocations", func(c Caller, r *http.Request) (any, error) {
		var cut Cut
		if c.Owner == "" || !decode(r, &cut) {
			return nil, ErrDenied
		}
		n, e := p.Cut(r.Context(), c.Owner, cut)
		return cutReport{n}, e
	})
	if closer, ok := p.(interface {
		CloseDiscard(context.Context, string, string, string) error
	}); ok {
		route("POST /v1/discards/{id}/close", func(c Caller, r *http.Request) (any, error) {
			var in struct{ Reason string }
			if c.Owner == "" || !decode(r, &in) {
				return nil, ErrDenied
			}
			return "closed_unconfirmed", closer.CloseDiscard(r.Context(), c.Owner, r.PathValue("id"), in.Reason)
		})
	}
	return mux
}
func decode(r *http.Request, p any) bool {
	if r.Header.Get("Content-Type") != "application/json" {
		return false
	}
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	return d.Decode(p) == nil && d.Decode(new(any)) == io.EOF
}
