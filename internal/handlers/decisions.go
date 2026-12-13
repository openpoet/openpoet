package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/application"
)

// Decision queue over the /api surface: the web UI answers cards, and agent
// sessions (MCP tools, session bearer) create, read, update and cancel their
// own cards. Both go through the same DecisionService as the automation
// capabilities.

const maxDecisionRequestBytes = 64 << 10

func (a *API) decisionService(w http.ResponseWriter) (*application.DecisionService, bool) {
	services, ok := requirePlatformApplicationServices(a, w)
	if !ok {
		return nil, false
	}
	if services.Collaboration.Decisions == nil {
		respondError(w, http.StatusServiceUnavailable, "the decision queue is unavailable")
		return nil, false
	}
	return services.Collaboration.Decisions, true
}

func decodeDecisionRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxDecisionRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			respondError(w, http.StatusRequestEntityTooLarge, "request is too large")
			return false
		}
		respondError(w, http.StatusBadRequest, "Invalid JSON: "+err.Error())
		return false
	}
	return true
}

// requireDecisionHuman refuses the answering routes to anything but the
// local user: an agent session must not answer the human's questions.
func requireDecisionHuman(w http.ResponseWriter, authorization application.ActionAuthorization) bool {
	if authorization.Actor.Type == "user" {
		return true
	}
	respondJSON(w, http.StatusForbidden, map[string]string{
		"error": "only the person using OpenPoet answers decision cards", "code": "decision_human_only",
	})
	return false
}

func parseDecisionTime(value, field string) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, &application.Error{Kind: application.ErrorValidation, Code: "decision_time_invalid",
			Message: field + " must be an ISO 8601 date-time with time zone (e.g. 2026-12-10T18:00:00-03:00)"}
	}
	return &parsed, nil
}

type decisionCreateRequest struct {
	Agent       string                            `json:"agent,omitempty"`
	Front       string                            `json:"front,omitempty"`
	Question    string                            `json:"question"`
	Context     string                            `json:"context"`
	Kind        string                            `json:"kind"`
	Options     []application.DecisionOptionInput `json:"options,omitempty"`
	Recommended json.RawMessage                   `json:"recommended,omitempty"`
	Urgency     string                            `json:"urgency"`
	Effort      string                            `json:"effort"`
	Deadline    string                            `json:"deadline,omitempty"`
	Blocked     string                            `json:"blocked,omitempty"`
	Authorizes  string                            `json:"authorizes,omitempty"`
	Link        string                            `json:"link,omitempty"`
	ArtifactID  string                            `json:"artifact_id,omitempty"`
	ReadMinutes int                               `json:"read_minutes,omitempty"`
	ProjectID   int64                             `json:"project_id,omitempty"`
	OriginRef   string                            `json:"origin_ref,omitempty"`
	DedupeKey   string                            `json:"dedupe_key,omitempty"`
	// AllowCustomAnswer is true when absent: only false makes a strict choice.
	AllowCustomAnswer *bool `json:"allow_custom_answer,omitempty"`
}

// rawText reads a JSON string or number as text ("2" or 2).
func rawText(raw json.RawMessage) string {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err == nil {
		return number.String()
	}
	return string(raw)
}

// CreateDecision handles POST /api/decisions. The caller owns the card: a
// session (bearer) or the local user. A session's card is tied to its
// project and named after it unless origin_ref says otherwise.
func (a *API) CreateDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	var input decisionCreateRequest
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	deadline, err := parseDecisionTime(input.Deadline, "deadline")
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	authorization := platformUIAuthorization(r)
	owner := application.DecisionOwner{Type: application.DecisionOwnerUser, ID: "local", Agent: input.Agent}
	source := "web"
	var projectID *int64
	if input.ProjectID > 0 {
		projectID = &input.ProjectID
	}
	if authorization.Actor.Type == "session" {
		owner = application.DecisionOwner{Type: application.DecisionOwnerSession, ID: authorization.Actor.ID, Agent: input.Agent}
		source = "session"
		if session, err := a.db.GetSession(r.Context(), authorization.Actor.ID); err == nil && session != nil {
			pid := session.ProjectID
			projectID = &pid
		}
		if strings.TrimSpace(input.OriginRef) == "" {
			input.OriginRef = "session:" + authorization.Actor.ID
		}
	} else if authorization.Actor.Type != "user" {
		respondJSON(w, http.StatusForbidden, map[string]string{"error": "automation clients create cards with the decisions.create capability", "code": "decision_owner_invalid"})
		return
	}
	result, err := service.Create(platformUIContext(r), application.CreateDecisionCommand{
		Owner: owner, ProjectID: projectID, Front: input.Front, Question: input.Question, Context: input.Context,
		Kind: input.Kind, Options: input.Options, Recommended: rawText(input.Recommended), Link: input.Link,
		ArtifactID: input.ArtifactID, ReadMinutes: input.ReadMinutes, Urgency: input.Urgency, Effort: input.Effort,
		DueAt: deadline, Blocks: input.Blocked, Authorizes: input.Authorizes, OriginRef: input.OriginRef,
		DedupeKey: input.DedupeKey, Source: source, AllowCustomAnswer: input.AllowCustomAnswer, Authorization: authorization,
	})
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	status := http.StatusCreated
	if !result.Created {
		status = http.StatusOK
	}
	respondJSON(w, status, result)
}

// ListDecisions handles GET /api/decisions. A session sees its own cards;
// the user sees every card. ?status=open|queued|on_desk|snoozed|answered|cancelled|declined
// (repeatable or comma-separated), ?effort=quick, ?limit=N.
func (a *API) ListDecisions(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	query := application.DecisionListQuery{Effort: r.URL.Query().Get("effort"), OriginRef: r.URL.Query().Get("origin_ref"), Deck: r.URL.Query().Get("deck")}
	for _, value := range r.URL.Query()["status"] {
		for _, status := range strings.Split(value, ",") {
			if status = strings.TrimSpace(status); status != "" {
				query.Statuses = append(query.Statuses, status)
			}
		}
	}
	if limit, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
		query.Limit = limit
	}
	authorization := platformUIAuthorization(r)
	if authorization.Actor.Type != "user" {
		query.OwnerType, query.OwnerID = authorization.Actor.Type, authorization.Actor.ID
	}
	cards, err := service.List(r.Context(), query)
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"cards": cards})
}

// GetDecision handles GET /api/decisions/{ref} (card id or D-N).
func (a *API) GetDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	card, err := service.Get(r.Context(), application.ParseDecisionRef(chi.URLParam(r, "ref")))
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	authorization := platformUIAuthorization(r)
	if authorization.Actor.Type != "user" && (card.Owner.Type != authorization.Actor.Type || card.Owner.ID != authorization.Actor.ID) {
		respondJSON(w, http.StatusNotFound, map[string]string{"error": "decision card not found", "code": "decision_not_found"})
		return
	}
	respondJSON(w, http.StatusOK, card)
}

// UpdateDecision handles PATCH /api/decisions/{ref}: urgency, deadline
// ("" clears it), context, blocked, link, artifact_id, and for a card the
// person asked context about: received, context_reply and hold. Owner (or
// the user) only.
func (a *API) UpdateDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	var input struct {
		Urgency         *string `json:"urgency,omitempty"`
		Deadline        *string `json:"deadline,omitempty"`
		Context         *string `json:"context,omitempty"`
		Blocked         *string `json:"blocked,omitempty"`
		Link            *string `json:"link,omitempty"`
		ArtifactID      *string `json:"artifact_id,omitempty"`
		ContextReply    *string `json:"context_reply,omitempty"`
		Received        bool    `json:"received,omitempty"`
		Hold            bool    `json:"hold,omitempty"`
		ExpectedVersion *int64  `json:"expected_version,omitempty"`
	}
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	command := application.UpdateDecisionCommand{
		Ref: application.ParseDecisionRef(chi.URLParam(r, "ref")), ExpectedVersion: input.ExpectedVersion,
		Urgency: input.Urgency, Context: input.Context, Blocks: input.Blocked, Link: input.Link, ArtifactID: input.ArtifactID,
		ContextReply: input.ContextReply, Received: input.Received, Hold: input.Hold, Authorization: platformUIAuthorization(r),
	}
	if input.Deadline != nil {
		if strings.TrimSpace(*input.Deadline) == "" {
			command.ClearDueAt = true
		} else {
			due, err := parseDecisionTime(*input.Deadline, "deadline")
			if err != nil {
				respondApplicationError(w, err)
				return
			}
			command.DueAt = due
		}
	}
	card, err := service.Update(platformUIContext(r), command)
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, card)
}

// CancelDecision handles POST /api/decisions/{ref}/cancel {reason}.
func (a *API) CancelDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	var input struct {
		Reason string `json:"reason"`
	}
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	card, err := service.Cancel(platformUIContext(r), application.CancelDecisionCommand{
		Ref: application.ParseDecisionRef(chi.URLParam(r, "ref")), Reason: input.Reason, Authorization: platformUIAuthorization(r),
	})
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, card)
}

// DeclineDecision handles POST /api/decisions/{ref}/decline {version?}: the
// person deletes a card from the queue without answering it.
func (a *API) DeclineDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	var input struct {
		Version *int64 `json:"version,omitempty"`
	}
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	authorization := platformUIAuthorization(r)
	if !requireDecisionHuman(w, authorization) {
		return
	}
	card, err := service.Decline(platformUIContext(r), application.DeclineDecisionCommand{
		Ref: application.ParseDecisionRef(chi.URLParam(r, "ref")), ExpectedVersion: input.Version, Channel: "web", Authorization: authorization,
	})
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, card)
}

// DecisionDesk handles GET /api/decisions/desk: the card on the desk and the
// queue counters.
func (a *API) DecisionDesk(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	if !requireDecisionHuman(w, platformUIAuthorization(r)) {
		return
	}
	desk, err := service.Desk(r.Context())
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, desk)
}

// NextDecision handles POST /api/decisions/next {effort?, deck?}: "próxima",
// "rápidas", or the next card of a deck.
func (a *API) NextDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	var input struct {
		Effort string `json:"effort,omitempty"`
		Deck   string `json:"deck,omitempty"`
	}
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	authorization := platformUIAuthorization(r)
	if !requireDecisionHuman(w, authorization) {
		return
	}
	desk, err := service.Next(platformUIContext(r), application.NextDecisionCommand{Effort: input.Effort, Deck: input.Deck, Via: "web", Authorization: authorization})
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, desk)
}

// OpenDecision handles POST /api/decisions/{ref}/open: "D-N".
func (a *API) OpenDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	authorization := platformUIAuthorization(r)
	if !requireDecisionHuman(w, authorization) {
		return
	}
	desk, err := service.Open(platformUIContext(r), application.OpenDecisionCommand{
		Ref: application.ParseDecisionRef(chi.URLParam(r, "ref")), Via: "web", Authorization: authorization,
	})
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, desk)
}

// SnoozeDecision handles POST /api/decisions/{ref}/snooze {minutes?}: "depois".
func (a *API) SnoozeDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	var input struct {
		Minutes int `json:"minutes,omitempty"`
	}
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	authorization := platformUIAuthorization(r)
	if !requireDecisionHuman(w, authorization) {
		return
	}
	var until *time.Time
	if input.Minutes > 0 {
		t := time.Now().Add(time.Duration(input.Minutes) * time.Minute)
		until = &t
	}
	card, err := service.Snooze(platformUIContext(r), application.SnoozeDecisionCommand{
		Ref: application.ParseDecisionRef(chi.URLParam(r, "ref")), Until: until, Authorization: authorization,
	})
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, card)
}

// AnswerDecision handles POST /api/decisions/{ref}/answer
// {option?, text?, from_audio?, expected_version?, mode?}. The web view
// always sends mode ("option" or "text") so one answer never becomes another.
func (a *API) AnswerDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	var input struct {
		Option          json.RawMessage `json:"option,omitempty"`
		Text            string          `json:"text,omitempty"`
		FromAudio       bool            `json:"from_audio,omitempty"`
		ExpectedVersion *int64          `json:"expected_version,omitempty"`
		Mode            string          `json:"mode,omitempty"`
	}
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	authorization := platformUIAuthorization(r)
	if !requireDecisionHuman(w, authorization) {
		return
	}
	card, err := service.Answer(platformUIContext(r), application.AnswerDecisionCommand{
		Ref: application.ParseDecisionRef(chi.URLParam(r, "ref")), ExpectedVersion: input.ExpectedVersion,
		OptionID: rawText(input.Option), Text: input.Text, FromAudio: input.FromAudio, Mode: input.Mode, Channel: "web", Authorization: authorization,
	})
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, card)
}

// ComplementDecision handles POST /api/decisions/{ref}/complement {text, from_audio?}.
func (a *API) ComplementDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	var input struct {
		Text      string `json:"text"`
		FromAudio bool   `json:"from_audio,omitempty"`
	}
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	authorization := platformUIAuthorization(r)
	if !requireDecisionHuman(w, authorization) {
		return
	}
	card, err := service.Complement(platformUIContext(r), application.ComplementDecisionCommand{
		Ref: application.ParseDecisionRef(chi.URLParam(r, "ref")), Text: input.Text, FromAudio: input.FromAudio,
		Channel: "web", Authorization: authorization,
	})
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, card)
}

// RequestDecisionContext handles POST /api/decisions/{ref}/request-context
// {text, from_audio?, expected_version?}: the person needs more context
// before deciding. The card leaves the queue and comes back when its owner
// updates it; nothing is answered.
func (a *API) RequestDecisionContext(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	var input struct {
		Text            string `json:"text"`
		FromAudio       bool   `json:"from_audio,omitempty"`
		ExpectedVersion *int64 `json:"expected_version,omitempty"`
	}
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	authorization := platformUIAuthorization(r)
	if !requireDecisionHuman(w, authorization) {
		return
	}
	card, err := service.RequestContext(platformUIContext(r), application.RequestDecisionContextCommand{
		Ref: application.ParseDecisionRef(chi.URLParam(r, "ref")), ExpectedVersion: input.ExpectedVersion,
		Text: input.Text, FromAudio: input.FromAudio, Channel: "web", Authorization: authorization,
	})
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, card)
}

// SkipDecision handles POST /api/decisions/{ref}/skip {deck?}: the card goes
// to the back of the deck and the next one comes to the desk. Returns
// {skipped, desk}.
func (a *API) SkipDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	var input struct {
		Deck string `json:"deck,omitempty"`
	}
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	authorization := platformUIAuthorization(r)
	if !requireDecisionHuman(w, authorization) {
		return
	}
	result, err := service.Skip(platformUIContext(r), application.SkipDecisionCommand{
		Ref: application.ParseDecisionRef(chi.URLParam(r, "ref")), Deck: input.Deck, Via: "web", Authorization: authorization,
	})
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, result)
}

// MarkDecision handles POST /api/decisions/{ref}/mark {important}: the
// person's star.
func (a *API) MarkDecision(w http.ResponseWriter, r *http.Request) {
	service, ok := a.decisionService(w)
	if !ok {
		return
	}
	var input struct {
		Important bool `json:"important"`
	}
	if !decodeDecisionRequest(w, r, &input) {
		return
	}
	authorization := platformUIAuthorization(r)
	if !requireDecisionHuman(w, authorization) {
		return
	}
	card, err := service.Mark(platformUIContext(r), application.MarkDecisionCommand{
		Ref: application.ParseDecisionRef(chi.URLParam(r, "ref")), Important: input.Important, Authorization: authorization,
	})
	if err != nil {
		respondApplicationError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, card)
}
