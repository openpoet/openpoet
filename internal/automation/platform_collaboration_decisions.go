package automation

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"time"

	"openpoet/internal/application"
)

// Decision queue capabilities. The owner of a card is always the calling
// client; "agent" names the agent behind it (a client can act for several).
// Field names follow the contract the clients already speak (blocked,
// deadline, link) and both the English and the Portuguese enum values are
// accepted.

const (
	decisionCardTargetDescription = `{} (the card is named in the payload: "ref" is its id or "D-N")`
	decisionCardNotes             = "A card is {id, number, ref:\"D-N\", owner{type,id,agent}, front, question, context, kind, options[{id,label,consequence}], recommended, link, artifact_id, read_minutes, urgency, effort, due_at, overdue, blocks, authorizes, origin_ref, dedupe_key, source, status (queued|on_desk|snoozed|answered|cancelled|declined), allow_custom_answer, version, answers[...], important, skip_count, skipped, context_requestable, awaiting_context, context_request{text, from_audio, channel, requested_by, requested_at, count, delivery, received_at, return_by, reply, returned_at, return_reason}}. "
	decisionEventsNotes           = "Changes are published as events decision.created|updated|presented|snoozed|answered|complemented|cancelled|declined|context_requested|context_received|context_returned|skipped (aggregate decision_card); filter /events with ?filter=decision. and match payload.owner. Only decision.answered is an answer (an answer may carry text and no option_id: the person's own words, never option 1). decision.declined means the person deleted the card and chose not to answer (payload.message): it is not an answer, not your cancellation, authorizes nothing, and the same question must not be asked again automatically (the same dedupe_key is refused). decision.context_requested means the person did NOT decide and needs context (acknowledge with decisions.update received=true, then bring it with decisions.update context/link/artifact_id/context_reply)."
	maxDecisionAutomationPayload  = 32 << 10
)

// flexibleText accepts a JSON string or number ("2" or 2).
type flexibleText string

func (f *flexibleText) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '"' {
		var text string
		if err := json.Unmarshal(data, &text); err != nil {
			return err
		}
		*f = flexibleText(text)
		return nil
	}
	var number json.Number
	if err := json.Unmarshal(data, &number); err != nil {
		return err
	}
	*f = flexibleText(number.String())
	return nil
}

type decisionOptionPayload struct {
	ID          string `json:"id,omitempty" doc:"optional option id (lowercase); options without one are numbered 1..n"`
	Label       string `json:"label" doc:"what the human picks (up to 120 characters)"`
	Consequence string `json:"consequence,omitempty" doc:"what happens if this option is chosen (up to 300)"`
}

type decisionCreatePayload struct {
	Agent             string                  `json:"agent,omitempty" doc:"slug of the agent that owns the card (the client stays the owner)"`
	AgentName         string                  `json:"agent_name,omitempty" doc:"the agent's display name from the client's platform (e.g. João, up to 60); names the agent on every card until a person edits it in OpenPoet"`
	OriginLabel       string                  `json:"origin_label,omitempty" doc:"an origin line the client's platform derives, such as its own task (up to 120); shown with the card's origin, never the asker's free text"`
	Front             string                  `json:"front,omitempty" doc:"front / project the card belongs to (up to 80)"`
	Question          string                  `json:"question" doc:"ONE short question (up to 200 characters)"`
	Context           string                  `json:"context" doc:"self-contained context, 40 to 700 characters: what is at stake first, short lines and - items, without repeating the question"`
	Kind              string                  `json:"kind" doc:"choice|yes_no|open|read (or escolha|sim_nao|aberta|leitura)"`
	Options           []decisionOptionPayload `json:"options,omitempty" doc:"2 to 5 options; required for choice, default Sim/Não for yes_no"`
	Recommended       flexibleText            `json:"recommended,omitempty" doc:"recommended option: its id or its position 1..n"`
	Urgency           string                  `json:"urgency" doc:"now|today|week|whenever (or agora|hoje|semana|quando_der); now needs a deadline within 24h or blocked work, and takes the desk"`
	Effort            string                  `json:"effort" doc:"effort of answering: quick|medium|long (or rapido|medio|longo)"`
	Deadline          string                  `json:"deadline,omitempty" doc:"ISO 8601 date-time with time zone"`
	Blocked           string                  `json:"blocked,omitempty" doc:"what is blocked until the answer (up to 300)"`
	Authorizes        string                  `json:"authorizes,omitempty" doc:"what the answer authorizes, and nothing beyond it (up to 300)"`
	Link              string                  `json:"link,omitempty" doc:"document to read: http(s) URL or /app/ path; required for read cards unless artifact_id is set"`
	ArtifactID        string                  `json:"artifact_id,omitempty" doc:"OpenPoet artifact to read instead of a link"`
	ReadMinutes       int                     `json:"read_minutes,omitempty" doc:"estimated reading time in minutes (0-600)"`
	ProjectID         int64                   `json:"project_id,omitempty" doc:"OpenPoet project the card is about"`
	OriginRef         string                  `json:"origin_ref,omitempty" doc:"where the question comes from (e.g. task:12, session:abc, or a reference of the client)"`
	DedupeKey         string                  `json:"dedupe_key,omitempty" doc:"an open card of this client with the same key is returned instead of a new one (new urgency, deadline, context or blocked are applied); a key whose card the person deleted (status declined) is refused with decision_declined"`
	AllowCustomAnswer *bool                   `json:"allow_custom_answer,omitempty" doc:"default true: the person may answer with their own text instead of an option, on every kind; the answer then has text and no option_id. Send false only for a strict choice"`
}

type decisionRefPayload struct {
	Ref string `json:"ref" doc:"card id or D-N"`
}

type decisionUpdatePayload struct {
	Ref             string  `json:"ref" doc:"card id or D-N"`
	Urgency         *string `json:"urgency,omitempty" doc:"now|today|week|whenever (or agora|hoje|semana|quando_der)"`
	Deadline        *string `json:"deadline,omitempty" doc:"ISO 8601 date-time with time zone; empty string clears it"`
	Context         *string `json:"context,omitempty" doc:"new context, 40 to 700 characters"`
	Blocked         *string `json:"blocked,omitempty" doc:"what is blocked; empty string clears it"`
	Link            *string `json:"link,omitempty" doc:"document to read: http(s) URL or /app/ path; empty string clears it"`
	ArtifactID      *string `json:"artifact_id,omitempty" doc:"OpenPoet artifact to read; empty string clears it"`
	ContextReply    *string `json:"context_reply,omitempty" doc:"short answer to the person's context request (up to 700), shown on top of the card when it comes back"`
	Received        bool    `json:"received,omitempty" doc:"acknowledge the person's context request: the card then waits up to 24 hours (without it, 30 minutes)"`
	Hold            bool    `json:"hold,omitempty" doc:"keep a card that waits for context waiting while you update it (by default new context, link, artifact_id or context_reply send it back to the queue)"`
	ExpectedVersion *int64  `json:"expected_version,omitempty" doc:"refuse the update if the card is no longer at this version"`
}

type decisionCancelPayload struct {
	Ref    string `json:"ref" doc:"card id or D-N"`
	Reason string `json:"reason" doc:"why the card is cancelled (up to 300)"`
}

type decisionListPayload struct {
	Agent     string   `json:"agent,omitempty" doc:"only cards of this agent"`
	AllOwners bool     `json:"all_owners,omitempty" doc:"list the cards of every owner (supervision); default: only this client's cards"`
	Status    []string `json:"status,omitempty" doc:"open (default), queued, on_desk, snoozed, answered, cancelled, declined"`
	OriginRef string   `json:"origin_ref,omitempty" doc:"only cards with this origin_ref"`
	DedupeKey string   `json:"dedupe_key,omitempty" doc:"only cards with this dedupe_key"`
	Effort    string   `json:"effort,omitempty" doc:"only cards of this effort (quick for the 'rápidas' filter)"`
	Deck      string   `json:"deck,omitempty" doc:"only cards of this deck: all, urgent, quick, important, waiting, skipped or front:<name>"`
	Limit     int      `json:"limit,omitempty" doc:"at most this many cards (default and maximum 500)"`
}

type decisionNextPayload struct {
	Deck   string `json:"deck,omitempty" doc:"deck the next card comes from: all (default), urgent, quick, important or front:<name>"`
	Effort string `json:"effort,omitempty" doc:"quick for 'rápidas': only cards of that effort come to the desk"`
	Via    string `json:"via,omitempty" doc:"channel that shows the card (web, whatsapp)"`
}

type decisionOpenPayload struct {
	Ref string `json:"ref" doc:"card id or D-N to put on the desk"`
	Via string `json:"via,omitempty" doc:"channel that shows the card (web, whatsapp)"`
}

type decisionSnoozePayload struct {
	Ref     string `json:"ref,omitempty" doc:"card id or D-N; default: the card on the desk"`
	Until   string `json:"until,omitempty" doc:"ISO 8601 date-time with time zone; default: 4 hours from now (at most 30 days)"`
	Minutes int    `json:"minutes,omitempty" doc:"snooze for this many minutes instead of until"`
}

type decisionAnswerPayload struct {
	Ref             string       `json:"ref,omitempty" doc:"card id or D-N; default: the card on the desk"`
	Option          flexibleText `json:"option,omitempty" doc:"chosen option: its id or its position 1..n"`
	Text            string       `json:"text,omitempty" doc:"free text: the answer itself ('Outro / vou explicar'), or a comment on the option"`
	FromAudio       bool         `json:"from_audio,omitempty" doc:"text is a transcription of audio (only the transcription is stored)"`
	Channel         string       `json:"channel,omitempty" doc:"where the human answered (web, whatsapp, api)"`
	ExpectedVersion *int64       `json:"expected_version,omitempty" doc:"refuse the answer if the card is no longer at this version"`
}

type decisionComplementPayload struct {
	Ref       string `json:"ref" doc:"card id or D-N of the answered card"`
	Text      string `json:"text" doc:"complement to the answer (up to 10 minutes after it)"`
	FromAudio bool   `json:"from_audio,omitempty" doc:"text is a transcription of audio"`
	Channel   string `json:"channel,omitempty" doc:"where the human answered (web, whatsapp, api)"`
}

type decisionRequestContextPayload struct {
	Ref             string `json:"ref,omitempty" doc:"card id or D-N; default: the card on the desk"`
	Text            string `json:"text" doc:"what is missing: a question, a link, information (up to 4000)"`
	FromAudio       bool   `json:"from_audio,omitempty" doc:"text is a transcription of audio"`
	Channel         string `json:"channel,omitempty" doc:"where the human asked (web, whatsapp, api)"`
	ExpectedVersion *int64 `json:"expected_version,omitempty" doc:"refuse the request if the card is no longer at this version"`
}

type decisionSkipPayload struct {
	Ref  string `json:"ref,omitempty" doc:"card id or D-N; default: the card on the desk"`
	Deck string `json:"deck,omitempty" doc:"deck the next card comes from: all (default), urgent, quick, important or front:<name>"`
	Via  string `json:"via,omitempty" doc:"channel that shows the next card (web, whatsapp)"`
}

type decisionMarkPayload struct {
	Ref       string `json:"ref" doc:"card id or D-N"`
	Important bool   `json:"important" doc:"true stars the card (deck important), false clears it"`
}

func decisionCollaborationDefinitions() []PlatformCapabilityDefinition {
	read := func(name string, prototype any, example, notes string) PlatformCapabilityDefinition {
		return withPayloadSchema(collaborationReadCapability(name, "decision_queue", "decisions:read"), decisionCardTargetDescription, prototype, example, notes)
	}
	write := func(name, scope string, prototype any, example, notes string) PlatformCapabilityDefinition {
		return withPayloadSchema(collaborationPayloadLimit(collaborationWriteCapability(name, "decision_queue", scope), maxDecisionAutomationPayload),
			decisionCardTargetDescription, prototype, example, notes)
	}
	return []PlatformCapabilityDefinition{
		write("decisions.create", "decisions:write", decisionCreatePayload{},
			`{"agent":"assistant","front":"Casa","question":"Aprovo o orçamento B?","context":"Três orçamentos; B é 12% mais caro mas inclui impermeabilização e começa dia 15.","kind":"escolha","options":[{"label":"Orçamento A","consequence":"mais barato"},{"label":"Orçamento B","consequence":"obra dia 15"}],"recommended":2,"urgency":"hoje","effort":"rapido","deadline":"2026-12-10T18:00:00-03:00","blocked":"agenda do pedreiro","origin_ref":"task:12","dedupe_key":"reforma-orcamento"}`,
			"Returns {card, created, position}. "+decisionCardNotes+decisionEventsNotes),
		write("decisions.update", "decisions:write", decisionUpdatePayload{}, `{"ref":"D-12","urgency":"agora","blocked":"obra parada"}`,
			"Owner only. Returns the card. "+decisionCardNotes),
		write("decisions.cancel", "decisions:write", decisionCancelPayload{}, `{"ref":"D-12","reason":"resolvido por outro caminho"}`,
			"Owner only. Returns the card. "+decisionCardNotes),
		read("decisions.get", decisionRefPayload{}, `{"ref":"D-12"}`, "Returns the card with its answers. "+decisionCardNotes),
		read("decisions.list", decisionListPayload{}, `{"agent":"assistant"}`,
			"Returns {cards} in queue order (the card on the desk first). "+decisionCardNotes),
		read("decisions.desk", nil, "", "Returns {card, counts{open,queued,quick,snoozed,now,on_desk}}: the card on the desk (null when none). Changes nothing."),
		write("decisions.next", "decisions:answer", decisionNextPayload{}, `{"effort":"rapido","via":"whatsapp"}`,
			"'próxima' / 'rápidas': keeps the card on the desk or brings up the head of the queue. Returns the desk."),
		write("decisions.open", "decisions:answer", decisionOpenPayload{}, `{"ref":"D-12","via":"whatsapp"}`,
			"'D-N': puts that card on the desk; the card there goes back to the queue. Returns the desk."),
		write("decisions.snooze", "decisions:answer", decisionSnoozePayload{}, `{"minutes":120}`,
			"'depois': takes the card out of the queue until a time. Returns the card."),
		write("decisions.answer", "decisions:answer", decisionAnswerPayload{}, `{"ref":"D-12","option":2,"channel":"whatsapp"}`,
			"The one answer of a card (a second one is refused with decision_already_answered). Returns the card. "+decisionEventsNotes),
		write("decisions.complement", "decisions:answer", decisionComplementPayload{}, `{"ref":"D-12","text":"e avise o pedreiro"}`,
			"Adds text to the answer, up to 10 minutes after it. Returns the card."),
		write("decisions.request_context", "decisions:answer", decisionRequestContextPayload{}, `{"ref":"D-12","text":"me manda o link do console de faturamento","channel":"whatsapp"}`,
			"'preciso de mais contexto': NOT an answer. The card leaves the queue (status snoozed, awaiting_context) and the owner gets decision.context_requested; it comes back when the owner updates it, or after 30 minutes without an acknowledgement, or 24 hours after one. Returns the card."),
		write("decisions.skip", "decisions:answer", decisionSkipPayload{}, `{"deck":"urgent","via":"whatsapp"}`,
			"'pular': the card goes to the back of the deck (an urgent one comes back after the next 3 cards) and the next card comes to the desk. Returns {skipped, desk}."),
		write("decisions.mark", "decisions:answer", decisionMarkPayload{}, `{"ref":"D-12","important":true}`,
			"Stars a card as important (deck important) or clears the star. Returns the card."),
	}
}

type decisionCollaborationExecutor struct {
	service *application.DecisionService
}

func (e *decisionCollaborationExecutor) Validate(_ context.Context, input PlatformExecutionInput) (PlatformValidatedCommand, error) {
	if e == nil || e.service == nil {
		return nil, platformFailure("decision_queue_unavailable", "the decision queue is unavailable", true)
	}
	if _, err := decodeCollaborationTarget(input.Target); err != nil {
		return nil, err
	}
	command := func(preview map[string]any, run func(context.Context, application.ActionAuthorization) (any, error)) (PlatformValidatedCommand, error) {
		return &collaborationValidatedCommand{preview: collaborationPreview(input.Handler, preview), execute: run}, nil
	}
	switch input.Handler {
	case "decisions.create":
		var payload decisionCreatePayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		deadline, err := decisionDeadline(payload.Deadline, "deadline")
		if err != nil {
			return nil, err
		}
		options := make([]application.DecisionOptionInput, len(payload.Options))
		for i, option := range payload.Options {
			options[i] = application.DecisionOptionInput{ID: option.ID, Label: option.Label, Consequence: option.Consequence}
		}
		var projectID *int64
		if payload.ProjectID > 0 {
			projectID = &payload.ProjectID
		}
		return command(map[string]any{"question": payload.Question, "urgency": payload.Urgency}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return e.service.Create(ctx, application.CreateDecisionCommand{
				Owner:     decisionOwnerFor(authorization, payload.Agent),
				ProjectID: projectID, Front: payload.Front, Question: payload.Question, Context: payload.Context,
				Kind: payload.Kind, Options: options, Recommended: string(payload.Recommended), Link: payload.Link,
				ArtifactID: payload.ArtifactID, ReadMinutes: payload.ReadMinutes, Urgency: payload.Urgency, Effort: payload.Effort,
				DueAt: deadline, Blocks: payload.Blocked, Authorizes: payload.Authorizes, OriginRef: payload.OriginRef,
				DedupeKey: payload.DedupeKey, Source: "automation", AgentName: payload.AgentName, OriginLabel: payload.OriginLabel, AllowCustomAnswer: payload.AllowCustomAnswer,
				Authorization: authorization,
			})
		})
	case "decisions.update":
		var payload decisionUpdatePayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		ref, err := requiredDecisionRef(payload.Ref)
		if err != nil {
			return nil, err
		}
		update := application.UpdateDecisionCommand{
			Ref: ref, ExpectedVersion: payload.ExpectedVersion, Urgency: payload.Urgency, Context: payload.Context, Blocks: payload.Blocked,
			Link: payload.Link, ArtifactID: payload.ArtifactID, ContextReply: payload.ContextReply, Received: payload.Received, Hold: payload.Hold,
		}
		if payload.Deadline != nil {
			if strings.TrimSpace(*payload.Deadline) == "" {
				update.ClearDueAt = true
			} else if update.DueAt, err = decisionDeadline(*payload.Deadline, "deadline"); err != nil {
				return nil, err
			}
		}
		return command(map[string]any{"ref": payload.Ref}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			update.Authorization = authorization
			return e.service.Update(ctx, update)
		})
	case "decisions.cancel":
		var payload decisionCancelPayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		ref, err := requiredDecisionRef(payload.Ref)
		if err != nil {
			return nil, err
		}
		return command(map[string]any{"ref": payload.Ref}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return e.service.Cancel(ctx, application.CancelDecisionCommand{Ref: ref, Reason: payload.Reason, Authorization: authorization})
		})
	case "decisions.get":
		var payload decisionRefPayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		ref, err := requiredDecisionRef(payload.Ref)
		if err != nil {
			return nil, err
		}
		return command(map[string]any{"ref": payload.Ref}, func(ctx context.Context, _ application.ActionAuthorization) (any, error) {
			return e.service.Get(ctx, ref)
		})
	case "decisions.list":
		var payload decisionListPayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		return command(map[string]any{"all_owners": payload.AllOwners}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			query := application.DecisionListQuery{
				Statuses: payload.Status, OwnerAgent: strings.ToLower(strings.TrimSpace(payload.Agent)), OriginRef: payload.OriginRef,
				DedupeKey: payload.DedupeKey, Effort: payload.Effort, Deck: payload.Deck, Limit: payload.Limit,
			}
			if !payload.AllOwners {
				owner := decisionOwnerFor(authorization, "")
				query.OwnerType, query.OwnerID = owner.Type, owner.ID
			}
			cards, err := e.service.List(ctx, query)
			if err != nil {
				return nil, err
			}
			return map[string]any{"cards": cards}, nil
		})
	case "decisions.desk":
		if err := requireEmptyCollaborationPayload(input.Payload); err != nil {
			return nil, err
		}
		return command(nil, func(ctx context.Context, _ application.ActionAuthorization) (any, error) {
			return e.service.Desk(ctx)
		})
	case "decisions.next":
		var payload decisionNextPayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		return command(map[string]any{"effort": payload.Effort, "deck": payload.Deck}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return e.service.Next(ctx, application.NextDecisionCommand{Effort: payload.Effort, Deck: payload.Deck, Via: payload.Via, Authorization: authorization})
		})
	case "decisions.open":
		var payload decisionOpenPayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		ref, err := requiredDecisionRef(payload.Ref)
		if err != nil {
			return nil, err
		}
		return command(map[string]any{"ref": payload.Ref}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return e.service.Open(ctx, application.OpenDecisionCommand{Ref: ref, Via: payload.Via, Authorization: authorization})
		})
	case "decisions.snooze":
		var payload decisionSnoozePayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		until, err := decisionDeadline(payload.Until, "until")
		if err != nil {
			return nil, err
		}
		if payload.Minutes < 0 || (payload.Minutes > 0 && until != nil) {
			return nil, platformFailure("platform_payload_invalid", "send until or a positive minutes, not both", false)
		}
		return command(map[string]any{"ref": payload.Ref}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			if payload.Minutes > 0 {
				t := time.Now().Add(time.Duration(payload.Minutes) * time.Minute)
				until = &t
			}
			return e.service.Snooze(ctx, application.SnoozeDecisionCommand{Ref: application.ParseDecisionRef(payload.Ref), Until: until, Authorization: authorization})
		})
	case "decisions.answer":
		var payload decisionAnswerPayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		return command(map[string]any{"ref": payload.Ref, "option": string(payload.Option)}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return e.service.Answer(ctx, application.AnswerDecisionCommand{
				Ref: application.ParseDecisionRef(payload.Ref), ExpectedVersion: payload.ExpectedVersion, OptionID: string(payload.Option),
				Text: payload.Text, FromAudio: payload.FromAudio, Channel: payload.Channel, Authorization: authorization,
			})
		})
	case "decisions.complement":
		var payload decisionComplementPayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		ref, err := requiredDecisionRef(payload.Ref)
		if err != nil {
			return nil, err
		}
		return command(map[string]any{"ref": payload.Ref}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return e.service.Complement(ctx, application.ComplementDecisionCommand{
				Ref: ref, Text: payload.Text, FromAudio: payload.FromAudio, Channel: payload.Channel, Authorization: authorization,
			})
		})
	case "decisions.request_context":
		var payload decisionRequestContextPayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		return command(map[string]any{"ref": payload.Ref}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return e.service.RequestContext(ctx, application.RequestDecisionContextCommand{
				Ref: application.ParseDecisionRef(payload.Ref), ExpectedVersion: payload.ExpectedVersion, Text: payload.Text,
				FromAudio: payload.FromAudio, Channel: payload.Channel, Authorization: authorization,
			})
		})
	case "decisions.skip":
		var payload decisionSkipPayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		return command(map[string]any{"ref": payload.Ref, "deck": payload.Deck}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return e.service.Skip(ctx, application.SkipDecisionCommand{
				Ref: application.ParseDecisionRef(payload.Ref), Deck: payload.Deck, Via: payload.Via, Authorization: authorization,
			})
		})
	case "decisions.mark":
		var payload decisionMarkPayload
		if err := decodeCollaborationPayload(input.Payload, &payload); err != nil {
			return nil, err
		}
		ref, err := requiredDecisionRef(payload.Ref)
		if err != nil {
			return nil, err
		}
		return command(map[string]any{"ref": payload.Ref, "important": payload.Important}, func(ctx context.Context, authorization application.ActionAuthorization) (any, error) {
			return e.service.Mark(ctx, application.MarkDecisionCommand{Ref: ref, Important: payload.Important, Authorization: authorization})
		})
	}
	return nil, platformFailure("platform_handler_unsupported", "the decision capability handler is unsupported", false)
}

// decisionOwnerFor makes the calling principal the owner of a card.
func decisionOwnerFor(authorization application.ActionAuthorization, agent string) application.DecisionOwner {
	ownerType := strings.TrimSpace(authorization.Actor.Type)
	switch ownerType {
	case application.DecisionOwnerSession, application.DecisionOwnerUser, application.DecisionOwnerAutomationClient:
	default:
		ownerType = application.DecisionOwnerAutomationClient
	}
	return application.DecisionOwner{Type: ownerType, ID: strings.TrimSpace(authorization.Actor.ID), Agent: agent}
}

func requiredDecisionRef(value string) (application.DecisionRef, error) {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > maxCollaborationIDRunes {
		return application.DecisionRef{}, platformFailure("platform_payload_invalid", "ref (card id or D-N) is required", false)
	}
	return application.ParseDecisionRef(value), nil
}

// decisionDeadline parses an ISO 8601 date-time that carries a time zone.
func decisionDeadline(value, field string) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil, platformFailure("platform_payload_invalid", field+" must be an ISO 8601 date-time with time zone (e.g. 2026-12-10T18:00:00-03:00)", false)
	}
	return &parsed, nil
}
