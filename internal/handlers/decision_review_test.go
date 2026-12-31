package handlers

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/sessionprompt"
)

func promptCard(t *testing.T, text string, options ...sessionprompt.Option) application.CreateDecisionCommand {
	t.Helper()
	for i := range options {
		options[i].Index = i + 1
	}
	command, ok := decisionPromptCard(&database.Session{ID: "sess-1"}, "", &sessionprompt.Question{ID: "h_1", Kind: sessionprompt.KindAskUserQuestion,
		AcceptsText: true, Text: text, Options: options})
	if n := utf8.RuneCountInString(command.Context); !ok || n > decisionContextLimit {
		t.Fatalf("card = %v, context of %d", ok, n)
	}
	for _, option := range command.Options {
		if utf8.RuneCountInString(option.Label) > application.MaxDecisionMonitorLabelRunes || utf8.RuneCountInString(option.Consequence) > application.MaxDecisionMonitorConsequenceRunes {
			t.Fatalf("a button is over the limit: %+v", option)
		}
	}
	return command
}

// "Sim" to the last question may be "não" to the first: a long text that asks
// twice gives the title to neither, and shows both.
func TestALongTextThatAsksTwiceGivesTheTitleToNoQuestion(t *testing.T) {
	yes, no := sessionprompt.Option{Label: "Sim"}, sessionprompt.Option{Label: "Não"}
	text := "Publicar? " + strings.Repeat("A loja fica fechada por um minuto. ", 8) + "Ou prefere adiar?"
	if card := promptCard(t, text, yes, no); card.Question != decisionPromptUntitled || !strings.HasPrefix(card.Context, text+"\n\n") {
		t.Fatalf("card = %q / %q", card.Question, card.Context)
	}
	// Over the room of the context too, none of the questions gives way.
	huge := strings.Repeat("Explico. ", 300) + "Publicar? " + strings.Repeat("Explico. ", 300) + "Ou prefere adiar?"
	if card := promptCard(t, huge, yes, no); card.Question != decisionPromptUntitled || !strings.Contains(card.Context, "\nPublicar?\nOu prefere adiar?\nO restante está na sessão.") {
		t.Fatalf("card = %q / %q", card.Question, card.Context)
	}
	if card := promptCard(t, strings.Repeat("Veja https://example.com/a?b=1 antes. ", 8)+"Publicar?", yes, no); card.Question != "Publicar?" {
		t.Fatalf("the ? of an address is no question: %q", card.Question)
	}
	artifact := decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano"}, []application.ArtifactQuestionView{choiceQuestion("D1", text, "Sim")}, "")
	if artifact.Question != "Uma decisão deste Artifact espera a sua resposta" || !strings.Contains(artifact.Context, "- "+text+" → recomendado: Sim") {
		t.Fatalf("artifact card = %q / %q", artifact.Question, artifact.Context)
	}
}

// A cut always shows, and two buttons never read the same.
func TestACutButtonSaysSoAndIsToldFromTheOthers(t *testing.T) {
	tail := strings.Repeat(" da loja de exemplo", 20)
	card := promptCard(t, "Qual?", sessionprompt.Option{Label: "Pintar a parede. Tira o quadro" + tail}, sessionprompt.Option{Label: "Pintar a parede. Deixa o quadro" + tail})
	for i, want := range []string{"1. Pintar a parede. Tira o quadro", "2. Pintar a parede. Deixa o quadro"} {
		if label := card.Options[i].Label; !strings.HasPrefix(label, want) || !strings.HasSuffix(label, "…") {
			t.Fatalf("button = %q", label)
		}
	}
	address := "https://example.com/" + strings.Repeat("a", 400)
	card = promptCard(t, "Qual?", sessionprompt.Option{Label: address}, sessionprompt.Option{Label: "Outra"})
	if label := card.Options[0].Label; !strings.HasPrefix(label, "1. https://example.com/aaaa") || !strings.HasSuffix(label, "a…") {
		t.Fatalf("button = %q", label)
	}
	if got := fitWords(strings.Repeat("a", 60)+". B"+strings.Repeat("b", 60), 100); got != strings.Repeat("a", 60)+". …" {
		t.Fatalf("fitWords = %q", got)
	}
	same := strings.Repeat("mesmo começo ", 25)
	for size, where := range map[int]string{1: "… (texto inteiro no card)", 300: "… (texto inteiro na sessão)"} {
		card = promptCard(t, "Qual?", sessionprompt.Option{Label: same + strings.Repeat("azul ", size)}, sessionprompt.Option{Label: same + strings.Repeat("verde ", 5*size)}, sessionprompt.Option{Label: "Outra"})
		if label := card.Options[1].Label; !strings.HasPrefix(label, "2. mesmo") || !strings.HasSuffix(label, where) || card.Options[2].Label != "Outra" {
			t.Fatalf("buttons = %+v", card.Options)
		}
		if whole := strings.Contains(card.Context, "- 2. "+strings.TrimSpace(same+strings.Repeat("verde ", 5*size))); whole != (size == 1) {
			t.Fatalf("whole = %v, context = %q", whole, card.Context)
		}
	}
	long := strings.Repeat("igual ", 170)
	card = promptCard(t, "Qual?", sessionprompt.Option{Label: "Seguir", Description: long + "um"}, sessionprompt.Option{Label: "Seguir", Description: long + "dois"})
	if !strings.HasSuffix(card.Options[0].Consequence, "… (texto inteiro no card)") || card.Options[0].Label != "1. Seguir" {
		t.Fatalf("buttons = %+v", card.Options)
	}
}

// The largest questions an artifact may declare still make a card, and the
// decisions left out are counted without the line that heads the list.
func TestArtifactContextNeverPassesTheLimit(t *testing.T) {
	multi := func(id string) application.ArtifactQuestionView {
		q := application.ArtifactQuestionView{ID: id, Prompt: strings.Repeat("Explico. ", 50) + "Seguir com estas?", Type: application.ArtifactQuestionMulti}
		for i := range 30 {
			option := fmt.Sprintf("o%d", i)
			q.Recommended = append(q.Recommended, option)
			q.Options = append(q.Options, application.ArtifactQuestionOption{ID: option, Label: strings.Repeat("r", 300)})
		}
		return q
	}
	for n := 1; n <= 6; n++ {
		var pending []application.ArtifactQuestionView
		for i := range n {
			pending = append(pending, multi(fmt.Sprintf("Q%d", i)))
		}
		card := decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano", Summary: strings.Repeat("Resumo. ", 200)}, pending, "")
		if size := utf8.RuneCountInString(card.Context); size > decisionContextLimit {
			t.Fatalf("%d questions: context of %d", n, size)
		}
		if !strings.Contains(card.Context, "+ mais 27 opções, no Artifact") {
			t.Fatalf("%d questions: context = %q", n, card.Context)
		}
	}
	pending := []application.ArtifactQuestionView{choiceQuestion("D0", "Primeira?", "Sim")}
	for i := range 20 {
		pending = append(pending, choiceQuestion(fmt.Sprintf("D%d", i+1), strings.Repeat("q", 490)+"?", "Sim"))
	}
	card := decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano"}, pending, "")
	var left int
	at := strings.Index(card.Context, "Há mais ")
	if at < 0 {
		t.Fatalf("context = %q", card.Context)
	}
	fmt.Sscanf(card.Context[at:], "Há mais %d", &left)
	if shown := strings.Count(card.Context, "\n- q"); shown+left != 20 || !strings.Contains(card.Context, "Mais 20 decisões:\n- q") {
		t.Fatalf("%d shown and %d left of 20: %q", shown, left, card.Context)
	}
	// With no room for a single one, the count is still of decisions.
	first := multi("Q0")
	first.Prompt = strings.Repeat("Explico. ", 210) + "Seguir?"
	card = decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano", Summary: strings.Repeat("Resumo. ", 200)}, append([]application.ArtifactQuestionView{first}, pending[1:]...), "")
	if !strings.Contains(card.Context, "Há mais 20 decisões no Artifact.") {
		t.Fatalf("context = %q", card.Context)
	}
}

// A long question keeps its place on the card when the options are long too.
func TestALongQuestionComesBeforeLongOptions(t *testing.T) {
	for _, words := range []int{240, 280, 470} {
		question := strings.Repeat("palavra ", words) + "certo?"
		card := promptCard(t, question, sessionprompt.Option{Label: "A", Description: strings.Repeat("d", 1500)}, sessionprompt.Option{Label: "B", Description: strings.Repeat("e", 1500)})
		if card.Question != decisionPromptUntitled || !strings.HasPrefix(card.Context, question) || strings.Contains(card.Context, decisionQuestionThere) {
			t.Fatalf("question of %d is not on the card: %q", len(question), card.Context)
		}
	}
}

// A "? (" in the middle of a statement does not make it a question.
func TestAStatementWithARemarkInTheMiddleIsNoQuestion(t *testing.T) {
	statement := "O aviso Tem vaga? (o da porta) já foi trocado."
	if withoutRemark(statement) != statement || asks(statement) {
		t.Fatalf("withoutRemark = %q", withoutRemark(statement))
	}
	if title, details := decisionPromptText(strings.Repeat("Explico tudo. ", 20) + statement); title != decisionPromptUntitled || !strings.HasSuffix(details, statement) {
		t.Fatalf("title = %q, details = %q", title, details)
	}
	for _, question := range []string{"Publicar? (só hoje)", "Publicar? (Só hoje (dia 3).)", "**Publicar? (só hoje)**."} {
		if got := withoutRemark(question); !strings.HasSuffix(got, "Publicar?") || !asks(question) {
			t.Fatalf("withoutRemark(%q) = %q", question, got)
		}
	}
	if got := "Publicar? (hoje) Ou adiar? (só hoje)"; withoutRemark(got) != "Publicar? (hoje) Ou adiar?" {
		t.Fatalf("withoutRemark = %q", withoutRemark(got))
	}
}

// Two lines are the title only when a space joins them in it.
func TestLinesThatJoinedMakeTheTitleAreNotTheTitle(t *testing.T) {
	if got := withoutSentence("Plano\nX", "PlanoX"); got != "Plano\nX" {
		t.Fatalf("withoutSentence = %q", got)
	}
	if got := withoutSentence("Plano\nX\nResto.", "Plano X"); got != "Resto." {
		t.Fatalf("withoutSentence = %q", got)
	}
}
