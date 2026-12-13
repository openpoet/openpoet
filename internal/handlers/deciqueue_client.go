package handlers

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/deciqueue"
	"openpoet/internal/secretvalue"
)

// OpenPoet as a client of the DeciQueue app (contract v1, package
// deciqueue). The person creates a link in the app and pastes it in
// Settings; each connection then runs one loop that sends the open cards,
// their order and every change, reads the person's actions from the mailbox
// and applies them to the decision queue. Nothing reaches OpenPoet from
// outside: the loop only makes outgoing requests to the relay.

const (
	deciqueueWait       = 20 * time.Second
	deciqueueResync     = 30 * time.Second
	deciqueueMaxBackoff = 2 * time.Minute
	deciqueueComplement = 10 * time.Minute
)

const (
	// deciqueueChannel is the channel the decision queue records for answers from the app.
	deciqueueChannel = "app"
	// deciqueueMaxSnoozeMinutes is the longest snooze the contract allows (30 days).
	deciqueueMaxSnoozeMinutes = 30 * 24 * 60
	// deciqueueOpRetention is how long the op_id ledger remembers a result.
	deciqueueOpRetention = 30 * 24 * time.Hour
)

// dqErrorOf maps an application error to a status and a contract error code.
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

var deciqueueActions = []string{"answer", "complement", "request_context", "snooze", "skip", "mark", "open", "open_link", "presented", "decline"}

type deciqueueState struct {
	mu    sync.Mutex
	loops map[string]*deciqueueLoop
	http  *http.Client
}

type deciqueueLoop struct {
	cancel context.CancelFunc
	kick   chan struct{}
}

type deciqueueSecret struct {
	Key   string `json:"key"`
	Token string `json:"token"`
}

func (a *API) deciqueue() *deciqueueState {
	a.deciqueueOnce.Do(func() {
		a.deciqueueState = &deciqueueState{loops: map[string]*deciqueueLoop{}, http: &http.Client{Timeout: deciqueueWait + 15*time.Second}}
	})
	return a.deciqueueState
}

func (a *API) deciqueueDecisions() *application.DecisionService {
	services, ok := a.platformApplicationServices()
	if !ok || services == nil {
		return nil
	}
	return services.Collaboration.Decisions
}

// StartDeciQueue starts a loop for every active connection. Call it once the
// platform services are configured.
func (a *API) StartDeciQueue(ctx context.Context) {
	connections, err := a.db.ListDeciQueueConnections(ctx)
	if err != nil {
		log.Printf("[DeciQueue] could not list connections: %v", err)
		return
	}
	for _, c := range connections {
		if c.Status == "active" {
			a.startDeciQueueLoop(c.ID)
		}
	}
}

// deciqueueNotify wakes every loop when a decision card changes, so the app
// sees it at once instead of at the next resync.
func (a *API) deciqueueNotify(_ context.Context, _ application.DecisionChange) {
	state := a.deciqueue()
	state.mu.Lock()
	defer state.mu.Unlock()
	for _, loop := range state.loops {
		select {
		case loop.kick <- struct{}{}:
		default:
		}
	}
}

func (a *API) startDeciQueueLoop(id string) {
	state := a.deciqueue()
	state.mu.Lock()
	defer state.mu.Unlock()
	if _, running := state.loops[id]; running {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	loop := &deciqueueLoop{cancel: cancel, kick: make(chan struct{}, 1)}
	state.loops[id] = loop
	go func() {
		a.runDeciQueue(ctx, id, loop.kick)
		state.mu.Lock()
		if state.loops[id] == loop {
			delete(state.loops, id)
		}
		state.mu.Unlock()
	}()
}

func (a *API) stopDeciQueueLoop(id string) {
	state := a.deciqueue()
	state.mu.Lock()
	defer state.mu.Unlock()
	if loop := state.loops[id]; loop != nil {
		loop.cancel()
		delete(state.loops, id)
	}
}

func (a *API) deciqueueMailbox(c *database.DeciQueueConnection) (*deciqueue.Mailbox, error) {
	plain, err := secretvalue.Resolve(c.Secret, a.encryptor.Decrypt)
	if err != nil {
		return nil, err
	}
	var secret deciqueueSecret
	if err := json.Unmarshal([]byte(plain), &secret); err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(secret.Key)
	if err != nil || len(key) != 32 {
		return nil, errors.New("stored key is invalid")
	}
	return &deciqueue.Mailbox{Relay: c.Relay, ID: c.Mailbox, Key: key, Token: secret.Token, HTTP: a.deciqueue().http}, nil
}

type deciqueueBatch struct {
	envelopes []deciqueue.Envelope
	last      int64
	err       error
}

func (a *API) runDeciQueue(ctx context.Context, id string, kick <-chan struct{}) {
	conn, err := a.db.GetDeciQueueConnection(ctx, id)
	if err != nil {
		log.Printf("[DeciQueue] connection %s: %v", id, err)
		return
	}
	mailbox, err := a.deciqueueMailbox(conn)
	if err != nil {
		log.Printf("[DeciQueue] connection %s: cannot open its secret: %v", id, err)
		_ = a.db.SaveDeciQueueProgress(ctx, id, conn.LastSeq, "cannot open the stored secret", time.Time{})
		return
	}
	sync := &deciqueueSync{api: a, conn: conn, mailbox: mailbox, digest: conn.QueueDigest}
	if err := mailbox.Send(ctx, deciqueue.TypeHello, deciqueue.Hello{Name: "OpenPoet", Contract: 1, Actions: deciqueueActions}); err != nil {
		if a.deciqueueEnded(ctx, id, err) {
			return
		}
	}

	batches := make(chan deciqueueBatch)
	go func() {
		seq := conn.LastSeq
		backoff := time.Second
		for ctx.Err() == nil {
			envelopes, last, err := mailbox.Receive(ctx, seq, deciqueueWait)
			if err == nil {
				backoff = time.Second
				seq = last
			}
			select {
			case batches <- deciqueueBatch{envelopes: envelopes, last: last, err: err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				var gone *deciqueue.RelayError
				if errors.As(err, &gone) && gone.Gone() {
					return
				}
				select {
				case <-time.After(backoff):
				case <-ctx.Done():
					return
				}
				backoff = min(backoff*2, deciqueueMaxBackoff)
			}
		}
	}()

	ticker := time.NewTicker(deciqueueResync)
	defer ticker.Stop()
	sync.run(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
			sync.run(ctx)
		case <-ticker.C:
			sync.run(ctx)
		case batch := <-batches:
			if batch.err != nil {
				if a.deciqueueEnded(ctx, id, batch.err) {
					return
				}
				_ = a.db.SaveDeciQueueProgress(ctx, id, 0, batch.err.Error(), time.Time{})
				continue
			}
			for _, envelope := range batch.envelopes {
				if envelope.Type == deciqueue.TypeAction {
					sync.handleAction(ctx, envelope.Body)
				}
			}
			if len(batch.envelopes) > 0 || batch.last > conn.LastSeq {
				_ = mailbox.Ack(ctx, batch.last)
			}
			conn.LastSeq = batch.last
			_ = a.db.SaveDeciQueueProgress(ctx, id, batch.last, "", time.Now())
			if len(batch.envelopes) > 0 {
				sync.run(ctx)
			}
		}
	}
}

// deciqueueEnded ends the connection when the relay says the mailbox is gone.
func (a *API) deciqueueEnded(ctx context.Context, id string, err error) bool {
	var relayErr *deciqueue.RelayError
	if errors.As(err, &relayErr) && relayErr.Gone() {
		_ = a.db.EndDeciQueueConnection(ctx, id, "the app ended the connection", time.Now())
		log.Printf("[DeciQueue] connection %s ended by the app", id)
		return true
	}
	return false
}

// deciqueueSync sends one connection what changed since the last send.
type deciqueueSync struct {
	api     *API
	conn    *database.DeciQueueConnection
	mailbox *deciqueue.Mailbox
	digest  string
	// origins is the origin each card was last sent with in this run of
	// OpenPoet: a card goes again when it changes (a session renamed, an agent
	// named) even at the same version, and once after a restart.
	origins map[string]string
}

func (s *deciqueueSync) run(ctx context.Context) {
	service := s.api.deciqueueDecisions()
	if service == nil {
		return
	}
	views, err := service.List(ctx, application.DecisionListQuery{Statuses: []string{"queued", "on_desk", "snoozed"}, Limit: 500})
	if err != nil {
		return
	}
	sent, err := s.api.db.ListDeciQueueSent(ctx, s.conn.ID)
	if err != nil {
		return
	}
	known := map[string]database.DeciQueueSent{}
	for _, item := range sent {
		known[item.CardID] = item
	}
	open := map[string]bool{}
	for _, view := range views {
		open[view.ID] = true
		card := s.api.deciqueueCardOf(ctx, view)
		origin, _ := json.Marshal(card.Origin)
		if prev, ok := known[view.ID]; ok && !prev.Gone && prev.Version >= view.Version && s.origins[view.ID] == string(origin) {
			continue
		}
		if err := s.mailbox.Send(ctx, deciqueue.TypeCard, card); err != nil {
			return
		}
		_ = s.api.db.MarkDeciQueueSent(ctx, s.conn.ID, view.ID, view.Version, false)
		if s.origins == nil {
			s.origins = map[string]string{}
		}
		s.origins[view.ID] = string(origin)
	}
	for _, item := range sent {
		if item.Gone || open[item.CardID] {
			continue
		}
		reason := "closed"
		if view, err := service.Get(ctx, application.DecisionRef{ID: item.CardID}); err == nil {
			reason = view.Status
			if view.CancelReason != "" {
				reason = view.Status + ": " + view.CancelReason
			}
		}
		if err := s.mailbox.Send(ctx, deciqueue.TypeCardGone, deciqueue.CardGone{ID: item.CardID, Reason: reason}); err != nil {
			return
		}
		_ = s.api.db.MarkDeciQueueSent(ctx, s.conn.ID, item.CardID, item.Version, true)
	}
	queue := s.api.deciqueueQueue(ctx, service, views)
	raw, _ := json.Marshal(queue)
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])
	if digest == s.digest {
		return
	}
	if err := s.mailbox.Send(ctx, deciqueue.TypeQueue, queue); err != nil {
		return
	}
	s.digest = digest
	_ = s.api.db.SaveDeciQueueQueueDigest(ctx, s.conn.ID, digest)
}

func deciqueueStatus(view application.DecisionCardView) string {
	switch view.Status {
	case "queued":
		return "open"
	case "snoozed":
		if view.AwaitingContext {
			return "awaiting_context"
		}
		return "snoozed"
	default: // on_desk, answered, cancelled
		return view.Status
	}
}

// deciqueueCardOf maps a decision card onto contract §4.2.
func (a *API) deciqueueCardOf(ctx context.Context, view application.DecisionCardView) deciqueue.Card {
	card := deciqueue.Card{
		ID: view.ID, Ref: view.Ref, Owner: view.Owner.Agent, Front: view.Front, Question: view.Question,
		Context: view.Context, Kind: view.Kind, Options: make([]deciqueue.CardOption, 0, len(view.Options)),
		Urgency: view.Urgency, Effort: view.Effort, DueAt: view.DueAt, Overdue: view.Overdue,
		Blocks: view.Blocks, Authorizes: view.Authorizes, Important: view.Important, Skipped: view.Skipped,
		Status: deciqueueStatus(view), SnoozedUntil: view.SnoozedUntil, CanRequestContext: view.ContextRequestable,
		CustomAnswer: view.AllowCustomAnswer,
		Answers:      make([]deciqueue.CardAnswer, 0, len(view.Answers)), Version: view.Version,
	}
	// Who asks, as a name: the agent, else the project. Never an id (the
	// session's id used to show here).
	card.Origin = a.deciqueueOriginOf(ctx, view)
	card.Owner = card.Origin.Agent
	if card.Owner == "" {
		card.Owner = card.Origin.Project
	}
	for _, o := range view.Options {
		card.Options = append(card.Options, deciqueue.CardOption{ID: o.ID, Label: o.Label, Consequence: o.Consequence, Recommended: o.ID == view.Recommended})
	}
	card.Link = a.deciqueueLinkOf(ctx, view)
	if r := view.ContextRequest; r != nil {
		state := "sent"
		switch {
		case r.ReturnedAt != nil:
			state = "answered"
		case r.ReceivedAt != nil:
			state = "received"
		}
		at := r.RequestedAt
		card.ContextRequest = &deciqueue.ContextRequest{Text: r.Text, At: &at, State: state, Reply: r.Reply}
	}
	for _, ans := range view.Answers {
		card.Answers = append(card.Answers, deciqueue.CardAnswer{
			OptionID: ans.OptionID, OptionLabel: ans.OptionLabel, Text: ans.Text, FromAudio: ans.FromAudio, Channel: ans.Channel, At: ans.CreatedAt,
		})
	}
	if view.Status == "answered" && view.ClosedAt != nil {
		until := view.ClosedAt.Add(deciqueueComplement)
		if time.Now().Before(until) {
			card.ComplementUntil = &until
		}
	}
	return card
}

// deciqueueLinkOf is the card's link as the phone opens it: always an
// absolute http(s) URL, or no link at all (a button that opens nothing is
// worse than none). A link a client stored absolute stays as it is; an
// OpenPoet path goes on the public base URL. An OpenPoet artifact, by
// artifact_id or by its own URL, is protected and can be read once without
// signing in (open_link).
func (a *API) deciqueueLinkOf(ctx context.Context, view application.DecisionCardView) *deciqueue.CardLink {
	links := a.Links()
	if id := a.deciqueueArtifactOf(ctx, view); id != "" {
		target := links.Absolute(ctx, "/app/artifact/"+id)
		if target == "" {
			target = deciqueueWebURL(view.Link)
		}
		if target == "" {
			return nil
		}
		return &deciqueue.CardLink{URL: target, Label: "Artifact", ReadMinutes: view.ReadMinutes, Protected: true}
	}
	if view.Link == "" {
		return nil
	}
	target := deciqueueWebURL(view.Link)
	if target == "" {
		target = links.Absolute(ctx, view.Link)
	}
	if target == "" {
		log.Printf("[DeciQueue] %s: link %q cannot be opened on the phone (no public base URL for a path); sent without it", view.Ref, view.Link)
		return nil
	}
	// Only artifacts open through a one-time URL (open_link); another page
	// opens as it is, in the phone's browser.
	return &deciqueue.CardLink{URL: target, ReadMinutes: view.ReadMinutes}
}

// deciqueueWebURL returns link when it is an absolute http(s) URL.
func deciqueueWebURL(link string) string {
	parsed, err := url.Parse(strings.TrimSpace(link))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return ""
	}
	return parsed.String()
}

// deciqueueArtifactOf is the OpenPoet artifact a card asks to read: its
// artifact_id, or the id in a link to this OpenPoet's artifact viewer
// (/app/artifact/<id>, as a path or on the public host).
func (a *API) deciqueueArtifactOf(ctx context.Context, view application.DecisionCardView) string {
	if view.ArtifactID != "" {
		return view.ArtifactID
	}
	parsed, err := url.Parse(strings.TrimSpace(view.Link))
	if err != nil || view.Link == "" {
		return ""
	}
	if parsed.Host != "" {
		host := a.Links().PublicHost(ctx)
		if host == "" || !strings.EqualFold(parsed.Hostname(), host) {
			return ""
		}
	}
	id, ok := strings.CutPrefix(parsed.Path, "/app/artifact/")
	if !ok || id == "" || strings.Contains(id, "/") {
		return ""
	}
	return id
}

// deciqueueQueue is contract §4.4: the open cards in the order the desk
// takes them (the card on the desk, then the queue with the cards skipped in
// this round last), the decks and the counters.
func (a *API) deciqueueQueue(ctx context.Context, service *application.DecisionService, views []application.DecisionCardView) deciqueue.Queue {
	queue := deciqueue.Queue{Order: []string{}, Decks: []deciqueue.QueueDeck{}, Counts: map[string]int{}}
	var fresh, skipped []string
	for _, view := range views {
		switch {
		case view.Status == "on_desk":
			queue.OnDesk = view.ID
		case view.Status == "queued" && view.Skipped:
			skipped = append(skipped, view.ID)
		case view.Status == "queued":
			fresh = append(fresh, view.ID)
		}
	}
	if queue.OnDesk != "" {
		queue.Order = append(queue.Order, queue.OnDesk)
	}
	queue.Order = append(append(queue.Order, fresh...), skipped...)
	desk, err := service.Desk(ctx)
	if err != nil || desk == nil {
		return queue
	}
	for _, d := range desk.Decks {
		queue.Decks = append(queue.Decks, deciqueue.QueueDeck{ID: d.ID, Label: d.Label, Count: d.Count, Flow: d.Flow})
	}
	raw, _ := json.Marshal(desk.Counts)
	_ = json.Unmarshal(raw, &queue.Counts)
	return queue
}

func deciqueueAuthorization(connID string) application.ActionAuthorization {
	return application.ActionAuthorization{
		Actor:  application.Actor{Type: "user", ID: "deciqueue:" + connID},
		Reason: "DeciQueue app", Approved: true, ApprovedBy: "deciqueue:" + connID,
	}
}

// handleAction applies one action and sends its result. A repeated op_id
// gets the first result again (the dq_ops ledger).
func (s *deciqueueSync) handleAction(ctx context.Context, body json.RawMessage) {
	var action deciqueue.Action
	if err := json.Unmarshal(body, &action); err != nil {
		return
	}
	action.OpID = strings.TrimSpace(action.OpID)
	if action.OpID == "" || len(action.OpID) > 100 {
		return
	}
	key := "deciqueue:" + s.conn.ID + ":" + action.OpID
	stored, claimed, err := s.api.db.ClaimDQOp(ctx, database.DQOp{OpID: key, DeviceID: s.conn.ID, CardID: action.CardID, Action: action.Action})
	if err != nil {
		return
	}
	if !claimed {
		if stored.Status != 0 {
			var result deciqueue.Result
			if json.Unmarshal([]byte(stored.Response), &result) == nil {
				_ = s.mailbox.Send(ctx, deciqueue.TypeResult, result)
			}
		}
		return
	}
	result, internal := s.apply(ctx, action)
	if internal {
		// Not the app's fault: forget the op_id so a retry runs it again.
		_ = s.api.db.ReleaseDQOp(ctx, key)
		return
	}
	raw, _ := json.Marshal(result)
	status := http.StatusOK
	if !result.OK {
		status = http.StatusUnprocessableEntity
	}
	_ = s.api.db.FinishDQOp(ctx, key, status, string(raw))
	_ = s.mailbox.Send(ctx, deciqueue.TypeResult, result)
}

func deciqueueFail(op, code, message string) deciqueue.Result {
	return deciqueue.Result{OpID: op, OK: false, Error: &deciqueue.ResultError{Code: code, Message: message}}
}

func (s *deciqueueSync) apply(ctx context.Context, action deciqueue.Action) (deciqueue.Result, bool) {
	service := s.api.deciqueueDecisions()
	if service == nil {
		return deciqueue.Result{}, true
	}
	auth := deciqueueAuthorization(s.conn.ID)
	op := action.OpID
	text := ""
	if action.Text != nil {
		text = strings.TrimSpace(*action.Text)
	}
	fromAudio := action.FromAudio != nil && *action.FromAudio
	ref := application.DecisionRef{ID: action.CardID}

	var current *application.DecisionCardView
	if action.CardID != "" {
		view, err := service.Get(ctx, ref)
		if err != nil {
			return s.failure(op, err)
		}
		current = view
	}
	need := func() (deciqueue.Result, bool, bool) {
		if current == nil {
			r, internal := deciqueueFail(op, "invalid_value", "card_id is required"), false
			return r, internal, true
		}
		return deciqueue.Result{}, false, false
	}
	var view *application.DecisionCardView
	var err error
	switch action.Action {
	case "answer":
		if r, internal, stop := need(); stop {
			return r, internal
		}
		option := ""
		if action.OptionID != nil {
			option = strings.TrimSpace(*action.OptionID)
		}
		mode := ""
		switch {
		case option != "" && text != "":
			return deciqueueFail(op, "invalid_value", "an answer is an option or a text, never both"), false
		case option != "":
			mode = "option"
		case text != "":
			mode = "text"
		case current.Kind != "read":
			return deciqueueFail(op, "invalid_value", "pick an option or write an answer"), false
		}
		view, err = service.Answer(ctx, application.AnswerDecisionCommand{
			Ref: ref, ExpectedVersion: action.Version, OptionID: option, Text: text, FromAudio: fromAudio,
			Mode: mode, Channel: deciqueueChannel, Authorization: auth,
		})
	case "complement":
		if r, internal, stop := need(); stop {
			return r, internal
		}
		view, err = service.Complement(ctx, application.ComplementDecisionCommand{Ref: ref, Text: text, FromAudio: fromAudio, Channel: deciqueueChannel, Authorization: auth})
	case "request_context":
		if r, internal, stop := need(); stop {
			return r, internal
		}
		view, err = service.RequestContext(ctx, application.RequestDecisionContextCommand{
			Ref: ref, ExpectedVersion: action.Version, Text: text, FromAudio: fromAudio, Channel: deciqueueChannel, Authorization: auth,
		})
	case "snooze":
		if r, internal, stop := need(); stop {
			return r, internal
		}
		minutes := 240
		if action.Minutes != nil {
			minutes = *action.Minutes
		}
		if minutes < 1 || minutes > deciqueueMaxSnoozeMinutes {
			return deciqueueFail(op, "invalid_value", "minutes must be between 1 and 43200"), false
		}
		until := time.Now().Add(time.Duration(minutes) * time.Minute)
		view, err = service.Snooze(ctx, application.SnoozeDecisionCommand{Ref: ref, Until: &until, Authorization: auth})
	case "skip":
		var result *application.DecisionSkipResult
		result, err = service.Skip(ctx, application.SkipDecisionCommand{Ref: ref, Deck: action.Deck, Via: deciqueueChannel, Authorization: auth})
		if err == nil {
			view = &result.Skipped
		}
	case "mark":
		if r, internal, stop := need(); stop {
			return r, internal
		}
		important := !current.Important
		if action.Important != nil {
			important = *action.Important
		}
		view, err = service.Mark(ctx, application.MarkDecisionCommand{Ref: ref, Important: important, Authorization: auth})
	case "open", "presented":
		var desk *application.DecisionDeskView
		if action.CardID != "" {
			desk, err = service.Open(ctx, application.OpenDecisionCommand{Ref: ref, Via: deciqueueChannel, Authorization: auth})
		} else {
			desk, err = service.Next(ctx, application.NextDecisionCommand{Deck: action.Deck, Via: deciqueueChannel, Authorization: auth})
		}
		if err == nil && desk != nil {
			view = desk.Card
		}
	case "decline":
		// "Excluir card": out of the queue for good, without an answer.
		if r, internal, stop := need(); stop {
			return r, internal
		}
		view, err = service.Decline(ctx, application.DeclineDecisionCommand{Ref: ref, ExpectedVersion: action.Version, Channel: deciqueueChannel, Authorization: auth})
	case "open_link":
		if r, internal, stop := need(); stop {
			return r, internal
		}
		card := s.api.deciqueueCardOf(ctx, *current)
		if card.Link == nil {
			return deciqueueFail(op, "not_found", "this card has no link"), false
		}
		artifactID := s.api.deciqueueArtifactOf(ctx, *current)
		if artifactID == "" {
			return deciqueue.Result{OpID: op, OK: true, URL: card.Link.URL}, false
		}
		ticket, err := s.api.deciqueueLinks().issue(artifactID, time.Now())
		if err != nil {
			return deciqueue.Result{}, true
		}
		once := s.api.Links().Absolute(ctx, deciqueueOncePath+ticket)
		if once == "" {
			return deciqueueFail(op, "not_actionable", "OpenPoet has no public address configured (Settings › Public base URL), so it cannot make a link the phone can open"), false
		}
		return deciqueue.Result{OpID: op, OK: true, URL: once}, false
	default:
		return deciqueueFail(op, "not_supported", "unknown action "+action.Action), false
	}
	if err != nil {
		return s.failure(op, err)
	}
	result := deciqueue.Result{OpID: op, OK: true}
	if view != nil {
		card := s.api.deciqueueCardOf(ctx, *view)
		result.Card = &card
	}
	return result, false
}

func (s *deciqueueSync) failure(op string, err error) (deciqueue.Result, bool) {
	status, code, message := dqErrorOf(err)
	switch {
	case status >= 500:
		return deciqueue.Result{}, true
	case code == "version_conflict":
		code = "version_changed"
	case code == "validation_failed":
		code = "invalid_value"
	}
	return deciqueueFail(op, code, message), false
}

// ConnectDeciQueue handles POST /api/deciqueue/connections: the signed-in
// owner pastes the link the app shows.
func (a *API) ConnectDeciQueue(w http.ResponseWriter, r *http.Request) {
	if !requireDecisionHuman(w, platformUIAuthorization(r)) {
		return
	}
	var input struct {
		Link string `json:"link"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&input); err != nil {
		respondError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	link, err := deciqueue.ParseLink(input.Link)
	if err != nil {
		respondError(w, http.StatusBadRequest, "this is not a DeciQueue connection link (copy it from the app's New connection screen)")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	mailbox, err := deciqueue.Claim(ctx, a.deciqueue().http, link)
	if err != nil {
		var relayErr *deciqueue.RelayError
		if errors.As(err, &relayErr) && (relayErr.Status == http.StatusGone || relayErr.Status == http.StatusForbidden || relayErr.Status == http.StatusNotFound) {
			respondError(w, http.StatusConflict, "this link was already used or expired; create a new one in the app")
			return
		}
		respondError(w, http.StatusBadGateway, "could not reach the app's relay: "+err.Error())
		return
	}
	plain, _ := json.Marshal(deciqueueSecret{Key: hex.EncodeToString(link.Key), Token: mailbox.Token})
	secret, err := secretvalue.Encrypt(a.encryptor, string(plain))
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not store the connection")
		return
	}
	idBytes := make([]byte, 6)
	_, _ = rand.Read(idBytes)
	conn := database.DeciQueueConnection{ID: "dqc_" + hex.EncodeToString(idBytes), Relay: link.Relay, Mailbox: link.Mailbox, Secret: secret, CreatedAt: time.Now()}
	if err := a.db.CreateDeciQueueConnection(r.Context(), conn); err != nil {
		respondError(w, http.StatusInternalServerError, "could not store the connection")
		return
	}
	a.startDeciQueueLoop(conn.ID)
	respondJSON(w, http.StatusCreated, deciqueueConnectionView(conn))
}

func deciqueueConnectionView(c database.DeciQueueConnection) map[string]any {
	out := map[string]any{"id": c.ID, "relay": c.Relay, "status": c.Status, "created_at": c.CreatedAt}
	if out["status"] == "" {
		out["status"] = "active"
	}
	if c.LastContactAt.Valid {
		out["last_contact_at"] = c.LastContactAt.Time
	}
	if c.LastError != "" {
		out["last_error"] = c.LastError
	}
	if c.EndedAt.Valid {
		out["ended_at"] = c.EndedAt.Time
	}
	return out
}

// ListDeciQueueConnections handles GET /api/deciqueue/connections.
func (a *API) ListDeciQueueConnections(w http.ResponseWriter, r *http.Request) {
	connections, err := a.db.ListDeciQueueConnections(r.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not list connections")
		return
	}
	out := make([]map[string]any, 0, len(connections))
	for _, c := range connections {
		out = append(out, deciqueueConnectionView(c))
	}
	respondJSON(w, http.StatusOK, map[string]any{"connections": out})
}

// DisconnectDeciQueue handles DELETE /api/deciqueue/connections/{id}: says
// goodbye to the app, deletes the mailbox and stops the loop.
func (a *API) DisconnectDeciQueue(w http.ResponseWriter, r *http.Request) {
	if !requireDecisionHuman(w, platformUIAuthorization(r)) {
		return
	}
	id := chi.URLParam(r, "id")
	conn, err := a.db.GetDeciQueueConnection(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		respondError(w, http.StatusNotFound, "unknown connection")
		return
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, "could not read the connection")
		return
	}
	a.stopDeciQueueLoop(id)
	if conn.Status == "active" {
		if mailbox, err := a.deciqueueMailbox(conn); err == nil {
			ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
			_ = mailbox.Send(ctx, deciqueue.TypeGoodbye, deciqueue.Goodbye{Reason: "disconnected in OpenPoet"})
			_ = mailbox.Delete(ctx)
			cancel()
		}
	}
	if err := a.db.EndDeciQueueConnection(r.Context(), id, "disconnected in OpenPoet", time.Now()); err != nil {
		respondError(w, http.StatusInternalServerError, "could not end the connection")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
