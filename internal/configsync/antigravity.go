package configsync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pkg/sftp"

	"openpoet/internal/database"
)

// Antigravity (agy) reads its workspace customizations from .agents/ — the
// same folder Codex uses for skills (https://antigravity.google/docs/customization-discovery):
//
//	.agents/skills/<name>/SKILL.md   skills (shared with Codex)
//	AGENTS.md                        repo instructions (shared with Codex)
//	.agents/mcp_config.json          MCP servers
//
// Generated files are added to .git/info/exclude (unversioned) so syncing
// never dirties the user's repository. Entries the user wrote themselves in
// mcp_config.json are preserved.
//
// OpenPoet runs agy only over ACP, where the runner reports turns, tools and
// approvals itself, so it writes no .agents/hooks.json. The hook set and the
// bridge script that the removed CLI runtime used are taken out of a
// workspace on sync; the user's own hooks stay.

const (
	antigravityHooksName      = "openpoet" // top-level hook name OpenPoet owns in hooks.json
	antigravityBridgeRelPath  = ".agents/hooks/openpoet-bridge.sh"
	antigravityHooksRelPath   = ".agents/hooks.json"
	antigravityMCPRelPath     = ".agents/mcp_config.json"
	antigravityMCPExecCommand = "mcp-exec"
)

// antigravityExcludeLines are the generated paths kept out of git.
var antigravityExcludeLines = []string{"/" + antigravityMCPRelPath}

// dropAntigravityHooks removes the hook set OpenPoet wrote under the
// "openpoet" name for the removed agy CLI runtime and keeps every other hook.
// changed is false when there was nothing of OpenPoet's; empty is true when
// nothing is left, so the file can be removed. A hooks.json that is not
// valid JSON is the user's and is left alone.
func dropAntigravityHooks(existing []byte) (out []byte, changed, empty bool) {
	if len(bytes.TrimSpace(existing)) == 0 {
		return nil, false, false
	}
	doc := map[string]json.RawMessage{}
	if err := json.Unmarshal(existing, &doc); err != nil {
		return nil, false, false
	}
	if _, ok := doc[antigravityHooksName]; !ok {
		return nil, false, false
	}
	delete(doc, antigravityHooksName)
	if len(doc) == 0 {
		return nil, true, true
	}
	out, err := marshalSortedJSON(doc)
	if err != nil {
		return nil, false, false
	}
	return out, true, false
}

// antigravityMCPLauncher is the mcp_config.json entry that starts one of the
// session's MCP servers: `openpoet mcp-exec <name>` finds it in the session's
// MCP config (OPENPOET_MCP_CONFIG_JSON, inherited from agy's environment) and
// execs it. The file therefore holds no secret and no per-session value, and
// every session of the project can share it.
func antigravityMCPLauncher(name string) map[string]interface{} {
	return map[string]interface{}{
		"command": "/bin/sh",
		"args":    []string{"-c", `exec "$OPENPOET_BIN" ` + antigravityMCPExecCommand + ` "$0"`, name},
	}
}

// isAntigravityMCPLauncher reports whether an mcp_config.json entry is one
// OpenPoet generated (so a server removed from OpenPoet is removed here too).
func isAntigravityMCPLauncher(raw json.RawMessage) bool {
	var entry struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	if json.Unmarshal(raw, &entry) != nil || entry.Command != "/bin/sh" || len(entry.Args) < 2 {
		return false
	}
	return strings.Contains(entry.Args[1], `"$OPENPOET_BIN" `+antigravityMCPExecCommand)
}

// buildAntigravityMCPConfigLocal returns mcp_config.json for a local project:
// a launcher for each OpenPoet-managed server (names, plus "openpoet" for the
// session's own server) and the user's other entries untouched.
func buildAntigravityMCPConfigLocal(existing []byte, names []string) ([]byte, error) {
	servers, other, err := splitAntigravityMCPConfig(existing)
	if err != nil {
		return nil, err
	}
	for name, raw := range servers {
		if isAntigravityMCPLauncher(raw) {
			delete(servers, name)
		}
	}
	all := append([]string{"openpoet"}, names...)
	for _, name := range all {
		raw, err := json.Marshal(antigravityMCPLauncher(name))
		if err != nil {
			return nil, err
		}
		servers[name] = raw
	}
	return joinAntigravityMCPConfig(servers, other)
}

// buildAntigravityMCPConfigRemote returns mcp_config.json for a remote
// project, where no openpoet binary exists: the servers are written as they
// are, like the remote Codex config.toml.
func buildAntigravityMCPConfigRemote(existing []byte, entries []codexMCPConfigEntry) ([]byte, error) {
	servers, other, err := splitAntigravityMCPConfig(existing)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		entry := map[string]interface{}{"command": e.Command}
		if len(e.Args) > 0 {
			entry["args"] = e.Args
		}
		if len(e.Env) > 0 {
			entry["env"] = e.Env
		}
		raw, err := json.Marshal(entry)
		if err != nil {
			return nil, err
		}
		servers[e.Name] = raw
	}
	return joinAntigravityMCPConfig(servers, other)
}

func splitAntigravityMCPConfig(existing []byte) (map[string]json.RawMessage, map[string]json.RawMessage, error) {
	other := map[string]json.RawMessage{}
	servers := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(existing)) == 0 {
		return servers, other, nil
	}
	if err := json.Unmarshal(existing, &other); err != nil {
		return nil, nil, fmt.Errorf("existing %s is not valid JSON: %w", antigravityMCPRelPath, err)
	}
	if raw, ok := other["mcpServers"]; ok {
		if err := json.Unmarshal(raw, &servers); err != nil {
			return nil, nil, fmt.Errorf("existing %s mcpServers is not an object: %w", antigravityMCPRelPath, err)
		}
		delete(other, "mcpServers")
	}
	return servers, other, nil
}

func joinAntigravityMCPConfig(servers, other map[string]json.RawMessage) ([]byte, error) {
	raw, err := marshalSortedJSON(servers)
	if err != nil {
		return nil, err
	}
	other["mcpServers"] = raw
	return marshalSortedJSON(other)
}

// marshalSortedJSON writes an object with sorted keys, indented, so repeated
// syncs produce identical files.
func marshalSortedJSON(doc map[string]json.RawMessage) ([]byte, error) {
	keys := make([]string, 0, len(doc))
	for k := range doc {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var buf bytes.Buffer
	buf.WriteString("{\n")
	for i, k := range keys {
		key, _ := json.Marshal(k)
		var value bytes.Buffer
		if err := json.Indent(&value, doc[k], "  ", "  "); err != nil {
			return nil, err
		}
		buf.WriteString("  ")
		buf.Write(key)
		buf.WriteString(": ")
		buf.Write(value.Bytes())
		if i < len(keys)-1 {
			buf.WriteString(",")
		}
		buf.WriteString("\n")
	}
	buf.WriteString("}\n")
	return buf.Bytes(), nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// antigravityMCPEntries resolves the project's enabled MCP servers (global,
// then project overrides), decrypted.
func (cs *ConfigSyncer) antigravityMCPEntries(ctx context.Context, project *database.Project) ([]codexMCPConfigEntry, error) {
	managed, err := cs.db.ManagedSources(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	entries := map[string]codexMCPConfigEntry{}
	servers, err := cs.db.ListEnabledMCPServers(ctx)
	if err != nil {
		log.Printf("Warning: failed to list global MCP servers for Antigravity config: %v", err)
	}
	targetsWindows := project.TargetsWindows()
	for _, server := range servers {
		if managed.Excluded(server.Name) {
			continue
		}
		rawCommand, rawArgs, rawEnv := server.PartsFor(targetsWindows)
		if managed.Template(server.Name) {
			rawEnv = database.TemplateEnvironment(rawEnv)
		}
		entry, decodeErr := cs.mcpConfigFromParts(server.Name, rawCommand, rawArgs, rawEnv)
		if decodeErr != nil {
			return nil, decodeErr
		}
		if !database.GlobalCommandRunsOn(project, entry.Command) {
			continue
		}
		if managed.Template(server.Name) && !managed.BrowserCommand(entry.Command, entry.Args) {
			continue
		}
		entries[server.Name] = entry
	}
	projectServers, err := cs.db.ListEnabledProjectMCPServers(ctx, project.ID)
	if err != nil {
		log.Printf("Warning: failed to list project MCP servers for Antigravity config: %v", err)
	}
	for _, server := range projectServers {
		if managed.Excluded(server.Name) {
			continue
		}
		if managed.Template(server.Name) {
			server.Env = database.TemplateEnvironment(server.Env)
		}
		entry, decodeErr := cs.mcpConfigFromParts(server.Name, server.Command, server.Args, server.Env)
		if decodeErr != nil {
			return nil, decodeErr
		}
		if managed.Template(server.Name) && !managed.BrowserCommand(entry.Command, entry.Args) {
			continue
		}
		entries[server.Name] = entry
	}
	out := make([]codexMCPConfigEntry, 0, len(entries))
	for _, e := range entries {
		if e.Name == "openpoet" {
			continue // the session's own server, never a user entry
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// syncToLocalAntigravity syncs an Antigravity project on this host.
func (cs *ConfigSyncer) syncToLocalAntigravity(ctx context.Context, project *database.Project) error {
	return cs.syncToLocalAntigravityMode(ctx, project, false)
}

func (cs *ConfigSyncer) syncToLocalAntigravityMode(ctx context.Context, project *database.Project, materializeOnly bool) error {
	projectPath := project.Path
	agentsDir := filepath.Join(projectPath, ".agents")
	skillsDir := filepath.Join(agentsDir, "skills")
	if err := os.MkdirAll(skillsDir, 0755); err != nil {
		return fmt.Errorf("failed to create %s: %w", skillsDir, err)
	}

	cs.reportProgress(project.ID, "skills", "running", "Syncing skills to .agents/skills...")
	if !materializeOnly {
		cs.importSkillsFromDisk(ctx, skillsDir, project)
	}
	if err := cs.syncSkillsToLocal(ctx, skillsDir, project, materializeOnly); err != nil {
		cs.reportProgress(project.ID, "skills", "error", err.Error())
		return fmt.Errorf("failed to sync Antigravity skills: %w", err)
	}
	cs.reportProgress(project.ID, "skills", "done", "Skills synced to .agents/skills")

	cs.reportProgress(project.ID, "hooks", "running", "Removing OpenPoet's agy CLI hooks...")
	hooksPath := filepath.Join(projectPath, antigravityHooksRelPath)
	existingHooks, _ := os.ReadFile(hooksPath)
	if out, changed, empty := dropAntigravityHooks(existingHooks); changed {
		var err error
		if empty {
			err = os.Remove(hooksPath)
		} else {
			err = os.WriteFile(hooksPath, out, 0644)
		}
		if err != nil {
			cs.reportProgress(project.ID, "hooks", "error", err.Error())
			return fmt.Errorf("failed to update %s: %w", antigravityHooksRelPath, err)
		}
	}
	bridgePath := filepath.Join(projectPath, antigravityBridgeRelPath)
	if err := os.Remove(bridgePath); err == nil {
		_ = os.Remove(filepath.Dir(bridgePath)) // only when now empty
	}
	cs.reportProgress(project.ID, "hooks", "done", "No hooks needed (Antigravity runs over ACP)")

	cs.reportProgress(project.ID, "mcps", "running", "Writing .agents/mcp_config.json...")
	entries, err := cs.antigravityMCPEntries(ctx, project)
	if err != nil {
		cs.reportProgress(project.ID, "mcps", "error", err.Error())
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name)
	}
	mcpPath := filepath.Join(projectPath, antigravityMCPRelPath)
	existingMCP, err := os.ReadFile(mcpPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Going on would rewrite the file without the user's own entries.
		cs.reportProgress(project.ID, "mcps", "error", err.Error())
		return fmt.Errorf("failed to read %s: %w", antigravityMCPRelPath, err)
	}
	existingMCP, err = cs.filterManagedMCP(ctx, project, existingMCP)
	if err != nil {
		return err
	}
	mcpJSON, err := buildAntigravityMCPConfigLocal(existingMCP, names)
	if err != nil {
		cs.reportProgress(project.ID, "mcps", "error", err.Error())
		return err
	}
	if err := os.WriteFile(mcpPath, mcpJSON, 0644); err != nil {
		cs.reportProgress(project.ID, "mcps", "error", err.Error())
		return fmt.Errorf("failed to write %s: %w", antigravityMCPRelPath, err)
	}
	cs.reportProgress(project.ID, "mcps", "done", "Antigravity MCP config written")

	if materializeOnly {
		return cs.materializeAgentsMD(ctx, project)
	}

	cs.reportProgress(project.ID, "memory_doc", "running", "Syncing AGENTS.md...")
	source, err := cs.syncCodexMemoryDocLocal(ctx, project)
	if err != nil {
		cs.reportProgress(project.ID, "memory_doc", "error", err.Error())
		return err
	}
	if source != "" {
		cs.reportProgress(project.ID, "memory_doc", "done", "AGENTS.md and CLAUDE.md synced from "+source)
	} else {
		cs.reportProgress(project.ID, "memory_doc", "done", "No AGENTS.md or CLAUDE.md found")
	}
	// Steering reaches agy through the per-session system prompt, never
	// AGENTS.md (synced with the memory doc; see syncToLocalCodex).

	ensureLocalExcludeLines(projectPath, antigravityExcludeLines)
	return nil
}

// ensureLocalExcludeLines appends lines to .git/info/exclude once each. A
// project that is not a plain git repo is left alone.
func ensureLocalExcludeLines(projectPath string, lines []string) {
	gitDir := filepath.Join(projectPath, ".git")
	if info, err := os.Stat(gitDir); err != nil || !info.IsDir() {
		return
	}
	excludePath := filepath.Join(gitDir, "info", "exclude")
	existing, _ := os.ReadFile(excludePath)
	missing := missingExcludeLines(string(existing), lines)
	if len(missing) == 0 {
		return
	}
	if err := os.MkdirAll(filepath.Dir(excludePath), 0755); err != nil {
		return
	}
	f, err := os.OpenFile(excludePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString("\n# OpenPoet (Antigravity)\n" + strings.Join(missing, "\n") + "\n")
}

func missingExcludeLines(existing string, lines []string) []string {
	have := map[string]bool{}
	for _, l := range strings.Split(existing, "\n") {
		have[strings.TrimSpace(l)] = true
	}
	var missing []string
	for _, l := range lines {
		if !have[l] {
			missing = append(missing, l)
		}
	}
	return missing
}

// syncToRemoteAntigravity syncs an Antigravity project over SSH/SFTP.
func (cs *ConfigSyncer) syncToRemoteAntigravity(ctx context.Context, project *database.Project) error {
	client, sftpClient, err := cs.dialRemote(project)
	if err != nil {
		return err
	}
	defer client.Close()
	defer sftpClient.Close()

	projectPath := project.Path
	skillsDir := filepath.Join(projectPath, ".agents", "skills")
	if err := sftpClient.MkdirAll(skillsDir); err != nil {
		return fmt.Errorf("failed to create remote %s: %w", skillsDir, err)
	}

	cs.reportProgress(project.ID, "skills", "running", "Syncing skills to remote .agents/skills...")
	cs.importSkillsFromRemote(ctx, sftpClient, skillsDir, project)
	if err := cs.syncSkillsToRemote(ctx, sftpClient, skillsDir, project); err != nil {
		cs.reportProgress(project.ID, "skills", "error", err.Error())
		return fmt.Errorf("failed to sync remote Antigravity skills: %w", err)
	}
	cs.reportProgress(project.ID, "skills", "done", "Skills synced to remote .agents/skills")

	cs.reportProgress(project.ID, "hooks", "running", "Removing OpenPoet's remote agy CLI hooks...")
	hooksPath := filepath.Join(projectPath, antigravityHooksRelPath)
	if out, changed, empty := dropAntigravityHooks(readRemoteFile(sftpClient, hooksPath)); changed {
		var err error
		if empty {
			err = sftpClient.Remove(hooksPath)
		} else {
			err = writeRemoteFile(sftpClient, hooksPath, out)
		}
		if err != nil {
			cs.reportProgress(project.ID, "hooks", "error", err.Error())
			return err
		}
	}
	bridgePath := filepath.Join(projectPath, antigravityBridgeRelPath)
	if err := sftpClient.Remove(bridgePath); err == nil {
		_ = sftpClient.RemoveDirectory(filepath.Dir(bridgePath)) // only when now empty
	}
	cs.reportProgress(project.ID, "hooks", "done", "No hooks needed (Antigravity runs over ACP)")

	cs.reportProgress(project.ID, "mcps", "running", "Writing remote .agents/mcp_config.json...")
	entries, err := cs.antigravityMCPEntries(ctx, project)
	if err != nil {
		cs.reportProgress(project.ID, "mcps", "error", err.Error())
		return err
	}
	mcpPath := filepath.Join(projectPath, antigravityMCPRelPath)
	existingMCP, err := cs.filterManagedMCP(ctx, project, readRemoteFile(sftpClient, mcpPath))
	if err != nil {
		return err
	}
	mcpJSON, err := buildAntigravityMCPConfigRemote(existingMCP, entries)
	if err != nil {
		cs.reportProgress(project.ID, "mcps", "error", err.Error())
		return err
	}
	if err := writeRemoteFile(sftpClient, mcpPath, mcpJSON); err != nil {
		cs.reportProgress(project.ID, "mcps", "error", err.Error())
		return err
	}
	_ = sftpClient.Chmod(mcpPath, 0600) // may hold MCP server credentials
	cs.reportProgress(project.ID, "mcps", "done", "Remote Antigravity MCP config written")

	cs.reportProgress(project.ID, "memory_doc", "running", "Syncing remote AGENTS.md...")
	source, err := cs.syncCodexMemoryDocRemote(ctx, sftpClient, project)
	if err != nil {
		cs.reportProgress(project.ID, "memory_doc", "error", err.Error())
		return err
	}
	if source != "" {
		cs.reportProgress(project.ID, "memory_doc", "done", "Remote AGENTS.md and CLAUDE.md synced from "+source)
	} else {
		cs.reportProgress(project.ID, "memory_doc", "done", "No remote AGENTS.md or CLAUDE.md found")
	}

	ensureRemoteExcludeLines(sftpClient, projectPath, antigravityExcludeLines)
	return nil
}

func readRemoteFile(sftpClient *sftp.Client, path string) []byte {
	f, err := sftpClient.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	data, _ := io.ReadAll(f)
	return data
}

func writeRemoteFile(sftpClient *sftp.Client, path string, data []byte) error {
	f, err := sftpClient.Create(path)
	if err != nil {
		return fmt.Errorf("failed to create remote %s: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("failed to write remote %s: %w", path, err)
	}
	return f.Close()
}

func ensureRemoteExcludeLines(sftpClient *sftp.Client, projectPath string, lines []string) {
	gitDir := filepath.Join(projectPath, ".git")
	if info, err := sftpClient.Stat(gitDir); err != nil || !info.IsDir() {
		return
	}
	excludePath := filepath.Join(gitDir, "info", "exclude")
	missing := missingExcludeLines(string(readRemoteFile(sftpClient, excludePath)), lines)
	if len(missing) == 0 {
		return
	}
	_ = sftpClient.MkdirAll(filepath.Dir(excludePath))
	f, err := sftpClient.OpenFile(excludePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write([]byte("\n# OpenPoet (Antigravity)\n" + strings.Join(missing, "\n") + "\n"))
}

func (cs *ConfigSyncer) filterManagedMCP(ctx context.Context, p *database.Project, data []byte) ([]byte, error) {
	managed, err := cs.db.ManagedSources(ctx, p.ID)
	if err != nil || len(managed) == 0 {
		return data, err
	}
	entries, other, err := splitAntigravityMCPConfig(data)
	if err != nil {
		return nil, err
	}
	for name := range entries {
		if managed.Excluded(name) || managed.Template(name) && !managed.SafeBrowserTemplate(entries[name]) {
			delete(entries, name)
		}
	}
	return joinAntigravityMCPConfig(entries, other)
}
