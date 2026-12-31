package handlers

import (
	"strings"
	"testing"
	"unicode/utf8"

	"openpoet/internal/database"
	"openpoet/internal/sessionprompt"
)

const remark = "Atenção: apaga o banco de teste."

// sentences is an option description a card can shorten sentence by sentence,
// so that the options take all the room the question leaves them.
var sentences = strings.TrimSpace(strings.Repeat("Um detalhe. ", 200))

func multiSelectContext(t *testing.T, text string, descriptions ...string) (title, details string) {
	t.Helper()
	sub := sessionprompt.SubQuestion{MultiSelect: true, Text: text}
	for i, description := range descriptions {
		sub.Options = append(sub.Options, sessionprompt.Option{Index: i + 1, Label: string(rune('A' + i)), Description: description})
	}
	card, ok := decisionPromptCard(&database.Session{ID: "sess-1"}, "", &sessionprompt.Question{ID: "h_1", Kind: sessionprompt.KindAskUserQuestion,
		AcceptsText: true, Questions: []sessionprompt.SubQuestion{sub}})
	if n := utf8.RuneCountInString(card.Context); !ok || n > decisionContextLimit {
		t.Fatalf("card = %v, context of %d", ok, n)
	}
	return card.Question, card.Context
}

// The "?" of code asks nothing, so the one question of the text is the title.
func TestTheMarkOfCodeIsNoQuestion(t *testing.T) {
	explained := strings.Repeat("A loja fica fechada por um minuto. ", 8)
	for _, code := range []string{"user?.name", "(?:abc)", "a?{id}", "(?=abc)", "lista?[0]", "(?<nome>a)", "fn?.()", "a?.[0]", "lista?[]", "(a)?(b)"} {
		if title, _ := decisionPromptText("O erro está em " + code + " no arquivo. " + explained + "Posso corrigir?"); title != "Posso corrigir?" {
			t.Errorf("%q: title = %q", code, title)
		}
	}
	for _, asked := range []string{"Publicar?—sim ou não.", "Publicar?** Sim ou não.", "Publicar?”, disse o cliente.", "Publicar?! Sim ou não.", "Publicar?(sim)", "Publicar?(s/n) Explico."} {
		if len(questionsIn(asked)) != 1 {
			t.Errorf("%q asks nothing", asked)
		}
	}
}

// The options of a multi-select do not take the place of a long request.
func TestALongRequestStaysOnAMultiSelectCard(t *testing.T) {
	request := "Escolha quais planos" + strings.Repeat(" da loja de exemplo", 120) + "."
	for _, text := range []string{request, request + " Explico depois."} {
		_, details := multiSelectContext(t, text, strings.Repeat("d", 1500), strings.Repeat("e", 1500))
		if !strings.HasPrefix(details, text+"\n") || !strings.Contains(details, "\n- A\n- B\n"+restInSession) {
			t.Fatalf("context = %q", details)
		}
	}
}

// A question too long for the card says where it is, whatever room the options
// leave to that line.
func TestAQuestionTooLongForTheCardAlwaysSaysSo(t *testing.T) {
	notice := utf8.RuneCountInString(decisionQuestionThere)
	question := "Seguir" + strings.Repeat("a", 4100) + "?"
	if got := fitQuestion(question, notice, restInSession); got != decisionQuestionThere {
		t.Fatalf("in the room of the notice: %q", got)
	}
	for size := 3780; size <= 3900; size++ {
		card := promptCard(t, question, sessionprompt.Option{Label: "Sim", Description: strings.Repeat("d", size)}, sessionprompt.Option{Label: "Não"})
		if !strings.HasPrefix(card.Context, decisionQuestionThere) {
			t.Fatalf("option of %d: context = %q", size, card.Context[:80])
		}
	}
}

// "In the card" needs a line of its own: the same words inside the line of
// another option are not the whole text of this one.
func TestAButtonIsInTheCardOnlyOnItsOwnLine(t *testing.T) {
	whole := strings.Repeat("igual ", 250) + "fim"
	card := promptCard(t, "Qual?", sessionprompt.Option{Label: "Seguir", Description: whole + " - 2. Seguir: " + whole + " e mais"}, sessionprompt.Option{Label: "Seguir", Description: whole})
	if !strings.Contains(card.Context, "- 2. Seguir: "+whole) || strings.Contains(card.Context, "\n- 2. Seguir: ") {
		t.Fatalf("the case needs the text only inside the other line: %q", card.Context)
	}
	if got := card.Options[1].Consequence; !strings.HasSuffix(got, "(texto inteiro na sessão)") {
		t.Fatalf("button = %q", got[len(got)-60:])
	}
}

// The remark after the question outlives the explanation before it on the card
// of a turn.
func TestTheRemarkStaysOnATurnCard(t *testing.T) {
	long := strings.Repeat("Explico. ", 600)
	card := decisionTurnCard("sess-1", "", "Posso publicar?", long+"Posso publicar? "+remark)
	if card.Question != "Posso publicar?" || !strings.Contains(card.Context, "\n"+remark+"\n"+restInSession) {
		t.Fatalf("title = %q, context = %q", card.Question, card.Context)
	}
	wide := "Posso publicar" + strings.Repeat(" a loja de exemplo", 40) + "?"
	card = decisionTurnCard("sess-1", "", wide, long+wide+" "+remark)
	if !strings.Contains(card.Context, "\n"+wide+"\n"+remark+"\n"+restInSession) {
		t.Fatalf("context = %q", card.Context)
	}
}

// And on the card of a multi-select, with a title or without one.
func TestTheRemarkStaysOnAMultiSelectCard(t *testing.T) {
	long := strings.Repeat("Explico. ", 600)
	title, details := multiSelectContext(t, long+"Quais publicar? "+remark, sentences, sentences)
	if !strings.HasPrefix(title, "Quais publicar?") || !strings.Contains(details, "\n"+remark+"\n") {
		t.Fatalf("title = %q, context = %q", title, details)
	}
	wide := "Quais publicar" + strings.Repeat(" da loja de exemplo", 120) + "?"
	if _, details = multiSelectContext(t, long+wide+" "+remark, sentences, sentences); !strings.Contains(details, wide+"\n"+remark+"\n") {
		t.Fatalf("context = %q", details)
	}
}

// Long options leave a long question the room of its remark, up to the size
// where the two fill the card.
func TestLongOptionsLeaveRoomForTheRemark(t *testing.T) {
	two := remark + " Não tem volta."
	for _, words := range []int{120, 160, 195, 200} {
		wide := "Posso publicar" + strings.Repeat(" a loja de exemplo", words) + "?"
		for _, before := range []string{"", strings.Repeat("Explico. ", 300)} {
			card := promptCard(t, before+wide+" "+two, sessionprompt.Option{Label: "Sim", Description: sentences}, sessionprompt.Option{Label: "Não", Description: sentences})
			if text := oneLine(card.Context); !strings.Contains(text, wide+" "+two) {
				t.Fatalf("question of %d: context = %q", len(wide), card.Context)
			}
		}
	}
	// What comes after is long too: its first sentence is the remark.
	wide := "Posso publicar" + strings.Repeat(" a loja de exemplo", 200) + "?"
	for _, before := range []string{"", strings.Repeat("Explico. ", 300)} {
		card := promptCard(t, before+wide+" "+remark+" "+strings.Repeat("Explico. ", 60), sessionprompt.Option{Label: "Sim", Description: sentences}, sessionprompt.Option{Label: "Não", Description: sentences})
		if !strings.Contains(card.Context, wide+"\n"+remark) || !strings.Contains(card.Context, restInSession) {
			t.Fatalf("context = %q", card.Context)
		}
	}
}

// The multi-select of two long options leaves 3857 characters to its text. One
// that fits goes whole, with no room kept for a line that says something is out.
func TestATextThatFitsGoesWholeOnAMultiSelectCard(t *testing.T) {
	const limit = 3857
	long := []string{strings.Repeat("d", 1500), strings.Repeat("e", 1500)}
	for _, before := range []string{"", "Oi. "} {
		for size := 3820; size <= limit+3; size++ {
			for _, after := range []string{"", " " + remark} {
				question := "Escolha" + strings.Repeat("a", size-utf8.RuneCountInString(before+after)-8) + "?"
				text := before + question + after
				_, details := multiSelectContext(t, text, long...)
				switch {
				case size <= limit && !strings.Contains(details, "\n- A\n- B\n"+restInSession):
					t.Fatalf("text of %d: no options: %q", size, details[len(details)-200:])
				case size <= limit && !strings.HasPrefix(details, text+"\n"):
					t.Fatalf("text of %d (%q, %q) is not whole: %q", size, before, after, details[:60])
				case size > limit && after != "" && !strings.HasPrefix(details, question+"\n"):
					t.Fatalf("text of %d (%q, %q) lost its question: %q", size, before, after, details[:60])
				case size > limit && after == "" && !strings.Contains(details, decisionQuestionThere+"\n"):
					t.Fatalf("text of %d: nothing says where the question is: %q", size, details[:60])
				}
			}
		}
	}
}

// The first sentence after a question stays only when it fits the room.
func TestTheSentenceAfterAQuestionDoesNotPassTheLimit(t *testing.T) {
	text := strings.Repeat("Explico. ", 60) + "Posso publicar? Atenção" + strings.Repeat("o", 370) + "."
	got := fitQuestion(text, 400, restInSession)
	if n := utf8.RuneCountInString(got); n > 400 || !strings.HasSuffix(got, "\nPosso publicar?\n"+restInSession) {
		t.Fatalf("%d characters: %q", n, got)
	}
}

// A question stays when not even one sentence after it fits.
func TestAQuestionStaysWithoutWhatComesAfter(t *testing.T) {
	question := "Escolha" + strings.Repeat("a", 3690) + "?"
	text := question + " Atenção" + strings.Repeat("o", 300) + "."
	if _, details := multiSelectContext(t, text, sentences, sentences); !strings.HasPrefix(details, question+"\n") {
		t.Fatalf("context = %q", details[:80])
	}
	card := promptCard(t, text, sessionprompt.Option{Label: "Sim", Description: sentences}, sessionprompt.Option{Label: "Não", Description: sentences})
	if !strings.HasPrefix(card.Context, question+"\n") {
		t.Fatalf("context = %q", card.Context[:80])
	}
}

// The names of the options of a multi-select stay beside a long text: they are
// what there is to choose from.
func TestTheNamesOfTheOptionsStayBesideALongText(t *testing.T) {
	question := "Escolha" + strings.Repeat("a", 2990) + "?"
	sub := sessionprompt.SubQuestion{MultiSelect: true, Text: question + " " + remark + " Explico" + strings.Repeat("o", 780) + "."}
	for i, name := range []string{"Primeira", "Segunda"} {
		sub.Options = append(sub.Options, sessionprompt.Option{Index: i + 1, Label: name + strings.Repeat("r", 100), Description: sentences})
	}
	_, details := decisionPromptGrouped(&sessionprompt.Question{ID: "h_1", Kind: sessionprompt.KindAskUserQuestion, AcceptsText: true, Questions: []sessionprompt.SubQuestion{sub}})
	if !strings.HasPrefix(details, question+"\n"+remark+"\n") || !strings.Contains(details, "\n- "+sub.Options[0].Label+"\n- "+sub.Options[1].Label+"\n") {
		t.Fatalf("details = %q", details)
	}
}
