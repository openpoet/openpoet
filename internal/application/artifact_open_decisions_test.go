package application

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"openpoet/internal/database"
)

func decisionsPage(body string) string {
	return "<!doctype html><html><body><h1>Plan</h1>" + body + "</body></html>"
}

func questionsBlock(ids ...string) string {
	var items []string
	for _, id := range ids {
		items = append(items, `{"id":"`+id+`","prompt":"Which?","type":"single","recommended":"a","options":[{"id":"a","label":"A"},{"id":"b","label":"B"}]}`)
	}
	return `<script type="application/json" id="openpoet-questions">{"questions":[` + strings.Join(items, ",") + `]}</script>`
}

// twelveDecisions has the structure of the page that made this a rule: a
// numbered section of cards, each with lettered options (the closing </p> is
// missing), the recommended one in bold, and no question declared.
func twelveDecisions(marked int) string {
	var sb strings.Builder
	sb.WriteString(`<section id="resumo"><h2>1. Resumo</h2><p>Três fases. A primeira só lê e avisa.</p></section>` +
		`<section id="decisoes"><h2>11. Decisões em aberto</h2><p>Responder "recomendadas" aceita todas.</p><div class="dec">`)
	for i := 1; i <= 12; i++ {
		attribute := ""
		if i <= marked {
			attribute = fmt.Sprintf(` data-openpoet-question="D%d"`, i)
		}
		fmt.Fprintf(&sb, `<article id="d%d" class="card"%s><h3>%d. Assunto %d</h3><p>A. Como hoje. <b>B. Do jeito novo (recomendada).</b> C. Mais tarde.<p class="muted">Parado sem isso: a fase %d.</article>`, i, attribute, i, i, i)
	}
	sb.WriteString(`</div></section>`)
	return sb.String()
}

func questionIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("D%d", i+1)
	}
	return ids
}

func TestArtifactWithDecisionsAsTextIsRefused(t *testing.T) {
	ctx := context.Background()
	service, _, _ := artifactTestService(t)
	cases := []struct {
		name, content, format string
		missing               int // 0 when it is accepted
	}{
		{"twelve decisions, no question", decisionsPage(twelveDecisions(0)), "html", 12},
		{"twelve decisions, seven marked questions", decisionsPage(twelveDecisions(7) + questionsBlock(questionIDs(7)...)), "html", 5},
		{"twelve decisions, seven questions a script places", decisionsPage(twelveDecisions(0) + questionsBlock(questionIDs(7)...)), "html", 12},
		{"twelve decisions, twelve questions", decisionsPage(twelveDecisions(12) + questionsBlock(questionIDs(12)...)), "html", 0},
		{"twelve questions a script places", decisionsPage(twelveDecisions(0) + questionsBlock(questionIDs(12)...)), "html", 0},
		{"one question in a page of its own", decisionsPage(`<h2>Decisão que falta</h2><section data-openpoet-question="D1"><h3>Como subir</h3><p>A. Agora. B. À noite (recomendado).</p></section>` + questionsBlock("D1")), "html", 0},
		{"table of pending decisions", decisionsPage(`<h2>Decisões pendentes</h2><table><thead><tr><th>Decisão</th><th>Recomendação</th></tr></thead><tbody><tr><td>Região</td><td>Recomendo EU</td></tr><tr><td>Janela</td><td>Recomendo a noite</td></tr></tbody></table>`), "html", 2},
		{"english list", decisionsPage(`<h2>Open questions</h2><ul><li>Which region do we use?</li><li>Who approves?</li></ul>`), "html", 2},
		{"markdown", "# Plano\n\n## Decisões em aberto\n\n1. Região: A) EU (recomendada) B) US\n2. Janela: A) noite (recomendada) B) manhã\n", "markdown", 2},
		{"decisions already made", decisionsPage(`<h2>Decisões</h2><ul><li>Região: EU. Decidido em 12/12.</li><li>Janela: noite. Decidido em 12/12.</li></ul>`), "html", 0},
		{"report of the decisions taken", decisionsPage(`<h2>Decisões tomadas</h2><ul><li>Região: EU, a opção recomendada.</li><li>Janela: noite.</li></ul>`), "html", 0},
		{"nothing pending", decisionsPage(`<h2>Decisões pendentes</h2><p>Nenhuma.</p>`), "html", 0},
		{"nothing pending now", decisionsPage(`<h2>Open decisions</h2><p>None at the moment. The rollout goes on.</p>`), "html", 0},
		{"heading that names a declared question", decisionsPage(`<h2>Veredito: depende de uma decisão sua (D1)</h2><p>O resto está pronto.</p><section data-openpoet-question="D1"><h3>Como subir</h3></section>` + questionsBlock("D1")), "html", 0},
		{"no decision", decisionsPage(`<h2>Resumo</h2><p>Recomendo ler o anexo.</p><h2>Testes</h2><p>Passaram.</p>`), "html", 0},
		{"text of a script", decisionsPage(`<script>const h = "<h2>Decisões em aberto</h2><ul><li>A?</li></ul>";</script>`), "html", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, dry := range []bool{true, false} {
				_, err := service.Create(ctx, CreateArtifactCommand{Title: "Plan " + tc.name, Content: tc.content, Format: tc.format, DryRun: dry, Authorization: phase4Authorization()})
				if tc.missing == 0 {
					if err != nil {
						t.Fatalf("dry=%v: refused: %v", dry, err)
					}
					continue
				}
				if ErrorCode(err) != "undeclared_decisions" || !strings.Contains(err.Error(), fmt.Sprintf("leaves %d decision(s)", tc.missing)) {
					t.Fatalf("dry=%v: err = %v", dry, err)
				}
				for _, want := range []string{`id="openpoet-questions"`, "data-openpoet-option", "decisions_settled", "is not a reason"} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("the refusal lacks %q: %v", want, err)
					}
				}
			}
		})
	}
	if list, err := service.List(ctx, ArtifactListQuery{}); err != nil {
		t.Fatal(err)
	} else {
		for _, artifact := range list {
			if strings.Contains(artifact.Title, "no question") {
				t.Fatalf("a refused artifact was stored: %+v", artifact)
			}
		}
	}
}

func TestArtifactUpdateAndPatchCannotAddUndeclaredDecisions(t *testing.T) {
	ctx := context.Background()
	service, _, _ := artifactTestService(t)
	auth := phase4Authorization()
	created, err := service.Create(ctx, CreateArtifactCommand{Title: "Plan", Content: decisionsPage("<p>x</p>"), Authorization: auth})
	if err != nil {
		t.Fatal(err)
	}
	id := created.Artifact.ID
	if _, err := service.Update(ctx, UpdateArtifactCommand{ArtifactID: id, Content: decisionsPage(twelveDecisions(0)), Authorization: auth}); ErrorCode(err) != "undeclared_decisions" {
		t.Fatalf("update err = %v", err)
	}
	edits := []ArtifactEdit{{Old: "<p>x</p>", New: twelveDecisions(0)}}
	for _, dry := range []bool{true, false} {
		if _, err := service.Patch(ctx, PatchArtifactCommand{ArtifactID: id, BaseVersion: 1, Edits: edits, DryRun: dry, Authorization: auth}); ErrorCode(err) != "undeclared_decisions" {
			t.Fatalf("patch dry=%v err = %v", dry, err)
		}
	}
	if view, err := service.Get(ctx, id); err != nil || view.CurrentVersion != 1 {
		t.Fatalf("a refused version was stored: %+v %v", view, err)
	}
	edits[0].New = twelveDecisions(12) + questionsBlock(questionIDs(12)...)
	if result, err := service.Patch(ctx, PatchArtifactCommand{ArtifactID: id, BaseVersion: 1, Edits: edits, Authorization: auth}); err != nil || result.Version != 2 || result.Questions != 12 {
		t.Fatalf("patch with the questions = %+v, %v", result, err)
	}
}

func TestDecisionsSettledIsRecordedAndNeverRestsOnAnOpenCard(t *testing.T) {
	ctx := context.Background()
	service, db, _ := artifactTestService(t)
	auth := phase4Authorization()
	page := decisionsPage(twelveDecisions(0))
	create := func(settled string) (ArtifactPublishResult, error) {
		return service.Create(ctx, CreateArtifactCommand{Title: "Plan", Content: page, DecisionsSettled: settled, Authorization: auth})
	}
	decisions := NewDecisionService(db, nil)
	card := func(key string) *DecisionCreateResult {
		t.Helper()
		result, err := decisions.Create(ctx, CreateDecisionCommand{Owner: DecisionOwner{Type: DecisionOwnerSession, ID: "sess-x"}, Question: "Which way " + key + "?", Context: "The rollout has two ways and each one costs the same.", Kind: "yes_no", Urgency: "today",
			Effort: "quick", DedupeKey: key, Authorization: auth})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	waiting, cancelled, answered := card("w"), card("c"), card("a")
	if err := decisions.CancelOpenByKey(ctx, cancelled.Card.Owner, "c", "duplicate", auth); err != nil {
		t.Fatal(err)
	}
	if _, err := decisions.Answer(ctx, AnswerDecisionCommand{Ref: DecisionRef{ID: answered.Card.ID}, OptionID: answered.Card.Options[0].ID, Channel: "web", Authorization: auth}); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{
		"done",
		"The owner already has a card for these decisions",
		"O dono já tem um cartão próprio com estas decisões",
		"Decided in " + waiting.Card.Ref + " by the owner today",
		"Decided in " + cancelled.Card.Ref + " by the owner today",
		"Decided in D-999 by the owner on December 12",
	} {
		if _, err := create(reason); ErrorCode(err) != "invalid_decisions_settled" {
			t.Fatalf("%q: err = %v", reason, err)
		}
	}
	reason := "The owner chose all twelve in " + answered.Card.Ref + " on December 12"
	result, err := create(reason)
	if err != nil {
		t.Fatal(err)
	}
	view, err := service.Get(ctx, result.Artifact.ID)
	if err != nil || len(view.Versions) != 1 || view.Versions[0].DecisionsSettled != reason {
		t.Fatalf("version history = %+v, %v", view.Versions, err)
	}
	stored, err := db.ListArtifactDecisionExemptions(ctx, result.Artifact.ID)
	if err != nil || len(stored) != 1 || stored[0].Version != 1 || stored[0].CreatedBy == "" || !strings.Contains(stored[0].DecisionsJSON, "12. Assunto 12") {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
	// It is stated for each version: the next one is checked again.
	if _, err := service.Update(ctx, UpdateArtifactCommand{ArtifactID: result.Artifact.ID, Content: page + "\n", Authorization: auth}); ErrorCode(err) != "undeclared_decisions" {
		t.Fatalf("update err = %v", err)
	}
	// Not recorded when nothing had to be let through.
	clean, err := service.Create(ctx, CreateArtifactCommand{Title: "Clean", Content: decisionsPage("<p>x</p>"), DecisionsSettled: "nothing here is a decision at all", Authorization: auth})
	if err != nil {
		t.Fatal(err)
	}
	if stored, _ := db.ListArtifactDecisionExemptions(ctx, clean.Artifact.ID); len(stored) != 0 {
		t.Fatalf("recorded without need: %+v", stored)
	}
}

func TestServerDocumentsAreNotCheckedForDecisions(t *testing.T) {
	service, _, _ := artifactTestService(t)
	exemption, err := service.checkArtifactDecisions(context.Background(), Actor{Type: "system", ID: "proposals"}, database.ArtifactFormatHTML, decisionsPage(twelveDecisions(0)), nil, "")
	if err != nil || exemption != nil {
		t.Fatalf("system document: %+v, %v", exemption, err)
	}
}
