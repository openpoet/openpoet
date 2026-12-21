package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// modelListRPCWriter answers initialize and model/list like a Codex app-server.
type modelListRPCWriter struct {
	runner *CodexRunner
	list   string
	fail   bool
}

func (w *modelListRPCWriter) Close() error { return nil }
func (w *modelListRPCWriter) Write(data []byte) (int, error) {
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	if err := json.Unmarshal(data, &req); err != nil {
		return 0, err
	}
	response := &codexWireMessage{ID: req.ID}
	switch req.Method {
	case "initialize":
		response.Result = json.RawMessage(`{"userAgent":"openpoet/0.177.1 (Ubuntu 26.4.0; x86_64) unknown (openpoet; 0.1.0)"}`)
	case "model/list":
		response.Result = json.RawMessage(w.list)
		if w.fail {
			response.Result = nil
			response.Error = &codexRPCError{Code: -32601, Message: "method not found"}
		}
	default:
		return len(data), nil
	}
	w.runner.handleMessage(response)
	return len(data), nil
}

func TestCodexWarnsWhenTheSessionCLIDoesNotKnowTheModel(t *testing.T) {
	const older = `{"data":[{"id":"gpt-6.2-astra","model":"gpt-6.2-astra"}],"nextCursor":null}`
	for _, tc := range []struct {
		name, model, list string
		fail, want        bool
	}{
		{"CLI older than the model", "gpt-6.3-astra", older, false, true},
		{"known model", "gpt-6.2-astra", older, false, false},
		{"hidden model", "gpt-hidden", `{"data":[{"model":"gpt-hidden","hidden":true}]}`, false, false},
		{"partial list", "gpt-6.3-astra", `{"data":[{"model":"gpt-6.2-astra"}],"nextCursor":"2"}`, false, false},
		{"empty list", "gpt-6.3-astra", `{"data":[]}`, false, false},
		{"list unavailable", "gpt-6.3-astra", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newExitTestCodexRunner(t)
			r.cfg = &SessionConfig{BackendConfig: `{"model":"` + tc.model + `","reasoning_effort":"high"}`}
			r.stdin = &modelListRPCWriter{runner: r, list: tc.list, fail: tc.fail}
			if err := r.initialize(context.Background()); err != nil {
				t.Fatal(err)
			}
			r.warnUnsupportedCodexModel(context.Background())

			var warnings []string
			for _, event := range r.transcript {
				if event.Kind == "warning" {
					warnings = append(warnings, event.Text)
				}
			}
			if !tc.want {
				if len(warnings) != 0 {
					t.Fatalf("unexpected warnings: %v", warnings)
				}
				return
			}
			if len(warnings) != 1 || !strings.Contains(warnings[0], "Codex 0.177.1") || !strings.Contains(warnings[0], tc.model) {
				t.Fatalf("warnings = %v, want one naming the CLI version and the model", warnings)
			}
		})
	}
}
