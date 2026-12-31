package configsync

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"openpoet/internal/database"
	"openpoet/internal/secretvalue"
	"openpoet/internal/sshauth"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// SyncProgressReporter is an interface for reporting sync progress.
type SyncProgressReporter interface {
	BroadcastSyncProgress(projectID int64, step, status, detail string)
}

type ConfigSyncer struct {
	db              *database.DB
	decryptFunc     func(string, string) (string, error)
	secretEncryptor secretvalue.Encryptor
	hub             SyncProgressReporter
	serverAddr      string
}

// SetSecretEncryptor keeps MCP imports encrypted after the legacy cutover.
// The runtime composition calls it once before accepting sync requests.
func (cs *ConfigSyncer) SetSecretEncryptor(encryptor interface {
	Encrypt(string) (string, string, error)
}) {
	if cs != nil {
		cs.secretEncryptor = encryptor
	}
}

func NewConfigSyncer(db *database.DB, decryptFunc func(string, string) (string, error), serverAddr string) *ConfigSyncer {
	return &ConfigSyncer{
		db:          db,
		decryptFunc: decryptFunc,
		serverAddr:  serverAddr,
	}
}

// SetHub sets the WebSocket hub for broadcasting sync progress.
func (cs *ConfigSyncer) SetHub(hub SyncProgressReporter) {
	cs.hub = hub
}

func (cs *ConfigSyncer) reportProgress(projectID int64, step, status, detail string) {
	if cs.hub != nil {
		cs.hub.BroadcastSyncProgress(projectID, step, status, detail)
	}
}

// memoryDocToMaterialize returns the shared memory doc of a project, or nil when
// it has none. A read failure is not the same thing and is returned.
func (cs *ConfigSyncer) memoryDocToMaterialize(ctx context.Context, projectID int64) (*database.MemoryDoc, error) {
	doc, err := cs.db.GetMemoryDoc(ctx, projectID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read memory doc: %w", err)
	}
	return doc, nil
}

// materializeAgentsMD writes the shared memory doc into a workspace lane
// (DB -> disk only).
func (cs *ConfigSyncer) materializeAgentsMD(ctx context.Context, project *database.Project) error {
	doc, err := cs.memoryDocToMaterialize(ctx, project.ID)
	if err == nil && doc != nil {
		if err = os.WriteFile(filepath.Join(project.Path, "AGENTS.md"), []byte(doc.Content), 0644); err != nil {
			err = fmt.Errorf("write AGENTS.md: %w", err)
		}
	}
	if err != nil {
		cs.reportProgress(project.ID, "memory_doc", "error", err.Error())
	}
	return err
}

// syncDirection compares file mtime vs DB updated_at with 1-second tolerance.
// Returns "file" if file is newer, "db" if DB is newer, "equal" if within tolerance.
func syncDirection(fileMtime, dbUpdatedAt time.Time) string {
	if fileMtime.After(dbUpdatedAt.Add(time.Second)) {
		return "file"
	}
	if dbUpdatedAt.After(fileMtime.Add(time.Second)) {
		return "db"
	}
	return "equal"
}

// syncMemoryDocLocal syncs a memory doc file (CLAUDE.md / AGENTS.md) bidirectionally
// with the database, keeping the newest version based on timestamp comparison.
// In materialize-only mode (workspace lanes) the DB is authoritative and the
// file is never imported — a lane edit must not overwrite the shared memory doc.
func (cs *ConfigSyncer) syncMemoryDocLocal(ctx context.Context, project *database.Project, mdPath string, materializeOnly bool) {
	fileInfo, fileErr := os.Stat(mdPath)
	dbDoc, dbErr := cs.db.GetMemoryDoc(ctx, project.ID)
	baseName := filepath.Base(mdPath)

	if materializeOnly {
		if dbErr == nil {
			os.WriteFile(mdPath, []byte(dbDoc.Content), 0644)
			cs.reportProgress(project.ID, "memory_doc", "done", "Memory doc materialized to "+baseName)
		} else {
			cs.reportProgress(project.ID, "memory_doc", "done", "No memory doc to materialize")
		}
		return
	}

	switch {
	case fileErr == nil && dbErr == nil:
		// Both exist — compare timestamps
		dir := syncDirection(fileInfo.ModTime(), dbDoc.UpdatedAt)
		if dir == "file" {
			data, _ := os.ReadFile(mdPath)
			cs.db.UpsertMemoryDoc(ctx, project.ID, string(data), "sync", "Synced from "+baseName)
			log.Printf("[configsync] memory doc project %d: %s newer, updated DB", project.ID, baseName)
			cs.reportProgress(project.ID, "memory_doc", "done", baseName+" newer, updated memory doc")
		} else if dir == "db" {
			os.WriteFile(mdPath, []byte(dbDoc.Content), 0644)
			log.Printf("[configsync] memory doc project %d: DB newer, wrote %s", project.ID, baseName)
			cs.reportProgress(project.ID, "memory_doc", "done", "Memory doc newer, updated "+baseName)
		} else {
			cs.reportProgress(project.ID, "memory_doc", "done", baseName+" in sync")
		}
	case fileErr == nil:
		// File exists, no DB doc → import
		data, _ := os.ReadFile(mdPath)
		cs.db.UpsertMemoryDoc(ctx, project.ID, string(data), "sync", "Synced from "+baseName)
		cs.reportProgress(project.ID, "memory_doc", "done", baseName+" imported to memory doc")
	case dbErr == nil:
		// DB exists, no file → write file
		os.WriteFile(mdPath, []byte(dbDoc.Content), 0644)
		cs.reportProgress(project.ID, "memory_doc", "done", "Memory doc written to "+baseName)
	default:
		cs.reportProgress(project.ID, "memory_doc", "done", "No "+baseName+" found")
	}
}

// syncMemoryDocRemote syncs a memory doc file bidirectionally via SFTP,
// keeping the newest version based on timestamp comparison.
func (cs *ConfigSyncer) syncMemoryDocRemote(ctx context.Context, sftpClient *sftp.Client, project *database.Project, mdPath string) {
	fileInfo, fileErr := sftpClient.Stat(mdPath)
	dbDoc, dbErr := cs.db.GetMemoryDoc(ctx, project.ID)
	baseName := filepath.Base(mdPath)

	switch {
	case fileErr == nil && dbErr == nil:
		dir := syncDirection(fileInfo.ModTime(), dbDoc.UpdatedAt)
		if dir == "file" {
			rf, _ := sftpClient.Open(mdPath)
			data, _ := io.ReadAll(rf)
			rf.Close()
			cs.db.UpsertMemoryDoc(ctx, project.ID, string(data), "sync", "Synced from "+baseName)
			log.Printf("[configsync] memory doc project %d: %s newer, updated DB", project.ID, baseName)
			cs.reportProgress(project.ID, "memory_doc", "done", baseName+" newer, updated memory doc")
		} else if dir == "db" {
			f, _ := sftpClient.Create(mdPath)
			f.Write([]byte(dbDoc.Content))
			f.Close()
			log.Printf("[configsync] memory doc project %d: DB newer, wrote %s", project.ID, baseName)
			cs.reportProgress(project.ID, "memory_doc", "done", "Memory doc newer, updated "+baseName)
		} else {
			cs.reportProgress(project.ID, "memory_doc", "done", baseName+" in sync")
		}
	case fileErr == nil:
		rf, _ := sftpClient.Open(mdPath)
		data, _ := io.ReadAll(rf)
		rf.Close()
		cs.db.UpsertMemoryDoc(ctx, project.ID, string(data), "sync", "Synced from "+baseName)
		cs.reportProgress(project.ID, "memory_doc", "done", baseName+" imported to memory doc")
	case dbErr == nil:
		f, _ := sftpClient.Create(mdPath)
		f.Write([]byte(dbDoc.Content))
		f.Close()
		cs.reportProgress(project.ID, "memory_doc", "done", "Memory doc written to "+baseName)
	default:
		cs.reportProgress(project.ID, "memory_doc", "done", "No "+baseName+" found")
	}
}

// SyncToProject syncs global configuration to a project
func (cs *ConfigSyncer) SyncToProject(ctx context.Context, project *database.Project) error {
	if project.Type == "local" {
		return cs.syncToLocal(ctx, project)
	}
	if project.Backend == "codex" {
		return cs.syncToRemoteCodex(ctx, project)
	}
	if project.Backend == "opencode" {
		return cs.syncToRemoteOpenCode(ctx, project)
	}
	if project.Backend == "antigravity" {
		return cs.syncToRemoteAntigravity(ctx, project)
	}
	return cs.syncToRemote(ctx, project)
}

// MaterializeToWorkspace provisions a workspace lane's agent-config layer
// (.claude/skills, hooks bridge, settings hooks block, CLAUDE.md) WITHOUT any
// of the disk→DB write-back halves. N lanes syncing through here can never
// ping-pong skills or memory docs through the database — the invariant is
// ZERO database writes on this path. The caller passes a shallow Project copy
// whose Path is the lane directory. Local claude-style projects only.
func (cs *ConfigSyncer) MaterializeToWorkspace(ctx context.Context, project *database.Project) error {
	if project.Type != "local" {
		// Remote lanes (Phase 7.3): same materialize-only layer over SFTP.
		return cs.materializeToRemoteLane(ctx, project)
	}
	return cs.syncToLocalMode(ctx, project, true)
}

func (cs *ConfigSyncer) syncToLocal(ctx context.Context, project *database.Project) error {
	return cs.syncToLocalMode(ctx, project, false)
}

func (cs *ConfigSyncer) syncToLocalMode(ctx context.Context, project *database.Project, materializeOnly bool) error {
	// Codex and Antigravity support materialize-only for worktree lanes (zero
	// DB writes) so switching a lane session to Codex or Antigravity provisions
	// .agents/skills, .agents/mcp_config.json / .codex/config.toml and AGENTS.md.
	if project.Backend == "codex" {
		return cs.syncToLocalCodexMode(ctx, project, materializeOnly)
	}
	if project.Backend == "antigravity" {
		return cs.syncToLocalAntigravityMode(ctx, project, materializeOnly)
	}
	if !materializeOnly {
		// Copilot projects use a different sync path
		if project.Backend == "copilot" {
			return cs.syncToLocalCopilot(ctx, project)
		}
		// ACP projects use .acp/ directory
		if project.Backend == "acp" {
			return cs.syncToLocalACP(ctx, project)
		}
		if project.Backend == "opencode" {
			return cs.syncToLocalOpenCode(ctx, project)
		}
	}

	projectPath := project.Path
	claudeDir := filepath.Join(projectPath, ".claude")
	skillsDir := filepath.Join(claudeDir, "skills")
	hooksDir := filepath.Join(claudeDir, "hooks")

	// Ensure directories exist
	if err := os.MkdirAll(skillsDir, 0755); err != nil {
		return fmt.Errorf("failed to create .claude/skills directory: %w", err)
	}
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		return fmt.Errorf("failed to create .claude/hooks directory: %w", err)
	}

	// Sync bridge.sh hook script
	cs.reportProgress(project.ID, "hooks", "running", "Syncing hook scripts...")
	if err := cs.syncBridgeScriptLocal(hooksDir); err != nil {
		cs.reportProgress(project.ID, "hooks", "error", err.Error())
		return fmt.Errorf("failed to sync bridge.sh: %w", err)
	}
	cs.reportProgress(project.ID, "hooks", "done", "Hook scripts synced")

	// Auto-detect: import skills from disk before pushing DB skills.
	// WRITE-BACK half — never runs against a workspace lane.
	if !materializeOnly {
		cs.importSkillsFromDisk(ctx, skillsDir, project)
	}

	// Sync skills with smart tracking
	cs.reportProgress(project.ID, "skills", "running", "Syncing skills...")
	if err := cs.syncSkillsToLocal(ctx, skillsDir, project, materializeOnly); err != nil {
		cs.reportProgress(project.ID, "skills", "error", err.Error())
		return fmt.Errorf("failed to sync skills: %w", err)
	}
	cs.reportProgress(project.ID, "skills", "done", "Skills synced")

	// Auto-detect: import MCP servers from .mcp.json.
	// WRITE-BACK half — never runs against a workspace lane.
	if !materializeOnly {
		if err := cs.importMCPsFromDisk(ctx, projectPath, project); err != nil {
			return err
		}
	}

	// MCP servers are passed via --mcp-config CLI flag at session start.
	cs.reportProgress(project.ID, "mcps", "done", "MCP servers configured via CLI flag at session start")

	// Sync hooks into settings.json (merge, preserving user's other settings)
	cs.reportProgress(project.ID, "settings", "running", "Syncing hooks to settings...")
	settingsPath := filepath.Join(claudeDir, "settings.json")

	existing := make(map[string]interface{})
	if data, err := os.ReadFile(settingsPath); err == nil {
		json.Unmarshal(data, &existing)
	}

	existing["hooks"] = cs.buildHooksConfig()

	settingsJSON, _ := json.MarshalIndent(existing, "", "  ")
	if err := os.WriteFile(settingsPath, settingsJSON, 0644); err != nil {
		cs.reportProgress(project.ID, "settings", "error", err.Error())
		return fmt.Errorf("failed to write settings.json: %w", err)
	}
	cs.reportProgress(project.ID, "settings", "done", "Hooks synced")

	// Sync CLAUDE.md ↔ memory doc (keep newest; lanes get DB→file only)
	cs.reportProgress(project.ID, "memory_doc", "running", "Syncing CLAUDE.md...")
	cs.syncMemoryDocLocal(ctx, project, filepath.Join(projectPath, "CLAUDE.md"), materializeOnly)

	// Managed steering: docs land as OpenPoet Docs, not native artifacts. Lives
	// in .claude/CLAUDE.md (Claude Code loads it as project memory) so the
	// bidirectional root CLAUDE.md ↔ memory-doc sync is never polluted.
	if err := upsertDocsSteeringFile(filepath.Join(claudeDir, "CLAUDE.md")); err != nil {
		cs.reportProgress(project.ID, "docs_steering", "error", err.Error())
	}

	return nil
}

// syncToLocalCopilot syncs configuration for Copilot CLI projects.
// Uses .github/ directory instead of .claude/ for hooks and instructions.
func (cs *ConfigSyncer) syncToLocalCopilot(ctx context.Context, project *database.Project) error {
	projectPath := project.Path
	githubDir := filepath.Join(projectPath, ".github")
	hooksDir := filepath.Join(githubDir, "hooks")

	// Ensure directories exist
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		return fmt.Errorf("failed to create .github/hooks directory: %w", err)
	}

	// Sync Copilot bridge script
	cs.reportProgress(project.ID, "hooks", "running", "Syncing Copilot hook scripts...")
	if err := cs.syncCopilotBridgeScriptLocal(hooksDir); err != nil {
		cs.reportProgress(project.ID, "hooks", "error", err.Error())
		return fmt.Errorf("failed to sync copilot-bridge.sh: %w", err)
	}

	// Write hooks.json for Copilot
	hooksConfig := cs.buildCopilotHooksConfig()
	hooksJSON, _ := json.MarshalIndent(hooksConfig, "", "  ")
	hooksConfigPath := filepath.Join(hooksDir, "hooks.json")
	if err := os.WriteFile(hooksConfigPath, hooksJSON, 0644); err != nil {
		cs.reportProgress(project.ID, "hooks", "error", err.Error())
		return fmt.Errorf("failed to write hooks.json: %w", err)
	}
	cs.reportProgress(project.ID, "hooks", "done", "Copilot hook scripts synced")

	// Sync skills → .github/copilot-instructions.md
	cs.reportProgress(project.ID, "skills", "running", "Syncing skills to Copilot instructions...")
	if err := cs.syncSkillsToCopilotInstructions(ctx, githubDir, project); err != nil {
		cs.reportProgress(project.ID, "skills", "error", err.Error())
		return fmt.Errorf("failed to sync skills to copilot instructions: %w", err)
	}
	cs.reportProgress(project.ID, "skills", "done", "Skills synced to copilot-instructions.md")

	// Auto-detect MCP servers from .mcp.json
	if err := cs.importMCPsFromDisk(ctx, projectPath, project); err != nil {
		return err
	}
	cs.reportProgress(project.ID, "mcps", "done", "MCP servers configured via CLI flag at session start")

	// Sync AGENTS.md / CLAUDE.md ↔ memory doc (keep newest)
	cs.reportProgress(project.ID, "memory_doc", "running", "Syncing memory doc...")
	agentsMDPath := filepath.Join(projectPath, "AGENTS.md")
	claudeMDPath := filepath.Join(projectPath, "CLAUDE.md")
	mdPath := agentsMDPath
	if _, err := os.Stat(agentsMDPath); os.IsNotExist(err) {
		mdPath = claudeMDPath
	}
	cs.syncMemoryDocLocal(ctx, project, mdPath, false)

	return nil
}

func (cs *ConfigSyncer) syncToRemote(ctx context.Context, project *database.Project) error {
	// Build SSH config
	config, err := cs.buildSSHConfig(project)
	if err != nil {
		return err
	}

	// Connect
	addr := fmt.Sprintf("%s:%d", project.SSHHost.String, project.SSHPort.Int64)
	client, err := ssh.Dial("tcp", addr, config)
	if err != nil {
		return fmt.Errorf("SSH connection failed: %w", err)
	}
	defer client.Close()

	// Create SFTP client
	sftpClient, err := sftp.NewClient(client)
	if err != nil {
		return fmt.Errorf("SFTP connection failed: %w", err)
	}
	defer sftpClient.Close()

	claudeDir := filepath.Join(project.Path, ".claude")
	skillsDir := filepath.Join(claudeDir, "skills")
	hooksDir := filepath.Join(claudeDir, "hooks")

	// Ensure directories exist
	sftpClient.MkdirAll(skillsDir)
	sftpClient.MkdirAll(hooksDir)

	// Sync the bash bridge.sh — claude.exe on Windows ships its own bash and
	// runs hooks through it (we proved this with stream-json hook responses
	// like "/usr/bin/bash: line 1: fg: no job control" when the command was
	// cmd-style %VAR%). So a single bash script works on both POSIX and
	// Windows hosts.
	cs.reportProgress(project.ID, "hooks", "running", "Syncing hook scripts to remote...")
	if err := cs.syncBridgeScriptRemote(client, sftpClient, hooksDir); err != nil {
		cs.reportProgress(project.ID, "hooks", "error", err.Error())
		return fmt.Errorf("failed to sync bridge.sh to remote: %w", err)
	}
	cs.reportProgress(project.ID, "hooks", "done", "Hook scripts synced")

	// Auto-detect: import skills from remote before pushing DB skills
	cs.importSkillsFromRemote(ctx, sftpClient, skillsDir, project)

	// Sync skills with smart tracking
	cs.reportProgress(project.ID, "skills", "running", "Syncing skills to remote...")
	if err := cs.syncSkillsToRemote(ctx, sftpClient, skillsDir, project); err != nil {
		cs.reportProgress(project.ID, "skills", "error", err.Error())
		return fmt.Errorf("failed to sync skills to remote: %w", err)
	}
	cs.reportProgress(project.ID, "skills", "done", "Skills synced")

	// Auto-detect: import MCP servers from remote .mcp.json
	if err := cs.importMCPsFromRemote(ctx, sftpClient, project.Path, project); err != nil {
		return err
	}

	// MCP servers are passed via --mcp-config CLI flag at session start.
	cs.reportProgress(project.ID, "mcps", "done", "MCP servers configured via CLI flag at session start")

	// Sync hooks into settings.json (merge, preserving user's other settings)
	cs.reportProgress(project.ID, "settings", "running", "Syncing hooks to remote settings...")
	settingsPath := filepath.Join(claudeDir, "settings.json")

	existing := make(map[string]interface{})
	if f, err := sftpClient.Open(settingsPath); err == nil {
		data, _ := io.ReadAll(f)
		f.Close()
		json.Unmarshal(data, &existing)
	}

	existing["hooks"] = cs.buildHooksConfig()

	settingsJSON, _ := json.MarshalIndent(existing, "", "  ")
	f, err := sftpClient.Create(settingsPath)
	if err != nil {
		cs.reportProgress(project.ID, "settings", "error", err.Error())
		return fmt.Errorf("failed to create settings.json: %w", err)
	}
	f.Write(settingsJSON)
	f.Close()
	cs.reportProgress(project.ID, "settings", "done", "Hooks synced")

	// Sync CLAUDE.md ↔ memory doc (keep newest)
	cs.reportProgress(project.ID, "memory_doc", "running", "Syncing CLAUDE.md...")
	cs.syncMemoryDocRemote(ctx, sftpClient, project, filepath.Join(project.Path, "CLAUDE.md"))

	return nil
}

func (cs *ConfigSyncer) syncToRemoteCodex(ctx context.Context, project *database.Project) error {
	config, err := cs.buildSSHConfig(project)
	if err != nil {
		return err
	}

	addr := fmt.Sprintf("%s:%d", project.SSHHost.String, project.SSHPort.Int64)
	client, err := ssh.Dial("tcp", addr, config)
	if err != nil {
		return fmt.Errorf("SSH connection failed: %w", err)
	}
	defer client.Close()

	sftpClient, err := sftp.NewClient(client)
	if err != nil {
		return fmt.Errorf("SFTP connection failed: %w", err)
	}
	defer sftpClient.Close()

	agentsSkillsDir := filepath.Join(project.Path, ".agents", "skills")
	codexDir := filepath.Join(project.Path, ".codex")
	if err := sftpClient.MkdirAll(agentsSkillsDir); err != nil {
		return fmt.Errorf("failed to create remote .agents/skills directory: %w", err)
	}
	if err := sftpClient.MkdirAll(codexDir); err != nil {
		return fmt.Errorf("failed to create remote .codex directory: %w", err)
	}

	cs.reportProgress(project.ID, "skills", "running", "Syncing Codex skills to remote .agents/skills...")
	cs.importSkillsFromRemote(ctx, sftpClient, agentsSkillsDir, project)
	if err := cs.syncSkillsToRemote(ctx, sftpClient, agentsSkillsDir, project); err != nil {
		cs.reportProgress(project.ID, "skills", "error", err.Error())
		return fmt.Errorf("failed to sync remote Codex skills: %w", err)
	}
	cs.reportProgress(project.ID, "skills", "done", "Codex skills synced to remote .agents/skills")

	if err := cs.importMCPsFromRemote(ctx, sftpClient, project.Path, project); err != nil {
		return err
	}
	cs.reportProgress(project.ID, "mcps", "running", "Writing remote .codex/config.toml...")
	if err := cs.writeCodexConfigRemote(ctx, sftpClient, filepath.Join(codexDir, "config.toml"), project); err != nil {
		cs.reportProgress(project.ID, "mcps", "error", err.Error())
		return err
	}
	cs.reportProgress(project.ID, "mcps", "done", "Remote Codex MCP config written")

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

	return nil
}

func (cs *ConfigSyncer) syncToRemoteOpenCode(ctx context.Context, project *database.Project) error {
	config, err := cs.buildSSHConfig(project)
	if err != nil {
		return err
	}

	addr := fmt.Sprintf("%s:%d", project.SSHHost.String, project.SSHPort.Int64)
	client, err := ssh.Dial("tcp", addr, config)
	if err != nil {
		return fmt.Errorf("SSH connection failed: %w", err)
	}
	defer client.Close()

	sftpClient, err := sftp.NewClient(client)
	if err != nil {
		return fmt.Errorf("SFTP connection failed: %w", err)
	}
	defer sftpClient.Close()

	openCodeDir := filepath.Join(project.Path, ".opencode")
	openCodeSkillsDir := filepath.Join(openCodeDir, "skills")
	openCodePluginsDir := filepath.Join(openCodeDir, "plugins")
	if err := sftpClient.MkdirAll(openCodeSkillsDir); err != nil {
		return fmt.Errorf("failed to create remote .opencode/skills directory: %w", err)
	}
	if err := sftpClient.MkdirAll(openCodePluginsDir); err != nil {
		return fmt.Errorf("failed to create remote .opencode/plugins directory: %w", err)
	}

	cs.reportProgress(project.ID, "hooks", "running", "Syncing remote OpenCode plugin...")
	if err := cs.syncOpenCodePluginRemote(sftpClient, openCodePluginsDir); err != nil {
		cs.reportProgress(project.ID, "hooks", "error", err.Error())
		return fmt.Errorf("failed to sync remote OpenCode plugin: %w", err)
	}
	cs.reportProgress(project.ID, "hooks", "done", "Remote OpenCode plugin synced")

	cs.reportProgress(project.ID, "skills", "running", "Syncing OpenCode skills to remote .opencode/skills...")
	cs.importSkillsFromRemote(ctx, sftpClient, openCodeSkillsDir, project)
	if err := cs.syncSkillsToRemote(ctx, sftpClient, openCodeSkillsDir, project); err != nil {
		cs.reportProgress(project.ID, "skills", "error", err.Error())
		return fmt.Errorf("failed to sync remote OpenCode skills: %w", err)
	}
	cs.reportProgress(project.ID, "skills", "done", "OpenCode skills synced to remote .opencode/skills")

	if err := cs.importMCPsFromRemote(ctx, sftpClient, project.Path, project); err != nil {
		return err
	}
	cs.reportProgress(project.ID, "mcps", "running", "Writing remote opencode.json...")
	if err := cs.writeOpenCodeConfigRemote(ctx, sftpClient, filepath.Join(project.Path, "opencode.json"), project); err != nil {
		cs.reportProgress(project.ID, "mcps", "error", err.Error())
		return err
	}
	cs.reportProgress(project.ID, "mcps", "done", "Remote OpenCode config written")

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

	return nil
}

// syncableSkill is a unified representation for syncing both global and project-specific skills.
type syncableSkill struct {
	Name           string
	Content        string
	UpdatedAt      time.Time // DB updated_at for timestamp comparison
	GlobalSkillID  int64     // >0 for global skills, 0 for project skills
	ProjectSkillID int64     // >0 for project skills, 0 for global skills
}

// getSkillsForProject returns the effective list of skills to sync for a project,
// respecting the project's skill_policy and per-project overrides.
func (cs *ConfigSyncer) getSkillsForProject(ctx context.Context, project *database.Project) ([]syncableSkill, error) {
	var result []syncableSkill

	if project.SkillPolicy == "custom" {
		// Custom: use per-project global skill overrides
		globalSkills, err := cs.db.ListEnabledSkillsForProject(ctx, project.ID)
		if err != nil {
			return nil, fmt.Errorf("failed to list enabled skills for project: %w", err)
		}
		for _, s := range globalSkills {
			result = append(result, syncableSkill{Name: s.Name, Content: s.Content, UpdatedAt: s.UpdatedAt, GlobalSkillID: s.ID})
		}
	} else {
		// Inherit: use all globally enabled skills
		globalSkills, err := cs.db.ListEnabledSkills(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list enabled skills: %w", err)
		}
		for _, s := range globalSkills {
			result = append(result, syncableSkill{Name: s.Name, Content: s.Content, UpdatedAt: s.UpdatedAt, GlobalSkillID: s.ID})
		}
	}

	// Always add enabled project-specific skills
	projectSkills, err := cs.db.ListEnabledProjectSkills(ctx, project.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to list project skills: %w", err)
	}
	// Project skills override global skills with the same name
	globalNames := make(map[string]bool)
	for _, s := range result {
		globalNames[s.Name] = true
	}
	for _, ps := range projectSkills {
		if globalNames[ps.Name] {
			// Project skill overrides global — remove the global one
			for i, s := range result {
				if s.Name == ps.Name {
					result = append(result[:i], result[i+1:]...)
					break
				}
			}
		}
		result = append(result, syncableSkill{Name: ps.Name, Content: ps.Content, UpdatedAt: ps.UpdatedAt, ProjectSkillID: ps.ID})
	}

	return result, nil
}

// syncSkillsToLocal syncs skills to a local project, tracking which files OpenPoet manages.
// Skills are written as .claude/skills/<name>/SKILL.md with YAML frontmatter.
func (cs *ConfigSyncer) syncSkillsToLocal(ctx context.Context, skillsDir string, project *database.Project, materializeOnly bool) error {
	projectID := project.ID

	skills, err := cs.getSkillsForProject(ctx, project)
	if err != nil {
		return err
	}

	// Build set of expected directory names (new format: <name>/SKILL.md)
	expectedDirs := make(map[string]bool)
	for _, skill := range skills {
		expectedDirs[skill.Name] = true
	}

	// Get previously synced files for this project. Skipped in materialize-only
	// mode: the tracking table is keyed by project ID and shared with the main
	// checkout — a lane must neither read nor mutate it.
	var syncedFiles []database.SyncedSkillFile
	if projectID > 0 && !materializeOnly {
		syncedFiles, _ = cs.db.ListSyncedSkillFiles(ctx, projectID)
		// Clean up stale ones
		for _, sf := range syncedFiles {
			// Extract dir name from tracked file (could be old "name.md" or new "name/SKILL.md")
			dirName := sf.FileName
			if strings.HasSuffix(dirName, ".md") && !strings.Contains(dirName, "/") {
				// Old flat format: "name.md" -> remove flat file
				dirName = strings.TrimSuffix(dirName, ".md")
				oldPath := filepath.Join(skillsDir, sf.FileName)
				os.Remove(oldPath)
			}
			if strings.HasSuffix(dirName, "/SKILL.md") {
				dirName = strings.TrimSuffix(dirName, "/SKILL.md")
			}

			if !expectedDirs[dirName] {
				// Skill deleted/disabled/renamed — remove directory
				dirPath := filepath.Join(skillsDir, dirName)
				os.RemoveAll(dirPath)
				cs.db.DeleteSyncedSkillFile(ctx, sf.ID)
			}
		}
	}

	// Write skills as <name>/SKILL.md
	for _, skill := range skills {
		skillDirPath := filepath.Join(skillsDir, skill.Name)
		skillFilePath := filepath.Join(skillDirPath, "SKILL.md")
		trackedName := skill.Name + "/SKILL.md"

		shouldWriteFile := true // default for new skills or global skills

		// For project skills: compare file mtime vs DB updated_at, keep newest
		if skill.ProjectSkillID > 0 && !materializeOnly {
			if info, err := os.Stat(skillFilePath); err == nil {
				dir := syncDirection(info.ModTime(), skill.UpdatedAt)
				if dir == "file" {
					// File newer → update DB, skip file write
					if raw, readErr := os.ReadFile(skillFilePath); readErr == nil {
						name, content, category := parseSkillMD(string(raw), skill.Name)
						if dbSkill, getErr := cs.db.GetProjectSkill(ctx, skill.ProjectSkillID); getErr == nil {
							dbSkill.Content = content
							dbSkill.Name = name
							if category != "" {
								dbSkill.Category = category
							}
							cs.db.UpdateProjectSkill(ctx, dbSkill)
							skill.Content = content
							log.Printf("[configsync] project skill '%s' updated from disk (file newer)", name)
						}
					}
					shouldWriteFile = false
				} else if dir == "equal" {
					shouldWriteFile = false // already in sync
				}
				// dir == "db" → shouldWriteFile stays true
			}
			// File doesn't exist → shouldWriteFile stays true (first sync)
		}

		if shouldWriteFile {
			if err := os.MkdirAll(skillDirPath, 0755); err != nil {
				return fmt.Errorf("failed to create skill dir %s: %w", skill.Name, err)
			}

			content := buildSkillMD(skill.Name, skill.Content)
			if err := os.WriteFile(skillFilePath, []byte(content), 0644); err != nil {
				return fmt.Errorf("failed to write skill %s: %w", skill.Name, err)
			}
		}

		// Clean up legacy flat file if it exists
		legacyPath := filepath.Join(skillsDir, skill.Name+".md")
		os.Remove(legacyPath)

		// Track with new format (zero DB writes in materialize-only mode)
		if projectID > 0 && !materializeOnly {
			if skill.GlobalSkillID > 0 {
				cs.db.UpsertSyncedSkillFile(ctx, projectID, skill.GlobalSkillID, trackedName)
				cs.db.IncrementSkillSyncCount(ctx, skill.GlobalSkillID)
			} else {
				cs.db.UpsertSyncedSkillFile(ctx, projectID, 0, trackedName)
				cs.db.IncrementProjectSkillSyncCount(ctx, skill.ProjectSkillID)
			}
		}
	}

	return nil
}

// syncSkillsToRemote syncs skills to a remote project via SFTP, tracking which files OpenPoet manages.
// Skills are written as .claude/skills/<name>/SKILL.md with YAML frontmatter.
func (cs *ConfigSyncer) syncSkillsToRemote(ctx context.Context, sftpClient *sftp.Client, skillsDir string, project *database.Project) error {
	skills, err := cs.getSkillsForProject(ctx, project)
	if err != nil {
		return err
	}

	// Build set of expected directory names
	expectedDirs := make(map[string]bool)
	for _, skill := range skills {
		expectedDirs[skill.Name] = true
	}

	// Get previously synced files for this project and remove stale ones
	syncedFiles, _ := cs.db.ListSyncedSkillFiles(ctx, project.ID)
	for _, sf := range syncedFiles {
		dirName := sf.FileName
		if strings.HasSuffix(dirName, ".md") && !strings.Contains(dirName, "/") {
			// Old flat format
			dirName = strings.TrimSuffix(dirName, ".md")
			sftpClient.Remove(filepath.Join(skillsDir, sf.FileName))
		}
		if strings.HasSuffix(dirName, "/SKILL.md") {
			dirName = strings.TrimSuffix(dirName, "/SKILL.md")
		}

		if !expectedDirs[dirName] {
			dirPath := filepath.Join(skillsDir, dirName)
			// Remove SKILL.md then directory
			sftpClient.Remove(filepath.Join(dirPath, "SKILL.md"))
			sftpClient.RemoveDirectory(dirPath)
			cs.db.DeleteSyncedSkillFile(ctx, sf.ID)
		}
	}

	// Write skills as <name>/SKILL.md
	for _, skill := range skills {
		skillDirPath := filepath.Join(skillsDir, skill.Name)
		skillFilePath := filepath.Join(skillDirPath, "SKILL.md")
		trackedName := skill.Name + "/SKILL.md"

		shouldWriteFile := true // default for new skills or global skills

		// For project skills: compare file mtime vs DB updated_at, keep newest
		if skill.ProjectSkillID > 0 {
			if info, err := sftpClient.Stat(skillFilePath); err == nil {
				dir := syncDirection(info.ModTime(), skill.UpdatedAt)
				if dir == "file" {
					// File newer → update DB, skip file write
					if f, readErr := sftpClient.Open(skillFilePath); readErr == nil {
						raw, ioErr := io.ReadAll(f)
						f.Close()
						if ioErr == nil {
							name, content, category := parseSkillMD(string(raw), skill.Name)
							if dbSkill, getErr := cs.db.GetProjectSkill(ctx, skill.ProjectSkillID); getErr == nil {
								dbSkill.Content = content
								dbSkill.Name = name
								if category != "" {
									dbSkill.Category = category
								}
								cs.db.UpdateProjectSkill(ctx, dbSkill)
								skill.Content = content
								log.Printf("[configsync] project skill '%s' updated from remote disk (file newer)", name)
							}
						}
					}
					shouldWriteFile = false
				} else if dir == "equal" {
					shouldWriteFile = false // already in sync
				}
				// dir == "db" → shouldWriteFile stays true
			}
			// File doesn't exist → shouldWriteFile stays true (first sync)
		}

		if shouldWriteFile {
			sftpClient.MkdirAll(skillDirPath)

			content := buildSkillMD(skill.Name, skill.Content)
			f, err := sftpClient.Create(skillFilePath)
			if err != nil {
				return fmt.Errorf("failed to create skill file: %w", err)
			}
			f.Write([]byte(content))
			f.Close()
		}

		// Clean up legacy flat file
		sftpClient.Remove(filepath.Join(skillsDir, skill.Name+".md"))

		if skill.GlobalSkillID > 0 {
			cs.db.UpsertSyncedSkillFile(ctx, project.ID, skill.GlobalSkillID, trackedName)
			cs.db.IncrementSkillSyncCount(ctx, skill.GlobalSkillID)
		} else {
			cs.db.UpsertSyncedSkillFile(ctx, project.ID, 0, trackedName)
			cs.db.IncrementProjectSkillSyncCount(ctx, skill.ProjectSkillID)
		}
	}

	return nil
}

// ──── Auto-detection: import from disk ────

// parseSkillMD parses a SKILL.md file and extracts the name, content body, and category.
// It is the inverse of buildSkillMD. If the file has YAML frontmatter, name is extracted
// from it (fallback to dirName). The content returned is the raw file content as-is
// (including frontmatter if present), suitable for storing in the database.
func parseSkillMD(raw string, dirName string) (name, content, category string) {
	trimmed := strings.TrimSpace(raw)
	name = dirName // default

	if !strings.HasPrefix(trimmed, "---") {
		// No frontmatter — use content as-is
		return name, trimmed, ""
	}

	// Find closing ---
	rest := trimmed[3:] // skip opening ---
	idx := strings.Index(rest, "\n---")
	if idx < 0 {
		return name, trimmed, ""
	}

	frontmatter := rest[:idx]

	// Parse frontmatter lines for name and description
	for _, line := range strings.Split(frontmatter, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "name:") {
			v := strings.TrimSpace(strings.TrimPrefix(line, "name:"))
			if v != "" {
				name = v
			}
		}
		if strings.HasPrefix(line, "description:") {
			category = strings.TrimSpace(strings.TrimPrefix(line, "description:"))
			if len(category) > 64 {
				category = category[:64]
			}
		}
	}

	// Store the full raw content (with frontmatter) so buildSkillMD preserves it on re-sync
	return name, trimmed, category
}

// importSkillsFromDisk scans .claude/skills/ for SKILL.md files not already tracked
// by OpenPoet and imports them as project-scoped skills.
func (cs *ConfigSyncer) importSkillsFromDisk(ctx context.Context, skillsDir string, project *database.Project) error {
	entries, err := os.ReadDir(skillsDir)
	if err != nil {
		return nil // directory doesn't exist yet, nothing to import
	}

	// Build set of already-tracked file names
	syncedFiles, _ := cs.db.ListSyncedSkillFiles(ctx, project.ID)
	trackedDirs := make(map[string]bool)
	for _, sf := range syncedFiles {
		dirName := sf.FileName
		if strings.HasSuffix(dirName, "/SKILL.md") {
			dirName = strings.TrimSuffix(dirName, "/SKILL.md")
		}
		trackedDirs[dirName] = true
	}

	// Build set of existing project skill names
	existingSkills, _ := cs.db.ListProjectSkills(ctx, project.ID)
	existingNames := make(map[string]bool)
	for _, ps := range existingSkills {
		existingNames[ps.Name] = true
	}

	// Also build set of global skill names to avoid importing duplicates
	globalSkills, _ := cs.db.ListSkills(ctx)
	globalNames := make(map[string]bool)
	for _, s := range globalSkills {
		globalNames[s.Name] = true
	}

	imported := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dirName := entry.Name()

		// Skip if already tracked by OpenPoet
		if trackedDirs[dirName] {
			continue
		}

		// Check if SKILL.md exists
		skillPath := filepath.Join(skillsDir, dirName, "SKILL.md")
		raw, err := os.ReadFile(skillPath)
		if err != nil {
			continue // no SKILL.md in this dir
		}

		name, content, category := parseSkillMD(string(raw), dirName)

		// Skip if already exists as project skill or global skill
		if existingNames[name] || globalNames[name] {
			continue
		}

		ps := &database.ProjectSkill{
			ProjectID: project.ID,
			Name:      name,
			Content:   content,
			Enabled:   true,
			Category:  category,
		}
		if err := cs.db.CreateProjectSkill(ctx, ps); err != nil {
			log.Printf("[configsync] failed to import skill '%s' for project %d: %v", name, project.ID, err)
			continue
		}
		existingNames[name] = true
		imported++
		log.Printf("[configsync] imported skill '%s' from disk for project %d (ID: %d)", name, project.ID, ps.ID)
	}

	if imported > 0 {
		cs.reportProgress(project.ID, "skills_import", "done", fmt.Sprintf("Imported %d skill(s) from disk", imported))
	}
	return nil
}

// importMCPsFromDisk reads .mcp.json from the project root and imports
// any MCP servers not already in the database as project-scoped servers.
// For existing project-scoped MCPs, updates the DB record if the file is newer.
func (cs *ConfigSyncer) importMCPsFromDisk(ctx context.Context, projectPath string, project *database.Project) error {
	managed, err := cs.db.ManagedSources(ctx, project.ID)
	if err != nil {
		return err
	}
	mcpPath := filepath.Join(projectPath, ".mcp.json")
	raw, err := os.ReadFile(mcpPath)
	if e := managed.CheckConfig(raw, err); e != nil {
		return e
	}
	if err != nil {
		return nil // file doesn't exist, nothing to import
	}

	var mcpConfig struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &mcpConfig); err != nil {
		log.Printf("[configsync] failed to parse .mcp.json for project %d: %v", project.ID, err)
		return nil
	}

	if len(mcpConfig.MCPServers) == 0 {
		return nil
	}

	// Get .mcp.json file modification time for timestamp comparison
	var mcpFileMtime time.Time
	if info, err := os.Stat(mcpPath); err == nil {
		mcpFileMtime = info.ModTime()
	}

	// Build set of existing project MCP server names
	existing, _ := cs.db.ListProjectMCPServers(ctx, project.ID)
	existingNames := make(map[string]bool)
	for _, m := range existing {
		existingNames[m.Name] = true
	}

	// Also check global MCP servers
	globalServers, _ := cs.db.ListMCPServers(ctx)
	globalNames := make(map[string]bool)
	for _, m := range globalServers {
		globalNames[m.Name] = true
	}

	imported := 0
	updated := 0
	for name, rawServer := range mcpConfig.MCPServers {
		if managed.Contains(name) {
			continue
		}
		var server struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		}
		if err := json.Unmarshal(rawServer, &server); err != nil {
			log.Printf("[configsync] failed to parse MCP server '%s': %v", name, err)
			continue
		}
		if server.Command == "" {
			continue
		}

		argsJSON, _ := json.Marshal(server.Args)
		if server.Args == nil {
			argsJSON = []byte("[]")
		}
		envJSON, _ := json.Marshal(server.Env)
		if server.Env == nil {
			envJSON = []byte("{}")
		}
		storedCommand, storedArgs, storedEnv, encryptErr := cs.encryptMCPStorage(server.Command, string(argsJSON), string(envJSON))
		if encryptErr != nil {
			return fmt.Errorf("encrypt imported MCP server %q: %w", name, encryptErr)
		}

		if existingNames[name] {
			// Project MCP exists — update if file is newer
			if !mcpFileMtime.IsZero() {
				if dbMCP, err := cs.db.GetProjectMCPServerByName(ctx, project.ID, name); err == nil {
					if mcpFileMtime.After(dbMCP.UpdatedAt.Add(time.Second)) {
						dbMCP.Command = storedCommand
						dbMCP.Args = storedArgs
						dbMCP.Env = storedEnv
						if err := cs.db.UpdateProjectMCPServer(ctx, dbMCP); err != nil {
							log.Printf("[configsync] failed to update MCP server '%s' for project %d: %v", name, project.ID, err)
						} else {
							updated++
							log.Printf("[configsync] updated MCP server '%s' from .mcp.json for project %d (file newer)", name, project.ID)
						}
					}
				}
			}
			continue
		}
		if globalNames[name] {
			// Global MCP — never update from project file
			continue
		}

		// New MCP server — import as project-scoped
		m := &database.ProjectMCPServer{
			ProjectID: project.ID,
			Name:      name,
			Command:   storedCommand,
			Args:      storedArgs,
			Env:       storedEnv,
			Enabled:   true,
		}
		if err := cs.db.CreateProjectMCPServer(ctx, m); err != nil {
			log.Printf("[configsync] failed to import MCP server '%s' for project %d: %v", name, project.ID, err)
			continue
		}
		existingNames[name] = true
		imported++
		log.Printf("[configsync] imported MCP server '%s' from .mcp.json for project %d (ID: %d)", name, project.ID, m.ID)
	}

	if imported > 0 || updated > 0 {
		cs.reportProgress(project.ID, "mcps_import", "done", fmt.Sprintf("Imported %d, updated %d MCP server(s) from .mcp.json", imported, updated))
	}
	return nil
}

// importSkillsFromRemote scans .claude/skills/ on a remote project via SFTP
// and imports untracked SKILL.md files as project-scoped skills.
func (cs *ConfigSyncer) importSkillsFromRemote(ctx context.Context, sftpClient *sftp.Client, skillsDir string, project *database.Project) error {
	entries, err := sftpClient.ReadDir(skillsDir)
	if err != nil {
		return nil // directory doesn't exist yet
	}

	// Build set of already-tracked dirs
	syncedFiles, _ := cs.db.ListSyncedSkillFiles(ctx, project.ID)
	trackedDirs := make(map[string]bool)
	for _, sf := range syncedFiles {
		dirName := sf.FileName
		if strings.HasSuffix(dirName, "/SKILL.md") {
			dirName = strings.TrimSuffix(dirName, "/SKILL.md")
		}
		trackedDirs[dirName] = true
	}

	// Build existing name sets
	existingSkills, _ := cs.db.ListProjectSkills(ctx, project.ID)
	existingNames := make(map[string]bool)
	for _, ps := range existingSkills {
		existingNames[ps.Name] = true
	}
	globalSkills, _ := cs.db.ListSkills(ctx)
	globalNames := make(map[string]bool)
	for _, s := range globalSkills {
		globalNames[s.Name] = true
	}

	imported := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dirName := entry.Name()
		if trackedDirs[dirName] {
			continue
		}

		skillPath := filepath.Join(skillsDir, dirName, "SKILL.md")
		f, err := sftpClient.Open(skillPath)
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			continue
		}

		name, content, category := parseSkillMD(string(raw), dirName)
		if existingNames[name] || globalNames[name] {
			continue
		}

		ps := &database.ProjectSkill{
			ProjectID: project.ID,
			Name:      name,
			Content:   content,
			Enabled:   true,
			Category:  category,
		}
		if err := cs.db.CreateProjectSkill(ctx, ps); err != nil {
			continue
		}
		existingNames[name] = true
		imported++
		log.Printf("[configsync] imported skill '%s' from remote for project %d", name, project.ID)
	}

	if imported > 0 {
		cs.reportProgress(project.ID, "skills_import", "done", fmt.Sprintf("Imported %d skill(s) from remote", imported))
	}
	return nil
}

// importMCPsFromRemote reads .mcp.json from a remote project via SFTP
// and imports untracked MCP servers as project-scoped servers.
// For existing project-scoped MCPs, updates the DB record if the file is newer.
func (cs *ConfigSyncer) importMCPsFromRemote(ctx context.Context, sftpClient *sftp.Client, projectPath string, project *database.Project) error {
	managed, err := cs.db.ManagedSources(ctx, project.ID)
	if err != nil {
		return err
	}
	mcpPath := filepath.Join(projectPath, ".mcp.json")
	f, err := sftpClient.Open(mcpPath)
	if err != nil {
		return managed.CheckConfig(nil, err)
	}
	raw, err := io.ReadAll(f)
	f.Close()
	if e := managed.CheckConfig(raw, err); e != nil {
		return e
	}
	if err != nil {
		return nil
	}

	var mcpConfig struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &mcpConfig); err != nil {
		return nil
	}
	if len(mcpConfig.MCPServers) == 0 {
		return nil
	}

	// Get remote .mcp.json file modification time
	var mcpFileMtime time.Time
	if info, err := sftpClient.Stat(mcpPath); err == nil {
		mcpFileMtime = info.ModTime()
	}

	existing, _ := cs.db.ListProjectMCPServers(ctx, project.ID)
	existingNames := make(map[string]bool)
	for _, m := range existing {
		existingNames[m.Name] = true
	}
	globalServers, _ := cs.db.ListMCPServers(ctx)
	globalNames := make(map[string]bool)
	for _, m := range globalServers {
		globalNames[m.Name] = true
	}

	imported := 0
	updated := 0
	for name, rawServer := range mcpConfig.MCPServers {
		if managed.Contains(name) {
			continue
		}
		var server struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		}
		if err := json.Unmarshal(rawServer, &server); err != nil || server.Command == "" {
			continue
		}

		argsJSON, _ := json.Marshal(server.Args)
		if server.Args == nil {
			argsJSON = []byte("[]")
		}
		envJSON, _ := json.Marshal(server.Env)
		if server.Env == nil {
			envJSON = []byte("{}")
		}
		storedCommand, storedArgs, storedEnv, encryptErr := cs.encryptMCPStorage(server.Command, string(argsJSON), string(envJSON))
		if encryptErr != nil {
			return fmt.Errorf("encrypt imported remote MCP server %q: %w", name, encryptErr)
		}

		if existingNames[name] {
			// Project MCP exists — update if file is newer
			if !mcpFileMtime.IsZero() {
				if dbMCP, err := cs.db.GetProjectMCPServerByName(ctx, project.ID, name); err == nil {
					if mcpFileMtime.After(dbMCP.UpdatedAt.Add(time.Second)) {
						dbMCP.Command = storedCommand
						dbMCP.Args = storedArgs
						dbMCP.Env = storedEnv
						if err := cs.db.UpdateProjectMCPServer(ctx, dbMCP); err == nil {
							updated++
							log.Printf("[configsync] updated MCP server '%s' from remote .mcp.json for project %d (file newer)", name, project.ID)
						}
					}
				}
			}
			continue
		}
		if globalNames[name] {
			// Global MCP — never update from project file
			continue
		}

		// New MCP server — import as project-scoped
		m := &database.ProjectMCPServer{
			ProjectID: project.ID,
			Name:      name,
			Command:   storedCommand,
			Args:      storedArgs,
			Env:       storedEnv,
			Enabled:   true,
		}
		if err := cs.db.CreateProjectMCPServer(ctx, m); err != nil {
			continue
		}
		existingNames[name] = true
		imported++
	}

	if imported > 0 || updated > 0 {
		cs.reportProgress(project.ID, "mcps_import", "done", fmt.Sprintf("Imported %d, updated %d MCP server(s) from remote .mcp.json", imported, updated))
	}
	return nil
}

// buildSkillMD generates a SKILL.md with YAML frontmatter from DB fields.
// If the content already has frontmatter (starts with ---), it is used as-is.
func buildSkillMD(name string, content string) string {
	trimmed := strings.TrimSpace(content)
	if strings.HasPrefix(trimmed, "---") {
		// Content already has frontmatter — use as-is
		return trimmed + "\n"
	}

	// Extract description from first markdown heading or first line
	description := "OpenPoet managed skill: " + name
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "# ") {
			description = strings.TrimPrefix(line, "# ")
			break
		}
		if line != "" && !strings.HasPrefix(line, "#") {
			description = line
			if len(description) > 120 {
				description = description[:120]
			}
			break
		}
	}

	var sb strings.Builder
	sb.WriteString("---\n")
	sb.WriteString("name: " + name + "\n")
	sb.WriteString("description: " + description + "\n")
	sb.WriteString("user-invocable: false\n")
	sb.WriteString("---\n\n")
	sb.WriteString(trimmed)
	sb.WriteString("\n")
	return sb.String()
}

// buildHooksConfig returns the hooks configuration that OpenPoet manages.
// This is the only section OpenPoet writes to a project's settings.json.
func (cs *ConfigSyncer) buildHooksConfig() map[string]interface{} {
	hookCommand := map[string]interface{}{
		"type":    "command",
		"command": "\"$CLAUDE_PROJECT_DIR\"/.claude/hooks/bridge.sh",
	}
	hookEntry := []interface{}{
		map[string]interface{}{
			"hooks": []interface{}{hookCommand},
		},
	}

	return map[string]interface{}{
		"SessionStart":       hookEntry,
		"PermissionRequest":  hookEntry,
		"PreToolUse":         hookEntry,
		"PostToolUse":        hookEntry,
		"PostToolUseFailure": hookEntry,
		"Notification":       hookEntry,
		"Stop":               hookEntry,
		"UserPromptSubmit":   hookEntry,
	}
}

// buildCopilotHooksConfig generates the hooks.json configuration for Copilot CLI.
func (cs *ConfigSyncer) buildCopilotHooksConfig() map[string]interface{} {
	hookCommand := map[string]interface{}{
		"type":    "command",
		"command": ".github/hooks/openpoet-bridge.sh",
	}
	hookEntry := []interface{}{
		map[string]interface{}{
			"hooks": []interface{}{hookCommand},
		},
	}

	return map[string]interface{}{
		"version": 1,
		"hooks": map[string]interface{}{
			"preToolUse":          hookEntry,
			"postToolUse":         hookEntry,
			"userPromptSubmitted": hookEntry,
			"sessionStart":        hookEntry,
			"sessionEnd":          hookEntry,
		},
	}
}

// syncCopilotBridgeScriptLocal writes the Copilot bridge script to .github/hooks/
func (cs *ConfigSyncer) syncCopilotBridgeScriptLocal(hooksDir string) error {
	bridgeScript := `#!/bin/bash
# OpenPoet Hook Bridge Script for GitHub Copilot CLI

HOOK_URL="${OPENPOET_HOOK_URL:-http://localhost:8080}"
SESSION_ID="${OPENPOET_SESSION_ID}"
HOOK_TOKEN="${OPENPOET_HOOK_TOKEN}"
INPUT=$(cat)

EVENT=""
if command -v jq &>/dev/null; then
    EVENT=$(echo "$INPUT" | jq -r '.hook_event_name // empty' 2>/dev/null)
fi
if [ -z "$EVENT" ]; then
    EVENT=$(echo "$INPUT" | sed -n 's/.*"hook_event_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
fi

if [ -z "$EVENT" ] || [ -z "$SESSION_ID" ]; then
    exit 0
fi

translate_response() {
    local RESPONSE="$1"
    if [ -z "$RESPONSE" ]; then return; fi
    if command -v jq &>/dev/null; then
        echo "$RESPONSE" | jq -c '.hookSpecificOutput.hookEventName = "preToolUse" |
            if .hookSpecificOutput.decision.behavior == "allow" then .hookSpecificOutput.decision.behavior = "approve" else . end' 2>/dev/null
    else
        echo "$RESPONSE" | sed 's/"behavior":"allow"/"behavior":"approve"/g' | sed 's/"hookEventName":"PermissionRequest"/"hookEventName":"preToolUse"/g'
    fi
}

case "$EVENT" in
    preToolUse)
        RESPONSE=$(curl -s --max-time 590 -X POST \
            "${HOOK_URL}/api/hooks/permission" \
            -H "Content-Type: application/json" \
            -H "X-Session-ID: ${SESSION_ID}" \
            -H "X-Hook-Token: ${HOOK_TOKEN}" \
            -H "X-Backend: copilot" \
            -d "$INPUT" 2>/dev/null)
        if [ $? -eq 0 ] && [ -n "$RESPONSE" ]; then
            translate_response "$RESPONSE"
        fi
        ;;
    postToolUse|userPromptSubmitted|sessionStart|sessionEnd)
        curl -s -X POST "${HOOK_URL}/api/hooks/event" \
            -H "Content-Type: application/json" \
            -H "X-Session-ID: ${SESSION_ID}" \
            -H "X-Hook-Token: ${HOOK_TOKEN}" \
            -H "X-Backend: copilot" \
            -d "$INPUT" > /dev/null 2>&1 &
        ;;
esac

exit 0
`
	bridgePath := filepath.Join(hooksDir, "openpoet-bridge.sh")
	if err := os.WriteFile(bridgePath, []byte(bridgeScript), 0755); err != nil {
		return err
	}
	return nil
}

// syncSkillsToCopilotInstructions concatenates all enabled skills into .github/copilot-instructions.md
func (cs *ConfigSyncer) syncSkillsToCopilotInstructions(ctx context.Context, githubDir string, project *database.Project) error {
	skills, err := cs.getSkillsForProject(ctx, project)
	if err != nil {
		return err
	}

	var sb strings.Builder
	sb.WriteString("# OpenPoet Custom Instructions\n\n")
	for _, skill := range skills {
		sb.WriteString("## " + skill.Name + "\n\n")
		sb.WriteString(skill.Content + "\n\n")
	}

	// When MCP is not enabled, inject CLI tool instructions so the AI can
	// interact with OpenPoet via bash commands instead.
	if !cs.isCopilotMCPEnabled(project) {
		sb.WriteString("## OpenPoet CLI Tools\n\n")
		sb.WriteString("You have access to OpenPoet project management tools via the CLI binary at `$OPENPOET_BIN`.\n\n")
		sb.WriteString("### Discover available tools\n\n")
		sb.WriteString("```bash\n$OPENPOET_BIN cli tools\n```\n\n")
		sb.WriteString("### Call a tool\n\n")
		sb.WriteString("```bash\n$OPENPOET_BIN cli call <tool_name> '<json_args>'\n```\n\n")
		sb.WriteString("### Examples\n\n")
		sb.WriteString("```bash\n")
		sb.WriteString("$OPENPOET_BIN cli call openpoet_list_tasks '{\"project_id\":\"1\"}'\n")
		sb.WriteString("$OPENPOET_BIN cli call openpoet_create_task '{\"project_id\":\"1\",\"title\":\"Fix bug\"}'\n")
		sb.WriteString("$OPENPOET_BIN cli call openpoet_update_task '{\"project_id\":\"1\",\"task_id\":\"5\",\"status\":\"done\"}'\n")
		sb.WriteString("$OPENPOET_BIN cli call openpoet_get_session_info '{}'\n")
		sb.WriteString("```\n\n")
		sb.WriteString("Always run `$OPENPOET_BIN cli tools` first to discover the exact tools available in the current session.\n\n")
	}

	sb.WriteString(OpenPoetDocsInstructionBlock())

	instructionsPath := filepath.Join(githubDir, "copilot-instructions.md")
	return os.WriteFile(instructionsPath, []byte(sb.String()), 0644)
}

// isCopilotMCPEnabled checks if MCP is enabled in the project's Copilot backend config.
func (cs *ConfigSyncer) isCopilotMCPEnabled(project *database.Project) bool {
	if project.BackendConfig == "" {
		return false
	}
	var cfg struct {
		EnableMCP bool `json:"enable_mcp"`
	}
	if err := json.Unmarshal([]byte(project.BackendConfig), &cfg); err != nil {
		return false
	}
	return cfg.EnableMCP
}

// syncToLocalACP syncs configuration for ACP agent projects.
// Uses .acp/ directory for instructions. The acp-agent wrapper calls hooks directly.
func (cs *ConfigSyncer) syncToLocalACP(ctx context.Context, project *database.Project) error {
	projectPath := project.Path
	acpDir := filepath.Join(projectPath, ".acp")

	if err := os.MkdirAll(acpDir, 0755); err != nil {
		return fmt.Errorf("failed to create .acp directory: %w", err)
	}

	// Sync skills → .acp/instructions.md
	cs.reportProgress(project.ID, "skills", "running", "Syncing skills to ACP instructions...")
	if err := cs.syncSkillsToACPInstructions(ctx, acpDir, project); err != nil {
		cs.reportProgress(project.ID, "skills", "error", err.Error())
		return fmt.Errorf("failed to sync ACP instructions: %w", err)
	}
	cs.reportProgress(project.ID, "skills", "done", "Skills synced to instructions.md")

	// Auto-detect MCP servers from .mcp.json
	if err := cs.importMCPsFromDisk(ctx, projectPath, project); err != nil {
		return err
	}
	cs.reportProgress(project.ID, "mcps", "done", "MCP servers configured at session start")

	// Sync AGENTS.md / CLAUDE.md ↔ memory doc (keep newest)
	cs.reportProgress(project.ID, "memory_doc", "running", "Syncing memory doc...")
	claudeMDPath := filepath.Join(projectPath, "CLAUDE.md")
	agentsMDPath := filepath.Join(projectPath, "AGENTS.md")
	mdPath := agentsMDPath
	if _, err := os.Stat(agentsMDPath); os.IsNotExist(err) {
		mdPath = claudeMDPath
	}
	cs.syncMemoryDocLocal(ctx, project, mdPath, false)

	return nil
}

// syncToLocalCodex syncs configuration for OpenAI Codex projects.
// Codex uses AGENTS.md for durable repo instructions, .agents/skills for
// repo-scoped skills, and .codex/config.toml for project-scoped settings.
func (cs *ConfigSyncer) syncToLocalCodex(ctx context.Context, project *database.Project) error {
	return cs.syncToLocalCodexMode(ctx, project, false)
}

func (cs *ConfigSyncer) syncToLocalCodexMode(ctx context.Context, project *database.Project, materializeOnly bool) error {
	projectPath := project.Path
	agentsSkillsDir := filepath.Join(projectPath, ".agents", "skills")
	codexDir := filepath.Join(projectPath, ".codex")

	if err := os.MkdirAll(agentsSkillsDir, 0755); err != nil {
		return fmt.Errorf("failed to create .agents/skills directory: %w", err)
	}
	if err := os.MkdirAll(codexDir, 0755); err != nil {
		return fmt.Errorf("failed to create .codex directory: %w", err)
	}

	cs.reportProgress(project.ID, "skills", "running", "Syncing skills to .agents/skills...")
	if !materializeOnly {
		cs.importSkillsFromDisk(ctx, agentsSkillsDir, project)
	}
	if err := cs.syncSkillsToLocal(ctx, agentsSkillsDir, project, materializeOnly); err != nil {
		cs.reportProgress(project.ID, "skills", "error", err.Error())
		return fmt.Errorf("failed to sync Codex skills: %w", err)
	}
	cs.reportProgress(project.ID, "skills", "done", "Skills synced to .agents/skills")

	if !materializeOnly {
		if err := cs.importMCPsFromDisk(ctx, projectPath, project); err != nil {
			return err
		}
	}
	cs.reportProgress(project.ID, "mcps", "running", "Writing .codex/config.toml...")
	if err := cs.writeCodexConfigLocal(ctx, filepath.Join(codexDir, "config.toml"), project); err != nil {
		cs.reportProgress(project.ID, "mcps", "error", err.Error())
		return err
	}
	cs.reportProgress(project.ID, "mcps", "done", "Codex MCP config written")

	if materializeOnly {
		// DB -> disk only so workspace lanes never ping-pong memory docs into DB.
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

	// NOTE(docs steering): codex/opencode read the root AGENTS.md, which is
	// synced bidirectionally with the memory doc — upserting the steering block
	// there would leak it into the user's memory doc and root CLAUDE.md. These
	// harnesses get the steering via the per-session system-prompt channel
	// (OPENPOET_APPEND_SYSTEM_PROMPT).

	return nil
}

// syncToLocalOpenCode syncs configuration for OpenCode projects.
// OpenCode uses AGENTS.md for repo instructions, .opencode/skills for
// repo-scoped skills, and opencode.json for project-scoped settings.
func (cs *ConfigSyncer) syncToLocalOpenCode(ctx context.Context, project *database.Project) error {
	projectPath := project.Path
	openCodeSkillsDir := filepath.Join(projectPath, ".opencode", "skills")
	openCodePluginsDir := filepath.Join(projectPath, ".opencode", "plugins")

	if err := os.MkdirAll(openCodeSkillsDir, 0755); err != nil {
		return fmt.Errorf("failed to create .opencode/skills directory: %w", err)
	}
	if err := os.MkdirAll(openCodePluginsDir, 0755); err != nil {
		return fmt.Errorf("failed to create .opencode/plugins directory: %w", err)
	}

	cs.reportProgress(project.ID, "hooks", "running", "Syncing OpenCode plugin...")
	if err := cs.syncOpenCodePluginLocal(openCodePluginsDir); err != nil {
		cs.reportProgress(project.ID, "hooks", "error", err.Error())
		return fmt.Errorf("failed to sync OpenCode plugin: %w", err)
	}
	cs.reportProgress(project.ID, "hooks", "done", "OpenCode plugin synced")

	cs.reportProgress(project.ID, "skills", "running", "Syncing skills to .opencode/skills...")
	cs.importSkillsFromDisk(ctx, openCodeSkillsDir, project)
	if err := cs.syncSkillsToLocal(ctx, openCodeSkillsDir, project, false); err != nil {
		cs.reportProgress(project.ID, "skills", "error", err.Error())
		return fmt.Errorf("failed to sync OpenCode skills: %w", err)
	}
	cs.reportProgress(project.ID, "skills", "done", "Skills synced to .opencode/skills")

	if err := cs.importMCPsFromDisk(ctx, projectPath, project); err != nil {
		return err
	}
	cs.reportProgress(project.ID, "mcps", "running", "Writing opencode.json...")
	if err := cs.writeOpenCodeConfigLocal(ctx, filepath.Join(projectPath, "opencode.json"), project); err != nil {
		cs.reportProgress(project.ID, "mcps", "error", err.Error())
		return err
	}
	cs.reportProgress(project.ID, "mcps", "done", "OpenCode config written")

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

	// NOTE(docs steering): codex/opencode read the root AGENTS.md, which is
	// synced bidirectionally with the memory doc — upserting the steering block
	// there would leak it into the user's memory doc and root CLAUDE.md. These
	// harnesses get the steering via the per-session system-prompt channel
	// (OPENPOET_APPEND_SYSTEM_PROMPT).

	return nil
}

type codexMemorySource struct {
	Name      string
	Path      string
	Content   string
	UpdatedAt time.Time
	IsDB      bool
}

func (cs *ConfigSyncer) syncCodexMemoryDocLocal(ctx context.Context, project *database.Project) (string, error) {
	agentsPath := filepath.Join(project.Path, "AGENTS.md")
	claudePath := filepath.Join(project.Path, "CLAUDE.md")

	sources := make([]codexMemorySource, 0, 3)
	if source, err := readCodexMemoryFile("AGENTS.md", agentsPath); err == nil {
		sources = append(sources, source)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if source, err := readCodexMemoryFile("CLAUDE.md", claudePath); err == nil {
		sources = append(sources, source)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	dbDoc, dbErr := cs.db.GetMemoryDoc(ctx, project.ID)
	if dbErr == nil {
		sources = append(sources, codexMemorySource{
			Name:      "memory doc",
			Content:   dbDoc.Content,
			UpdatedAt: dbDoc.UpdatedAt,
			IsDB:      true,
		})
	} else if !errors.Is(dbErr, sql.ErrNoRows) {
		return "", fmt.Errorf("failed to load memory doc: %w", dbErr)
	}

	winner, ok := newestCodexMemorySource(sources)
	if !ok {
		return "", nil
	}

	for _, path := range []string{agentsPath, claudePath} {
		if err := writeCodexMemoryFileIfChanged(path, winner.Content); err != nil {
			return "", err
		}
	}

	if dbErr != nil || dbDoc.Content != winner.Content {
		if _, err := cs.db.UpsertMemoryDoc(ctx, project.ID, winner.Content, "sync", "Synced from "+winner.Name); err != nil {
			return "", err
		}
	}

	log.Printf("[configsync] project %d: synced Codex memory from %s", project.ID, winner.Name)
	return winner.Name, nil
}

func (cs *ConfigSyncer) syncCodexMemoryDocRemote(ctx context.Context, sftpClient *sftp.Client, project *database.Project) (string, error) {
	agentsPath := filepath.Join(project.Path, "AGENTS.md")
	claudePath := filepath.Join(project.Path, "CLAUDE.md")

	sources := make([]codexMemorySource, 0, 3)
	if source, err := readCodexMemoryFileRemote(sftpClient, "AGENTS.md", agentsPath); err == nil {
		sources = append(sources, source)
	} else if !isRemoteNotExist(err) {
		return "", err
	}
	if source, err := readCodexMemoryFileRemote(sftpClient, "CLAUDE.md", claudePath); err == nil {
		sources = append(sources, source)
	} else if !isRemoteNotExist(err) {
		return "", err
	}
	dbDoc, dbErr := cs.db.GetMemoryDoc(ctx, project.ID)
	if dbErr == nil {
		sources = append(sources, codexMemorySource{
			Name:      "memory doc",
			Content:   dbDoc.Content,
			UpdatedAt: dbDoc.UpdatedAt,
			IsDB:      true,
		})
	} else if !errors.Is(dbErr, sql.ErrNoRows) {
		return "", fmt.Errorf("failed to load memory doc: %w", dbErr)
	}

	winner, ok := newestCodexMemorySource(sources)
	if !ok {
		return "", nil
	}

	for _, path := range []string{agentsPath, claudePath} {
		if err := writeCodexMemoryFileRemoteIfChanged(sftpClient, path, winner.Content); err != nil {
			return "", err
		}
	}

	if dbErr != nil || dbDoc.Content != winner.Content {
		if _, err := cs.db.UpsertMemoryDoc(ctx, project.ID, winner.Content, "sync", "Synced from "+winner.Name); err != nil {
			return "", err
		}
	}

	log.Printf("[configsync] project %d: synced remote Codex memory from %s", project.ID, winner.Name)
	return winner.Name, nil
}

func readCodexMemoryFile(name, path string) (codexMemorySource, error) {
	info, err := os.Stat(path)
	if err != nil {
		return codexMemorySource{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return codexMemorySource{}, err
	}
	return codexMemorySource{
		Name:      name,
		Path:      path,
		Content:   string(data),
		UpdatedAt: info.ModTime(),
	}, nil
}

func newestCodexMemorySource(sources []codexMemorySource) (codexMemorySource, bool) {
	var winner codexMemorySource
	found := false
	for _, source := range sources {
		if !found || source.UpdatedAt.After(winner.UpdatedAt) ||
			(source.UpdatedAt.Equal(winner.UpdatedAt) && codexMemorySourcePriority(source) > codexMemorySourcePriority(winner)) {
			winner = source
			found = true
		}
	}
	return winner, found
}

func codexMemorySourcePriority(source codexMemorySource) int {
	switch source.Name {
	case "AGENTS.md":
		return 3
	case "CLAUDE.md":
		return 2
	default:
		return 1
	}
}

func writeCodexMemoryFileIfChanged(path, content string) error {
	if data, err := os.ReadFile(path); err == nil && string(data) == content {
		return nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.WriteFile(path, []byte(content), 0644)
}

func readCodexMemoryFileRemote(sftpClient *sftp.Client, name, path string) (codexMemorySource, error) {
	info, err := sftpClient.Stat(path)
	if err != nil {
		return codexMemorySource{}, err
	}
	f, err := sftpClient.Open(path)
	if err != nil {
		return codexMemorySource{}, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return codexMemorySource{}, err
	}
	return codexMemorySource{
		Name:      name,
		Path:      path,
		Content:   string(data),
		UpdatedAt: info.ModTime(),
	}, nil
}

func writeCodexMemoryFileRemoteIfChanged(sftpClient *sftp.Client, path, content string) error {
	if f, err := sftpClient.Open(path); err == nil {
		data, readErr := io.ReadAll(f)
		closeErr := f.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if string(data) == content {
			return nil
		}
	} else if !isRemoteNotExist(err) {
		return err
	}

	f, err := sftpClient.Create(path)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte(content)); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func isRemoteNotExist(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no such file") || strings.Contains(msg, "file does not exist") || strings.Contains(msg, "not found")
}

type codexMCPConfigEntry struct {
	Name    string
	Command string
	Args    []string
	Env     map[string]string
}

func (cs *ConfigSyncer) writeCodexConfigLocal(ctx context.Context, configPath string, project *database.Project) error {
	content, err := cs.buildCodexConfigTOML(ctx, project)
	if err != nil {
		return err
	}
	// The file can hold MCP server tokens (env values): owner-only, also when
	// it already existed with a wider mode.
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Chmod(configPath, 0o600)
}

func (cs *ConfigSyncer) writeCodexConfigRemote(ctx context.Context, sftpClient *sftp.Client, configPath string, project *database.Project) error {
	content, err := cs.buildCodexConfigTOML(ctx, project)
	if err != nil {
		return err
	}
	f, err := sftpClient.Create(configPath)
	if err != nil {
		return fmt.Errorf("failed to create remote config.toml: %w", err)
	}
	// Owner-only before any byte lands: the file can hold MCP server tokens.
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("failed to protect remote config.toml: %w", err)
	}
	if _, err := f.Write([]byte(content)); err != nil {
		f.Close()
		return fmt.Errorf("failed to write remote config.toml: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close remote config.toml: %w", err)
	}
	return nil
}

type openCodeSyncConfig struct {
	Model          string `json:"model"`
	Agent          string `json:"agent"`
	EnableMCP      bool   `json:"enable_mcp"`
	PermissionMode string `json:"permission_mode"`
}

func parseOpenCodeSyncConfig(raw string) openCodeSyncConfig {
	cfg := openCodeSyncConfig{EnableMCP: true}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &cfg)
	}
	switch strings.TrimSpace(strings.ToLower(cfg.PermissionMode)) {
	case "allow", "ask", "deny":
		cfg.PermissionMode = strings.TrimSpace(strings.ToLower(cfg.PermissionMode))
	default:
		cfg.PermissionMode = ""
	}
	cfg.Model = strings.TrimSpace(cfg.Model)
	cfg.Agent = strings.TrimSpace(cfg.Agent)
	return cfg
}

func (cs *ConfigSyncer) writeOpenCodeConfigLocal(ctx context.Context, configPath string, project *database.Project) error {
	existing := make(map[string]interface{})
	if data, err := os.ReadFile(configPath); err == nil && len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &existing); err != nil {
			return fmt.Errorf("failed to parse existing opencode.json: %w", err)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := cs.mergeOpenCodeConfig(ctx, existing, project); err != nil {
		return err
	}
	data, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(configPath, data, 0644)
}

func (cs *ConfigSyncer) writeOpenCodeConfigRemote(ctx context.Context, sftpClient *sftp.Client, configPath string, project *database.Project) error {
	existing := make(map[string]interface{})
	if f, err := sftpClient.Open(configPath); err == nil {
		data, readErr := io.ReadAll(f)
		closeErr := f.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if len(strings.TrimSpace(string(data))) > 0 {
			if err := json.Unmarshal(data, &existing); err != nil {
				return fmt.Errorf("failed to parse existing remote opencode.json: %w", err)
			}
		}
	} else if !isRemoteNotExist(err) {
		return err
	}

	if err := cs.mergeOpenCodeConfig(ctx, existing, project); err != nil {
		return err
	}
	data, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	f, err := sftpClient.Create(configPath)
	if err != nil {
		return fmt.Errorf("failed to create remote opencode.json: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return fmt.Errorf("failed to write remote opencode.json: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("failed to close remote opencode.json: %w", err)
	}
	return nil
}

func (cs *ConfigSyncer) mergeOpenCodeConfig(ctx context.Context, config map[string]interface{}, project *database.Project) error {
	if entries, ok := config["mcp"].(map[string]interface{}); ok {
		managed, err := cs.db.ManagedSources(ctx, project.ID)
		if err != nil {
			return err
		}
		for name := range entries {
			if managed.Contains(name) {
				delete(entries, name)
			}
		}
	}

	oc := parseOpenCodeSyncConfig(project.BackendConfig)
	if _, ok := config["$schema"]; !ok {
		config["$schema"] = "https://opencode.ai/config.json"
	}
	if oc.Model != "" {
		config["model"] = oc.Model
	}
	if oc.Agent != "" {
		config["default_agent"] = oc.Agent
	}
	if oc.PermissionMode != "" {
		config["permission"] = oc.PermissionMode
	}
	if oc.EnableMCP {
		mcpConfig, err := cs.buildOpenCodeMCPConfig(ctx, project)
		if err != nil {
			return err
		}
		if len(mcpConfig) > 0 {
			config["mcp"] = mcpConfig
		}
	}
	return nil
}

func (cs *ConfigSyncer) buildOpenCodeMCPConfig(ctx context.Context, project *database.Project) (map[string]interface{}, error) {
	managed, err := cs.db.ManagedSources(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	entries := make(map[string]codexMCPConfigEntry)

	servers, err := cs.db.ListEnabledMCPServers(ctx)
	if err != nil {
		log.Printf("Warning: failed to list global MCP servers for OpenCode config: %v", err)
	} else {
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
			entries[server.Name] = entry
		}
	}

	projectServers, err := cs.db.ListEnabledProjectMCPServers(ctx, project.ID)
	if err != nil {
		log.Printf("Warning: failed to list project MCP servers for OpenCode config: %v", err)
	} else {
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
			entries[server.Name] = entry
		}
	}
	if err := cs.applyBrowserProfiles(ctx, project, entries); err != nil {
		return nil, err
	}
	if managed.Template("playwright") {
		delete(entries, "playwright")
	}

	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)

	config := make(map[string]interface{}, len(names))
	for _, name := range names {
		entry := entries[name]
		command := append([]string{entry.Command}, entry.Args...)
		server := map[string]interface{}{
			"type":    "local",
			"command": command,
			"enabled": true,
		}
		if len(entry.Env) > 0 {
			server["environment"] = entry.Env
		}
		config[entry.Name] = server
	}
	return config, nil
}

func (cs *ConfigSyncer) syncOpenCodePluginLocal(pluginsDir string) error {
	return os.WriteFile(filepath.Join(pluginsDir, "openpoet.js"), []byte(openCodePluginJS), 0644)
}

func (cs *ConfigSyncer) syncOpenCodePluginRemote(sftpClient *sftp.Client, pluginsDir string) error {
	path := filepath.Join(pluginsDir, "openpoet.js")
	if f, err := sftpClient.Open(path); err == nil {
		data, readErr := io.ReadAll(f)
		closeErr := f.Close()
		if readErr != nil {
			return readErr
		}
		if closeErr != nil {
			return closeErr
		}
		if string(data) == openCodePluginJS {
			return nil
		}
	} else if !isRemoteNotExist(err) {
		return err
	}

	f, err := sftpClient.Create(path)
	if err != nil {
		return err
	}
	if _, err := f.Write([]byte(openCodePluginJS)); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

const openCodePluginJS = `import { tool } from "@opencode-ai/plugin"

function apiBase() {
  return process.env.OPENPOET_HOOK_URL || process.env.OPENPOET_API_URL || ""
}

function openpoetSessionID() {
  return process.env.OPENPOET_SESSION_ID || ""
}

function post(path, body) {
  const base = apiBase()
  const sessionID = openpoetSessionID()
  if (!base || !sessionID) return Promise.resolve(null)
  return fetch(base.replace(/\/$/, "") + path, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "X-Session-ID": sessionID,
      "X-Hook-Token": process.env.OPENPOET_HOOK_TOKEN || "",
      "X-Backend": "opencode",
    },
    body: JSON.stringify(body || {}),
  })
}

function findSessionID(value, depth = 0) {
  if (!value || depth > 5) return ""
  if (typeof value !== "object") return ""
  for (const key of ["id", "sessionID", "sessionId", "session_id"]) {
    if (typeof value[key] === "string" && value[key]) return value[key]
  }
  for (const key of ["session", "properties", "payload", "data"]) {
    const nested = findSessionID(value[key], depth + 1)
    if (nested) return nested
  }
  return ""
}

function normalizeQuestions(args) {
  if (Array.isArray(args.questions)) return args.questions
  if (typeof args.questions === "string") {
    try {
      const parsed = JSON.parse(args.questions)
      if (Array.isArray(parsed)) return parsed
    } catch (_) {}
    return [{ question: args.questions }]
  }
  if (typeof args.question === "string") return [{ question: args.question }]
  return [{ question: "Please provide the requested input." }]
}

function planFromTodos(todos) {
  if (!Array.isArray(todos) || todos.length === 0) return ""
  const lines = ["## OpenCode Todo Plan", ""]
  for (const todo of todos) {
    if (!todo || typeof todo !== "object") continue
    const content = todo.content || todo.text || todo.title || todo.name
    if (!content) continue
    const status = todo.status ? " [" + todo.status + "]" : ""
    lines.push("-" + status + " " + content)
  }
  return lines.length > 2 ? lines.join("\n") : ""
}

function findTodos(value, depth = 0) {
  if (!value || depth > 5) return null
  if (Array.isArray(value)) {
    if (value.some((item) => item && typeof item === "object" && (item.content || item.text || item.title))) return value
    for (const item of value) {
      const nested = findTodos(item, depth + 1)
      if (nested) return nested
    }
    return null
  }
  if (typeof value === "object") {
    for (const key of ["todos", "todo", "items", "data", "payload"]) {
      const nested = findTodos(value[key], depth + 1)
      if (nested) return nested
    }
  }
  return null
}

function findPlanText(value, depth = 0) {
  if (!value || depth > 5) return ""
  if (typeof value === "string") {
    const lower = value.toLowerCase()
    if (lower.includes("## plan") || lower.includes("implementation plan") || lower.includes("opencode todo plan")) return value
    return ""
  }
  if (Array.isArray(value)) {
    for (const item of value) {
      const nested = findPlanText(item, depth + 1)
      if (nested) return nested
    }
    return ""
  }
  if (typeof value === "object") {
    for (const key of ["plan", "markdown", "text", "content", "message", "parts", "data", "payload"]) {
      const nested = findPlanText(value[key], depth + 1)
      if (nested) return nested
    }
  }
  return ""
}

async function sendPlan(plan) {
  if (!plan || !plan.trim()) return
  await post("/api/hooks/event", {
    hook_event_name: "opencode_plan_updated",
    plan,
  })
}

export const OpenPoetPlugin = async () => {
  return {
    event: async ({ event }) => {
      try {
        if (!event || !event.type) return
        if (event.type === "session.created") {
          const providerSessionID = findSessionID(event)
          if (providerSessionID) {
            await post("/api/hooks/event", {
              hook_event_name: "opencode_session_info",
              provider_session_id: providerSessionID,
            })
          }
          return
        }
        if (event.type === "todo.updated") {
          await sendPlan(planFromTodos(findTodos(event)))
          return
        }
        if (event.type === "message.updated" || event.type === "message.part.updated") {
          await sendPlan(findPlanText(event))
        }
      } catch (err) {
        console.error("[openpoet] plugin event error", err)
      }
    },
    tool: {
      AskUserQuestion: tool({
        description: "Ask the OpenPoet user one or more questions and wait for their answers.",
        args: {
          questions: tool.schema.any(),
          question: tool.schema.string().optional(),
        },
        async execute(args) {
          const questions = normalizeQuestions(args || {})
          const response = await post("/api/hooks/permission", {
            hook_event_name: "PermissionRequest",
            tool_name: "AskUserQuestion",
            tool_input: { questions },
          })
          if (!response) return "OpenPoet is not connected; ask the user in the terminal."
          if (response.status === 204) return "The user dismissed the question."
          const data = await response.json()
          const decision = data && data.hookSpecificOutput && data.hookSpecificOutput.decision
          if (!decision || decision.behavior === "deny") {
            throw new Error((decision && decision.message) || "The user denied the question.")
          }
          const answers = (decision.updatedInput && decision.updatedInput.answers) || {}
          return JSON.stringify(answers)
        },
      }),
    },
  }
}
`

func (cs *ConfigSyncer) buildCodexConfigTOML(ctx context.Context, project *database.Project) (string, error) {
	managed, err := cs.db.ManagedSources(ctx, project.ID)
	if err != nil {
		return "", err
	}
	entries := make(map[string]codexMCPConfigEntry)

	servers, err := cs.db.ListEnabledMCPServers(ctx)
	if err != nil {
		log.Printf("Warning: failed to list global MCP servers for Codex config: %v", err)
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
			return "", decodeErr
		}
		if !database.GlobalCommandRunsOn(project, entry.Command) {
			continue
		}
		entries[server.Name] = entry
	}

	projectServers, err := cs.db.ListEnabledProjectMCPServers(ctx, project.ID)
	if err != nil {
		log.Printf("Warning: failed to list project MCP servers for Codex config: %v", err)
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
			return "", decodeErr
		}
		entries[server.Name] = entry
	}
	if err := cs.applyBrowserProfiles(ctx, project, entries); err != nil {
		return "", err
	}
	if managed.Template("playwright") {
		delete(entries, "playwright")
	}

	var sb strings.Builder
	sb.WriteString("# OpenPoet-managed Codex project configuration.\n")
	sb.WriteString("# The OpenPoet MCP server is injected at session start because it needs\n")
	sb.WriteString("# the current OpenPoet session id.\n\n")

	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entry := entries[name]
		sb.WriteString("[mcp_servers." + codexTomlKey(entry.Name) + "]\n")
		sb.WriteString("command = " + codexTomlString(entry.Command) + "\n")
		if len(entry.Args) > 0 {
			sb.WriteString("args = " + codexTomlStringArray(entry.Args) + "\n")
		}
		if len(entry.Env) > 0 {
			sb.WriteString("\n[mcp_servers." + codexTomlKey(entry.Name) + ".env]\n")
			envNames := make([]string, 0, len(entry.Env))
			for k := range entry.Env {
				envNames = append(envNames, k)
			}
			sort.Strings(envNames)
			for _, k := range envNames {
				sb.WriteString(codexTomlKey(k) + " = " + codexTomlString(entry.Env[k]) + "\n")
			}
		}
		sb.WriteString("\n")
	}

	return sb.String(), nil
}

func (cs *ConfigSyncer) mcpConfigFromParts(name, command, argsJSON, envJSON string) (codexMCPConfigEntry, error) {
	command, err := secretvalue.Resolve(command, cs.decryptFunc)
	if err != nil {
		return codexMCPConfigEntry{}, fmt.Errorf("resolve MCP server %q command: %w", name, err)
	}
	argsJSON, err = secretvalue.Resolve(argsJSON, cs.decryptFunc)
	if err != nil {
		return codexMCPConfigEntry{}, fmt.Errorf("resolve MCP server %q args: %w", name, err)
	}
	envJSON, err = secretvalue.Resolve(envJSON, cs.decryptFunc)
	if err != nil {
		return codexMCPConfigEntry{}, fmt.Errorf("resolve MCP server %q environment: %w", name, err)
	}
	var args []string
	var env map[string]string
	if strings.TrimSpace(argsJSON) != "" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return codexMCPConfigEntry{}, fmt.Errorf("MCP server %q args are invalid", name)
		}
	}
	if strings.TrimSpace(envJSON) != "" {
		if err := json.Unmarshal([]byte(envJSON), &env); err != nil {
			return codexMCPConfigEntry{}, fmt.Errorf("MCP server %q environment is invalid", name)
		}
	}
	if env == nil {
		env = make(map[string]string)
	}
	return codexMCPConfigEntry{
		Name:    name,
		Command: command,
		Args:    args,
		Env:     env,
	}, nil
}

func (cs *ConfigSyncer) encryptMCPStorage(command, argsJSON, envJSON string) (string, string, string, error) {
	if cs.secretEncryptor == nil {
		// Backward compatibility for isolated tests and pre-composition callers.
		// Production composition always injects the process encryptor.
		return command, argsJSON, envJSON, nil
	}
	commandEnvelope, err := secretvalue.Encrypt(cs.secretEncryptor, command)
	if err != nil {
		return "", "", "", err
	}
	argsEnvelope, err := secretvalue.Encrypt(cs.secretEncryptor, argsJSON)
	if err != nil {
		return "", "", "", err
	}
	envEnvelope, err := secretvalue.Encrypt(cs.secretEncryptor, envJSON)
	if err != nil {
		return "", "", "", err
	}
	return commandEnvelope, argsEnvelope, envEnvelope, nil
}

func codexTomlString(v string) string {
	return strconv.Quote(v)
}

func codexTomlStringArray(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, v := range values {
		quoted = append(quoted, codexTomlString(v))
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

func codexTomlKey(v string) string {
	if v == "" {
		return `""`
	}
	for _, r := range v {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return strconv.Quote(v)
	}
	return v
}

// syncSkillsToACPInstructions concatenates all enabled skills into .acp/instructions.md
func (cs *ConfigSyncer) syncSkillsToACPInstructions(ctx context.Context, acpDir string, project *database.Project) error {
	skills, err := cs.getSkillsForProject(ctx, project)
	if err != nil {
		return err
	}

	var sb strings.Builder
	sb.WriteString("# OpenPoet Custom Instructions\n\n")
	for _, skill := range skills {
		sb.WriteString("## " + skill.Name + "\n\n")
		sb.WriteString(skill.Content + "\n\n")
	}

	sb.WriteString(OpenPoetDocsInstructionBlock())

	instructionsPath := filepath.Join(acpDir, "instructions.md")
	return os.WriteFile(instructionsPath, []byte(sb.String()), 0644)
}

// bridgeEventDeliveryFunctions and bridgeEventDeliveryCases deliver the
// non-blocking hook events. Each event gets an id and its emission time
// (nanoseconds; microsecond or second precision where the shell offers no
// better) so the server drops a retried copy and ignores a delivery older
// than the event that set the session's turn. curl retries a refused
// connection, a timeout and a 5xx. Stop and Notification are the only events
// that close a turn, so they are delivered before the hook returns; the
// others stay in the background so a prompt or a tool never waits on them.
const bridgeEventDeliveryFunctions = `
bridge_now_ns() {
    if [ -n "${EPOCHREALTIME:-}" ]; then
        local t="${EPOCHREALTIME/[.,]/}"
        case "$t" in *[!0-9]*|"") ;; *) echo "${t}000"; return ;; esac
    fi
    local t
    t=$(date +%s%N 2>/dev/null)
    case "$t" in *[!0-9]*|"") t="$(date +%s)000000000" ;; esac
    echo "$t"
}

EVENT_AT=$(bridge_now_ns)
EVENT_ID="${EVENT_AT}-$$-${RANDOM}${RANDOM}"

bridge_post_event() {
    curl -s -o /dev/null --connect-timeout 2 --max-time 5 \
        --retry 5 --retry-delay 2 --retry-max-time 30 --retry-connrefused \
        -X POST "${HOOK_URL}/api/hooks/event" \
        -H "Content-Type: application/json" \
        -H "X-Session-ID: ${SESSION_ID}" \
        -H "X-Hook-Token: ${HOOK_TOKEN}" \
        -H "X-Hook-Event-ID: ${EVENT_ID}" \
        -H "X-Hook-Event-At: ${EVENT_AT}" \
        -d "$INPUT" > /dev/null 2>&1
}
`

const bridgeEventDeliveryCases = `    Stop|Notification)
        bridge_post_event
        ;;
    SessionStart|PostToolUse|PostToolUseFailure|UserPromptSubmit)
        bridge_post_event &
        ;;
`

// localBridgeScript is the Claude Code hook bridge written into local projects.
var localBridgeScript = `#!/bin/bash
# OpenPoet Hook Bridge Script
# Receives hook event JSON on stdin, POSTs to OpenPoet API, returns response on stdout.

HOOK_URL="${OPENPOET_HOOK_URL:-http://localhost:8080}"
SESSION_ID="${OPENPOET_SESSION_ID}"
HOOK_TOKEN="${OPENPOET_HOOK_TOKEN}"
INPUT=$(cat)

EVENT=""
if command -v jq &>/dev/null; then
    EVENT=$(echo "$INPUT" | jq -r '.hook_event_name // empty' 2>/dev/null)
fi
if [ -z "$EVENT" ]; then
    EVENT=$(echo "$INPUT" | sed -n 's/.*"hook_event_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
fi

if [ -z "$EVENT" ] || [ -z "$SESSION_ID" ]; then
    exit 0
fi
` + bridgeEventDeliveryFunctions + `
case "$EVENT" in
    PermissionRequest)
        RESPONSE=$(curl -s --max-time 590 -X POST \
            "${HOOK_URL}/api/hooks/permission" \
            -H "Content-Type: application/json" \
            -H "X-Session-ID: ${SESSION_ID}" \
            -H "X-Hook-Token: ${HOOK_TOKEN}" \
            -d "$INPUT" 2>/dev/null)
        if [ $? -eq 0 ] && [ -n "$RESPONSE" ]; then
            echo "$RESPONSE"
        fi
        ;;
    PreToolUse)
        # SYNCHRONOUS conflict gate (Phase 5): the verdict must reach Claude Code
        # BEFORE the tool runs, and it must work even under skip-permissions
        # (PreToolUse fires in every mode). The server also feeds the async index
        # from this same call, so there is no separate background POST here.
        RESPONSE=$(curl -s --max-time 5 -X POST \
            "${HOOK_URL}/api/hooks/pretooluse" \
            -H "Content-Type: application/json" \
            -H "X-Session-ID: ${SESSION_ID}" \
            -H "X-Hook-Token: ${HOOK_TOKEN}" \
            -d "$INPUT" 2>/dev/null)
        if [ $? -eq 0 ] && [ -n "$RESPONSE" ]; then
            echo "$RESPONSE"
        fi
        ;;
` + bridgeEventDeliveryCases + `esac

exit 0
`

// syncBridgeScriptLocal copies bridge.sh to the project's .claude/hooks/ directory
func (cs *ConfigSyncer) syncBridgeScriptLocal(hooksDir string) error {
	bridgeScript := localBridgeScript
	bridgePath := filepath.Join(hooksDir, "bridge.sh")
	if err := os.WriteFile(bridgePath, []byte(bridgeScript), 0755); err != nil {
		return err
	}
	return nil
}

// remoteBridgeScript is the Claude Code hook bridge written into remote projects.
var remoteBridgeScript = `#!/bin/bash
HOOK_URL="${OPENPOET_HOOK_URL:-http://localhost:8080}"
SESSION_ID="${OPENPOET_SESSION_ID}"
HOOK_TOKEN="${OPENPOET_HOOK_TOKEN}"
INPUT=$(cat)

EVENT=""
if command -v jq &>/dev/null; then
    EVENT=$(echo "$INPUT" | jq -r '.hook_event_name // empty' 2>/dev/null)
fi
if [ -z "$EVENT" ]; then
    EVENT=$(echo "$INPUT" | sed -n 's/.*"hook_event_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -1)
fi

if [ -z "$EVENT" ] || [ -z "$SESSION_ID" ]; then
    exit 0
fi
` + bridgeEventDeliveryFunctions + `
case "$EVENT" in
    PermissionRequest)
        RESPONSE=$(curl -s --max-time 590 -X POST \
            "${HOOK_URL}/api/hooks/permission" \
            -H "Content-Type: application/json" \
            -H "X-Session-ID: ${SESSION_ID}" \
            -H "X-Hook-Token: ${HOOK_TOKEN}" \
            -d "$INPUT" 2>/dev/null)
        if [ $? -eq 0 ] && [ -n "$RESPONSE" ]; then
            echo "$RESPONSE"
        fi
        ;;
    PreToolUse)
        # SYNCHRONOUS conflict gate (Phase 5): the verdict must reach Claude Code
        # BEFORE the tool runs, and it must work even under skip-permissions
        # (PreToolUse fires in every mode). The server also feeds the async index
        # from this same call, so there is no separate background POST here.
        RESPONSE=$(curl -s --max-time 5 -X POST \
            "${HOOK_URL}/api/hooks/pretooluse" \
            -H "Content-Type: application/json" \
            -H "X-Session-ID: ${SESSION_ID}" \
            -H "X-Hook-Token: ${HOOK_TOKEN}" \
            -d "$INPUT" 2>/dev/null)
        if [ $? -eq 0 ] && [ -n "$RESPONSE" ]; then
            echo "$RESPONSE"
        fi
        ;;
` + bridgeEventDeliveryCases + `esac

exit 0
`

// syncBridgeScriptRemote copies bridge.sh to the remote project's .claude/hooks/ directory
func (cs *ConfigSyncer) syncBridgeScriptRemote(sshClient *ssh.Client, sftpClient *sftp.Client, hooksDir string) error {
	bridgeScript := remoteBridgeScript
	bridgePath := filepath.Join(hooksDir, "bridge.sh")
	f, err := sftpClient.Create(bridgePath)
	if err != nil {
		return fmt.Errorf("failed to create bridge.sh on remote: %w", err)
	}
	f.Write([]byte(bridgeScript))
	f.Close()

	// Make executable
	session, err := sshClient.NewSession()
	if err != nil {
		return fmt.Errorf("failed to create SSH session for chmod: %w", err)
	}
	defer session.Close()
	session.Run("chmod +x " + bridgePath)

	return nil
}

func (cs *ConfigSyncer) buildSSHConfig(project *database.Project) (*ssh.ClientConfig, error) {
	authType := project.SSHAuthType.String
	user := project.SSHUser.String
	hasCredential := project.SSHCredentialEncrypted.Valid && project.SSHCredentialEncrypted.String != ""

	var authMethods []ssh.AuthMethod

	if authType == "password" && hasCredential {
		password, err := cs.decryptFunc(
			project.SSHCredentialEncrypted.String,
			project.SSHCredentialIV.String,
		)
		if err != nil {
			return nil, err
		}
		authMethods = append(authMethods, ssh.Password(password))
	} else if (authType == "key" || authType == "key_passphrase") && hasCredential {
		keyData, err := cs.decryptFunc(
			project.SSHCredentialEncrypted.String,
			project.SSHCredentialIV.String,
		)
		if err != nil {
			return nil, err
		}

		signer, err := ssh.ParsePrivateKey([]byte(keyData))
		if err != nil {
			return nil, err
		}
		authMethods = append(authMethods, ssh.PublicKeys(signer))
	}

	// No stored credential (or auth type without one): the user's own default
	// keys — the standard ssh behavior, matching internal/files/sftp.go.
	if len(authMethods) == 0 {
		authMethods = sshauth.DefaultKeyAuthMethods()
	}

	if len(authMethods) == 0 {
		return nil, fmt.Errorf("no authentication methods available")
	}

	return &ssh.ClientConfig{
		User:            user,
		Auth:            authMethods,
		HostKeyCallback: sshauth.HostKeyCallback(), // TOFU ledger (V72)
		Timeout:         30 * time.Second,          // unified with the other SSH surfaces
	}, nil
}

// SyncAllProjects syncs configuration to all projects
func (cs *ConfigSyncer) SyncAllProjects(ctx context.Context) error {
	projects, err := cs.db.ListProjects(ctx)
	if err != nil {
		return err
	}

	var lastErr error
	for _, project := range projects {
		if err := cs.SyncToProject(ctx, &project); err != nil {
			lastErr = err
			// Continue with other projects
		} else {
			cs.db.UpdateProjectConfigSyncedAt(ctx, project.ID)
		}
	}

	return lastErr
}
