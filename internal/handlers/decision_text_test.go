package handlers

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"openpoet/internal/application"
	"openpoet/internal/database"
	"openpoet/internal/sessionprompt"
)

func choiceQuestion(id, prompt, recommended string) application.ArtifactQuestionView {
	return application.ArtifactQuestionView{ID: id, Prompt: prompt, Type: application.ArtifactQuestionSingle, Recommended: []string{"a"},
		Options: []application.ArtifactQuestionOption{{ID: "a", Label: recommended}, {ID: "b", Label: "Outra"}}}
}

// An artifact's card says each thing once: the question in the title, the
// others in the list, the summary whole, and the artifact's name in none of
// them (the origin has it).
func TestArtifactCardSaysEachThingOnceAndWhole(t *testing.T) {
	summary := "Segunda proposta. Cada mesa ganha um cardápio, e o cliente pede pelo celular. " +
		strings.Repeat("O garçom confirma os pratos antes de a cozinha começar. ", 4) + "Faltam duas escolhas."
	artifact := application.ArtifactView{ID: "a1", Title: "Estudo: painel da loja de exemplo", Summary: summary}
	card := decisionArtifactCard(artifact, []application.ArtifactQuestionView{
		choiceQuestion("D1", "Onde o cliente paga a conta?", "No balcão"),
		choiceQuestion("D2", "Qual cor usar na capa?", "Verde"),
	}, "Loja")
	if card.Question != "Onde o cliente paga a conta? (e mais 1 decisão)" {
		t.Fatalf("question = %q", card.Question)
	}
	want := "→ recomendado: No balcão\n\nMais 1 decisão:\n- Qual cor usar na capa? → recomendado: Verde\n\n" + summary
	if card.Context != want {
		t.Fatalf("context = %q\nwant      %q", card.Context, want)
	}
	if text := card.Question + card.Context; strings.Contains(text, artifact.Title) || strings.Contains(text, "…") {
		t.Fatalf("the title is repeated or a text is cut: %q", text)
	}
}

func TestArtifactCardWithoutSummaryAndWithAHugeOne(t *testing.T) {
	q := []application.ArtifactQuestionView{choiceQuestion("D1", "Publicar?", "Sim")}
	for _, summary := range []string{"", "Plano", "Publicar?", "Plano\nPublicar?"} { // none, and ones that only repeat a title
		card := decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano", Summary: summary}, q, "")
		if card.Question != "Publicar?" || card.Context != "→ recomendado: Sim\n\nAbra o Artifact para ver as opções e os prós e contras." {
			t.Fatalf("card = %q / %q", card.Question, card.Context)
		}
	}
	card := decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano", Summary: strings.Repeat("Uma frase com ação e coração. ", 100)}, q, "")
	if n := utf8.RuneCountInString(card.Context); n > decisionSummaryLimit+40 || !strings.HasSuffix(card.Context, "ação e coração.") {
		t.Fatalf("context (%d) = %q", n, card.Context)
	}
	short := decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano", Summary: "Curto."}, q, "")
	if utf8.RuneCountInString(short.Context) < 40 {
		t.Fatalf("context is under the least a card takes: %q", short.Context)
	}
}

// A question too long for a title is asked by its own question, and the rest
// of it goes in the context; one with no question that fits goes whole in the
// list.
func TestArtifactCardWithALongQuestion(t *testing.T) {
	long := strings.Repeat("Explicação comprida do que está em jogo. ", 6) + "Seguimos por este caminho?"
	card := decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano"}, []application.ArtifactQuestionView{choiceQuestion("D1", long, "Sim")}, "")
	if card.Question != "Seguimos por este caminho?" || strings.Contains(card.Context, card.Question) ||
		!strings.HasPrefix(card.Context, "Explicação comprida do que está em jogo. ") || !strings.Contains(card.Context, "em jogo.\n\n→ recomendado: Sim") {
		t.Fatalf("card = %q / %q", card.Question, card.Context)
	}
	card = decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano", Summary: long}, []application.ArtifactQuestionView{choiceQuestion("D1", long, "Sim")}, "")
	if strings.Count(card.Context, "em jogo.") != 6 {
		t.Fatalf("the summary repeats the question: %q", card.Context)
	}
	card = decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano", Summary: strings.TrimSuffix(long, "Seguimos por este caminho?")}, []application.ArtifactQuestionView{choiceQuestion("D1", long, "Sim")}, "")
	if strings.Count(card.Context, "em jogo.") != 6 {
		t.Fatalf("the summary repeats the explanation: %q", card.Context)
	}
	card = decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano", Summary: "O backup terminou."}, []application.ArtifactQuestionView{choiceQuestion("D1", "O backup terminou. Publicar?", "Sim")}, "")
	if strings.Contains(card.Context, "backup") {
		t.Fatalf("the summary repeats the title: %q", card.Context)
	}
	endless := strings.Repeat("palavra ", 40) + "fim?"
	card = decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano"}, []application.ArtifactQuestionView{choiceQuestion("D1", endless, "Sim"), choiceQuestion("D2", "E depois?", "Nada")}, "")
	for _, same := range []string{endless, "E depois?", "Versão nova. E depois?"} {
		again := decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Plano", Summary: same}, []application.ArtifactQuestionView{choiceQuestion("D1", endless, "Sim"), choiceQuestion("D2", "E depois?", "Nada")}, "")
		if strings.Count(again.Context, "E depois?") != 1 || strings.Count(again.Context, endless) != 1 {
			t.Fatalf("the summary repeats a question: %q", again.Context)
		}
	}
	if !strings.Contains(card.Context, "Decisões pendentes:\n- "+endless+" → recomendado: Sim\n- E depois? → recomendado: Nada") || strings.Contains(card.Context, "%!") {
		t.Fatalf("card = %q / %q", card.Question, card.Context)
	}
}

func TestSplitAndFitSentences(t *testing.T) {
	text := "O Dr. Silva aprovou a v0.4.4 em 1.200 lojas. Vale para 2027? Sim (veja o anexo). E depois… nada muda."
	want := []string{"O Dr. Silva aprovou a v0.4.4 em 1.200 lojas.", "Vale para 2027?", "Sim (veja o anexo).", "E depois… nada muda."}
	if got := splitSentences(text); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sentences = %q", got)
	}
	for limit := 0; limit <= utf8.RuneCountInString(text); limit++ {
		got := fitSentences(text, limit)
		if utf8.RuneCountInString(got) > limit || !strings.HasPrefix(text, got) || (got != "" && !strings.ContainsAny(got[len(got)-1:], ".?")) {
			t.Fatalf("limit %d = %q", limit, got)
		}
	}
	if got := fitWords("palavras compridas sem ponto final nenhum", 22); got != "palavras compridas…" {
		t.Fatalf("fitWords = %q", got)
	}
}

// What does not fit gives way to the question and the options, never the
// other way round.
func TestLongPromptsKeepTheQuestionAndTheOptions(t *testing.T) {
	session := &database.Session{ID: "sess-1"}
	question := "P" + strings.Repeat("ergunta comprida p", 11) + "vale?" // over what a title with a suffix takes
	multi := &sessionprompt.Question{ID: "h_1", Kind: sessionprompt.KindAskUserQuestion, AcceptsText: true, Questions: []sessionprompt.SubQuestion{{
		MultiSelect: true, Text: strings.Repeat("Explicação do que está em jogo. ", 200) + question, Options: []sessionprompt.Option{{Index: 1, Label: "Uma"}, {Index: 2, Label: "Outra"}}}}}
	command, _ := decisionPromptCard(session, "", multi)
	if !strings.Contains(command.Context, "\n"+question+"\nOpções:\n- Uma\n- Outra") || strings.Contains(command.Context, "…") {
		t.Fatalf("context = %q", command.Context)
	}
	label := strings.Repeat("opção comprida ", 30) + "fim"
	single := &sessionprompt.Question{ID: "h_2", Kind: sessionprompt.KindAskUserQuestion, AcceptsText: true, Text: "Qual?",
		Options: []sessionprompt.Option{{Index: 1, Label: label}, {Index: 2, Label: "Outra"}}}
	command, _ = decisionPromptCard(session, "", single)
	if !strings.Contains(command.Context, "Opções por extenso:\n- 1. "+label+"\n\n") || utf8.RuneCountInString(command.Options[0].Label) > application.MaxDecisionMonitorLabelRunes {
		t.Fatalf("a long option is not whole on the card: %+v", command)
	}

	// Options that take the whole card still leave the question in it.
	asked := strings.Repeat("palavra ", 28) + "fim?"
	single.Text = asked
	for _, sizes := range [][]int{{1009, 950, 950, 950}, {1001, 950, 950, 950}, {1500, 1500, 1500, 1500}, {9000, 1}} {
		single.Options = nil
		for i, n := range sizes {
			single.Options = append(single.Options, sessionprompt.Option{Index: i + 1, Label: "x", Description: strings.Repeat("d", n)})
		}
		command, _ = decisionPromptCard(session, "", single)
		if !strings.HasPrefix(command.Context, asked+"\n\n") || utf8.RuneCountInString(command.Context) > decisionContextLimit {
			t.Fatalf("sizes %v: context = %q", sizes, command.Context)
		}
	}

	// So do several questions, each with options of its own.
	big := sessionprompt.SubQuestion{Text: "Primeira?"}
	for i := range 4 {
		big.Options = append(big.Options, sessionprompt.Option{Index: i + 1, Label: "opção", Description: strings.Repeat("d", 1000)})
	}
	group := &sessionprompt.Question{ID: "h_3", Kind: sessionprompt.KindAskUserQuestion, AcceptsText: true,
		Questions: []sessionprompt.SubQuestion{big, {Text: "Segunda?", Options: []sessionprompt.Option{{Index: 1, Label: "A", Description: "um"}}}, {Text: strings.Repeat("Explico. ", 900) + "Terceira?"}}}
	command, _ = decisionPromptCard(session, "", group)
	if n := utf8.RuneCountInString(command.Context); n > decisionContextLimit || !strings.Contains(command.Context, "1. Primeira?\n   - opção\n") ||
		!strings.Contains(command.Context, "\n2. Segunda?\n   - A") || !strings.Contains(command.Context, "Terceira?\nO restante está na sessão.") {
		t.Fatalf("grouped (%d) = %q", n, command.Context)
	}

	// The long one takes the room the short one leaves.
	long := "Contexto. P" + strings.Repeat("a b", 700) + "?"
	group.Questions = []sessionprompt.SubQuestion{{Text: long}, {Text: "Onde?"}}
	command, _ = decisionPromptCard(session, "", group)
	if !strings.Contains(command.Context, "1. "+long+"\n2. Onde?\n\n") {
		t.Fatalf("grouped = %q", command.Context)
	}
	// A multi-select loses what its options mean before their names.
	multi.Questions[0] = sessionprompt.SubQuestion{MultiSelect: true, Text: "Quais?", Options: []sessionprompt.Option{{Index: 1, Label: "A", Description: strings.Repeat("d", 4000)}, {Index: 2, Label: "B"}}}
	command, _ = decisionPromptCard(session, "", multi)
	if !strings.HasPrefix(command.Context, "Opções:\n- A\n- B\nO restante está na sessão.\n\n") {
		t.Fatalf("multi = %q", command.Context)
	}
	// Two long labels that start alike are told apart by their numbers.
	single.Options = []sessionprompt.Option{{Index: 1, Label: strings.Repeat("mesmo ", 51) + "A"}, {Index: 2, Label: strings.Repeat("mesmo ", 51) + "B"}}
	command, _ = decisionPromptCard(session, "", single)
	if !strings.HasPrefix(command.Options[1].Label, "2. mesmo") || !strings.Contains(command.Context, "- 2. mesmo") || !strings.Contains(command.Context, "mesmo B\n") {
		t.Fatalf("options = %+v, context = %q", command.Options, command.Context)
	}

	// Short questions keep the names of all their options, whatever the first ones mean.
	names := func(description string) (out []sessionprompt.Option) {
		for i := range 4 {
			out = append(out, sessionprompt.Option{Index: i + 1, Label: strings.Repeat("n", 300), Description: description})
		}
		return out
	}
	group.Questions = []sessionprompt.SubQuestion{{Text: strings.Repeat("Explico. ", 500) + "Quais?", MultiSelect: true}, {Text: "Onde?"}}
	command, _ = decisionPromptCard(session, "", group)
	if !strings.Contains(command.Context, "Quais? (pode escolher mais de uma)\n2. Onde?") {
		t.Fatalf("grouped = %q", command.Context)
	}
	group.Questions = []sessionprompt.SubQuestion{{Text: "Um?", Options: names(strings.Repeat("d", 400))}, {Text: "Dois?", Options: names("")}}
	command, _ = decisionPromptCard(session, "", group)
	if n := strings.Count(command.Context, "- "+strings.Repeat("n", 300)); n != 8 {
		t.Fatalf("%d options = %q", n, command.Context)
	}
	if title, details := decisionPromptText("Concluí os testes. P" + strings.Repeat("alavra p", 600) + "?"); title == "" || details != "Concluí os testes.\nA pergunta inteira está na sessão." {
		t.Fatalf("title = %q, details = %q", title, details)
	}
	if title, _ := decisionPromptText(strings.Repeat("Explico tudo. ", 20) + "A versão escolhida foi 2. Podemos publicar?"); title != "Podemos publicar?" {
		t.Fatalf("title = %q", title)
	}
	if title, details := decisionPromptText("O que muda? " + strings.Repeat("Explico. ", 500) + "Autoriza" + strings.Repeat(" isto e", 30) + " tudo?"); title != decisionPromptUntitled || !strings.HasSuffix(details, " tudo?\nO restante está na sessão.") {
		t.Fatalf("an earlier question took the title: %q, %q", title, details)
	}
	if title, _ := decisionPromptText(strings.Repeat("Contexto. ", 420) + "Posso publicar?!"); title != "Posso publicar?!" {
		t.Fatalf("title = %q", title)
	}
	if got := fitSentences("Migrar somente para a versão\n2.5 ou superior.", 30); got != "" {
		t.Fatalf("half a sentence = %q", got)
	}
	if got := withoutSentence("O backup terminou. Publicar? A janela fecha às 18h.", "O backup terminou. Publicar?"); got != "A janela fecha às 18h." {
		t.Fatalf("withoutSentence = %q", got)
	}
	if got := fitShares([]string{strings.Repeat("Passo concluído\n", 500) + "Publicar?", "Onde?"}, 2000); !strings.HasSuffix(got[0], "concluído Publicar?") || got[1] != "Onde?" {
		t.Fatalf("fitShares = %q", got)
	}
	for _, one := range []string{"A empresa Exemplo S.A. NÃO autorizou.", "A empresa Exemplo Ltda. NÃO autorizou.", "Excluir o banco\n**somente após validar**."} {
		if got := splitSentences(one); len(got) != 1 {
			t.Fatalf("sentences = %q", got)
		}
	}
	if got := splitSentences("Fazer\n* depois"); len(got) != 2 {
		t.Fatalf("an item went on with the line before it: %q", got)
	}
	for _, empty := range []string{"", "\u00a0", "# \u00a0", "# ", "##"} {
		if title, details := decisionPromptPlan(empty); title != "Aprovar o plano desta sessão?" || details != "" {
			t.Fatalf("empty plan %q = %q, %q", empty, title, details)
		}
	}
	if title, _ := decisionPromptPlan("scp backup.sql servidor:"); title != "Aprovar o plano «scp backup.sql servidor:»?" {
		t.Fatalf("plan = %q", title)
	}
	for plan, want := range map[string]string{"#\n## Migração": "Migração", "# Plano: git add .": "git add ."} {
		if title, _ := decisionPromptPlan(plan); title != "Aprovar o plano «"+want+"»?" {
			t.Fatalf("plan %q = %q", plan, title)
		}
	}
	if got := splitSentences("find . -name 'cache?' -delete"); len(got) != 1 {
		t.Fatalf("a command was split: %q", got)
	}
	if got := splitSentences("Posso apagar o que casa com `cache?` **sem tocar no resto**? (só em teste)"); len(got) != 1 {
		t.Fatalf("a question was split: %q", got)
	}
	if title, _ := decisionPromptText(strings.Repeat("Explico. ", 500) + "Posso publicar? (só em teste)"); title != "Posso publicar? (só em teste)" {
		t.Fatalf("title = %q", title)
	}
	if got := splitSentences("Excluir o que tem mais de\n**30 dias**."); len(got) != 1 {
		t.Fatalf("a line was cut: %q", got)
	}
	if title, _ := decisionPromptPlan("#\nExcluir os backups\nsomente após validar."); title != "Aprovar o plano desta sessão?" {
		t.Fatalf("plan = %q", title)
	}
	if got := fitSentences("git add . ':!secrets.env'", 9); got != "" {
		t.Fatalf("half a command = %q", got)
	}
	if title, _ := decisionPromptPlan("cd .."); title != "Aprovar o plano «cd ..»?" {
		t.Fatalf("plan = %q", title)
	}
	multi.Questions[0] = sessionprompt.SubQuestion{MultiSelect: true, Text: strings.Repeat("Explico. ", 280) + "Quais?", Options: []sessionprompt.Option{{Index: 1, Label: "A", Description: strings.Repeat("d", 1000)}, {Index: 2, Label: "B", Description: strings.Repeat("d", 1000)}, {Index: 3, Label: "C", Description: strings.Repeat("d", 1000)}}}
	if command, _ = decisionPromptCard(session, "", multi); strings.Count(command.Context, "O restante está na sessão.") != 1 {
		t.Fatalf("multi = %q", command.Context)
	}
	if title, details := decisionPromptPlan("Excluir os backups\nsomente após validar a réplica."); title != "Aprovar o plano desta sessão?" || details != "Excluir os backups\nsomente após validar a réplica." {
		t.Fatalf("plan = %q, %q", title, details)
	}
	if title, _ := decisionPromptPlan("git add .\n- depois"); title != "Aprovar o plano «git add .»?" {
		t.Fatalf("plan = %q", title)
	}
	if got := withoutSentence(strings.Repeat("a", 210)+"."+strings.Repeat(" \n", 2000)+"Publicar?", "Publicar?"); got != strings.Repeat("a", 210)+"." {
		t.Fatalf("withoutSentence = %q", got)
	}
	if got := fitQuestion(strings.Repeat("palavra ", 500)+"fim?", 3000, ""); got != "A pergunta inteira está na sessão." {
		t.Fatalf("fitQuestion = %q", got)
	}
	single.Text = strings.Repeat("Explico. ", 330) + "Publicar?"
	single.Options = []sessionprompt.Option{{Index: 1, Label: "Sim", Description: strings.Repeat("d ", 900)}, {Index: 2, Label: "Não"}}
	if command, _ = decisionPromptCard(session, "", single); command.Question != "Publicar?" || strings.Contains(command.Context, "A pergunta inteira") || !strings.Contains(command.Context, "Explico.\nO restante está na sessão.\n\nOpções por extenso:\n- Sim: d d") {
		t.Fatalf("command = %q, %q", command.Question, command.Context)
	}
	if title, _ := decisionPromptText(strings.Repeat("Explicação detalhada. ", 200) + "Posso publicar? (Só em homologação.)"); title != "Posso publicar? (Só em homologação.)" {
		t.Fatalf("title = %q", title)
	}
	if got := questionsIn("Explico. Posso publicar? (Só no ambiente de testes (QA).)"); len(got) != 1 || !asks(got[0]) || got[0] != "Posso publicar? (Só no ambiente de testes (QA).)" {
		t.Fatalf("questionsIn = %q", got)
	}
	if got := fitSentences("find . -name 'cache?' \\\n  -delete", 21); got != "" {
		t.Fatalf("half a command = %q", got)
	}
	if got := withoutSentence("Terminei. Publicar? (Só em homologação.) Obrigado.", "Publicar?"); got != "Terminei.\n(Só em homologação.) Obrigado." {
		t.Fatalf("withoutSentence = %q", got)
	}
	if got := questionsIn("O que mudou? Explico. Posso publicar em produção (hoje)?"); len(got) != 2 || got[1] != "Posso publicar em produção (hoje)?" {
		t.Fatalf("questionsIn = %q", got)
	}
	if got := fitSentences(`git commit -m "Corrigir login. Atualizar testes" --dry-run`, 30); got != "" {
		t.Fatalf("half a command = %q", got)
	}
	if got := fitSentences(`O aviso diz "Pronto." Depois confirme o resto.`, 30); got != `O aviso diz "Pronto."` {
		t.Fatalf("fitSentences = %q", got)
	}
	remark := choiceQuestion("D1", "Publicar? (Só em homologação.)", "Sim")
	if got := decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Entrega", Summary: "Publicar?"}, []application.ArtifactQuestionView{remark}, ""); strings.Contains(got.Context, "Publicar?") {
		t.Fatalf("the question is said twice: %q", got.Context)
	}
	if got := decisionArtifactCard(application.ArtifactView{ID: "a1", Title: "Entrega"}, []application.ArtifactQuestionView{{ID: "T", Prompt: "Qual nome?", Type: application.ArtifactQuestionText}}, ""); strings.Contains(got.Context, "opções") {
		t.Fatalf("a text question has no options: %q", got.Context)
	}
	if title, details := decisionPromptPlan("1. Validar o backup\n2. Excluir o banco de teste"); title != "Aprovar o plano desta sessão?" || !strings.HasPrefix(details, "1. Validar") {
		t.Fatalf("plan = %q, %q", title, details)
	}
	if got := splitSentences("A entrega sai às 9:45. A versão é a 0.1.3. Inclui “Menos busca. Mais tempo.” no topo."); len(got) != 3 {
		t.Fatalf("splitSentences = %q", got)
	}
	if got := fitSentences("rsync -a --delete src/ dst/ \\\n  --dry-run", 35); got != "" {
		t.Fatalf("half a command = %q", got)
	}
	long = "P" + strings.Repeat("a", 210) + "?"
	if got := fitQuestion(strings.Repeat("Explico. ", 100)+"A operação é irreversível. "+long, 400, "O restante está na sessão."); !strings.HasPrefix(got, "Explico. ") || !strings.HasSuffix(got, "Explico.\n"+long+"\nO restante está na sessão.") || utf8.RuneCountInString(got) > 400 {
		t.Fatalf("fitQuestion = %q", got)
	}
	if got := fitSentences("Publicar somente após\n15 de janeiro.", 25); got != "" {
		t.Fatalf("half a sentence = %q", got)
	}
	if title, details := decisionPromptPlan("~~~sh\n# ver o cache\n~~~"); title != "Aprovar o plano desta sessão?" || details != "~~~sh\n# ver o cache\n~~~" {
		t.Fatalf("plan = %q, %q", title, details)
	}
	if title, details := decisionPromptText(strings.Repeat("Explicação detalhada. ", 200) + "Publicar?"); title != "Publicar?" || !strings.HasSuffix(details, "detalhada.\nO restante está na sessão.") {
		t.Fatalf("title = %q, details = %q", title, details)
	}
	if _, details := decisionPromptPlan(strings.Repeat("Passo completo.\n", 240) + "Excluir o banco de teste\nsomente depois de validar o backup na réplica e confirmar a volta de tudo. " + strings.Repeat("Mais. ", 60)); strings.Contains(details, "Excluir") != strings.Contains(details, "somente depois") {
		t.Fatalf("a step lost its condition: %q", details)
	}
	if _, details := decisionPromptPlan("# Plano: Limpar\n````\n```\n# nota\n````\n# Fim"); details != "````\n```\n# nota\n````\nFim" {
		t.Fatalf("plan = %q", details)
	}
	wide := strings.Repeat("palavra ", 300) + "certo?"
	multi.Questions[0] = sessionprompt.SubQuestion{MultiSelect: true, Text: wide, Options: []sessionprompt.Option{{Index: 1, Label: "A", Description: strings.Repeat("d", 1100)}, {Index: 2, Label: "B", Description: strings.Repeat("d", 1100)}}}
	if command, _ = decisionPromptCard(session, "", multi); !strings.HasPrefix(command.Context, wide+"\nOpções:\n- A\n- B\n") {
		t.Fatalf("multi = %q", command.Context)
	}
	if _, details := decisionPromptPlan("# Plano: Limpar\n```\n# rm -rf /tmp/cache\n```\n## Fim"); details != "```\n# rm -rf /tmp/cache\n```\nFim" {
		t.Fatalf("plan = %q", details)
	}
	if text := "O que faz o botão Excluir? Remove também os anexos."; withoutSentence(text, "Excluir?") != text {
		t.Fatalf("part of a sentence was dropped: %q", withoutSentence(text, "Excluir?"))
	}

	// The title's question may go over two lines, and a plan may be one paragraph.
	title, details := decisionPromptText(strings.Repeat("Explico tudo. ", 20) + "Podemos\npublicar?")
	if title != "Podemos publicar?" || strings.Contains(details, "publicar") {
		t.Fatalf("title = %q, details = %q", title, details)
	}
	if got := withoutSentence("Explico. Excluir? A URL é https://example.com/Excluir?modo=1.", "Excluir?"); got != "Explico.\nA URL é https://example.com/Excluir?modo=1." {
		t.Fatalf("withoutSentence = %q", got)
	}
	if got := fitSentences("Publique apenas se\na conta fechar "+strings.Repeat("x", 700), 600); got != "" {
		t.Fatalf("half a sentence = %q", got)
	}
	if _, details = decisionPromptPlan("# Plano: Migração\n## Passos\n" + strings.Repeat("Executar a validação. ", 300)); !strings.HasPrefix(details, "Passos\nExecutar a validação. Executar") {
		t.Fatalf("plan = %q", details)
	}
	if _, details = decisionPromptPlan("# Plano: Migração\n\n" + strings.Repeat("Um passo curto. ", 300)); !strings.HasPrefix(details, "Um passo curto. ") || !strings.HasSuffix(details, "curto.\nO plano continua na sessão.") {
		t.Fatalf("plan = %q", details)
	}
}

func TestSessionPromptCardsAreWholeAndSayWhatIsAsked(t *testing.T) {
	session := &database.Session{ID: "sess-1", Name: "nome da sessão", ProjectID: 3}
	group := &sessionprompt.Question{ID: "h_1", Kind: sessionprompt.KindAskUserQuestion, AcceptsText: true, ToolName: "AskUserQuestion", ToolInput: `{"questions":[]}`,
		Questions: []sessionprompt.SubQuestion{
			{Header: "Conta", Text: strings.Repeat("Explicação da conta de teste. ", 30) + "Qual conta uso?", Options: []sessionprompt.Option{{Index: 1, Label: "A minha", Description: "com acesso"}, {Index: 2, Label: "Outra"}}},
			{Header: "Gasto", Text: "Qual o teto?", MultiSelect: true, Options: []sessionprompt.Option{{Index: 1, Label: "R$ 1"}, {Index: 2, Label: "R$ 5"}}},
		}}
	command, fits := decisionPromptCard(session, "web", group)
	if !fits || command.Question != "Responder a 2 perguntas: Conta, Gasto" {
		t.Fatalf("command = %+v %v", command, fits)
	}
	for _, want := range []string{"Qual conta uso?\n   - A minha: com acesso\n   - Outra\n2. Qual o teto? (pode escolher mais de uma)\n   - R$ 1", "A sessão está parada"} {
		if !strings.Contains(command.Context, want) {
			t.Fatalf("context lacks %q: %q", want, command.Context)
		}
	}
	if strings.ContainsAny(command.Context, "…{") || strings.Contains(command.Context, session.Name) {
		t.Fatalf("context is cut, technical or repeats the origin: %q", command.Context)
	}

	plan := &sessionprompt.Question{ID: "h_2", Kind: sessionprompt.KindPlanApproval, AcceptsText: true, ToolName: "ExitPlanMode",
		Text:    "# Plano: Trocar o cache\n\n## Passos\n- medir\n- trocar\n" + strings.Repeat("Mais uma linha do plano.\n", 300),
		Options: []sessionprompt.Option{{Index: 1, Label: "Approve"}, {Index: 4, Label: "Keep planning"}}}
	command, fits = decisionPromptCard(session, "web", plan)
	if !fits || command.Question != "Aprovar o plano «Trocar o cache»?" || !strings.HasPrefix(command.Context, "Passos\n- medir\n- trocar\n") ||
		!strings.Contains(command.Context, "Mais uma linha do plano.\nO plano continua na sessão.\n\n") || utf8.RuneCountInString(command.Context) > decisionContextLimit {
		t.Fatalf("plan = %q / %q", command.Question, command.Context)
	}
}

// Only OpenPoet's own monitors get the longer texts: an agent still writes a
// short context, and saying it is a monitor changes nothing.
func TestLongContextIsForMonitorsOnly(t *testing.T) {
	api, _ := decisionEnforcementFixture(t)
	services, _ := api.platformApplicationServices()
	command := application.CreateDecisionCommand{Owner: application.DecisionOwner{Type: application.DecisionOwnerSession, ID: "sess-enf"},
		Question: "Seguir?", Context: strings.Repeat("á", 701), Kind: "open", Urgency: "today", Effort: "quick", Monitor: true,
		Authorization: application.ActionAuthorization{Actor: application.Actor{Type: "session", ID: "sess-enf"}}}
	if _, err := services.Collaboration.Decisions.Create(context.Background(), command); err == nil {
		t.Fatal("a session wrote a context over 700 characters")
	}
	asker := command.Authorization
	command.DedupeKey = "k"
	command.Authorization.Actor = application.Actor{Type: "system", ID: "test-monitor"}
	created, err := services.Collaboration.Decisions.Create(context.Background(), command)
	if err != nil || utf8.RuneCountInString(created.Card.Context) != 701 {
		t.Fatalf("monitor card = %+v, %v", created, err)
	}
	long := strings.Repeat("é", 702)
	if _, err := services.Collaboration.Decisions.RefreshOpenByKey(context.Background(), command.Owner, "k", application.RefreshDecisionCommand{Context: &long, Monitor: true}, asker); err == nil {
		t.Fatal("a session rewrote a card with a context over 700 characters")
	}
	if ok, err := services.Collaboration.Decisions.RefreshOpenByKey(context.Background(), command.Owner, "k", application.RefreshDecisionCommand{Context: &long, Monitor: true}, command.Authorization); err != nil || !ok {
		t.Fatalf("monitor refresh = %v, %v", ok, err)
	}
}

// A card already open when the server starts gets the texts this version
// writes; one whose context the person asked about keeps its own.
func TestOpenArtifactCardsGetTheNewTextsAtStart(t *testing.T) {
	api, project := decisionEnforcementFixture(t)
	ctx := context.Background()
	artifact := publishArtifact(t, api, project.ID, "Rollout plan", artifactPage(artifactQ1))
	api.syncArtifactDecision(ctx, artifact)
	card := openArtifactCard(t, api)
	old := func() {
		t.Helper()
		if _, err := api.db.ExecContext(ctx, `UPDATE decision_cards SET question = 'velho' WHERE id = ?`, card.ID); err != nil {
			t.Fatal(err)
		}
	}
	old()
	api.mergeLegacyArtifactCards(ctx)
	if got := openArtifactCard(t, api); got.ID != card.ID || got.Number != card.Number || got.Question != "Ship it today?" {
		t.Fatalf("card at start = %+v", got)
	}
	old()
	if _, err := api.db.ExecContext(ctx, `UPDATE decision_cards SET context_requested_at = CURRENT_TIMESTAMP, context_request = 'por quê?' WHERE id = ?`, card.ID); err != nil {
		t.Fatal(err)
	}
	api.mergeLegacyArtifactCards(ctx)
	if got := openArtifactCard(t, api); got.Question != "velho" {
		t.Fatalf("a card with a context request was rewritten: %+v", got)
	}
	// An old card of one question still goes, and the artifact's own stays as it is.
	if _, err := api.db.ExecContext(ctx, `UPDATE decision_cards SET dedupe_key = dedupe_key || ':Q1', context_requested_at = NULL, context_request = '' WHERE id = ?`, card.ID); err != nil {
		t.Fatal(err)
	}
	api.syncArtifactDecision(ctx, artifact)
	own := openArtifactCard(t, api)
	if _, err := api.db.ExecContext(ctx, `UPDATE decision_cards SET question = 'velho', context_requested_at = CURRENT_TIMESTAMP, context_request = 'por quê?' WHERE id = ?`, own.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := api.db.ExecContext(ctx, `UPDATE decision_cards SET status = 'queued' WHERE id = ?`, card.ID); err != nil {
		t.Fatal(err)
	}
	api.mergeLegacyArtifactCards(ctx)
	if got := openArtifactCard(t, api); got.ID != own.ID || got.Question != "velho" {
		t.Fatalf("after merging the old card: %+v", got)
	}
	// The same when the session is over, without a context request.
	if _, err := api.db.ExecContext(ctx, `UPDATE decision_cards SET context_requested_at = NULL, context_request = '' WHERE id = ?`, own.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := api.db.ExecContext(ctx, `UPDATE decision_cards SET status = 'queued' WHERE id = ?`, card.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := api.db.ExecContext(ctx, `UPDATE sessions SET status = 'stopped' WHERE id = ?`, own.Owner.ID); err != nil {
		t.Fatal(err)
	}
	api.mergeLegacyArtifactCards(ctx)
	if got := openArtifactCard(t, api); got.ID != own.ID || got.Question != "velho" {
		t.Fatalf("the card of a closed session: %+v", got)
	}
}
