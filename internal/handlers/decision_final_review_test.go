package handlers

import (
	"strings"
	"testing"
	"unicode/utf8"

	"openpoet/internal/application"
	"openpoet/internal/sessionprompt"
)

const restInSession = "O restante está na sessão."

// A question counts whatever comes after its mark; the "?" of an address does not.
func TestAQuestionCountsWhateverFollowsItsMark(t *testing.T) {
	explained := strings.Repeat("A loja fica fechada por um minuto. ", 8)
	for _, mark := range []string{"?:", "?,", "?;", "? —", "?—", "? –", "?...", "?»"} {
		text := "Publicar" + mark + " sim ou não. " + explained + "Ou prefere adiar?"
		if title, details := decisionPromptText(text); title != decisionPromptUntitled || details != text {
			t.Fatalf("%q: title = %q, details = %q", mark, title, details)
		}
	}
	for _, address := range []string{"https://example.com/a?b=1", "https://example.com/?q", "/busca?pagina=2&x"} {
		if title, _ := decisionPromptText("Veja " + address + " antes. " + explained + "Publicar?"); title != "Publicar?" {
			t.Fatalf("%q: title = %q", address, title)
		}
	}
}

// Buttons that read the same are numbered, like their whole texts in the context.
func TestButtonsThatReadTheSameAreNumbered(t *testing.T) {
	long := strings.Repeat("igual ", 170)
	card := promptCard(t, "Qual?", sessionprompt.Option{Label: "Seguir", Description: long + "um"}, sessionprompt.Option{Label: "Seguir", Description: long + "dois"}, sessionprompt.Option{Label: "Parar", Description: long + "um"})
	for i, want := range []string{"1. Seguir", "2. Seguir", "Parar"} {
		if card.Options[i].Label != want {
			t.Fatalf("button %d = %q, want %q", i, card.Options[i].Label, want)
		}
	}
	if !strings.Contains(card.Context, "\n- 1. Seguir: "+long+"um\n- 2. Seguir: "+long+"dois\n- Parar: ") {
		t.Fatalf("context = %q", card.Context)
	}
	// The number takes its room from a label that had none to spare.
	label := strings.Repeat("r", application.MaxDecisionMonitorLabelRunes)
	card = promptCard(t, "Qual?", sessionprompt.Option{Label: label, Description: long + "um"}, sessionprompt.Option{Label: label, Description: long + "dois"})
	if card.Options[0].Label == card.Options[1].Label || !strings.HasPrefix(card.Options[0].Label, "1. rrr") || !strings.Contains(card.Context, "\n- 1. "+label+": ") {
		t.Fatalf("buttons = %+v", card.Options)
	}
}

// A request without a "?" is as much a question as one with it.
func TestALongRequestWithoutAQuestionMarkStaysOnTheCard(t *testing.T) {
	options := func() []sessionprompt.Option {
		return []sessionprompt.Option{{Label: "A", Description: strings.Repeat("d", 1500)}, {Label: "B", Description: strings.Repeat("e", 1500)}}
	}
	request := "Escolha qual plano" + strings.Repeat(" da loja de exemplo", 120) + "."
	if card := promptCard(t, request, options()...); !strings.HasPrefix(card.Context, request+"\n") || strings.Contains(card.Context, decisionQuestionThere) {
		t.Fatalf("context = %q", card.Context)
	}
	if card := promptCard(t, request+" Explico depois.", options()...); !strings.HasPrefix(card.Context, request) {
		t.Fatalf("context = %q", card.Context)
	}
	// Too long to go whole: its end asks.
	if _, details := decisionPromptText(strings.Repeat("Explico. ", 600) + "Escolha qual plano seguir."); !strings.HasSuffix(details, "Explico.\nEscolha qual plano seguir.\n"+restInSession) {
		t.Fatalf("details = %q", details)
	}
}

// "In the card" is said only of a line that is there whole.
func TestAButtonDoesNotSayTheCardHasWhatItLeftOut(t *testing.T) {
	start := strings.Repeat("igual ", 200) + "fim"
	card := promptCard(t, "Qual?", sessionprompt.Option{Label: "Seguir", Description: start + strings.Repeat(" e mais", 330)}, sessionprompt.Option{Label: "Seguir", Description: start})
	if !strings.HasSuffix(card.Options[0].Consequence, "(texto inteiro no card)") || !strings.HasSuffix(card.Options[1].Consequence, "(texto inteiro na sessão)") {
		t.Fatalf("buttons = %+v", card.Options)
	}
}

// What is left out is always said, even when the questions take the card.
func TestAnExplanationNeverGoesWithoutNotice(t *testing.T) {
	for size := decisionPromptBudget - 60; size <= decisionPromptBudget+2; size++ {
		text := "Explico tudo. A" + strings.Repeat("a", size-2) + "?"
		_, details := decisionPromptText(text)
		if n := utf8.RuneCountInString(details); n > decisionPromptBudget {
			t.Fatalf("question of %d: details of %d", size, n)
		}
		if details != text && !strings.HasSuffix(details, "\n"+restInSession) && !strings.HasSuffix(details, decisionQuestionThere) {
			t.Fatalf("question of %d: nothing says a text was left out: %q", size, details[max(0, len(details)-80):])
		}
	}
}

// What comes right after the question qualifies it.
func TestTheRemarkAfterAQuestionStays(t *testing.T) {
	const warning = "Atenção: apaga o banco de teste."
	long := strings.Repeat("Explico. ", 600)
	title, details := decisionPromptText(long + "Posso publicar? " + warning)
	if title != "Posso publicar?" || !strings.HasSuffix(details, "Explico.\n"+warning+"\n"+restInSession) || utf8.RuneCountInString(details) > decisionPromptBudget {
		t.Fatalf("title = %q, details = %q", title, details)
	}
	title, details = decisionPromptText("O que muda? " + long + "Posso publicar? " + warning)
	if title != decisionPromptUntitled || !strings.HasSuffix(details, "\nO que muda?\nPosso publicar?\n"+warning+"\n"+restInSession) || utf8.RuneCountInString(details) > decisionPromptBudget {
		t.Fatalf("title = %q, details = %q", title, details)
	}
	// A long text after the question leaves the short one before it.
	if _, details = decisionPromptText("Os testes passaram. Posso publicar? " + warning + " " + long); !strings.HasPrefix(details, "Os testes passaram.\n"+warning+" Explico.") || !strings.HasSuffix(details, restInSession) {
		t.Fatalf("details = %q", details)
	}
	// Long options do not take its place either.
	card := promptCard(t, long+"Posso publicar? "+warning, sessionprompt.Option{Label: "Sim", Description: strings.Repeat("d", 1800)}, sessionprompt.Option{Label: "Não", Description: strings.Repeat("e", 1800)})
	if !strings.Contains(card.Context, "\n"+warning+"\n") {
		t.Fatalf("context = %q", card.Context)
	}
	wide := strings.Repeat("palavra ", 270) + "certo?"
	card = promptCard(t, wide+" "+warning+" "+strings.Repeat("Explico. ", 10), sessionprompt.Option{Label: "Sim", Description: strings.Repeat("d", 1800)}, sessionprompt.Option{Label: "Não", Description: strings.Repeat("e", 1800)})
	if !strings.HasPrefix(card.Context, wide+" "+warning) && !strings.HasPrefix(card.Context, wide+"\n"+warning) {
		t.Fatalf("context = %q", card.Context)
	}
}
