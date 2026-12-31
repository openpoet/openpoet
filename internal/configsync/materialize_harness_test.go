package configsync

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"openpoet/internal/database"
)

func TestMaterializeToWorkspaceSupportsAntigravityAndCodexWithZeroDBWrites(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sync.db")
	db, err := database.New(dbPath)
	if err != nil {
		t.Fatalf("database.New: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	proj := &database.Project{
		Name:    "demo",
		Path:    t.TempDir(),
		Type:    "local",
		Backend: "claude_code",
	}
	if err := db.CreateProject(ctx, proj); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := db.CreateSkill(ctx, &database.Skill{
		Name:    "lint-check",
		Content: "Run linters cleanly.",
		Enabled: true,
	}); err != nil {
		t.Fatalf("CreateSkill: %v", err)
	}
	if _, err := db.UpsertMemoryDoc(ctx, proj.ID, "# Shared Repo Rules\nKeep tests fast.", "user", "init"); err != nil {
		t.Fatalf("UpsertMemoryDoc: %v", err)
	}

	cs := NewConfigSyncer(db, nil, "127.0.0.1:8080")

	// 1. Materialize Antigravity into a worktree lane.
	agyLane := *proj
	agyLane.Path = t.TempDir()
	agyLane.Backend = "antigravity"
	if err := cs.MaterializeToWorkspace(ctx, &agyLane); err != nil {
		t.Fatalf("MaterializeToWorkspace(antigravity): %v", err)
	}
	if _, err := os.Stat(filepath.Join(agyLane.Path, ".agents", "skills", "lint-check", "SKILL.md")); err != nil {
		t.Fatalf("expected .agents/skills/lint-check/SKILL.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(agyLane.Path, ".agents", "mcp_config.json")); err != nil {
		t.Fatalf("expected .agents/mcp_config.json: %v", err)
	}
	if _, err := os.Stat(filepath.Join(agyLane.Path, "AGENTS.md")); err != nil {
		t.Fatalf("expected AGENTS.md: %v", err)
	}

	// 2. Materialize Codex into a worktree lane.
	codexLane := *proj
	codexLane.Path = t.TempDir()
	codexLane.Backend = "codex"
	if err := cs.MaterializeToWorkspace(ctx, &codexLane); err != nil {
		t.Fatalf("MaterializeToWorkspace(codex): %v", err)
	}
	if _, err := os.Stat(filepath.Join(codexLane.Path, ".agents", "skills", "lint-check", "SKILL.md")); err != nil {
		t.Fatalf("expected codex .agents/skills/lint-check/SKILL.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(codexLane.Path, ".codex", "config.toml")); err != nil {
		t.Fatalf("expected .codex/config.toml: %v", err)
	}
	if _, err := os.Stat(filepath.Join(codexLane.Path, "AGENTS.md")); err != nil {
		t.Fatalf("expected codex AGENTS.md: %v", err)
	}

	// Zero synced_skill_files rows should have been written in materialize-only mode.
	synced, err := db.ListSyncedSkillFiles(ctx, proj.ID)
	if err != nil {
		t.Fatalf("ListSyncedSkillFiles: %v", err)
	}
	if len(synced) != 0 {
		t.Fatalf("materializeOnly must not write synced_skill_files, got %d rows", len(synced))
	}
}
