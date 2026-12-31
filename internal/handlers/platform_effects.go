package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/mcp"
	"openpoet/internal/websocket"
)

// platformEffects is deliberately best-effort. Application services invoke it
// only after their mutation succeeds, so an unavailable websocket or audit
// sink must never turn a committed mutation into a reported failure.
type platformEffects struct {
	api *API
	db  *database.DB
	hub *websocket.Hub
}

func (e *platformEffects) PublishApplicationChange(ctx context.Context, change application.ApplicationChange) {
	e.publish(ctx, change.Domain, change.Action, numericAggregateID(change.ID), application.Actor{})
}

func (e *platformEffects) PublishProjectChange(change application.ProjectChange) {
	e.publish(context.Background(), "project", change.Action, numericAggregateID(change.ID), application.Actor{})
}

func (e *platformEffects) PublishProjectOperation(ctx context.Context, change application.ProjectOperationChange) {
	e.publish(ctx, "project_operation", change.Action, numericAggregateID(change.ProjectID), change.Actor)
}

// PublishSessionChange adds last_input (who wrote the last prompt the agent
// accepted) to the platform.session.* payload when it is known.
func (e *platformEffects) PublishSessionChange(ctx context.Context, change application.SessionChange) {
	action := boundedEffectName(change.Action, "changed")
	aggregateID := nonEmptyAggregateID(change.ID)
	fields := map[string]any{"action": action}
	if e.api != nil {
		if last, ok := e.api.hookHandler.LastSessionInput(change.ID); ok {
			fields["last_input"] = last
		}
	}
	if action == "input_answered" {
		if milestones := e.milestones(); milestones != nil {
			milestones.noteInputActor(change.ID, change.Actor)
		}
	}
	e.broadcastStateUpdate("session", action, aggregateID)
	e.auditPayload(ctx, "session", action, aggregateID, change.Actor, fields)
}

func (e *platformEffects) milestones() *sessionMilestones {
	if e.api == nil || e.api.hookHandler == nil {
		return nil
	}
	return e.api.hookHandler.milestones
}

func (e *platformEffects) PublishSessionWatcherChange(ctx context.Context, change application.SessionWatcherChange) {
	e.publish(ctx, "session_watcher", change.Action, change.SessionID, change.Actor)
}

func (e *platformEffects) RecordSessionTaskSuggestion(ctx context.Context, entry application.SessionTaskSuggestionAuditEntry) {
	// Only bounded metadata crosses this boundary. The terminal context, prompt,
	// provider output and provider error are intentionally not retained.
	e.publish(ctx, "session_task_suggestion", entry.Event, entry.SessionID, entry.Actor)
}

func (e *platformEffects) PublishFileMutation(ctx context.Context, change application.FileMutationChange) {
	id := numericAggregateID(change.ProjectID)
	if strings.TrimSpace(change.SessionID) != "" {
		id = change.SessionID
	}
	e.publish(ctx, "file", change.Action, id, change.Actor)
}

func (e *platformEffects) PublishGitMutation(ctx context.Context, change application.GitMutationChange) {
	e.publish(ctx, "git", change.Action, numericAggregateID(change.ProjectID), change.Actor)
}

func (e *platformEffects) PublishHookResponse(ctx context.Context, change application.HookResponseChange) {
	if milestones := e.milestones(); milestones != nil && change.Action == "permission_responded" {
		milestones.noteInputActor(change.SessionID, change.Actor)
	}
	e.publish(ctx, "hook_response", change.Action, change.SessionID, change.Actor)
}

func (e *platformEffects) PublishTunnelMutation(ctx context.Context, change application.TunnelMutationChange) {
	e.publish(ctx, "tunnel", change.Action, nonEmptyAggregateID(change.DeviceID), change.Actor)
}

func (e *platformEffects) PublishUpdateMutation(ctx context.Context, change application.UpdateMutationChange) {
	if e.api != nil {
		// Preserve the existing post-update restart semantics. PublishUpdateMutation
		// itself is asynchronous and cannot falsify the successful update result.
		e.api.PublishUpdateMutation(ctx, change)
	}
	e.audit(ctx, "update", change.Action, nonEmptyAggregateID(change.Version), change.Actor)
}

func (e *platformEffects) publish(ctx context.Context, domain, action, aggregateID string, actor application.Actor) {
	domain = boundedEffectName(domain, "platform")
	action = boundedEffectName(action, "changed")
	aggregateID = nonEmptyAggregateID(aggregateID)
	e.broadcastStateUpdate(domain, action, aggregateID)
	e.audit(ctx, domain, action, aggregateID, actor)
	if affectsMCPToolList(domain, action) {
		mcp.NotifyToolsChanged()
	}
}

// affectsMCPToolList reports whether a change can alter the tool list an open
// MCP session sees: shares, global and per-project tool policies, and the
// settings and project writes those live in.
func affectsMCPToolList(domain, action string) bool {
	switch domain {
	case "tools", "settings":
		return true
	case "projects":
		return action == "shares_replaced"
	case "project":
		return action == "updated" || action == "deleted"
	}
	return false
}

func (e *platformEffects) broadcastStateUpdate(domain, action, aggregateID string) {
	if e.hub != nil {
		// Do not forward application Meta or mutation payloads: they may contain
		// credentials. Consumers receive a refresh signal with bounded identity.
		e.hub.BroadcastStateUpdate(domain, map[string]string{
			"action": action,
			"id":     aggregateID,
		})
	}
}

// RecordSessionClosure keeps who closed a completed session and why, both in
// the event outbox and in the linked task's history. The generic "closed_completed"
// session change is published separately by the service.
func (e *platformEffects) RecordSessionClosure(ctx context.Context, closure application.SessionClosure) {
	actorID := strings.TrimSpace(closure.Actor.ID)
	e.auditPayload(ctx, "session", "closure_recorded", nonEmptyAggregateID(closure.SessionID), closure.Actor, map[string]any{
		"action": "closure_recorded", "task_id": closure.TaskID, "task_status": closure.TaskStatus,
		"mode": closure.Mode, "reason": closure.Reason, "approved_by": closure.ApprovedBy,
	})
	if e.db == nil || closure.TaskID <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	details, _ := json.Marshal(map[string]any{
		"session_id": closure.SessionID, "reason": closure.Reason, "mode": closure.Mode,
		"actor_type": closure.Actor.Type, "approved_by": closure.ApprovedBy,
	})
	if actorID == "" {
		actorID = "automation"
	}
	history := &database.TaskHistory{
		TaskID: closure.TaskID, ProjectID: closure.ProjectID, EventType: "session_closed_completed",
		Details: string(details), Actor: actorID,
		SessionID: sql.NullString{String: closure.SessionID, Valid: closure.SessionID != ""},
	}
	if err := e.db.CreateTaskHistory(ctx, history); err != nil {
		log.Printf("[Automation] session closure history failed task=%d session=%s: %v", closure.TaskID, closure.SessionID, err)
	}
}

// RecordSessionHarnessSwitch writes a platform.session.harness_switched outbox
// event and records session_harness_switched in the linked task's history.
func (e *platformEffects) RecordSessionHarnessSwitch(ctx context.Context, record application.SessionHarnessSwitchRecord) {
	actorID := strings.TrimSpace(record.Actor.ID)
	e.auditPayload(ctx, "session", "harness_switched", nonEmptyAggregateID(record.SessionID), record.Actor, map[string]any{
		"action":            "harness_switched",
		"project_id":        record.ProjectID,
		"task_id":           record.TaskID,
		"from_seq":          record.FromSeq,
		"from_backend":      record.FromBackend,
		"from_harness":      record.FromHarness,
		"from_model":        record.FromModel,
		"from_effort":       record.FromEffort,
		"to_seq":            record.ToSeq,
		"to_backend":        record.ToBackend,
		"to_harness":        record.ToHarness,
		"to_model":          record.ToModel,
		"to_effort":         record.ToEffort,
		"reason":            record.Reason,
		"handoff_chars":     record.HandoffChars,
		"handoff_messages":  record.HandoffMessages,
		"handoff_truncated": record.HandoffTruncated,
		"approved_by":       record.ApprovedBy,
	})
	if e.db == nil || record.TaskID <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	details, _ := json.Marshal(map[string]any{
		"session_id":        record.SessionID,
		"from_seq":          record.FromSeq,
		"from_backend":      record.FromBackend,
		"from_model":        record.FromModel,
		"to_seq":            record.ToSeq,
		"to_backend":        record.ToBackend,
		"to_model":          record.ToModel,
		"reason":            record.Reason,
		"handoff_messages":  record.HandoffMessages,
		"handoff_chars":     record.HandoffChars,
		"handoff_truncated": record.HandoffTruncated,
		"actor_type":        record.Actor.Type,
	})
	if actorID == "" {
		actorID = "user"
	}
	history := &database.TaskHistory{
		TaskID:    record.TaskID,
		ProjectID: record.ProjectID,
		EventType: "session_harness_switched",
		Details:   string(details),
		Actor:     actorID,
		SessionID: sql.NullString{String: record.SessionID, Valid: record.SessionID != ""},
	}
	if err := e.db.CreateTaskHistory(ctx, history); err != nil {
		log.Printf("[Automation] session harness switch history failed task=%d session=%s: %v", record.TaskID, record.SessionID, err)
	}
}

// RecordSessionTurnReconciliation keeps every turn reconciliation attempt
// (reconciled, already_closed or refused, with its blockers), who made it,
// on what evidence and under which authorization: in the event outbox and in
// the linked task's history.
func (e *platformEffects) RecordSessionTurnReconciliation(ctx context.Context, record application.SessionTurnReconciliation) {
	if milestones := e.milestones(); milestones != nil && record.Outcome == "reconciled" {
		milestones.settleReconciled(record.SessionID, record.Evidence)
	}
	fields := map[string]any{
		"action": "turn_reconcile_recorded", "outcome": record.Outcome, "evidence": record.Evidence,
		"turn_token": record.TurnToken, "reason": record.Reason,
		"authorization_ref": record.AuthorizationRef, "approved_by": record.ApprovedBy,
	}
	if len(record.Blockers) > 0 {
		fields["blockers"] = record.Blockers
	}
	if !record.PreviousSince.IsZero() {
		fields["previous_since"] = record.PreviousSince.UTC()
		fields["previous_reason"] = record.PreviousReason
	}
	if record.TaskID > 0 {
		fields["task_id"] = record.TaskID
	}
	e.auditPayload(ctx, "session", "turn_reconcile_recorded", nonEmptyAggregateID(record.SessionID), record.Actor, fields)
	log.Printf("[Automation] session turn reconcile %s session=%s evidence=%s blockers=%v actor=%s:%s ref=%s",
		record.Outcome, record.SessionID, record.Evidence, record.Blockers, record.Actor.Type, record.Actor.ID, record.AuthorizationRef)
	if e.db == nil || record.TaskID <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	details, _ := json.Marshal(map[string]any{
		"session_id": record.SessionID, "outcome": record.Outcome, "evidence": record.Evidence, "blockers": record.Blockers,
		"previous_since": record.PreviousSince.UTC(), "previous_reason": record.PreviousReason,
		"reason": record.Reason, "authorization_ref": record.AuthorizationRef,
		"actor_type": record.Actor.Type, "approved_by": record.ApprovedBy,
	})
	actorID := strings.TrimSpace(record.Actor.ID)
	if actorID == "" {
		actorID = "automation"
	}
	history := &database.TaskHistory{
		TaskID: record.TaskID, ProjectID: record.ProjectID, EventType: "session_turn_reconciled",
		Details: string(details), Actor: actorID,
		SessionID: sql.NullString{String: record.SessionID, Valid: record.SessionID != ""},
	}
	if err := e.db.CreateTaskHistory(ctx, history); err != nil {
		log.Printf("[Automation] session turn reconcile history failed task=%d session=%s: %v", record.TaskID, record.SessionID, err)
	}
}

// RecordSessionPermissionModeChange keeps who changed a session's permission
// mode, from what to what, under which authorization and why: in the event
// outbox (its correlation_id is the command's authorization reference) and in
// the linked task's history. The bare "permission_mode_changed" session change
// is published separately by the service, only when the mode changed.
func (e *platformEffects) RecordSessionPermissionModeChange(ctx context.Context, change application.SessionPermissionModeChange) {
	fields := map[string]any{
		"action": "permission_mode_recorded", "requested": change.Requested, "from": change.From, "to": change.To,
		"presses": change.Presses, "outcome": change.Outcome, "reason": change.Reason,
		"authorization_ref": change.AuthorizationRef, "approved_by": change.ApprovedBy,
	}
	if change.Error != "" {
		fields["error"] = change.Error
	}
	if change.TaskID > 0 {
		fields["task_id"] = change.TaskID
	}
	e.auditPayload(ctx, "session", "permission_mode_recorded", nonEmptyAggregateID(change.SessionID), change.Actor, fields)
	log.Printf("[Automation] session permission mode %s session=%s %s->%s requested=%s actor=%s:%s ref=%s",
		change.Outcome, change.SessionID, change.From, change.To, change.Requested, change.Actor.Type, change.Actor.ID, change.AuthorizationRef)
	if e.db == nil || change.TaskID <= 0 {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	details, _ := json.Marshal(map[string]any{
		"session_id": change.SessionID, "requested": change.Requested, "from": change.From, "to": change.To,
		"outcome": change.Outcome, "error": change.Error, "reason": change.Reason,
		"authorization_ref": change.AuthorizationRef, "actor_type": change.Actor.Type, "approved_by": change.ApprovedBy,
	})
	actorID := strings.TrimSpace(change.Actor.ID)
	if actorID == "" {
		actorID = "automation"
	}
	history := &database.TaskHistory{
		TaskID: change.TaskID, ProjectID: change.ProjectID, EventType: "session_permission_mode_changed",
		Details: string(details), Actor: actorID,
		SessionID: sql.NullString{String: change.SessionID, Valid: change.SessionID != ""},
	}
	if err := e.db.CreateTaskHistory(ctx, history); err != nil {
		log.Printf("[Automation] permission mode history failed task=%d session=%s: %v", change.TaskID, change.SessionID, err)
	}
}

func (e *platformEffects) audit(ctx context.Context, domain, action, aggregateID string, actor application.Actor) {
	e.auditPayload(ctx, domain, action, aggregateID, actor, map[string]any{"action": action})
}

func (e *platformEffects) auditPayload(ctx context.Context, domain, action, aggregateID string, actor application.Actor, fields map[string]any) {
	if e.db == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	metadata := application.EventMetadataFromContext(ctx)
	if strings.TrimSpace(actor.Type) == "" && strings.TrimSpace(actor.ID) == "" {
		actor = metadata.Actor
	}
	payload, _ := json.Marshal(fields)
	tx, err := e.db.BeginTxx(ctx, nil)
	if err != nil {
		log.Printf("[Automation] platform audit unavailable domain=%s action=%s: %v", domain, action, err)
		return
	}
	defer tx.Rollback()
	_, err = database.AppendEventOutbox(ctx, tx, database.EventOutboxAppend{
		EventID:       uuid.NewString(),
		EventType:     "platform." + domain + "." + action,
		AggregateType: domain,
		AggregateID:   aggregateID,
		Actor:         application.EventActorValue(actor),
		CorrelationID: strings.TrimSpace(metadata.CorrelationID),
		SchemaVersion: 1,
		PayloadJSON:   string(payload),
		OccurredAt:    time.Now().UTC(),
	})
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		log.Printf("[Automation] platform audit append failed domain=%s action=%s: %v", domain, action, err)
		return
	}
	e.db.NotifyOutboxAppended()
}

func numericAggregateID(id int64) string {
	if id <= 0 {
		return "global"
	}
	return strconv.FormatInt(id, 10)
}

func nonEmptyAggregateID(id string) string {
	id = strings.TrimSpace(id)
	if id == "" {
		return "global"
	}
	if len(id) > 256 {
		return id[:256]
	}
	return id
}

func boundedEffectName(value, fallback string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return fallback
	}
	if len(value) > 80 {
		return value[:80]
	}
	return value
}
