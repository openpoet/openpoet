package application

import "testing"

func TestArtifactUndeclaredDecisionsWarnsOnlyWithoutDeclaredQuestions(t *testing.T) {
	cases := []struct {
		name, format, content string
		declared              int
		want                  string
	}{
		{"pt heading", "html", `<h2 id="d">Decisões <small>pendentes</small></h2><p>1. ...</p>`, 0, "Decisões pendentes"},
		{"en heading", "html", `<h1>Plan</h1><h3>Open questions</h3>`, 0, "Open questions"},
		{"markdown", "markdown", "# Plano\n\n## Perguntas para você\n\n- A?", 0, "Perguntas para você"},
		{"declared", "html", `<h2>Decisões</h2>`, 2, ""},
		{"no heading", "html", `<p>Decisões tomadas ontem.</p>`, 0, ""},
		{"unrelated", "html", `<h2>Resumo</h2><h2>Testes</h2>`, 0, ""},
		{"entity", "html", `<h2>Pend&ecirc;ncias</h2>`, 0, "Pendências"},
	}
	for _, tc := range cases {
		if got := artifactUndeclaredDecisions(tc.format, tc.content, tc.declared); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
