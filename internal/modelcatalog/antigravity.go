package modelcatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"openpoet/internal/agyterms"
)

// probeAntigravity lists the models of the Antigravity CLI with `agy models`.
//
// agy 1.5.25 prints a "Fetching available models..." line, then one
// "<slug>\t<display name>" line per model, and rejects --output-format, so
// the probe runs `agy models` once. A JSON answer is still read if a later
// release switches to it.
func probeAntigravity(ctx context.Context) ([]Model, error) {
	bin, err := findBinary("agy")
	if err != nil {
		return nil, err
	}
	// The agy bundle unpacks its runtime into TMPDIR on every launch; give the
	// probe a throwaway directory so repeated probes cannot fill /tmp.
	tmp, err := os.MkdirTemp("", "openpoet-agy-probe-")
	if err != nil {
		return nil, fmt.Errorf("agy models: temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	env := append(probeEnv(), "AGY_CLI_DISABLE_AUTO_UPDATE=true", "TMPDIR="+tmp)

	run := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = env
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if agyterms.IsSuspension(string(out) + "\n" + stderr.String()) {
			return nil, errors.New(agyterms.Message())
		}
		if err != nil {
			msg := strings.TrimSpace(stderr.String())
			if len(msg) > 300 {
				msg = msg[:300]
			}
			if msg != "" {
				return nil, fmt.Errorf("agy %s failed: %w: %s", strings.Join(args, " "), err, msg)
			}
			return nil, fmt.Errorf("agy %s failed: %w", strings.Join(args, " "), err)
		}
		return out, nil
	}

	out, err := run("models")
	if err != nil {
		return nil, err
	}
	if models, ok := parseAntigravityModelsJSON(out); ok {
		return models, nil
	}
	return parseAntigravityModelsText(string(out)), nil
}

// parseAntigravityModelsJSON reads a JSON model list. ok is false when the
// output is not JSON or holds no recognizable model.
func parseAntigravityModelsJSON(out []byte) ([]Model, bool) {
	var raw interface{}
	if err := json.Unmarshal(bytes.TrimSpace(out), &raw); err != nil {
		return nil, false
	}
	items := antigravityModelItems(raw)
	var models []Model
	seen := map[string]bool{}
	for _, item := range items {
		var id, label, desc string
		var efforts []string
		var isDefault bool
		switch v := item.(type) {
		case string:
			id = strings.TrimSpace(v)
		case map[string]interface{}:
			id = firstJSONString(v, "slug", "id", "model", "model_id", "modelId", "name")
			label = firstJSONString(v, "display_name", "displayName", "label", "title", "name")
			desc = firstJSONString(v, "description")
			efforts = jsonStringList(v, "efforts", "supported_efforts", "supportedEfforts", "reasoning_efforts", "thinking_levels", "thinkingLevels")
			isDefault, _ = v["default"].(bool)
			if !isDefault {
				isDefault, _ = v["is_default"].(bool)
			}
		}
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if label == "" {
			label = id
		}
		models = append(models, Model{ID: id, Label: label, Description: desc, IsDefault: isDefault, Efforts: normalizeEfforts(efforts)})
	}
	return models, len(models) > 0
}

func antigravityModelItems(raw interface{}) []interface{} {
	switch v := raw.(type) {
	case []interface{}:
		return v
	case map[string]interface{}:
		for _, key := range []string{"models", "data", "items", "result"} {
			if list, ok := v[key].([]interface{}); ok {
				return list
			}
		}
	}
	return nil
}

func firstJSONString(m map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func jsonStringList(m map[string]interface{}, keys ...string) []string {
	for _, k := range keys {
		list, ok := m[k].([]interface{})
		if !ok {
			continue
		}
		var out []string
		for _, item := range list {
			switch v := item.(type) {
			case string:
				out = append(out, v)
			case map[string]interface{}:
				if s := firstJSONString(v, "id", "value", "name"); s != "" {
					out = append(out, s)
				}
			}
		}
		return out
	}
	return nil
}

// antigravitySlug matches a model slug such as gemini-3-pro or
// claude-opus-5-5: lower-case words joined by - . / or :, with a digit or a
// dash so header words ("MODEL", "Available") never pass.
var antigravitySlug = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]*[a-z0-9]$`)

// parseAntigravityModelsText reads a text model list: the first field of each
// line that looks like a slug, labelled by the text after a tab when there is
// one. A trailing "(default)" or "*" marks the default.
func parseAntigravityModelsText(out string) []Model {
	var models []Model
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "-*•>"))
		fields := strings.Fields(trimmed)
		if len(fields) == 0 {
			continue
		}
		id := strings.TrimRight(fields[0], ",:")
		if !antigravitySlug.MatchString(id) || !strings.ContainsAny(id, "-0123456789") || seen[id] {
			continue
		}
		seen[id] = true
		label := id
		if _, after, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && strings.TrimSpace(after) != "" {
			label = strings.TrimSpace(after)
		}
		lower := strings.ToLower(line)
		models = append(models, Model{
			ID:        id,
			Label:     label,
			IsDefault: strings.Contains(lower, "(default)") || strings.HasPrefix(strings.TrimSpace(line), "*"),
		})
	}
	return models
}
