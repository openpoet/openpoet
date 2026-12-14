package application

import (
	"context"
	"testing"

	"openpoet/internal/database"
	"openpoet/internal/sessionprompt"
)

// operatorKinds are the prompts the session operator answers: they never
// become a decision card, and a card never answers them.
var operatorKinds = []string{
	sessionprompt.KindToolPermission, sessionprompt.KindWorkspaceTrust, sessionprompt.KindBypassPermissions,
	sessionprompt.KindConfirm, sessionprompt.KindSelection, "something_new", "",
}

func TestIsOwnerDecisionOnlyForTheAgentsQuestionAndPlanApproval(t *testing.T) {
	for _, kind := range operatorKinds {
		if sessionprompt.IsOwnerDecision(&sessionprompt.Question{Kind: kind}) {
			t.Errorf("%q is not the person's decision", kind)
		}
	}
	for _, kind := range []string{sessionprompt.KindAskUserQuestion, sessionprompt.KindPlanApproval} {
		if !sessionprompt.IsOwnerDecision(&sessionprompt.Question{Kind: kind}) {
			t.Errorf("%q is the person's decision", kind)
		}
	}
	if sessionprompt.IsOwnerDecision(nil) {
		t.Error("no question is no decision")
	}
}

// A card's answer, context request or deletion must never reach a prompt the
// operator answers: free text would become a tool's deny reason.
func TestAnswerFromADecisionCardReachesOnlyThePersonsDecision(t *testing.T) {
	session := &database.Session{ID: "s1", SkipPermissions: true}
	person := ActionAuthorization{Actor: Actor{Type: "user", ID: "deciqueue"}, Reason: "decision card D-1 answered", Approved: true}
	for _, kind := range operatorKinds {
		q := permissionQuestion(kind)
		service, port, _ := newQuestionService(q, session)
		for _, answer := range []sessionprompt.Answer{{Text: "this is not the channel for this question"}, {Option: 1}, {Option: 2}} {
			_, err := service.Answer(context.Background(), AnswerSessionQuestionCommand{
				SessionID: "s1", QuestionID: q.ID, Answer: answer, Authorization: person, TextIsComment: true, FromDecisionCard: true,
			})
			if ErrorCode(err) != "session_question_not_a_card" {
				t.Errorf("%q answered from a card with %+v: err = %v", kind, answer, err)
			}
		}
		if len(port.answered) != 0 {
			t.Errorf("%q: a card answer reached the session: %+v", kind, port.answered)
		}
		// The operator still answers it (here with Deny, which grants nothing).
		if _, err := service.Answer(context.Background(), AnswerSessionQuestionCommand{
			SessionID: "s1", QuestionID: q.ID, Answer: sessionprompt.Answer{Option: 2}, Authorization: ActionAuthorization{Actor: assistant},
		}); err != nil || len(port.answered) != 1 {
			t.Errorf("%q: the operator's answer = %v (%d delivered)", kind, err, len(port.answered))
		}
	}
	for _, kind := range []string{sessionprompt.KindAskUserQuestion, sessionprompt.KindPlanApproval} {
		q := permissionQuestion(kind)
		service, port, _ := newQuestionService(q, session)
		if _, err := service.Answer(context.Background(), AnswerSessionQuestionCommand{
			SessionID: "s1", QuestionID: q.ID, Answer: sessionprompt.Answer{Text: "Postgres"}, Authorization: person, FromDecisionCard: true,
		}); err != nil || len(port.answered) != 1 {
			t.Errorf("%q answered from a card = %v (%d delivered)", kind, err, len(port.answered))
		}
	}
}

type escalatorFake struct{ calls int }

func (e *escalatorFake) EscalateQuestion(_ context.Context, _ string, q *sessionprompt.Question, urgency string) (*DecisionCardView, error) {
	e.calls++
	return &DecisionCardView{Ref: "D-1", Question: q.Text, Urgency: urgency}, nil
}

func TestEscalateRefusesEveryPromptThatIsNotThePersonsDecision(t *testing.T) {
	operator := ActionAuthorization{Actor: assistant}
	for _, kind := range operatorKinds {
		q := permissionQuestion(kind)
		service, _, _ := newQuestionService(q, &database.Session{ID: "s1"})
		escalator := &escalatorFake{}
		service.SetEscalator(escalator)
		_, err := service.Escalate(context.Background(), EscalateSessionQuestionCommand{SessionID: "s1", QuestionID: q.ID, Urgency: "now", Authorization: operator})
		if ErrorCode(err) != "session_question_not_a_card" || escalator.calls != 0 {
			t.Errorf("escalating %q = %v (%d escalations)", kind, err, escalator.calls)
		}
	}
	for _, kind := range []string{sessionprompt.KindAskUserQuestion, sessionprompt.KindPlanApproval} {
		q := permissionQuestion(kind)
		service, _, _ := newQuestionService(q, &database.Session{ID: "s1"})
		escalator := &escalatorFake{}
		service.SetEscalator(escalator)
		card, err := service.Escalate(context.Background(), EscalateSessionQuestionCommand{SessionID: "s1", QuestionID: q.ID, Urgency: "now", Authorization: operator})
		if err != nil || card == nil || card.Urgency != "now" || escalator.calls != 1 {
			t.Errorf("escalating %q = %+v, %v", kind, card, err)
		}
	}
}
