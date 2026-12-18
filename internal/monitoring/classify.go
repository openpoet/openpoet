package monitoring

import (
	"regexp"
	"strings"
)

var (
	keyUUID   = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	keyHex    = regexp.MustCompile(`(?i)\b[0-9a-f]{7,}\b`)
	keyNum    = regexp.MustCompile(`\d+`)
	keyQuoted = regexp.MustCompile(`"[^"]{0,200}"|'[^']{0,200}'`)
	keySpaces = regexp.MustCompile(`\s+`)
)

// NormalizeKey reduces a message to a dedupe key: ids, hashes, numbers and
// quoted values are replaced so repeats of one failure share a key.
func NormalizeKey(s string) string {
	s = keyUUID.ReplaceAllString(s, "<id>")
	s = keyHex.ReplaceAllString(s, "<hex>")
	s = keyQuoted.ReplaceAllString(s, "<q>")
	s = keyNum.ReplaceAllString(s, "<n>")
	s = strings.ToLower(strings.TrimSpace(keySpaces.ReplaceAllString(s, " ")))
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

// loginPatterns are what the agent CLIs print when their sign-in is missing
// or expired.
var loginPatterns = regexp.MustCompile(`(?i)` + strings.Join([]string{
	`please run /login`,
	`run\s+/login`,
	`invalid api key`,
	`oauth token (?:has )?expired`,
	`token (?:has |is )?expired`,
	`authentication_error`,
	`not (?:signed|logged) in`,
	`login (?:has )?expired`,
	`session expired`,
	`401 unauthorized`,
	`re-?authenticate`,
	`(?:codex|agy|gemini|claude|copilot|opencode) (?:auth )?login`,
}, "|"))

// LooksLikeLoginFailure reports whether an agent's error text says its CLI
// sign-in is missing or expired.
func LooksLikeLoginFailure(text string) bool {
	return loginPatterns.MatchString(text)
}

// TailLines returns the last n non-empty lines of text.
func TailLines(text string, n int) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r", ""), "\n")
	var kept []string
	for i := len(lines) - 1; i >= 0 && len(kept) < n; i-- {
		if l := strings.TrimRight(lines[i], " \t"); strings.TrimSpace(l) != "" {
			kept = append(kept, l)
		}
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	return strings.Join(kept, "\n")
}
