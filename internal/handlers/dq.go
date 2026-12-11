package handlers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/application"
	"openpoet/internal/database"
)

// dq/1: OpenPoet as a source of the DeciQueue app (spec: github.com/
// miqueiasdernier/deciqueue, spec/dq-1.md). The app pairs once with a
// single-use code minted by the signed-in owner and then authenticates every
// request with its own credential (prefix opdq1_). That credential reaches
// only these routes: the REST /api resolver does not know the prefix, so it
// cannot act as the owner anywhere else. Cookies are never read here.

const (
	dqProtocol          = "dq/1"
	dqCredentialPrefix  = "opdq1_"
	dqPairCodeTTL       = 10 * time.Minute
	dqPairCodeAlphabet  = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	dqPairCodeLength    = 8
	dqChannel           = "app"
	dqOpRetention       = 30 * 24 * time.Hour
	dqEventPoll         = 2 * time.Second
	dqEventPing         = 25 * time.Second
	dqMaxSnoozeMinutes  = 30 * 24 * 60
	dqPairFailureWindow = 10 * time.Minute
	dqPairFailureLimit  = 20
	dqPairPollInterval  = 3
	dqPairWaitingLimit  = 10
)

var dqCapabilities = []string{"answer", "complement", "request_context", "skip", "snooze", "mark", "presented", "events"}

type dqDeviceKey struct{}

// dqCard is a card as dq/1 describes it (spec §4).
type dqCard struct {
	ID        string     `json:"id"`
	Ref       string     `json:"ref"`
	Question  string     `json:"question"`
	Context   string     `json:"context,omitempty"`
	Kind      string     `json:"kind"`
	Options   []dqOption `json:"options"`
	Urgency   string     `json:"urgency"`
	Effort    string     `json:"effort"`
	DueAt     *time.Time `json:"due_at,omitempty"`
	Owner     dqOwner    `json:"owner"`
	Status    string     `json:"status"`
	Version   int64      `json:"version"`
	Important bool       `json:"important"`
	Link      *dqLink    `json:"link,omitempty"`
	URL       string     `json:"url,omitempty"`
	Answer    *dqAnswer  `json:"answer,omitempty"`
	UpdatedAt time.Time  `json:"updated_at"`
}

type dqOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Recommended bool   `json:"recommended"`
}

type dqOwner struct {
	Label string `json:"label"`
}

type dqLink struct {
	URL    string `json:"url"`
	Label  string `json:"label,omitempty"`
	Ticket bool   `json:"ticket"`
}

type dqAnswer struct {
	OptionID    string    `json:"option_id,omitempty"`
	OptionLabel string    `json:"option_label,omitempty"`
	Text        string    `json:"text,omitempty"`
	FromAudio   bool      `json:"from_audio"`
	Channel     string    `json:"channel"`
	At          time.Time `json:"at"`
}

type dqDeck struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

type dqActionBody struct {
	OpID            string  `json:"op_id"`
	ExpectedVersion *int64  `json:"expected_version,omitempty"`
	OptionID        *string `json:"option_id,omitempty"`
	Text            *string `json:"text,omitempty"`
	FromAudio       *bool   `json:"from_audio,omitempty"`
	Minutes         *int    `json:"minutes,omitempty"`
	Important       *bool   `json:"important,omitempty"`
}

// dqState keeps the in-memory pieces of the dq/1 surface: the throttle on
// failed pairings and the last-seen debounce.
type dqState struct {
	mu           sync.Mutex
	pairFailures []time.Time
	lastSeen     map[string]time.Time
}

func (a *API) dq() *dqState {
	a.dqOnce.Do(func() { a.dqState = &dqState{lastSeen: map[string]time.Time{}} })
	return a.dqState
}

func dqError(w http.ResponseWriter, status int, code, message string) {
	respondJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func dqHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

func dqRandom(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("dq: crypto/rand failed: %v", err))
	}
	return b
}

func dqNewPairCode() string {
	raw := dqRandom(dqPairCodeLength)
	out := make([]byte, dqPairCodeLength)
	for i, b := range raw {
		out[i] = dqPairCodeAlphabet[int(b)%len(dqPairCodeAlphabet)]
	}
	return string(out)
}

// dqBase is the absolute dq/1 base for links shown to the owner: the public
// base URL when one is configured, else the address the request came in on.
func (a *API) dqBase(r *http.Request) string {
	if base := strings.TrimRight(a.Links().PublicBaseURL(r.Context()), "/"); base != "" {
		return base + "/dq/1"
	}
	return strings.TrimRight(requestLocalBase(r), "/") + "/dq/1"
}

// RegisterDQRoutes mounts discovery, the dq/1 surface and /d/{ref}.
func (a *API) RegisterDQRoutes(r chi.Router) {
	go func() {
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			a.PruneDQ(context.Background())
			<-ticker.C
		}
	}()
	r.Get("/.well-known/decision-queue", a.DQDiscovery)
	r.Get("/d/{ref}", a.DQCardLink)
	r.Route("/dq/1", func(r chi.Router) {
		r.Post("/pair", a.DQPair)
		r.Post("/pair/start", a.DQPairStart)
		r.Post("/pair/poll", a.DQPairPoll)
		r.Group(func(r chi.Router) {
			r.Use(a.dqAuth)
			r.Get("/cards", a.DQListCards)
			r.Get("/cards/{id}", a.DQGetCard)
			r.Post("/cards/{id}/{action}", a.DQAct)
			r.Get("/events", a.DQEvents)
			r.Delete("/device", a.DQUnpair)
		})
	})
}

// DQDiscovery handles GET /.well-known/decision-queue (spec §2).
func (a *API) DQDiscovery(w http.ResponseWriter, r *http.Request) {
	respondJSON(w, http.StatusOK, map[string]any{
		"protocol": dqProtocol, "name": "OpenPoet", "base": "/dq/1", "capabilities": dqCapabilities,
		"pairing": []string{"code", "link"},
	})
}

// DQCardLink handles GET /d/{ref}: the canonical card link. Until the web
// decision screen is retired it opens there; the app claims the same URL.
func (a *API) DQCardLink(w http.ResponseWriter, r *http.Request) {
	ref := application.ParseDecisionRef(chi.URLParam(r, "ref"))
	target := "/app/decision"
	if ref.Number > 0 {
		target += "/D-" + strconv.FormatInt(ref.Number, 10)
	}
	http.Redirect(w, r, target, http.StatusFound)
}

// CreateDQPairCode handles POST /api/dq/pair-codes: the signed-in owner mints
// a single-use pairing link for the app.
func (a *API) CreateDQPairCode(w http.ResponseWriter, r *http.Request) {
	if !requireDecisionHuman(w, platformUIAuthorization(r)) {
		return
	}
	code := dqNewPairCode()
	expires := time.Now().Add(dqPairCodeTTL)
	if err := a.db.CreateDQPairCode(r.Context(), dqHash(code), expires); err != nil {
		respondError(w, http.StatusInternalServerError, "could not create a pairing code")
		return
	}
	base := a.dqBase(r)
	link := "deciqueue://pair?base=" + url.QueryEscape(base) + "&code=" + code
	respondJSON(w, http.StatusCreated, map[string]any{"code": code, "base": base, "link": link, "expires_at": expires.UTC()})
}

// ListDQDevices handles GET /api/dq/devices.
func (a *API) ListDQDevices(w http.ResponseWriter, r *http.Request) {
	devices, err := a.db.ListDQDevices(r.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not list devices")
		return
	}
	out := make([]map[string]any, 0, len(devices))
	for _, d := range devices {
		item := map[string]any{"id": d.ID, "name": d.Name, "platform": d.Platform, "created_at": d.CreatedAt, "revoked": d.RevokedAt.Valid}
		if d.LastSeenAt.Valid {
			item["last_seen_at"] = d.LastSeenAt.Time
		}
		out = append(out, item)
	}
	respondJSON(w, http.StatusOK, map[string]any{"devices": out})
}

// RevokeDQDevice handles DELETE /api/dq/devices/{id}.
func (a *API) RevokeDQDevice(w http.ResponseWriter, r *http.Request) {
	if !requireDecisionHuman(w, platformUIAuthorization(r)) {
		return
	}
	if err := a.db.RevokeDQDevice(r.Context(), chi.URLParam(r, "id"), time.Now()); err != nil {
		respondError(w, http.StatusInternalServerError, "could not revoke the device")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// DQPair handles POST /dq/1/pair (spec §3).
func (a *API) DQPair(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Code       string `json:"code"`
		DeviceName string `json:"device_name"`
		Platform   string `json:"platform"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&input); err != nil {
		dqError(w, http.StatusBadRequest, "invalid_request", "invalid JSON")
		return
	}
	state := a.dq()
	now := time.Now()
	state.mu.Lock()
	recent := state.pairFailures[:0]
	for _, t := range state.pairFailures {
		if now.Sub(t) < dqPairFailureWindow {
			recent = append(recent, t)
		}
	}
	state.pairFailures = recent
	throttled := len(recent) >= dqPairFailureLimit
	state.mu.Unlock()
	if throttled {
		dqError(w, http.StatusTooManyRequests, "too_many_attempts", "too many failed pairings; try again later")
		return
	}
	credential, device := dqNewDevice(input.DeviceName, input.Platform)
	code := strings.ToUpper(strings.TrimSpace(input.Code))
	if err := a.db.RedeemDQPairCode(r.Context(), dqHash(code), now, device); err != nil {
		if errors.Is(err, database.ErrDQCodeInvalid) {
			state.mu.Lock()
			state.pairFailures = append(state.pairFailures, now)
			state.mu.Unlock()
			dqError(w, http.StatusNotFound, "not_found", "the pairing code is unknown, used or expired")
			return
		}
		dqError(w, http.StatusInternalServerError, "internal", "could not pair")
		return
	}
	respondDQPaired(w, device.ID, credential)
}

func dqDeviceName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 80 {
		return "App"
	}
	return name
}

func dqPlatform(platform string) string {
	platform = strings.TrimSpace(platform)
	if len(platform) > 40 {
		return ""
	}
	return platform
}

// dqNewDevice mints a device credential and the device row that holds its digest.
func dqNewDevice(name, platform string) (string, database.DQDevice) {
	credential := dqCredentialPrefix + base64.RawURLEncoding.EncodeToString(dqRandom(32))
	return credential, database.DQDevice{
		ID: "dqd_" + hex.EncodeToString(dqRandom(6)), Name: dqDeviceName(name), Platform: dqPlatform(platform),
		CredentialHash: dqHash(credential), Scopes: `["decisions:read","decisions:answer"]`,
	}
}

func respondDQPaired(w http.ResponseWriter, deviceID, credential string) {
	respondJSON(w, http.StatusCreated, map[string]any{
		"device_id": deviceID, "credential": credential, "scopes": []string{"decisions:read", "decisions:answer"},
		"source": map[string]string{"name": "OpenPoet"},
	})
}

// dqNormalizeUserCode keeps the letters and digits of a typed code, upper
// case: "k7qf-29md" and "K7QF29MD" are the same code.
func dqNormalizeUserCode(code string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(code) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// DQPairStart handles POST /dq/1/pair/start (spec §3.1): the app asks for a
// code to show; the owner approves it by typing the code in Settings.
func (a *API) DQPairStart(w http.ResponseWriter, r *http.Request) {
	var input struct {
		DeviceName string `json:"device_name"`
		Platform   string `json:"platform"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&input); err != nil {
		dqError(w, http.StatusBadRequest, "invalid_request", "invalid JSON")
		return
	}
	now := time.Now()
	waiting, err := a.db.CountWaitingDQPairRequests(r.Context(), now)
	if err != nil {
		dqError(w, http.StatusInternalServerError, "internal", "could not start pairing")
		return
	}
	if waiting >= dqPairWaitingLimit {
		dqError(w, http.StatusTooManyRequests, "too_many_requests", "too many pairing requests are waiting; try again later")
		return
	}
	deviceCode := base64.RawURLEncoding.EncodeToString(dqRandom(32))
	userCode := dqNewPairCode()
	req := database.DQPairRequest{
		ID: "dqp_" + hex.EncodeToString(dqRandom(6)), DeviceCodeHash: dqHash(deviceCode), UserCode: userCode,
		DeviceName: dqDeviceName(input.DeviceName), Platform: dqPlatform(input.Platform),
		CreatedAt: now, ExpiresAt: now.Add(dqPairCodeTTL),
	}
	if err := a.db.CreateDQPairRequest(r.Context(), req); err != nil {
		dqError(w, http.StatusInternalServerError, "internal", "could not start pairing")
		return
	}
	respondJSON(w, http.StatusCreated, map[string]any{
		"device_code": deviceCode, "user_code": userCode[:4] + "-" + userCode[4:],
		"expires_at": req.ExpiresAt.UTC(), "interval": dqPairPollInterval,
	})
}

// DQPairPoll handles POST /dq/1/pair/poll (spec §3.1).
func (a *API) DQPairPoll(w http.ResponseWriter, r *http.Request) {
	var input struct {
		DeviceCode string `json:"device_code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&input); err != nil || input.DeviceCode == "" {
		dqError(w, http.StatusBadRequest, "invalid_request", "device_code is required")
		return
	}
	credential, device := dqNewDevice("", "")
	paired, err := a.db.DeliverDQPairRequest(r.Context(), dqHash(input.DeviceCode), time.Now(), device)
	switch {
	case err == nil:
		respondDQPaired(w, paired.ID, credential)
	case errors.Is(err, database.ErrDQPairPending):
		respondJSON(w, http.StatusAccepted, map[string]string{"status": "pending"})
	case errors.Is(err, database.ErrDQCodeInvalid):
		dqError(w, http.StatusGone, "code_expired", "the pairing request expired or was already used")
	case errors.Is(err, sql.ErrNoRows):
		dqError(w, http.StatusNotFound, "not_found", "unknown pairing request")
	default:
		dqError(w, http.StatusInternalServerError, "internal", "could not check the pairing request")
	}
}

// ApproveDQPairRequest handles POST /api/dq/pair-requests/approve: the
// signed-in owner types the code the app shows.
func (a *API) ApproveDQPairRequest(w http.ResponseWriter, r *http.Request) {
	if !requireDecisionHuman(w, platformUIAuthorization(r)) {
		return
	}
	var input struct {
		UserCode string `json:"user_code"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&input); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	code := dqNormalizeUserCode(input.UserCode)
	if len(code) != dqPairCodeLength {
		respondError(w, http.StatusBadRequest, "the code has 8 letters and digits, like K7QF-29MD")
		return
	}
	req, err := a.db.ApproveDQPairRequest(r.Context(), code, time.Now())
	if errors.Is(err, database.ErrDQCodeInvalid) {
		respondError(w, http.StatusNotFound, "no app is waiting with this code; it may have expired (10 minutes)")
		return
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not approve the code")
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"device_name": req.DeviceName, "platform": req.Platform})
}

func (a *API) dqAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok || !strings.HasPrefix(token, dqCredentialPrefix) {
			dqError(w, http.StatusUnauthorized, "unauthenticated", "a device credential is required")
			return
		}
		device, err := a.db.GetDQDeviceByCredential(r.Context(), dqHash(token))
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				dqError(w, http.StatusUnauthorized, "unauthenticated", "unknown or revoked credential")
				return
			}
			dqError(w, http.StatusInternalServerError, "internal", "could not check the credential")
			return
		}
		state := a.dq()
		now := time.Now()
		state.mu.Lock()
		touch := now.Sub(state.lastSeen[device.ID]) > time.Minute
		if touch {
			state.lastSeen[device.ID] = now
		}
		state.mu.Unlock()
		if touch {
			_ = a.db.TouchDQDevice(r.Context(), device.ID, now)
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), dqDeviceKey{}, device)))
	})
}

func dqDevice(r *http.Request) *database.DQDevice {
	device, _ := r.Context().Value(dqDeviceKey{}).(*database.DQDevice)
	return device
}

func dqAuthorization(device *database.DQDevice) application.ActionAuthorization {
	return application.ActionAuthorization{
		Actor:  application.Actor{Type: "user", ID: "dq:" + device.ID},
		Reason: "DeciQueue app (" + device.Name + ")", Approved: true, ApprovedBy: "dq:" + device.ID,
	}
}

// DQUnpair handles DELETE /dq/1/device: the app forgets this source.
func (a *API) DQUnpair(w http.ResponseWriter, r *http.Request) {
	if err := a.db.RevokeDQDevice(r.Context(), dqDevice(r).ID, time.Now()); err != nil {
		dqError(w, http.StatusInternalServerError, "internal", "could not revoke")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func dqStatus(view application.DecisionCardView) string {
	switch view.Status {
	case "answered", "cancelled":
		return view.Status
	case "snoozed":
		if view.AwaitingContext {
			return "awaiting_context"
		}
		return "snoozed"
	default: // queued, on_desk
		return "open"
	}
}

func (a *API) dqCardOf(ctx context.Context, view application.DecisionCardView) dqCard {
	links := a.Links()
	card := dqCard{
		ID: view.ID, Ref: view.Ref, Question: view.Question, Context: view.Context, Kind: view.Kind,
		Options: make([]dqOption, 0, len(view.Options)), Urgency: view.Urgency, Effort: view.Effort,
		DueAt: view.DueAt, Status: dqStatus(view), Version: view.Version, Important: view.Important,
		URL: links.Absolute(ctx, "/d/"+view.Ref), UpdatedAt: view.UpdatedAt,
	}
	for _, o := range view.Options {
		card.Options = append(card.Options, dqOption{ID: o.ID, Label: o.Label, Recommended: o.ID == view.Recommended})
	}
	card.Owner.Label = view.Owner.Agent
	if card.Owner.Label == "" {
		card.Owner.Label = view.Owner.ID
	}
	switch {
	case view.ArtifactID != "":
		card.Link = &dqLink{URL: links.Absolute(ctx, "/app/artifact/"+view.ArtifactID), Label: "Artifact", Ticket: true}
	case view.Link != "":
		internal := strings.HasPrefix(view.Link, "/")
		card.Link = &dqLink{URL: links.Absolute(ctx, view.Link), Ticket: internal}
	}
	var texts []string
	for _, ans := range view.Answers {
		if ans.Kind == "answer" && card.Answer == nil {
			card.Answer = &dqAnswer{OptionID: ans.OptionID, OptionLabel: ans.OptionLabel, FromAudio: ans.FromAudio, Channel: ans.Channel, At: ans.CreatedAt}
		}
		if ans.Text != "" {
			texts = append(texts, ans.Text)
		}
	}
	if card.Answer != nil {
		card.Answer.Text = strings.Join(texts, "\n")
	}
	return card
}

// dqDecks lists the decks the owner's queue has, as dq/1 decks.
func (a *API) dqDecks(ctx context.Context, service *application.DecisionService) []dqDeck {
	desk, err := service.Desk(ctx)
	decks := []dqDeck{}
	if err != nil || desk == nil {
		return append(decks, dqDeck{ID: "all", Label: "Todos"})
	}
	hasAll := false
	for _, d := range desk.Decks {
		decks = append(decks, dqDeck{ID: d.ID, Label: d.Label, Count: d.Count})
		hasAll = hasAll || d.ID == "all"
	}
	if !hasAll {
		decks = append([]dqDeck{{ID: "all", Label: "Todos", Count: desk.Counts.Open}}, decks...)
	}
	return decks
}

// dqChangedSince returns the cards changed at or after since (inclusive, so
// two changes in the same instant are never lost; the client upserts) and
// the new cursor.
func (a *API) dqChangedSince(ctx context.Context, service *application.DecisionService, since time.Time) ([]dqCard, time.Time, error) {
	stamps, err := a.db.ListDQCardStamps(ctx)
	if err != nil {
		return nil, since, err
	}
	sort.Slice(stamps, func(i, j int) bool { return stamps[i].UpdatedAt.Before(stamps[j].UpdatedAt) })
	cursor := since
	cards := []dqCard{}
	for _, s := range stamps {
		if s.UpdatedAt.Before(since) {
			continue
		}
		view, err := service.Get(ctx, application.DecisionRef{ID: s.ID})
		if err != nil {
			continue // removed meanwhile
		}
		cards = append(cards, a.dqCardOf(ctx, *view))
		if s.UpdatedAt.After(cursor) {
			cursor = s.UpdatedAt
		}
	}
	return cards, cursor, nil
}

func dqCursor(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// DQListCards handles GET /dq/1/cards (spec §5).
func (a *API) DQListCards(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	ctx := r.Context()
	query := r.URL.Query()
	deck := strings.TrimSpace(query.Get("deck"))
	if deck == "all" {
		deck = ""
	}
	var cards []dqCard
	cursor := time.Time{}
	if since := strings.TrimSpace(query.Get("since")); since != "" {
		at, err := time.Parse(time.RFC3339Nano, since)
		if err != nil {
			dqError(w, http.StatusGone, "cursor_expired", "unknown cursor; read without since")
			return
		}
		changed, next, err := a.dqChangedSince(ctx, service, at)
		if err != nil {
			dqError(w, http.StatusInternalServerError, "internal", "could not read changes")
			return
		}
		cards, cursor = changed, next
		if deck != "" {
			inDeck, err := service.List(ctx, application.DecisionListQuery{Deck: deck, Statuses: []string{"open"}, Limit: 500})
			if err != nil {
				respondDQApplicationError(w, err)
				return
			}
			keep := map[string]bool{}
			for _, v := range inDeck {
				keep[v.ID] = true
			}
			filtered := cards[:0]
			for _, c := range cards {
				if keep[c.ID] || c.Status == "answered" || c.Status == "cancelled" {
					filtered = append(filtered, c)
				}
			}
			cards = filtered
		}
	} else {
		views, err := service.List(ctx, application.DecisionListQuery{Deck: deck, Statuses: []string{"open"}, Limit: 500})
		if err != nil {
			respondDQApplicationError(w, err)
			return
		}
		cards = make([]dqCard, 0, len(views))
		for _, v := range views {
			cards = append(cards, a.dqCardOf(ctx, v))
		}
		stamps, err := a.db.ListDQCardStamps(ctx)
		if err == nil {
			for _, s := range stamps {
				if s.UpdatedAt.After(cursor) {
					cursor = s.UpdatedAt
				}
			}
		}
	}
	respondJSON(w, http.StatusOK, map[string]any{"cards": cards, "decks": a.dqDecks(ctx, service), "cursor": dqCursor(cursor)})
}

// DQGetCard handles GET /dq/1/cards/{id}.
func (a *API) DQGetCard(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	view, err := service.Get(r.Context(), application.ParseDecisionRef(chi.URLParam(r, "id")))
	if err != nil {
		respondDQApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, a.dqCardOf(r.Context(), *view))
}

// dqErrorOf maps an application error to a dq/1 status and code (spec §1).
func dqErrorOf(err error) (int, string, string) {
	code := application.ErrorCode(err)
	switch {
	case application.ErrorIsKind(err, application.ErrorNotFound):
		return http.StatusNotFound, "not_found", err.Error()
	case application.ErrorIsKind(err, application.ErrorConflict):
		switch {
		case strings.Contains(code, "already_answered"):
			return http.StatusConflict, "already_answered", err.Error()
		case strings.Contains(code, "version"):
			return http.StatusConflict, "version_conflict", err.Error()
		default:
			return http.StatusConflict, "not_actionable", err.Error()
		}
	case application.ErrorIsKind(err, application.ErrorValidation):
		return http.StatusUnprocessableEntity, "validation_failed", err.Error()
	}
	return http.StatusInternalServerError, "internal", "internal error"
}

func respondDQApplicationError(w http.ResponseWriter, err error) {
	status, code, message := dqErrorOf(err)
	dqError(w, status, code, message)
}

// DQAct handles POST /dq/1/cards/{id}/{action} (spec §6). The op_id ledger
// makes a retried action return its first result instead of acting twice.
func (a *API) DQAct(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	action := chi.URLParam(r, "action")
	switch action {
	case "answer", "complement", "request-context", "skip", "snooze", "mark", "presented":
	default:
		dqError(w, http.StatusNotFound, "not_found", "unknown action "+action)
		return
	}
	var body dqActionBody
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDecisionRequestBytes))
	if err := decoder.Decode(&body); err != nil {
		dqError(w, http.StatusBadRequest, "invalid_request", "invalid JSON")
		return
	}
	body.OpID = strings.TrimSpace(body.OpID)
	if body.OpID == "" || len(body.OpID) > 100 {
		dqError(w, http.StatusBadRequest, "invalid_request", "op_id is required (at most 100 characters)")
		return
	}
	device := dqDevice(r)
	ctx := r.Context()
	ref := application.ParseDecisionRef(chi.URLParam(r, "id"))
	current, err := service.Get(ctx, ref)
	if err != nil {
		respondDQApplicationError(w, err)
		return
	}
	stored, claimed, err := a.db.ClaimDQOp(ctx, database.DQOp{OpID: device.ID + ":" + body.OpID, DeviceID: device.ID, CardID: current.ID, Action: action})
	if err != nil {
		dqError(w, http.StatusInternalServerError, "internal", "could not record the operation")
		return
	}
	if !claimed {
		switch {
		case stored.CardID != current.ID || stored.Action != action:
			dqError(w, http.StatusConflict, "op_id_reused", "this op_id was used for another action")
		case stored.Status == 0:
			w.Header().Set("Retry-After", "2")
			dqError(w, http.StatusServiceUnavailable, "op_in_progress", "the same operation is still running")
		default:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(stored.Status)
			_, _ = w.Write([]byte(stored.Response))
		}
		return
	}
	view, err := a.dqRun(ctx, service, device, ref, current, action, body)
	status, payload := http.StatusOK, []byte(nil)
	if err != nil {
		code, errCode, message := dqErrorOf(err)
		if code >= 500 {
			_ = a.db.ReleaseDQOp(ctx, device.ID+":"+body.OpID)
			dqError(w, code, errCode, message)
			return
		}
		status = code
		payload, _ = json.Marshal(map[string]any{"error": map[string]string{"code": errCode, "message": message}})
	} else {
		payload, _ = json.Marshal(a.dqCardOf(ctx, *view))
	}
	_ = a.db.FinishDQOp(ctx, device.ID+":"+body.OpID, status, string(payload))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

func dqValidation(code, message string) error {
	return &application.Error{Kind: application.ErrorValidation, Code: code, Message: message}
}

func (a *API) dqRun(ctx context.Context, service *application.DecisionService, device *database.DQDevice,
	ref application.DecisionRef, current *application.DecisionCardView, action string, body dqActionBody) (*application.DecisionCardView, error) {
	auth := dqAuthorization(device)
	text := ""
	if body.Text != nil {
		text = strings.TrimSpace(*body.Text)
	}
	fromAudio := body.FromAudio != nil && *body.FromAudio
	switch action {
	case "answer":
		option := ""
		if body.OptionID != nil {
			option = strings.TrimSpace(*body.OptionID)
		}
		mode := ""
		switch {
		case option != "" && text == "":
			mode = "option"
		case option == "" && text != "":
			mode = "text"
		case option == "" && text == "" && current.Kind != "read":
			return nil, dqValidation("dq_answer_empty", "pick an option or write an answer")
		}
		return service.Answer(ctx, application.AnswerDecisionCommand{
			Ref: ref, ExpectedVersion: body.ExpectedVersion, OptionID: option, Text: text, FromAudio: fromAudio,
			Mode: mode, Channel: dqChannel, Authorization: auth,
		})
	case "complement":
		return service.Complement(ctx, application.ComplementDecisionCommand{Ref: ref, Text: text, FromAudio: fromAudio, Channel: dqChannel, Authorization: auth})
	case "request-context":
		return service.RequestContext(ctx, application.RequestDecisionContextCommand{
			Ref: ref, ExpectedVersion: body.ExpectedVersion, Text: text, FromAudio: fromAudio, Channel: dqChannel, Authorization: auth,
		})
	case "skip":
		result, err := service.Skip(ctx, application.SkipDecisionCommand{Ref: ref, Via: dqChannel, Authorization: auth})
		if err != nil {
			return nil, err
		}
		return &result.Skipped, nil
	case "snooze":
		minutes := 240
		if body.Minutes != nil {
			minutes = *body.Minutes
		}
		if minutes < 1 || minutes > dqMaxSnoozeMinutes {
			return nil, dqValidation("dq_snooze_range", "minutes must be between 1 and 43200")
		}
		until := time.Now().Add(time.Duration(minutes) * time.Minute)
		return service.Snooze(ctx, application.SnoozeDecisionCommand{Ref: ref, Until: &until, Authorization: auth})
	case "mark":
		important := !current.Important
		if body.Important != nil {
			important = *body.Important
		}
		return service.Mark(ctx, application.MarkDecisionCommand{Ref: ref, Important: important, Authorization: auth})
	case "presented":
		if _, err := service.Open(ctx, application.OpenDecisionCommand{Ref: ref, Via: dqChannel, Authorization: auth}); err != nil {
			return nil, err
		}
		return service.Get(ctx, ref)
	}
	return nil, dqValidation("dq_action_unknown", "unknown action")
}

// DQEvents handles GET /dq/1/events (spec §7): Server-Sent Events of changed
// cards, resumable with Last-Event-ID or ?since=.
func (a *API) DQEvents(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		dqError(w, http.StatusInternalServerError, "internal", "streaming unsupported")
		return
	}
	ctx := r.Context()
	cursor := time.Now()
	from := r.Header.Get("Last-Event-ID")
	if from == "" {
		from = r.URL.Query().Get("since")
	}
	if from != "" {
		at, err := time.Parse(time.RFC3339Nano, from)
		if err != nil {
			dqError(w, http.StatusGone, "cursor_expired", "unknown cursor")
			return
		}
		cursor = at
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// A card sent at the cursor instant is not repeated while the cursor
	// stays there (the cursor is inclusive).
	sent := map[string]int64{}
	poll := time.NewTicker(dqEventPoll)
	defer poll.Stop()
	lastWrite := time.Now()
	for {
		cards, next, err := a.dqChangedSince(ctx, service, cursor)
		if err == nil {
			for _, card := range cards {
				if v, seen := sent[card.ID]; seen && v == card.Version {
					continue
				}
				data, _ := json.Marshal(card)
				if _, err := fmt.Fprintf(w, "id: %s\nevent: card\ndata: %s\n\n", dqCursor(card.UpdatedAt), data); err != nil {
					return
				}
				sent[card.ID] = card.Version
				lastWrite = time.Now()
			}
			if next.After(cursor) {
				cursor = next
				for id := range sent {
					delete(sent, id)
				}
				for _, card := range cards {
					if card.UpdatedAt.Equal(cursor) {
						sent[card.ID] = card.Version
					}
				}
			}
		}
		if time.Since(lastWrite) >= dqEventPing {
			if _, err := fmt.Fprint(w, "event: ping\ndata:\n\n"); err != nil {
				return
			}
			lastWrite = time.Now()
		}
		flusher.Flush()
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		}
	}
}

// PruneDQ drops expired pairing codes and old op_id entries.
func (a *API) PruneDQ(ctx context.Context) {
	_ = a.db.PruneDQ(ctx, time.Now(), dqOpRetention)
}
