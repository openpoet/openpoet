package mcp

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

func executeSwitchSessionHarnessTool(client *APIClient, params map[string]interface{}, callingSessionID string) (string, error) {
	targetSessionID := strings.TrimSpace(stringArg(params, "session_id"))
	if targetSessionID == "" {
		targetSessionID = strings.TrimSpace(callingSessionID)
	}
	if targetSessionID == "" {
		return "", fmt.Errorf("session_id is required when not called from a session")
	}
	backend := strings.ToLower(strings.TrimSpace(stringArg(params, "backend")))
	if backend == "" {
		return "", fmt.Errorf("backend is required")
	}
	switch backend {
	case "opencode":
		return "", fmt.Errorf("switching to opencode is disabled in this version: it only accepts handoff context as a command-line prompt argument (visible in process listings and auto-executed instead of waiting idle). Supported targets: claude_code, antigravity, codex")
	case "acp":
		return "", fmt.Errorf("switching to acp is disabled in this version: it only accepts handoff context on the command line (visible in process listings). Supported targets: claude_code, antigravity, codex")
	case "copilot":
		return "", fmt.Errorf("switching to copilot is disabled in this version: Copilot CLI does not support injecting a handoff system prompt. Supported targets: claude_code, antigravity, codex")
	}

	reqBody := map[string]interface{}{
		"backend": backend,
	}
	for _, key := range []string{"model", "effort", "prompt", "reason"} {
		if v := strings.TrimSpace(stringArg(params, key)); v != "" {
			reqBody[key] = v
		}
	}
	if force, ok := params["force"].(bool); ok && force {
		reqBody["force"] = true
	}
	if allow, ok := params["allow_missing_history"].(bool); ok && allow {
		reqBody["allow_missing_history"] = true
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return "", err
	}
	body, err := client.Post("/api/sessions/"+url.PathEscape(targetSessionID)+"/switch-harness", string(payload))
	if err != nil {
		return "", err
	}
	return string(body), nil
}

func stringArg(params map[string]interface{}, key string) string {
	if params == nil {
		return ""
	}
	if v, ok := params[key].(string); ok {
		return v
	}
	return ""
}
