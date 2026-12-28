package jsonlview

import "testing"

func TestLatestTitle(t *testing.T) {
	const first = `{"type":"ai-title","aiTitle":"First","sessionId":"s"}` + "\n"
	const second = `{"type":"ai-title","aiTitle":"Second","sessionId":"s"}` + "\n"
	for name, tc := range map[string]struct{ data, want string }{
		"none":                {`{"type":"user"}` + "\n", ""},
		"empty":               {"", ""},
		"latest":              {first + `{"type":"assistant"}` + "\n" + second + `{"type":"user"}` + "\n", "Second"},
		"no final newline":    {first + second[:len(second)-1], "Second"},
		"cut last line":       {first + second[:20], "First"},
		"cut first line":      {`itle":"x"}` + "\n" + first, "First"},
		"quoted in a message": {first + `{"type":"user","message":{"content":"{\"type\":\"ai-title\",\"aiTitle\":\"Fake\"}"}}` + "\n", "First"},
		"named in Claude":     {`{"type":"custom-title","customTitle":"Mine","sessionId":"s"}` + "\n" + second, "Mine"},
		"blank":               {`{"type":"ai-title","aiTitle":" "}` + "\n", ""},
	} {
		if got := LatestTitle([]byte(tc.data)); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
