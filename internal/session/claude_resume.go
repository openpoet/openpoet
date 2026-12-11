package session

import (
	"os"
	"path/filepath"
	"strings"
)

// A Claude session is reopened with `--resume <id>`, which exits with "No
// conversation found" when the session never wrote a conversation: a session
// that never got past its first dialog (workspace trust) and then lost its
// transport is reconnected straight into that error. When no <id>.jsonl
// exists the reopen starts the same id fresh with `--session-id` instead.

// claudeResumeIndex returns the index of the value of --resume in args, or -1.
func claudeResumeIndex(args []string) int {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--resume" && strings.TrimSpace(args[i+1]) != "" {
			return i + 1
		}
	}
	return -1
}

// claudeFreshArgs returns args with `--resume <id>` turned into
// `--session-id <id>` (idx is claudeResumeIndex's result).
func claudeFreshArgs(args []string, idx int) []string {
	out := append([]string(nil), args...)
	out[idx-1] = "--session-id"
	return out
}

// claudeConversationExists reports whether a Claude conversation file for id
// exists under configDir/projects/<any project>/.
func claudeConversationExists(configDir, id string) bool {
	if configDir == "" || id == "" || strings.ContainsAny(id, `/\*?[`) {
		return false
	}
	matches, err := filepath.Glob(filepath.Join(configDir, "projects", "*", id+".jsonl"))
	return err == nil && len(matches) > 0
}

// localClaudeConfigDir is the Claude config directory a local session uses.
func localClaudeConfigDir(envVars map[string]string) string {
	if dir := strings.TrimSpace(envVars["CLAUDE_CONFIG_DIR"]); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude")
}
