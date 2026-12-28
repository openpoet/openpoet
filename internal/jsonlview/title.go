package jsonlview

import (
	"bytes"
	"encoding/json"
	"strings"
)

// LatestTitle returns the title Claude Code last wrote for the conversation
// in the given piece of a transcript, or "". The program writes it again as
// the conversation grows, so the end of the file always has it. A title the
// person gave inside Claude Code (/rename) comes before the generated one.
func LatestTitle(data []byte) string {
	generated := ""
	for len(data) > 0 {
		data = bytes.TrimRight(data, "\r\n")
		start := bytes.LastIndexByte(data, '\n') + 1
		line := data[start:]
		data = data[:start]
		if !bytes.Contains(line, []byte(`-title"`)) {
			continue
		}
		var entry struct {
			Type        string `json:"type"`
			AITitle     string `json:"aiTitle"`
			CustomTitle string `json:"customTitle"`
		}
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		switch entry.Type {
		case "custom-title":
			if title := strings.TrimSpace(entry.CustomTitle); title != "" {
				return title
			}
		case "ai-title":
			if generated == "" {
				generated = strings.TrimSpace(entry.AITitle)
			}
		}
	}
	return generated
}
