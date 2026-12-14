package application

import (
	"context"
	"strings"
	"unicode/utf8"

	"openpoet/internal/database"
	"openpoet/internal/sessioninput"
	"openpoet/internal/sessionprompt"
)

const (
	maxQuestionAnswerRunes = 4000
	maxQuestionAnswers     = 20
)

// SessionQuestionPort reads and answers whatever a session is blocked on: a
// parked PermissionRequest hook (tool permission, AskUserQuestion, plan
// approval) or a dialog painted on its terminal.
type SessionQuestionPort interface {
	PendingQuestion(ctx context.Context, sessionID string) (*sessionprompt.Question, error)
	AnswerQuestion(ctx context.Context, sessionID string, question *sessionprompt.Question, answer sessionprompt.Answer) error
}

// SessionQuestionStore is the session lookup the answer policy needs.
type SessionQuestionStore interface {
	GetSession(context.Context, string) (*database.Session, error)
}

// SessionQuestionService lets any actor see a session's pending question and
// lets an authorized actor answer it, with the risk of the chosen answer
// deciding what authorization is required.
type SessionQuestionService struct {
	store   SessionQuestionStore
	port    SessionQuestionPort
	effects SessionEffects
	inputs  SessionInputRecorder
	// escalator sends a pending question to the decision queue at once
	// (sessions.escalate_prompt).
	escalator SessionQuestionEscalator
}

// SessionQuestionEscalator turns a session's pending question into a card
// of the decision queue, with the given urgency ("" keeps the default).
type SessionQuestionEscalator interface {
	EscalateQuestion(ctx context.Context, sessionID string, question *sessionprompt.Question, urgency string) (*DecisionCardView, error)
}

// SetEscalator lets an actor send the person's own pending decision (the
// agent's question, a plan to approve) to the decision queue.
func (s *SessionQuestionService) SetEscalator(escalator SessionQuestionEscalator) {
	s.escalator = escalator
}

// EscalateSessionQuestionCommand asks the person, through the decision
// queue, the question a session is stopped on.
type EscalateSessionQuestionCommand struct {
	SessionID     string
	QuestionID    string
	Urgency       string
	Authorization ActionAuthorization
}

// Escalate turns the session's pending question into a decision card now.
// The question must still be the pending one and the person's own decision
// (sessionprompt.IsOwnerDecision); the card answers it. A tool permission,
// workspace trust, bypass-permissions or terminal dialog is refused.
func (s *SessionQuestionService) Escalate(ctx context.Context, command EscalateSessionQuestionCommand) (*DecisionCardView, error) {
	if s == nil || s.port == nil || s.escalator == nil {
		return nil, conflictError("session_question_escalation_unavailable", "escalating a session question is unavailable")
	}
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	sessionID, err := validateActionSessionID(command.SessionID)
	if err != nil {
		return nil, err
	}
	command.SessionID = sessionID
	switch command.Urgency {
	case "", "now", "today", "week", "whenever":
	default:
		return nil, validationError("session_question_urgency_invalid", "urgency must be now, today, week or whenever")
	}
	question, err := s.port.PendingQuestion(ctx, command.SessionID)
	if err != nil {
		return nil, err
	}
	if question == nil || question.ID != command.QuestionID {
		return nil, conflictError("session_question_changed", "the session is no longer waiting on that question; re-read sessions.get")
	}
	if !sessionprompt.IsOwnerDecision(question) {
		return nil, validationError("session_question_not_a_card",
			"only ask_user_question and plan_approval become decision cards; a "+question.Kind+" prompt is the operator's to answer with sessions.answer_prompt")
	}
	card, err := s.escalator.EscalateQuestion(ctx, command.SessionID, question, command.Urgency)
	if err != nil {
		return nil, err
	}
	if card == nil {
		return nil, validationError("session_question_not_a_card", "this question cannot become a decision card (decision cards from session prompts are turned off, or it has no answer a card can carry)")
	}
	return card, nil
}

// SetInputRecorder lets text answers be attributed to their sender when the
// agent takes them as a prompt.
func (s *SessionQuestionService) SetInputRecorder(inputs SessionInputRecorder) {
	s.inputs = inputs
}

func NewSessionQuestionService(store SessionQuestionStore, port SessionQuestionPort, effects SessionEffects) *SessionQuestionService {
	return &SessionQuestionService{store: store, port: port, effects: effects}
}

// Pending returns the session's pending question, or nil.
func (s *SessionQuestionService) Pending(ctx context.Context, sessionID string) (*sessionprompt.Question, error) {
	if s == nil || s.port == nil {
		return nil, nil
	}
	return s.port.PendingQuestion(ctx, sessionID)
}

type AnswerSessionQuestionCommand struct {
	SessionID     string
	QuestionID    string
	Answer        sessionprompt.Answer
	Authorization ActionAuthorization
	// TextIsComment marks Answer.Text as a remark that came with the chosen
	// option (a decision card's comment), not as text to type: when the
	// question accepts no text, the option is answered and the text dropped
	// instead of the whole answer being refused.
	TextIsComment bool
	// FromDecisionCard marks an answer that comes from a decision card (its
	// answer, a context request or its deletion). It may only answer the
	// person's own decision (sessionprompt.IsOwnerDecision): a card's free
	// text must never reach a tool permission as a deny reason, nor a card's
	// option grant one.
	FromDecisionCard bool
}

type AnswerSessionQuestionResult struct {
	SessionID  string                `json:"session_id"`
	QuestionID string                `json:"question_id"`
	Kind       string                `json:"kind"`
	Source     string                `json:"source"`
	Answered   bool                  `json:"answered"`
	Option     *sessionprompt.Option `json:"option,omitempty"`
}

// Answer validates an answer against the question currently pending and
// delivers it.
//
// Risk policy: an answer that grants the agent a permission (allowing a tool,
// accepting bypass-permissions mode) or that makes the agent exit requires an
// explicit approval with a reason, the same bar as hooks.respond_permission.
// Accepting bypass-permissions mode additionally requires the session to have
// been created with dangerously_skip_permissions, so an answer can never grant
// more than the create call was authorized for. Everything else (trusting the
// project's own workspace, answering the agent's questions, approving a plan)
// only requires an authenticated actor.
func (s *SessionQuestionService) Answer(ctx context.Context, command AnswerSessionQuestionCommand) (*AnswerSessionQuestionResult, error) {
	if err := requireActionActor(command.Authorization); err != nil {
		return nil, err
	}
	sessionID, err := validateActionSessionID(command.SessionID)
	if err != nil {
		return nil, err
	}
	questionID := strings.TrimSpace(command.QuestionID)
	if questionID == "" || len(questionID) > 100 {
		return nil, validationError("question_id_required", "question_id is required (read it from sessions.get awaiting_input)")
	}
	if s.port == nil || s.store == nil {
		return nil, validationError("session_questions_unavailable", "Session question answering is unavailable")
	}
	session, err := s.store.GetSession(ctx, sessionID)
	if err != nil || session == nil {
		return nil, notFoundError("session_not_found", "Session not found", err)
	}
	question, err := s.port.PendingQuestion(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if question == nil {
		return nil, conflictError("session_question_not_pending", "The session has no pending question")
	}
	if question.ID != questionID {
		return nil, conflictError("session_question_changed", "The pending question is now "+question.ID+"; re-read sessions.get and answer that one")
	}
	if command.FromDecisionCard && !sessionprompt.IsOwnerDecision(question) {
		return nil, conflictError("session_question_not_a_card",
			"a decision card cannot answer a "+question.Kind+" prompt; the session operator answers it with sessions.answer_prompt")
	}
	answer := command.Answer
	if command.TextIsComment && answer.Option > 0 && !question.AcceptsText {
		answer.Text = ""
	}
	answer, chosen, err := normalizeQuestionAnswer(question, answer)
	if err != nil {
		return nil, err
	}
	if chosen != nil && (chosen.GrantsPermission || chosen.EndsSession) {
		if err := requireExplicitActionApproval(command.Authorization); err != nil {
			return nil, validationError("session_question_reason_required",
				"This answer grants a permission or ends the session: send a reason with the command")
		}
		if question.Kind == sessionprompt.KindBypassPermissions && chosen.GrantsPermission && !session.SkipPermissions {
			return nil, validationError("unsafe_permissions_forbidden",
				"Bypass permissions can only be accepted for a session created with dangerously_skip_permissions")
		}
	}
	if text := strings.TrimSpace(answer.Text); text != "" && s.inputs != nil {
		s.inputs.ExpectSessionInput(sessionID, expectedSessionInput(ctx, text, command.Authorization.Actor, sessioninput.ViaAnswerPrompt))
	}
	if err := s.port.AnswerQuestion(ctx, sessionID, question, answer); err != nil {
		return nil, err
	}
	if s.effects != nil {
		s.effects.PublishSessionChange(ctx, SessionChange{Action: "input_answered", ID: sessionID, Actor: command.Authorization.Actor})
	}
	return &AnswerSessionQuestionResult{
		SessionID: sessionID, QuestionID: question.ID, Kind: question.Kind, Source: question.Source,
		Answered: true, Option: chosen,
	}, nil
}

// normalizeQuestionAnswer checks the answer's shape against the question and
// returns the chosen option (nil for text-only and multi-question answers).
func normalizeQuestionAnswer(question *sessionprompt.Question, answer sessionprompt.Answer) (sessionprompt.Answer, *sessionprompt.Option, error) {
	answer.Text = strings.TrimSpace(answer.Text)
	if utf8.RuneCountInString(answer.Text) > maxQuestionAnswerRunes || strings.IndexByte(answer.Text, 0) >= 0 {
		return answer, nil, validationError("session_question_answer_invalid", "text must not exceed 4000 characters or contain NUL")
	}
	if len(answer.Answers) > maxQuestionAnswers || len(answer.Options) > maxQuestionAnswers {
		return answer, nil, validationError("session_question_answer_invalid", "at most 20 answers or options are accepted")
	}
	for key, value := range answer.Answers {
		if strings.TrimSpace(key) == "" || utf8.RuneCountInString(key) > maxQuestionAnswerRunes || utf8.RuneCountInString(value) > maxQuestionAnswerRunes {
			return answer, nil, validationError("session_question_answer_invalid", "answers keys and values must be 1-4000 characters")
		}
	}
	if len(answer.Answers) > 0 && question.Kind != sessionprompt.KindAskUserQuestion {
		return answer, nil, validationError("session_question_answer_invalid", "answers is only accepted for ask_user_question")
	}
	if len(answer.Options) > 0 {
		if question.Kind != sessionprompt.KindAskUserQuestion || len(question.Questions) != 1 || !question.Questions[0].MultiSelect {
			return answer, nil, validationError("session_question_answer_invalid", "options is only accepted for a single multi-select ask_user_question")
		}
		for _, index := range answer.Options {
			if _, ok := question.OptionByIndex(index); !ok {
				return answer, nil, validationError("session_question_answer_invalid", "options contains an index that is not offered")
			}
		}
		return answer, nil, nil
	}
	if answer.Text != "" && !question.AcceptsText {
		return answer, nil, validationError("session_question_answer_invalid", "this question does not accept text; answer with option")
	}
	if answer.Option == 0 {
		if answer.Text == "" && len(answer.Answers) == 0 {
			return answer, nil, validationError("session_question_answer_invalid", "send option (the 1-based index from awaiting_input.options), text, or answers")
		}
		if answer.Text != "" && question.Kind != sessionprompt.KindConfirm && question.Kind != sessionprompt.KindAskUserQuestion && question.Kind != sessionprompt.KindPlanApproval && question.Kind != sessionprompt.KindToolPermission {
			return answer, nil, validationError("session_question_answer_invalid", "this question needs an option")
		}
		return answer, nil, nil
	}
	option, ok := question.OptionByIndex(answer.Option)
	if !ok {
		return answer, nil, validationError("session_question_answer_invalid", "option is not one of the offered indexes")
	}
	return answer, &option, nil
}
