package application

import (
	"strings"
	"testing"
)

// The formats a session sees when it inspects its own process list or
// launch command: the MCP config JSON (raw and escaped in a JSONL line), the
// mcp-serve flag, and an environment-style credential variable.
func TestRedactSecretsCoversLaunchCommandFormats(t *testing.T) {
	const bearer = "opst1_00000000-0000-4000-8000-000000000001.c2VjcmV0dmFsdWVfZm9yX3Rlc3Rz"
	const extension = "Zm9vYmFyYmF6cXV4MTIzNDU2Nzg5MA"
	cases := map[string]struct {
		in   string
		keep string
	}{
		"json header":         {in: `{"headers":{"Authorization":"Bearer ` + bearer + `"}}`, keep: `"Authorization":"Bearer [REDACTED]`},
		"escaped json header": {in: `"text":"{\"headers\":{\"Authorization\":\"Bearer ` + bearer + `\"}}"`, keep: `\"Authorization\":\"Bearer [REDACTED]`},
		"session token flag":  {in: `openpoet mcp-serve --session-id x --session-token ` + bearer, keep: `--session-token [REDACTED]`},
		"token flag equals":   {in: `tool --api-token=fake-value-for-test`, keep: `--api-token=[REDACTED]`},
		"json args":           {in: `"args":["mcp-serve","--session-token","` + bearer + `"]`, keep: `"--session-token","[REDACTED]"`},
		"extension env json":  {in: `"env":{"PLAYWRIGHT_MCP_EXTENSION_TOKEN":"` + extension + `"}`, keep: `"PLAYWRIGHT_MCP_EXTENSION_TOKEN":"[REDACTED]"`},
		"extension env esc":   {in: `\"PLAYWRIGHT_MCP_EXTENSION_TOKEN\":\"` + extension + `\"`, keep: `\"PLAYWRIGHT_MCP_EXTENSION_TOKEN\":\"[REDACTED]`},
		"extension env shell": {in: `export PLAYWRIGHT_MCP_EXTENSION_TOKEN=` + extension, keep: `PLAYWRIGHT_MCP_EXTENSION_TOKEN=[REDACTED]`},
		"hook token":          {in: `token opht1_abcdef0123456789`, keep: `token [REDACTED]`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := RedactSecrets(tc.in)
			if strings.Contains(got, bearer) || strings.Contains(got, extension) || strings.Contains(got, "fake-value-for-test") || strings.Contains(got, "opht1_abc") {
				t.Fatalf("secret survived: %s", got)
			}
			if !strings.Contains(got, tc.keep) {
				t.Fatalf("got %q, want it to contain %q", got, tc.keep)
			}
		})
	}
}

func TestRedactSecretsLeavesOrdinaryTextAlone(t *testing.T) {
	for _, in := range []string{
		`max_tokens: 4096`,
		`MAX_TOKENS=4096`,
		`the opst1_ prefix marks a session bearer`,
		`PRIMARY_KEY=id`,
		`use --token-file to read it`,
	} {
		if got := RedactSecrets(in); got != in {
			t.Errorf("RedactSecrets(%q) = %q, want unchanged", in, got)
		}
	}
}

func TestMaskArtifactSecretsReportsNewKinds(t *testing.T) {
	content := "line one\n" +
		`{"Authorization":"Bearer opst1_abc.defghijk"}` + "\n" +
		`PLAYWRIGHT_MCP_EXTENSION_TOKEN=Zm9vYmFyYmF6cXV4` + "\n"
	masked, redactions := maskArtifactSecrets(content)
	if strings.Contains(masked, "defghijk") || strings.Contains(masked, "Zm9vYmFyYmF6cXV4") {
		t.Fatalf("masked content still holds a value: %s", masked)
	}
	kinds := map[string]int{}
	for _, r := range redactions {
		kinds[r.Kind] = r.Line
	}
	if kinds["authorization bearer"] != 2 {
		t.Errorf("authorization bearer line = %d, want 2 (%v)", kinds["authorization bearer"], redactions)
	}
	if kinds["credential variable"] != 3 {
		t.Errorf("credential variable line = %d, want 3 (%v)", kinds["credential variable"], redactions)
	}
}
