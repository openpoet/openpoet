package modelcatalog

import "testing"

func TestParseAntigravityModelsJSONArrayOfObjects(t *testing.T) {
	out := []byte(`[{"slug":"gemini-3-pro","display_name":"Gemini 3 Pro","default":true,"thinking_levels":["Low","High"]},{"id":"claude-opus-5-5"},{"slug":"gemini-3-pro"}]`)
	models, ok := parseAntigravityModelsJSON(out)
	if !ok || len(models) != 2 {
		t.Fatalf("models = %+v ok=%v", models, ok)
	}
	if models[0].ID != "gemini-3-pro" || models[0].Label != "Gemini 3 Pro" || !models[0].IsDefault {
		t.Fatalf("first = %+v", models[0])
	}
	if len(models[0].Efforts) != 2 || models[0].Efforts[0] != "low" {
		t.Fatalf("efforts = %v", models[0].Efforts)
	}
	if models[1].ID != "claude-opus-5-5" || models[1].Label != "claude-opus-5-5" {
		t.Fatalf("second = %+v", models[1])
	}
}

func TestParseAntigravityModelsJSONWrapped(t *testing.T) {
	models, ok := parseAntigravityModelsJSON([]byte(`{"models":["gemini-3-flash","gemini-3-pro"]}`))
	if !ok || len(models) != 2 || models[1].ID != "gemini-3-pro" {
		t.Fatalf("models = %+v ok=%v", models, ok)
	}
	if _, ok := parseAntigravityModelsJSON([]byte("not json")); ok {
		t.Fatal("text must not parse as JSON")
	}
	if _, ok := parseAntigravityModelsJSON([]byte(`{"models":[]}`)); ok {
		t.Fatal("an empty list is not a catalog")
	}
}

func TestParseAntigravityModelsText(t *testing.T) {
	out := "Available models:\nMODEL            DESCRIPTION\n* gemini-3-pro   (default) Most capable\n  gemini-3-flash Fast\n- claude-opus-5-5\n\nUse --model <slug>\n"
	models := parseAntigravityModelsText(out)
	if len(models) != 3 {
		t.Fatalf("models = %+v", models)
	}
	if models[0].ID != "gemini-3-pro" || !models[0].IsDefault {
		t.Fatalf("first = %+v", models[0])
	}
	if models[1].ID != "gemini-3-flash" || models[1].IsDefault {
		t.Fatalf("second = %+v", models[1])
	}
	if models[2].ID != "claude-opus-5-5" {
		t.Fatalf("third = %+v", models[2])
	}
}

func TestAntigravityFallbackEfforts(t *testing.T) {
	got := KnownEfforts("antigravity", Catalog{})
	if len(got) != 5 || got[0] != "low" || got[4] != "max" {
		t.Fatalf("fallback efforts = %v", got)
	}
	if !NewService().Supported("antigravity") {
		t.Fatal("antigravity must have a model probe")
	}
}

// Output of `agy models` from agy 1.5.25 (trimmed).
func TestParseAntigravityModelsTextRealOutput(t *testing.T) {
	out := "Fetching available models...\ngemini-4-neon-high\tGemini 4 Neon (High)\ngemini-4-neon-low\tGemini 4 Neon (Low)\ngemini-pro-orchestrator\tOrchestrator (Carbon)\nclaude-opus-5-5-high\tClaude Opus 5.5 (High)\n"
	if _, ok := parseAntigravityModelsJSON([]byte(out)); ok {
		t.Fatal("the text listing must not parse as JSON")
	}
	models := parseAntigravityModelsText(out)
	if len(models) != 4 {
		t.Fatalf("models = %+v", models)
	}
	if models[0].ID != "gemini-4-neon-high" || models[0].Label != "Gemini 4 Neon (High)" {
		t.Fatalf("first = %+v", models[0])
	}
	if models[3].ID != "claude-opus-5-5-high" || models[3].Label != "Claude Opus 5.5 (High)" {
		t.Fatalf("last = %+v", models[3])
	}
}
