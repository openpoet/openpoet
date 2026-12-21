package session

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
)

const codexModelSupportTimeout = 10 * time.Second

// warnUnsupportedCodexModel tells the user when the Codex CLI running this
// session does not know the model it was asked for. Codex accepts such a model
// anyway and runs it with generic settings (another tool set, no
// model-specific options), which usually means the CLI is older than the model.
//
// OpenPoet validates models against the CLI on its own host, so for a remote
// project this is the first point where the CLI that matters can be asked.
// Best effort: the session starts whatever the answer is.
func (r *CodexRunner) warnUnsupportedCodexModel(ctx context.Context) {
	model := strings.TrimSpace(r.effectiveCodexConfig().Model)
	if model == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, codexModelSupportTimeout)
	defer cancel()
	raw, err := r.request(ctx, "model/list", map[string]interface{}{"limit": 100, "includeHidden": true})
	if err != nil {
		log.Printf("[Codex] model/list failed while checking model support: %v", err)
		return
	}
	if !codexModelMissing(raw, model) {
		return
	}
	r.mu.Lock()
	version := r.cliVersion
	r.mu.Unlock()
	r.writeCodexWarning("Codex CLI out of date", fmt.Sprintf(
		"%s on this session's host does not know the model %s and will run it with generic settings. "+
			"Update the Codex CLI on that host, then reopen the session.",
		codexJoinNonEmpty(" ", "Codex", version), model))
}

// codexModelMissing reports whether a model/list reply is a complete, non-empty
// list without model. Anything less conclusive is not reported as missing.
func codexModelMissing(raw json.RawMessage, model string) bool {
	var resp struct {
		Data []struct {
			ID    string `json:"id"`
			Model string `json:"model"`
		} `json:"data"`
		NextCursor string `json:"nextCursor"`
	}
	if json.Unmarshal(raw, &resp) != nil || len(resp.Data) == 0 || resp.NextCursor != "" {
		return false
	}
	for _, item := range resp.Data {
		if item.ID == model || item.Model == model {
			return false
		}
	}
	return true
}

// codexVersionFromInitialize reads the CLI version out of the initialize
// reply's userAgent, e.g. "openpoet/0.177.4 (Ubuntu 22.4.0; x86_64) ...".
func codexVersionFromInitialize(raw json.RawMessage) string {
	product, _, _ := strings.Cut(extractString(raw, "userAgent"), " ")
	_, version, _ := strings.Cut(product, "/")
	return version
}
