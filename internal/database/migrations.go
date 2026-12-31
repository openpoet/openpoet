package database

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"time"

	"github.com/jmoiron/sqlx"
)

// Migration represents a versioned database schema migration.
type Migration struct {
	Version     int
	Description string
	Up          func(tx *sqlx.Tx) error
}

var migrations = []Migration{
	{Version: 1, Description: "initial schema", Up: migrateV1},
	{Version: 2, Description: "notifications: add permission and hook_notification types", Up: migrateV2},
	{Version: 3, Description: "skills: add category, sort_order, sync_count; add synced_skill_files and skill_versions tables", Up: migrateV3},
	{Version: 4, Description: "ai: add ai_conversations and ai_messages tables", Up: migrateV4},
	{Version: 5, Description: "meta: add project_meta_documents table", Up: migrateV5},
	{Version: 6, Description: "docs: add temp_documents table", Up: migrateV6},
	{Version: 7, Description: "tasks: add project_tasks table", Up: migrateV7},
	{Version: 8, Description: "session-task integration: session_tasks, ai_suggestions tables, session name/task_id columns", Up: migrateV8},
	{Version: 9, Description: "ai proactive: add source/level/context columns to ai_conversations and ai_suggestions", Up: migrateV9},
	{Version: 10, Description: "tokens: add token_usage table for tracking AI and Claude Code token consumption", Up: migrateV10},
	{Version: 11, Description: "tokens: add subcategory column for AI assistant usage breakdown", Up: migrateV11},
	{Version: 12, Description: "rename project_meta_documents to memory_docs", Up: migrateV12},
	{Version: 13, Description: "docs: add conversation_id to temp_documents", Up: migrateV13},
	{Version: 14, Description: "remove macros table", Up: migrateV14},
	{Version: 15, Description: "docs: add summary and status to temp_documents", Up: migrateV15},
	{Version: 16, Description: "ai_messages: add status and error_info columns for streaming persistence", Up: migrateV16},
	{Version: 17, Description: "projects: add tool_policy column for per-project tool access control", Up: migrateV17},
	{Version: 18, Description: "docs: add message_id to temp_documents", Up: migrateV18},
	{Version: 19, Description: "tasks: add global_sort_order for cross-project ordering", Up: migrateV19},
	{Version: 20, Description: "sessions: add last_activity_at for tracking last output/event", Up: migrateV20},
	{Version: 21, Description: "ai: add feedback_ack to temp_documents and session_id to ai_conversations", Up: migrateV21},
	{Version: 22, Description: "sessions: add plan_content and plan_updated_at for persisting plans", Up: migrateV22},
	{Version: 23, Description: "tasks: add task_history table for activity tracking", Up: migrateV23},
	{Version: 24, Description: "tasks: add awaiting_approval status and verification_doc_id column", Up: migrateV24},
	{Version: 25, Description: "docs: add task_id to temp_documents for task-document linking", Up: migrateV25},
	{Version: 26, Description: "skills: per-project skill config and project-specific skills", Up: migrateV26},
	{Version: 27, Description: "notifications: add link column for context-aware navigation", Up: migrateV27},
	{Version: 28, Description: "ai_suggestions: add unlink_task type to CHECK constraint", Up: migrateV28},
	{Version: 29, Description: "tasks: remove blocked status from CHECK constraint", Up: migrateV29},
	{Version: 30, Description: "ai: add ai_configs and ai_config_assignments tables for multi-provider support", Up: migrateV30},
	{Version: 31, Description: "tunnel: add paired_devices table for remote access authentication", Up: migrateV31},
	{Version: 32, Description: "shares: add project_shares table for cross-project file read access", Up: migrateV32},
	{Version: 33, Description: "mcp: add project_mcp_servers table for per-project MCP server configurations", Up: migrateV33},
	{Version: 34, Description: "projects: add dangerously_skip_permissions column", Up: migrateV34},
	{Version: 35, Description: "multi-backend: add backend and backend_config columns to projects and sessions", Up: migrateV35},
	{Version: 36, Description: "sessions: add skip_permissions for auto-restore on restart", Up: migrateV36},
	{Version: 37, Description: "docs: add session_id to temp_documents for session-document linking", Up: migrateV37},
	{Version: 38, Description: "tags: add project_tags table for project tagging and grouping", Up: migrateV38},
	{Version: 39, Description: "tools: add project_tools table for custom per-project tool definitions", Up: migrateV39},
	{Version: 40, Description: "tags: add global tags table and migrate project_tags to use tag_id FK", Up: migrateV40},
	{Version: 41, Description: "agents: add ai_agents table and agent_id column to ai_conversations", Up: migrateV41},
	{Version: 42, Description: "sessions: add provider_session_id for native backend resume cursors", Up: migrateV42},
	{Version: 43, Description: "codex: persist app-server structured transcript events", Up: migrateV43},
	{Version: 44, Description: "codex: add transcript retention cleanup index", Up: migrateV44},
	{Version: 45, Description: "mcp: persist HTTP transport session status and history", Up: migrateV45},
	{Version: 46, Description: "mcp: add HTTP transport retention cleanup indexes", Up: migrateV46},
	{Version: 47, Description: "sessions: persist runtime model, effort, and harness", Up: migrateV47},
	{Version: 48, Description: "automation: add scoped API clients", Up: migrateV48},
	{Version: 49, Description: "automation: add idempotency command ledger", Up: migrateV49},
	{Version: 50, Description: "automation: add transactional event outbox and consumer cursors", Up: migrateV50},
	{Version: 51, Description: "reports: add structured session turns and deterministic daily materializations", Up: migrateV51},
	{Version: 52, Description: "automation: add first-class work runs and durable plans", Up: migrateV52},
	{Version: 53, Description: "automation: add one-time explicit approval grants", Up: migrateV53},
	{Version: 54, Description: "sessions: distinguish requested and effective runtime models", Up: migrateV54},
	{Version: 55, Description: "projects: remove foreign backend settings from Claude Code", Up: migrateV55},
	{Version: 56, Description: "tasks: add per-project verification auto-approval override", Up: migrateV56},
	{Version: 57, Description: "sessions: add per-session MCP and hook token hashes", Up: migrateV57},
	{Version: 58, Description: "coordinator: add session_file_activity claim ledger", Up: migrateV58},
	{Version: 59, Description: "coordinator: add conflict incidents table", Up: migrateV59},
	{Version: 60, Description: "workspaces: add workspaces table (full phase-N schema)", Up: migrateV60},
	{Version: 61, Description: "sessions: add work_dir and workspace_id columns", Up: migrateV61},
	{Version: 62, Description: "sessions: add parent_session_id and spawned_by lineage columns", Up: migrateV62},
	{Version: 63, Description: "brain v1: coordinator_mode dial, ai_coordinator slot, Coordinator persona, coordinator_consults ledger", Up: migrateV63},
	{Version: 64, Description: "conflict gate: per-project conflict_policy dial (observe|warn|gate|enforce)", Up: migrateV64},
	{Version: 65, Description: "reach: tags coordination flag + settings_json; automation_clients project_filter scoping", Up: migrateV65},
	{Version: 66, Description: "blackboard: shared CAS/TTL/fence key-value store (blackboard_entries)", Up: migrateV66},
	{Version: 67, Description: "environments: manifest content-hash approval ledger (environment_manifests)", Up: migrateV67},
	{Version: 68, Description: "environments: resource registry + port allocator (environment_resources) with reserved 8080/8081/8090", Up: migrateV68},
	{Version: 69, Description: "maestro: temp_documents mission_id link (docs land attached to the mission that produced them)", Up: migrateV69},
	{Version: 70, Description: "maestro: milestone report fields on structured_session_reports (next_step, needs_from_coordinator_json)", Up: migrateV70},
	{Version: 71, Description: "maestro: missions + mission_workers (goal-driven orchestration registry; one active mission per coordination group)", Up: migrateV71},
	{Version: 72, Description: "ssh hardening: ssh_known_hosts TOFU ledger (first contact records, later contacts verify, mismatch fails closed)", Up: migrateV72},
	{Version: 73, Description: "maestro integration: mission_grants (multi-use, mission-scoped human authority for destructive capabilities like workspaces.merge)", Up: migrateV73},
	{Version: 74, Description: "retire missions: drop missions/mission_workers/mission_grants and the mission-coordinator skill (the coordinator tier stays)", Up: migrateV74},
	{Version: 75, Description: "mcp: per-OS command variants on global servers (command_windows/args_windows/env_windows) so one logical server serves a mixed Linux/Windows fleet", Up: migrateV75},
	{Version: 76, Description: "sessions: add error_reason and last_output so an errored session explains itself after its runtime is gone", Up: migrateV76},
	{Version: 77, Description: "automation_commands: record command_id and capability so a client can look a command up by either (automation.commands.get)", Up: migrateV77},
	{Version: 78, Description: "sessions: session_restart_state keeps each live session's turn (open/closed) and pending question across a server restart, so an interrupted turn can be resumed", Up: migrateV78},
	{Version: 79, Description: "retire the coordinator tier: delete the session-report skill and the coordinator lease/spawn blackboard keys (the conflict radar and lifecycle reports stay)", Up: migrateV79},
	{Version: 80, Description: "sessions: effective_effort (reported by the runtime) and model_source/effort_source (request, session, project or global) for explicit model/effort", Up: migrateV80},
	{Version: 81, Description: "artifacts: versioned interactive HTML artifacts stored in the database (artifacts, artifact_versions) and user annotations on them (artifact_annotations)", Up: migrateV81},
	{Version: 82, Description: "tool policies: allowlists that grant the Docs tools also grant the HTML artifact tools, so artifacts are available wherever Docs already are", Up: migrateV82},
	{Version: 83, Description: "tool policies: allowlists that grant read_document or read_artifact also grant get_link, the tool that returns the link of an artifact, Doc, session or task", Up: migrateV83},
	{Version: 84, Description: "artifacts: questions a version declares for the reader (artifact_questions) and answers stored as annotations (kind, question_id, answer_json, updated_at; one open answer per question)", Up: migrateV84},
	{Version: 85, Description: "tool policies: allowlists that grant update_artifact also grant patch_artifact, the tool that changes an artifact by sending only the replacements", Up: migrateV85},
	{Version: 86, Description: "artifacts: when an annotation was last sent to the agent and to which session (artifact_annotations.sent_at, sent_session_id), so the viewer can show it after a reload", Up: migrateV86},
	{Version: 87, Description: "artifacts: the format of each version (artifact_versions.format: html or markdown), so a markdown document is stored as its source and rendered when it is shown", Up: migrateV87},
	{Version: 88, Description: "artifacts: approval state of an artifact (artifact_reviews), the artifact an old Doc id stands for (artifact_legacy_docs) and the file cards of a chat conversation (ai_chat_file_cards), so proposals and verification documents can be artifacts", Up: migrateV88},
	{Version: 89, Description: "tool policies: allowlists that grant the retired Docs tools grant the artifact tools that replace them (create_document: create/update/patch_artifact and resolve_artifact_annotation; read_document: read_artifact, list_artifacts, list_artifact_annotations and get_link)", Up: migrateV89},
	{Version: 90, Description: "devbox ports: the ports agents publish from their devbox container (devbox_port_publications: app, container, project, session, container and host port, relay mode)", Up: migrateV90},
	{Version: 91, Description: "decision queue: cards that ask the human one question at a time (decision_cards: owner, question, context, kind, options, urgency, effort, due date, dedupe key, desk/queue status) and their answers and complements (decision_card_answers)", Up: migrateV91},
	{Version: 92, Description: "decision queue: context requests (the person asks the owner for context; the card waits and comes back), skipping a card to the back of the deck, and the important flag (decision_cards: context_request*, context_delivery, context_received_at, context_return_by, context_reply, context_returned_at, context_return_reason, context_requestable, skip_count, skipped_at, skip_hold, important)", Up: migrateV92},
	{Version: 93, Description: "artifacts: a declared question can be deferred or already decided, so it no longer waits for the person (artifact_questions.status)", Up: migrateV93},
	{Version: 94, Description: "dq/1 source for the DeciQueue app: paired app devices with a hashed per-device credential (dq_devices), one-time pairing codes (dq_pair_codes) and the idempotency ledger of device actions by op_id (dq_ops)", Up: migrateV94},
	{Version: 95, Description: "named browser profiles per project: each one becomes its own Playwright MCP server (playwright-<name>), in a dedicated browser data directory or through the browser extension with an encrypted token (browser_profiles)", Up: migrateV95},
	{Version: 96, Description: "dq/1 pairing by a code the DeciQueue app shows: requests waiting for the owner to type the code (dq_pair_requests: hashed device code, user code, device name, expiry, approval, delivery)", Up: migrateV96},
	{Version: 97, Description: "DeciQueue contract v1: OpenPoet as a client of the DeciQueue app through a relay mailbox (deciqueue_connections: relay, mailbox, encrypted key and token, last message read; deciqueue_sent: the card versions already sent to each connection)", Up: migrateV97},
	{Version: 98, Description: "browser profiles shared by every project on the same host (browser_profiles.shared), and a per-project default profile also served as the plain playwright MCP server (project_browser_settings)", Up: migrateV98},
	{Version: 99, Description: "browser profiles in extension mode name the browser profile directory the extension lives in (browser_profiles.profile_dir_name), since a browser can hold the extension in several profiles", Up: migrateV99},
	{Version: 100, Description: "where a decision card comes from: the display name of each agent of an automation client (decision_agent_names, editable) and a copy of each card's origin (decision_card_origins: the client's own origin line, and the project, session, task and artifact seen last, kept when the session is gone)", Up: migrateV100},
	{Version: 101, Description: "decision queue: a card the person deleted without answering (decision_cards.declined: a cancelled card the person declined, shown as status declined) and whether a card takes the person's own text instead of an option (decision_cards.allow_custom_answer, default 1)", Up: migrateV101},
	{Version: 102, Description: "artifacts: the options a declared question recommends (artifact_questions.recommended_json), so one decision card per artifact can offer to follow the recommendations", Up: migrateV102},
	{Version: 103, Description: "decision queue: cancel the open cards made from a session prompt that is not the person's decision (a tool or command permission, workspace trust, bypass-permissions, a terminal dialog); only AskUserQuestion and plan approvals stay cards", Up: migrateV103},
	{Version: 104, Description: "artifacts: what a publisher stated to publish a version whose text seems to leave decisions open (artifact_decision_exemptions)", Up: migrateV104},
	{Version: 105, Description: "access principals, target inventory and scoped bindings", Up: migrateV105},
	{Version: 106, Description: "credential references, grants and use history", Up: migrateV106},
	{Version: 107, Description: "access requests, uses, receipts, revocations and incident notices", Up: migrateV107},
	{Version: 108, Description: "private delivery bindings and protected source exclusions", Up: migrateV108},
	{Version: 109, Description: "versioned renewal claims and private challenges", Up: migrateV109},
	{Version: 110, Description: "access import receipts, anonymous totals and reconciliation watermark", Up: migrateV110},
	{Version: 111, Description: "record recipient discard acknowledgements", Up: migrateV111},
	{Version: 112, Description: "scope each renewed version to the active grant union", Up: migrateV112},
	{Version: 113, Description: "expire stale requests without recording a refusal", Up: migrateV113},
	{Version: 114, Description: "retain minimal operation deduplication keys", Up: migrateV114},
	{Version: 115, Description: "anchor event visibility to authenticated origin", Up: migrateV115},
	{Version: 116, Description: "archive control state on project removal", Up: migrateV116},
	{Version: 117, Description: "persist invalid audit cursor intervals across restores", Up: migrateV117},
	{Version: 118, Description: "bind sessions to devices and record scoped revocation reasons", Up: migrateV118},
	{Version: 119, Description: "chain audit event digests and retain a pruning anchor", Up: migrateV119},
	{Version: 120, Description: "pin refreshed versions to a single recipient", Up: migrateV120},
	{Version: 121, Description: "track unconfirmed discard deadlines", Up: migrateV121},
	{Version: 122, Description: "prevent reactivation of cut device sessions", Up: migrateV122},
	{Version: 123, Description: "quarantine altered audit rows without blocking recall", Up: migrateV123},
	{Version: 124, Description: "detach minimal recall state from expiring usage records", Up: migrateV124},
	{Version: 125, Description: "retain chain boundaries across noncontiguous event expiry", Up: migrateV125},
	{Version: 126, Description: "prevent recreation of retired legacy credential sources", Up: migrateV126},
	{Version: 127, Description: "archive only explicitly mapped columns on project removal", Up: migrateV127},
	{Version: 128, Description: "compact replay markers and expire duplicate cut history", Up: migrateV128},
	{Version: 129, Description: "keep compact intent markers compatible with rotation scans", Up: migrateV129},
	{Version: 130, Description: "Keep scoped issuances active independently", Up: migrateV130},
	{Version: 131, Description: "Remember unconfirmed closure independently of event retention", Up: migrateV131},
	{Version: 132, Description: "Bound canceled exchanges across versions and clients", Up: migrateV132},
	{Version: 133, Description: "Retire scoped versions on the last matching revocation", Up: migrateV133},
	{Version: 134, Description: "Use SQLite 3.37 compatible project and replay triggers", Up: migrateV134},
	{Version: 137, Description: "session harness switching: per-segment history snapshots, handoff metadata, and transcript row-id watermarks (session_segments)", Up: migrateV137},
	{Version: 138, Description: "track the SSH launch whose exit must be confirmed across restarts", Up: migrateV138},
	{Version: 139, Description: "automation clients: who changed the scopes of a client, when, and the scopes before and after (automation_client_scope_changes)", Up: migrateV139},
}

// RunMigrations applies all pending migrations to the database.
func RunMigrations(db *sqlx.DB) error {
	return runMigrations(db, migrations)
}

// firstLedgerMigration is the first migration that only ever ships in builds
// that keep schema_migrations. A database already at or above it without a
// ledger was written by a development build that skipped earlier versions, and
// nothing in it says which ones are missing.
const firstLedgerMigration = 137

// reconcileMigrationLedger makes the ledger agree with schema_version, which
// builds without the ledger still move, and updates applied in place:
//
//   - empty ledger: every version up to schema_version ran in sequence, so all
//     of them are recorded, not only the ones this binary carries;
//   - schema_version ahead of the ledger: an older build applied the versions
//     in between; running them again would fail on objects that exist;
//   - schema_version behind the ledger: somebody undid a migration by hand and
//     lowered schema_version (the documented rollback), so it has to run again.
func reconcileMigrationLedger(db *sqlx.DB, applied map[int]bool, currentVersion int, hasVersionRow bool) error {
	highest := 0
	for v := range applied {
		if v > highest {
			highest = v
		}
	}
	if !hasVersionRow || highest == currentVersion {
		return nil
	}
	if highest == 0 && currentVersion >= firstLedgerMigration {
		return fmt.Errorf("schema version %d has no migration ledger: it was written by a development build that skipped earlier versions and cannot be upgraded; restore a backup or recreate the database", currentVersion)
	}

	tx, err := db.Beginx()
	if err != nil {
		return fmt.Errorf("failed to begin schema_migrations reconciliation: %w", err)
	}
	defer tx.Rollback()
	for v := highest + 1; v <= currentVersion; v++ {
		if _, err := tx.Exec("INSERT OR IGNORE INTO schema_migrations (version) VALUES (?)", v); err != nil {
			return fmt.Errorf("failed to backfill schema_migrations version %d: %w", v, err)
		}
	}
	if _, err := tx.Exec("DELETE FROM schema_migrations WHERE version > ?", currentVersion); err != nil {
		return fmt.Errorf("failed to drop rolled back versions from schema_migrations: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit schema_migrations reconciliation: %w", err)
	}
	for v := highest + 1; v <= currentVersion; v++ {
		applied[v] = true
	}
	for v := range applied {
		if v > currentVersion {
			delete(applied, v)
		}
	}
	return nil
}

func runMigrations(db *sqlx.DB, list []Migration) error {
	// Keep schema_version for compatibility with older binaries (e.g. rollback
	// to pre-ledger builds that only read SELECT version FROM schema_version).
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_version (
		version INTEGER NOT NULL,
		applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	)`)
	if err != nil {
		return fmt.Errorf("failed to create schema_version table: %w", err)
	}

	// Track each applied migration version individually so out-of-order
	// migrations across branches (e.g. V137 applied before V105..V134) are not
	// permanently skipped.
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
	)`)
	if err != nil {
		return fmt.Errorf("failed to create schema_migrations table: %w", err)
	}

	// Validate and sort a shallow copy by ascending version so slice order
	// after merges cannot apply pending migrations out of sequence.
	ordered := make([]Migration, len(list))
	copy(ordered, list)
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].Version < ordered[j].Version
	})
	for i, m := range ordered {
		if m.Version <= 0 {
			return fmt.Errorf("invalid migration version %d (%s)", m.Version, m.Description)
		}
		if i > 0 && ordered[i-1].Version == m.Version {
			return fmt.Errorf("duplicate migration version %d", m.Version)
		}
	}

	// Read legacy high-water mark from schema_version.
	var currentVersion int
	var hasVersionRow bool
	err = db.Get(&currentVersion, "SELECT version FROM schema_version LIMIT 1")
	if err != nil {
		if err == sql.ErrNoRows {
			currentVersion = 0
		} else {
			return fmt.Errorf("failed to read schema version: %w", err)
		}
	} else {
		hasVersionRow = true
	}

	// Load already-applied migration versions from the ledger.
	var appliedVersions []int
	if err := db.Select(&appliedVersions, "SELECT version FROM schema_migrations"); err != nil {
		return fmt.Errorf("failed to read schema_migrations: %w", err)
	}
	applied := make(map[int]bool, len(appliedVersions))
	for _, v := range appliedVersions {
		applied[v] = true
	}

	if err := reconcileMigrationLedger(db, applied, currentVersion, hasVersionRow); err != nil {
		return err
	}

	// Apply every migration not yet recorded in schema_migrations.
	for _, m := range ordered {
		if applied[m.Version] {
			continue
		}

		tx, err := db.Beginx()
		if err != nil {
			return fmt.Errorf("failed to begin transaction for migration v%d: %w", m.Version, err)
		}

		if err := m.Up(tx); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration v%d (%s) failed: %w", m.Version, m.Description, err)
		}

		if _, err := tx.Exec("INSERT INTO schema_migrations (version) VALUES (?)", m.Version); err != nil {
			tx.Rollback()
			return fmt.Errorf("failed to record migration v%d in schema_migrations: %w", m.Version, err)
		}

		// Maintain schema_version as the monotonic high-water mark so older
		// binaries keep seeing the highest applied version.
		if !hasVersionRow {
			if _, err := tx.Exec("INSERT INTO schema_version (version) VALUES (?)", m.Version); err != nil {
				tx.Rollback()
				return fmt.Errorf("failed to update schema version to %d: %w", m.Version, err)
			}
		} else if m.Version > currentVersion {
			if _, err := tx.Exec("UPDATE schema_version SET version = ?, applied_at = CURRENT_TIMESTAMP", m.Version); err != nil {
				tx.Rollback()
				return fmt.Errorf("failed to update schema version to %d: %w", m.Version, err)
			}
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("failed to commit migration v%d: %w", m.Version, err)
		}

		log.Printf("[DB] Migration v%d: %s - OK", m.Version, m.Description)
		applied[m.Version] = true
		if !hasVersionRow || m.Version > currentVersion {
			currentVersion = m.Version
			hasVersionRow = true
		}
	}

	log.Printf("[DB] Schema version: %d", currentVersion)
	return nil
}

// migrateV1 creates the initial schema (all tables + indices).
// Uses CREATE TABLE IF NOT EXISTS so it's idempotent for existing databases.
func migrateV1(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS projects (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT UNIQUE NOT NULL,
			path TEXT NOT NULL,
			type TEXT NOT NULL CHECK(type IN ('local', 'remote')),
			ssh_host TEXT,
			ssh_port INTEGER,
			ssh_user TEXT,
			ssh_auth_type TEXT CHECK(ssh_auth_type IN ('password', 'key', 'key_passphrase', NULL)),
			ssh_credential_encrypted TEXT,
			ssh_credential_iv TEXT,
			config_synced_at TIMESTAMP,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS sessions (
			id TEXT PRIMARY KEY,
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			status TEXT NOT NULL CHECK(status IN ('starting', 'running', 'stopped', 'error', 'completed')),
			pid INTEGER,
			start_time TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			end_time TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS skills (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT UNIQUE NOT NULL,
			content TEXT NOT NULL,
			enabled BOOLEAN NOT NULL DEFAULT 1,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS mcp_servers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT UNIQUE NOT NULL,
			command TEXT NOT NULL,
			args TEXT NOT NULL DEFAULT '[]',
			env TEXT NOT NULL DEFAULT '{}',
			enabled BOOLEAN NOT NULL DEFAULT 1,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS settings (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS push_subscriptions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			endpoint TEXT UNIQUE NOT NULL,
			p256dh TEXT NOT NULL,
			auth TEXT NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS notifications (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
			type TEXT NOT NULL CHECK(type IN ('info', 'warning', 'error', 'question', 'permission', 'hook_notification')),
			title TEXT NOT NULL,
			body TEXT NOT NULL DEFAULT '',
			read BOOLEAN NOT NULL DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_project_id ON sessions(project_id)`,
		`CREATE INDEX IF NOT EXISTS idx_sessions_status ON sessions(status)`,
		`CREATE INDEX IF NOT EXISTS idx_notifications_session_id ON notifications(session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_notifications_read ON notifications(read)`,
	}

	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV2 updates the notifications CHECK constraint to include 'permission' and 'hook_notification'.
// For databases created with v1 (which already has the new types), this is a no-op.
func migrateV2(tx *sqlx.Tx) error {
	// Check if constraint already supports 'permission' by trying a test insert
	_, err := tx.Exec("INSERT INTO notifications (session_id, type, title, body) VALUES ('__test__', 'permission', '__test__', '__test__')")
	if err != nil {
		// Constraint doesn't allow 'permission' - need to recreate table
		stmts := []string{
			`CREATE TABLE notifications_new (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
				type TEXT NOT NULL CHECK(type IN ('info', 'warning', 'error', 'question', 'permission', 'hook_notification')),
				title TEXT NOT NULL,
				body TEXT NOT NULL DEFAULT '',
				read BOOLEAN NOT NULL DEFAULT 0,
				created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
			)`,
			`INSERT INTO notifications_new SELECT * FROM notifications`,
			`DROP TABLE notifications`,
			`ALTER TABLE notifications_new RENAME TO notifications`,
			`CREATE INDEX IF NOT EXISTS idx_notifications_session_id ON notifications(session_id)`,
			`CREATE INDEX IF NOT EXISTS idx_notifications_read ON notifications(read)`,
		}
		for _, s := range stmts {
			if _, err := tx.Exec(s); err != nil {
				return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
			}
		}
	} else {
		// Constraint already allows 'permission' - clean up test row
		tx.Exec("DELETE FROM notifications WHERE session_id = '__test__' AND title = '__test__'")
	}
	return nil
}

// migrateV3 adds category, sort_order, sync_count to skills;
// creates synced_skill_files and skill_versions tables.
func migrateV3(tx *sqlx.Tx) error {
	stmts := []string{
		// New columns on skills
		`ALTER TABLE skills ADD COLUMN category TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE skills ADD COLUMN sort_order INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE skills ADD COLUMN sync_count INTEGER NOT NULL DEFAULT 0`,

		// Track which skill files OpenPoet wrote to each project
		`CREATE TABLE IF NOT EXISTS synced_skill_files (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL,
			skill_id INTEGER,
			file_name TEXT NOT NULL,
			synced_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
			FOREIGN KEY (skill_id) REFERENCES skills(id) ON DELETE SET NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_synced_skill_files_project ON synced_skill_files(project_id)`,

		// Skill version history
		`CREATE TABLE IF NOT EXISTS skill_versions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			skill_id INTEGER NOT NULL,
			name TEXT NOT NULL,
			content TEXT NOT NULL,
			version INTEGER NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (skill_id) REFERENCES skills(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_skill_versions_skill ON skill_versions(skill_id)`,
	}

	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV6 adds the temp_documents table for AI-generated temporary documents.
func migrateV6(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS temp_documents (
			id TEXT PRIMARY KEY,
			title TEXT NOT NULL DEFAULT '',
			content TEXT NOT NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV5 adds the project_meta_documents table for per-project meta docs.
func migrateV5(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS project_meta_documents (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL UNIQUE REFERENCES projects(id) ON DELETE CASCADE,
			content TEXT NOT NULL DEFAULT '',
			version INTEGER NOT NULL DEFAULT 1,
			last_updated_by TEXT NOT NULL DEFAULT '',
			summary TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_project_meta_project ON project_meta_documents(project_id)`,
	}

	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV7 adds the project_tasks table for per-project task management.
func migrateV7(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS project_tasks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			parent_id INTEGER REFERENCES project_tasks(id) ON DELETE CASCADE,
			title TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'todo' CHECK(status IN ('todo', 'in_progress', 'done', 'blocked')),
			priority TEXT NOT NULL DEFAULT 'medium' CHECK(priority IN ('low', 'medium', 'high', 'urgent')),
			due_date TIMESTAMP,
			sort_order INTEGER NOT NULL DEFAULT 0,
			due_notified BOOLEAN NOT NULL DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tasks_project ON project_tasks(project_id)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tasks_parent ON project_tasks(parent_id)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tasks_status ON project_tasks(status)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tasks_due_date ON project_tasks(due_date)`,
	}

	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV8 adds session-task integration tables and columns.
func migrateV8(tx *sqlx.Tx) error {
	stmts := []string{
		// Add name and task_id columns to sessions
		`ALTER TABLE sessions ADD COLUMN name TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN task_id INTEGER REFERENCES project_tasks(id) ON DELETE SET NULL`,

		// Junction table: session <-> task relationship
		`CREATE TABLE IF NOT EXISTS session_tasks (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			task_id INTEGER NOT NULL REFERENCES project_tasks(id) ON DELETE CASCADE,
			role TEXT NOT NULL DEFAULT 'works_on' CHECK(role IN ('works_on', 'created_from', 'registered_as')),
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(session_id, task_id, role)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_session_tasks_session ON session_tasks(session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_session_tasks_task ON session_tasks(task_id)`,

		// AI suggestions table
		`CREATE TABLE IF NOT EXISTS ai_suggestions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
			project_id INTEGER REFERENCES projects(id) ON DELETE CASCADE,
			type TEXT NOT NULL CHECK(type IN ('link_task', 'create_task', 'update_task', 'complete_task')),
			title TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			context_json TEXT NOT NULL DEFAULT '{}',
			status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending', 'accepted', 'dismissed')),
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
	}

	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV9 adds proactive AI interaction framework columns.
func migrateV9(tx *sqlx.Tx) error {
	stmts := []string{
		// ai_conversations: track source (user vs ai-initiated)
		`ALTER TABLE ai_conversations ADD COLUMN source TEXT NOT NULL DEFAULT 'user'`,
		`ALTER TABLE ai_conversations ADD COLUMN proactive_level TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE ai_conversations ADD COLUMN proactive_type TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE ai_conversations ADD COLUMN proactive_context TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE ai_conversations ADD COLUMN is_read INTEGER NOT NULL DEFAULT 1`,

		// ai_suggestions: add level and link to conversation
		`ALTER TABLE ai_suggestions ADD COLUMN level TEXT NOT NULL DEFAULT 'standard'`,
		`ALTER TABLE ai_suggestions ADD COLUMN conversation_id INTEGER REFERENCES ai_conversations(id) ON DELETE SET NULL`,

		// Indexes
		`CREATE INDEX IF NOT EXISTS idx_ai_conversations_source ON ai_conversations(source)`,
		`CREATE INDEX IF NOT EXISTS idx_ai_suggestions_conversation ON ai_suggestions(conversation_id)`,
	}

	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV10 adds the token_usage table for tracking token consumption.
func migrateV10(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS token_usage (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			source TEXT NOT NULL CHECK(source IN ('ai_assistant', 'claude_code')),
			project_id INTEGER REFERENCES projects(id) ON DELETE SET NULL,
			session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
			conversation_id INTEGER REFERENCES ai_conversations(id) ON DELETE SET NULL,
			model TEXT NOT NULL DEFAULT '',
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens INTEGER NOT NULL DEFAULT 0,
			cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
			cost_usd REAL NOT NULL DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_token_usage_source ON token_usage(source)`,
		`CREATE INDEX IF NOT EXISTS idx_token_usage_project ON token_usage(project_id)`,
		`CREATE INDEX IF NOT EXISTS idx_token_usage_session ON token_usage(session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_token_usage_conversation ON token_usage(conversation_id)`,
		`CREATE INDEX IF NOT EXISTS idx_token_usage_created ON token_usage(created_at)`,
	}

	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV11 adds subcategory column to token_usage for AI assistant breakdown.
func migrateV11(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE token_usage ADD COLUMN subcategory TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_token_usage_subcategory ON token_usage(subcategory)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV12 renames project_meta_documents to memory_docs.
func migrateV12(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE project_meta_documents RENAME TO memory_docs`,
		`DROP INDEX IF EXISTS idx_project_meta_project`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_memory_docs_project ON memory_docs(project_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV13 adds conversation_id to temp_documents for cleanup on conversation deletion.
func migrateV13(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE temp_documents ADD COLUMN conversation_id INTEGER`,
		`CREATE INDEX IF NOT EXISTS idx_temp_documents_conversation ON temp_documents(conversation_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV14 removes the macros table.
func migrateV14(tx *sqlx.Tx) error {
	_, err := tx.Exec(`DROP TABLE IF EXISTS macros`)
	return err
}

// migrateV15 adds summary and status columns to temp_documents for persistence in chat history.
func migrateV15(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE temp_documents ADD COLUMN summary TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE temp_documents ADD COLUMN status TEXT NOT NULL DEFAULT 'pending'`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV16 adds status and error_info columns to ai_messages for streaming persistence.
func migrateV16(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE ai_messages ADD COLUMN status TEXT NOT NULL DEFAULT 'completed'`,
		`ALTER TABLE ai_messages ADD COLUMN error_info TEXT NOT NULL DEFAULT ''`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV17 adds tool_policy column to projects for per-project tool access control.
func migrateV17(tx *sqlx.Tx) error {
	_, err := tx.Exec(`ALTER TABLE projects ADD COLUMN tool_policy TEXT NOT NULL DEFAULT ''`)
	return err
}

// migrateV18 adds message_id to temp_documents for associating doc cards with specific messages.
func migrateV18(tx *sqlx.Tx) error {
	_, err := tx.Exec(`ALTER TABLE temp_documents ADD COLUMN message_id INTEGER NOT NULL DEFAULT 0`)
	return err
}

// migrateV19 adds global_sort_order to project_tasks for cross-project ordering in the global view.
func migrateV19(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE project_tasks ADD COLUMN global_sort_order INTEGER NOT NULL DEFAULT 0`,
		`UPDATE project_tasks SET global_sort_order = id`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV20 adds last_activity_at to sessions for tracking last output/event.
func migrateV20(tx *sqlx.Tx) error {
	_, err := tx.Exec(`ALTER TABLE sessions ADD COLUMN last_activity_at TIMESTAMP`)
	return err
}

// migrateV21 adds feedback_ack to temp_documents for tracking AI acknowledgment of proposal outcomes,
// and session_id to ai_conversations for persisting Claude Code session IDs across restarts.
func migrateV21(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE temp_documents ADD COLUMN feedback_ack INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE ai_conversations ADD COLUMN session_id TEXT NOT NULL DEFAULT ''`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func migrateV22(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE sessions ADD COLUMN plan_content TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN plan_updated_at TIMESTAMP`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

func migrateV23(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS task_history (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			task_id INTEGER NOT NULL REFERENCES project_tasks(id) ON DELETE CASCADE,
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			event_type TEXT NOT NULL,
			details TEXT NOT NULL DEFAULT '{}',
			actor TEXT NOT NULL DEFAULT 'system',
			session_id TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX idx_task_history_task ON task_history(task_id)`,
		`CREATE INDEX idx_task_history_created ON task_history(created_at)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// migrateV24 adds awaiting_approval status and verification_doc_id column to project_tasks.
func migrateV24(tx *sqlx.Tx) error {
	// First, add the verification_doc_id column
	_, err := tx.Exec(`ALTER TABLE project_tasks ADD COLUMN verification_doc_id TEXT NOT NULL DEFAULT ''`)
	if err != nil {
		// Column may already exist
		log.Printf("migrateV24: ALTER TABLE (add column) note: %v", err)
	}

	// Check if constraint already supports 'awaiting_approval' by trying a test insert
	_, err = tx.Exec("INSERT INTO project_tasks (project_id, title, status) VALUES (0, '__test_v24__', 'awaiting_approval')")
	if err != nil {
		// Constraint doesn't allow 'awaiting_approval' - need to recreate table
		stmts := []string{
			`CREATE TABLE project_tasks_new (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
				parent_id INTEGER REFERENCES project_tasks_new(id) ON DELETE CASCADE,
				title TEXT NOT NULL,
				description TEXT NOT NULL DEFAULT '',
				status TEXT NOT NULL DEFAULT 'todo' CHECK(status IN ('todo', 'in_progress', 'done', 'blocked', 'awaiting_approval')),
				priority TEXT NOT NULL DEFAULT 'medium' CHECK(priority IN ('low', 'medium', 'high', 'urgent')),
				due_date TIMESTAMP,
				sort_order INTEGER NOT NULL DEFAULT 0,
				global_sort_order INTEGER NOT NULL DEFAULT 0,
				due_notified BOOLEAN NOT NULL DEFAULT 0,
				verification_doc_id TEXT NOT NULL DEFAULT '',
				created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
				updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
			)`,
			`INSERT INTO project_tasks_new SELECT id, project_id, parent_id, title, description, status, priority, due_date, sort_order, global_sort_order, due_notified, verification_doc_id, created_at, updated_at FROM project_tasks`,
			`DROP TABLE project_tasks`,
			`ALTER TABLE project_tasks_new RENAME TO project_tasks`,
			`CREATE INDEX IF NOT EXISTS idx_project_tasks_project ON project_tasks(project_id)`,
			`CREATE INDEX IF NOT EXISTS idx_project_tasks_parent ON project_tasks(parent_id)`,
			`CREATE INDEX IF NOT EXISTS idx_project_tasks_status ON project_tasks(status)`,
			`CREATE INDEX IF NOT EXISTS idx_project_tasks_due_date ON project_tasks(due_date)`,
		}
		for _, s := range stmts {
			if _, err := tx.Exec(s); err != nil {
				return fmt.Errorf("migrateV24 statement failed: %w\nSQL: %s", err, s)
			}
		}
	} else {
		// Constraint already allows 'awaiting_approval' - clean up test row
		tx.Exec("DELETE FROM project_tasks WHERE project_id = 0 AND title = '__test_v24__'")
	}
	return nil
}

// migrateV25 adds task_id column to temp_documents for linking documents to tasks.
func migrateV25(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE temp_documents ADD COLUMN task_id INTEGER`,
		`CREATE INDEX IF NOT EXISTS idx_temp_documents_task ON temp_documents(task_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			log.Printf("migrateV25: %v (may already exist)", err)
		}
	}
	return nil
}

// migrateV26 adds per-project skill configuration and project-specific skills.
func migrateV26(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE projects ADD COLUMN skill_policy TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE IF NOT EXISTS project_skill_config (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL,
			skill_id INTEGER NOT NULL,
			enabled BOOLEAN NOT NULL DEFAULT 1,
			UNIQUE(project_id, skill_id),
			FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE,
			FOREIGN KEY (skill_id) REFERENCES skills(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_skill_config_project ON project_skill_config(project_id)`,
		`CREATE TABLE IF NOT EXISTS project_skills (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL,
			name TEXT NOT NULL,
			content TEXT NOT NULL DEFAULT '',
			enabled BOOLEAN NOT NULL DEFAULT 1,
			category TEXT NOT NULL DEFAULT '',
			sort_order INTEGER NOT NULL DEFAULT 0,
			sync_count INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(project_id, name),
			FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_skills_project ON project_skills(project_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			log.Printf("migrateV26: %v (may already exist)", err)
		}
	}
	return nil
}

// migrateV27 adds a link column to notifications for context-aware navigation.
func migrateV27(tx *sqlx.Tx) error {
	_, err := tx.Exec(`ALTER TABLE notifications ADD COLUMN link TEXT NOT NULL DEFAULT ''`)
	if err != nil {
		log.Printf("migrateV27: %v (column may already exist)", err)
	}
	return nil
}

// migrateV28 adds unlink_task to ai_suggestions type CHECK constraint.
// SQLite requires table recreation to modify CHECK constraints.
func migrateV28(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE ai_suggestions_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
			project_id INTEGER REFERENCES projects(id) ON DELETE CASCADE,
			type TEXT NOT NULL CHECK(type IN ('link_task', 'create_task', 'update_task', 'complete_task', 'unlink_task')),
			title TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			context_json TEXT NOT NULL DEFAULT '{}',
			status TEXT NOT NULL DEFAULT 'pending' CHECK(status IN ('pending', 'accepted', 'dismissed')),
			level TEXT NOT NULL DEFAULT 'standard',
			conversation_id INTEGER REFERENCES ai_conversations(id) ON DELETE SET NULL,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO ai_suggestions_new SELECT id, session_id, project_id, type, title, description, context_json, status, level, conversation_id, created_at FROM ai_suggestions`,
		`DROP TABLE ai_suggestions`,
		`ALTER TABLE ai_suggestions_new RENAME TO ai_suggestions`,
		`CREATE INDEX IF NOT EXISTS idx_ai_suggestions_session ON ai_suggestions(session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_ai_suggestions_conversation ON ai_suggestions(conversation_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV28 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV29(tx *sqlx.Tx) error {
	// Convert any existing blocked tasks to todo
	if _, err := tx.Exec(`UPDATE project_tasks SET status = 'todo' WHERE status = 'blocked'`); err != nil {
		return fmt.Errorf("migrateV29 update blocked→todo failed: %w", err)
	}
	stmts := []string{
		`CREATE TABLE project_tasks_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			parent_id INTEGER REFERENCES project_tasks_new(id) ON DELETE CASCADE,
			title TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'todo' CHECK(status IN ('todo', 'in_progress', 'done', 'awaiting_approval')),
			priority TEXT NOT NULL DEFAULT 'medium' CHECK(priority IN ('low', 'medium', 'high', 'urgent')),
			due_date TIMESTAMP,
			sort_order INTEGER NOT NULL DEFAULT 0,
			global_sort_order INTEGER NOT NULL DEFAULT 0,
			due_notified BOOLEAN NOT NULL DEFAULT 0,
			verification_doc_id TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO project_tasks_new SELECT id, project_id, parent_id, title, description, status, priority, due_date, sort_order, global_sort_order, due_notified, verification_doc_id, created_at, updated_at FROM project_tasks`,
		`DROP TABLE project_tasks`,
		`ALTER TABLE project_tasks_new RENAME TO project_tasks`,
		`CREATE INDEX IF NOT EXISTS idx_project_tasks_project ON project_tasks(project_id)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tasks_parent ON project_tasks(parent_id)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tasks_status ON project_tasks(status)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tasks_due_date ON project_tasks(due_date)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV29 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV30 adds ai_configs and ai_config_assignments tables for multi-provider support.
// Migrates existing flat settings into a "Default" configuration if ai_provider is set.
func migrateV30(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS ai_configs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT UNIQUE NOT NULL,
			provider_type TEXT NOT NULL,
			api_key_encrypted TEXT NOT NULL DEFAULT '',
			api_key_iv TEXT NOT NULL DEFAULT '',
			api_key_preview TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			base_url TEXT NOT NULL DEFAULT '',
			extra_json TEXT NOT NULL DEFAULT '{}',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS ai_config_assignments (
			slot TEXT PRIMARY KEY,
			config_id INTEGER REFERENCES ai_configs(id) ON DELETE SET NULL
		)`,
		`INSERT OR IGNORE INTO ai_config_assignments(slot, config_id) VALUES ('ai_chat', NULL)`,
		`INSERT OR IGNORE INTO ai_config_assignments(slot, config_id) VALUES ('ai_background', NULL)`,
		`INSERT OR IGNORE INTO ai_config_assignments(slot, config_id) VALUES ('claude_session', NULL)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV30 failed: %w\nSQL: %s", err, s)
		}
	}

	// Migrate existing flat settings into a "Default" config
	var providerType string
	err := tx.Get(&providerType, "SELECT value FROM settings WHERE key = 'ai_provider'")
	if err != nil || providerType == "" {
		// No provider configured — skip migration, slots stay NULL (auto-detect)
		return nil
	}

	// Read existing settings
	getSetting := func(key string) string {
		var val string
		_ = tx.Get(&val, "SELECT value FROM settings WHERE key = ?", key)
		return val
	}

	model := getSetting("ai_model")
	baseURL := ""
	apiKeyEnc := getSetting("anthropic_api_key")
	apiKeyIV := getSetting("anthropic_api_key_iv")
	apiKeyPreview := getSetting("anthropic_api_key_preview")

	// For ollama providers, use ollama-specific settings
	if providerType == "ollama" || providerType == "ollama-sdk" {
		baseURL = getSetting("ollama_base_url")
		if m := getSetting("ollama_model"); m != "" {
			model = m
		}
		if apiKeyEnc == "" {
			apiKeyEnc = getSetting("ollama_api_key")
			apiKeyIV = getSetting("ollama_api_key_iv")
			apiKeyPreview = getSetting("ollama_api_key_preview")
		}
	}

	// Create "Default" config
	result, err := tx.Exec(
		`INSERT INTO ai_configs (name, provider_type, api_key_encrypted, api_key_iv, api_key_preview, model, base_url)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"Default", providerType, apiKeyEnc, apiKeyIV, apiKeyPreview, model, baseURL,
	)
	if err != nil {
		// If insert fails (e.g. duplicate name), skip assignment
		log.Printf("[Migration V30] Could not create Default config: %v", err)
		return nil
	}

	configID, _ := result.LastInsertId()

	// Assign the Default config to all 3 slots
	for _, slot := range []string{"ai_chat", "ai_background", "claude_session"} {
		if _, err := tx.Exec("UPDATE ai_config_assignments SET config_id = ? WHERE slot = ?", configID, slot); err != nil {
			return fmt.Errorf("migrateV30 assign %s failed: %w", slot, err)
		}
	}

	log.Printf("[Migration V30] Migrated existing settings into 'Default' config (id=%d, type=%s)", configID, providerType)
	return nil
}

// migrateV4 adds AI conversation and message tables.
func migrateV4(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS ai_conversations (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			title TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS ai_messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			conversation_id INTEGER NOT NULL,
			role TEXT NOT NULL CHECK(role IN ('user', 'assistant')),
			content TEXT NOT NULL,
			tool_calls TEXT NOT NULL DEFAULT '[]',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (conversation_id) REFERENCES ai_conversations(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ai_messages_conversation ON ai_messages(conversation_id)`,
	}

	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("statement failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV31(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS paired_devices (
		id TEXT PRIMARY KEY,
		device_name TEXT NOT NULL DEFAULT '',
		user_agent TEXT NOT NULL DEFAULT '',
		encryption_key TEXT NOT NULL DEFAULT '',
		encryption_key_iv TEXT NOT NULL DEFAULT '',
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		last_seen_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		revoked INTEGER DEFAULT 0
	)`)
	return err
}

func migrateV33(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS project_mcp_servers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL,
			name TEXT NOT NULL,
			command TEXT NOT NULL,
			args TEXT NOT NULL DEFAULT '[]',
			env TEXT NOT NULL DEFAULT '{}',
			enabled BOOLEAN NOT NULL DEFAULT 1,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(project_id, name),
			FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_mcp_servers_project ON project_mcp_servers(project_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV33 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV34(tx *sqlx.Tx) error {
	_, err := tx.Exec(`ALTER TABLE projects ADD COLUMN dangerously_skip_permissions INTEGER NOT NULL DEFAULT 0`)
	if err != nil {
		return fmt.Errorf("migrateV34 failed: %w", err)
	}
	return nil
}

func migrateV32(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS project_shares (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			shared_project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(project_id, shared_project_id),
			CHECK(project_id != shared_project_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_shares_project ON project_shares(project_id)`,
		`CREATE INDEX IF NOT EXISTS idx_project_shares_shared ON project_shares(shared_project_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV32 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV35(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE projects ADD COLUMN backend TEXT NOT NULL DEFAULT 'claude_code'`,
		`ALTER TABLE projects ADD COLUMN backend_config TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE sessions ADD COLUMN backend TEXT NOT NULL DEFAULT 'claude_code'`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV35 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV36(tx *sqlx.Tx) error {
	_, err := tx.Exec(`ALTER TABLE sessions ADD COLUMN skip_permissions INTEGER NOT NULL DEFAULT 0`)
	if err != nil {
		return fmt.Errorf("migrateV36 failed: %w", err)
	}
	return nil
}

func migrateV37(tx *sqlx.Tx) error {
	for _, q := range []string{
		`ALTER TABLE temp_documents ADD COLUMN session_id TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_temp_documents_session ON temp_documents(session_id)`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("migrateV37 failed: %w", err)
		}
	}
	return nil
}

func migrateV38(tx *sqlx.Tx) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS project_tags (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			tag TEXT NOT NULL,
			color TEXT NOT NULL DEFAULT '#7aa2f7',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(project_id, tag)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tags_tag ON project_tags(tag)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tags_project ON project_tags(project_id)`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("migrateV38 failed: %w", err)
		}
	}
	return nil
}

func migrateV39(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS project_tools (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL,
			name TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			command TEXT NOT NULL,
			parameters TEXT NOT NULL DEFAULT '{}',
			confirm INTEGER NOT NULL DEFAULT 0,
			working_dir TEXT NOT NULL DEFAULT '',
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(project_id, name),
			FOREIGN KEY (project_id) REFERENCES projects(id) ON DELETE CASCADE
		)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tools_project ON project_tools(project_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV39 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV40(tx *sqlx.Tx) error {
	stmts := []string{
		// Create global tags table
		`CREATE TABLE IF NOT EXISTS tags (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT UNIQUE NOT NULL,
			color TEXT NOT NULL DEFAULT '#7aa2f7',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		// Migrate existing tags from project_tags into global tags table
		`INSERT OR IGNORE INTO tags (name, color)
		 SELECT DISTINCT tag, color FROM project_tags`,
		// Recreate project_tags with tag_id FK
		`CREATE TABLE project_tags_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			tag_id INTEGER NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(project_id, tag_id)
		)`,
		// Migrate existing assignments
		`INSERT INTO project_tags_new (project_id, tag_id, created_at)
		 SELECT pt.project_id, t.id, pt.created_at
		 FROM project_tags pt JOIN tags t ON pt.tag = t.name`,
		// Swap tables
		`DROP TABLE project_tags`,
		`ALTER TABLE project_tags_new RENAME TO project_tags`,
		`CREATE INDEX IF NOT EXISTS idx_project_tags_project ON project_tags(project_id)`,
		`CREATE INDEX IF NOT EXISTS idx_project_tags_tag ON project_tags(tag_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV40 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV41(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS ai_agents (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			name TEXT NOT NULL UNIQUE,
			system_prompt TEXT NOT NULL DEFAULT '',
			tool_policy TEXT NOT NULL DEFAULT '',
			project_filter TEXT NOT NULL DEFAULT '',
			is_default INTEGER NOT NULL DEFAULT 0,
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`INSERT INTO ai_agents (name, system_prompt, tool_policy, project_filter, is_default, enabled)
		 VALUES ('Default', '', '', '', 1, 1)`,
		`ALTER TABLE ai_conversations ADD COLUMN agent_id INTEGER REFERENCES ai_agents(id) ON DELETE SET NULL`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV41 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV42(tx *sqlx.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE sessions ADD COLUMN provider_session_id TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("migrateV42 failed: %w", err)
	}
	return nil
}

func migrateV43(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS codex_transcript_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			event_id INTEGER NOT NULL,
			kind TEXT NOT NULL DEFAULT 'status',
			text TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			command TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT '',
			append INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_codex_transcript_session_id ON codex_transcript_events(session_id, id)`,
		`CREATE INDEX IF NOT EXISTS idx_codex_transcript_event_id ON codex_transcript_events(session_id, event_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV43 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV44(tx *sqlx.Tx) error {
	_, err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_sessions_status_end_time ON sessions(status, end_time)`)
	if err != nil {
		return fmt.Errorf("migrateV44 failed: %w", err)
	}
	return nil
}

func migrateV45(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS mcp_http_sessions (
			id TEXT PRIMARY KEY,
			openpoet_session_id TEXT NOT NULL DEFAULT '',
			context TEXT NOT NULL DEFAULT 'http',
			status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active', 'closed', 'expired')),
			initialized_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			last_used_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			closed_at TIMESTAMP,
			request_count INTEGER NOT NULL DEFAULT 0,
			last_method TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS mcp_http_session_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			mcp_session_id TEXT NOT NULL REFERENCES mcp_http_sessions(id) ON DELETE CASCADE,
			openpoet_session_id TEXT NOT NULL DEFAULT '',
			method TEXT NOT NULL DEFAULT '',
			event_type TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT '',
			error TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_mcp_http_sessions_status_last_used ON mcp_http_sessions(status, last_used_at)`,
		`CREATE INDEX IF NOT EXISTS idx_mcp_http_sessions_openpoet_session ON mcp_http_sessions(openpoet_session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_mcp_http_session_events_session ON mcp_http_session_events(mcp_session_id, id)`,
		`CREATE INDEX IF NOT EXISTS idx_mcp_http_session_events_created ON mcp_http_session_events(created_at)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV45 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV46(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE INDEX IF NOT EXISTS idx_mcp_http_sessions_status_closed ON mcp_http_sessions(status, closed_at)`,
		`CREATE INDEX IF NOT EXISTS idx_mcp_http_session_events_created ON mcp_http_session_events(created_at)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV46 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}
func migrateV47(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE sessions ADD COLUMN model TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN effort TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN harness TEXT NOT NULL DEFAULT ''`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV47 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV48(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS automation_clients (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL UNIQUE,
			token_prefix TEXT NOT NULL UNIQUE,
			token_hash BLOB NOT NULL UNIQUE,
			scopes TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(scopes)),
			enabled INTEGER NOT NULL DEFAULT 1,
			last_used_at TIMESTAMP,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			rotated_at TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_automation_clients_enabled ON automation_clients(enabled)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV48 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV49(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS automation_commands (
			id TEXT PRIMARY KEY,
			client_id TEXT NOT NULL REFERENCES automation_clients(id) ON DELETE CASCADE,
			idempotency_key TEXT NOT NULL,
			request_fingerprint TEXT NOT NULL,
			operation TEXT NOT NULL,
			status TEXT NOT NULL CHECK(status IN ('processing', 'succeeded', 'failed', 'indeterminate')),
			resource_type TEXT NOT NULL DEFAULT '',
			resource_id TEXT NOT NULL DEFAULT '',
			response_status INTEGER NOT NULL DEFAULT 0,
			response_content_type TEXT NOT NULL DEFAULT '',
			response_body BLOB NOT NULL DEFAULT X'',
			error_code TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			expires_at TIMESTAMP,
			UNIQUE(client_id, idempotency_key)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_automation_commands_status_created ON automation_commands(status, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_automation_commands_expires ON automation_commands(expires_at)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV49 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV50(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS event_outbox (
			sequence INTEGER PRIMARY KEY AUTOINCREMENT,
			event_id TEXT NOT NULL UNIQUE,
			event_type TEXT NOT NULL,
			aggregate_type TEXT NOT NULL,
			aggregate_id TEXT NOT NULL,
			actor TEXT NOT NULL,
			correlation_id TEXT NOT NULL DEFAULT '',
			schema_version INTEGER NOT NULL DEFAULT 1 CHECK(schema_version > 0),
			payload_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(payload_json)),
			occurred_at TIMESTAMP NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS event_outbox_consumers (
			automation_client_id TEXT NOT NULL REFERENCES automation_clients(id) ON DELETE CASCADE,
			consumer TEXT NOT NULL,
			cursor_sequence INTEGER NOT NULL DEFAULT 0 CHECK(cursor_sequence >= 0),
			acked_at TIMESTAMP,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY(automation_client_id, consumer)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_event_outbox_event_type_sequence ON event_outbox(event_type, sequence)`,
		`CREATE INDEX IF NOT EXISTS idx_event_outbox_aggregate_sequence ON event_outbox(aggregate_type, aggregate_id, sequence)`,
		`CREATE INDEX IF NOT EXISTS idx_event_outbox_occurred_sequence ON event_outbox(occurred_at, sequence)`,
		`CREATE INDEX IF NOT EXISTS idx_event_outbox_consumers_cursor ON event_outbox_consumers(cursor_sequence)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV50 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV51(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS structured_session_reports (
			report_id TEXT PRIMARY KEY,
			session_id TEXT NOT NULL,
			turn_id TEXT NOT NULL,
			report_date TEXT NOT NULL,
			timezone TEXT NOT NULL,
			project_id INTEGER NOT NULL,
			project_name TEXT NOT NULL,
			task_id INTEGER,
			task_title TEXT NOT NULL DEFAULT '',
			session_name TEXT NOT NULL DEFAULT '',
			session_status TEXT NOT NULL,
			session_started_at TIMESTAMP NOT NULL,
			session_ended_at TIMESTAMP,
			state TEXT NOT NULL CHECK(state IN ('updated', 'finalized')),
			incomplete INTEGER NOT NULL DEFAULT 0,
			objective TEXT NOT NULL DEFAULT '',
			outcome TEXT NOT NULL DEFAULT '',
			work_summary TEXT NOT NULL DEFAULT '',
			decisions_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(decisions_json) AND json_type(decisions_json) = 'array'),
			verification_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(verification_json) AND json_type(verification_json) = 'object'),
			evidence_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(evidence_json) AND json_type(evidence_json) = 'array'),
			completed_task_ids_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(completed_task_ids_json) AND json_type(completed_task_ids_json) = 'array'),
			changed_task_ids_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(changed_task_ids_json) AND json_type(changed_task_ids_json) = 'array'),
			incomplete_reasons_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(incomplete_reasons_json) AND json_type(incomplete_reasons_json) = 'array'),
			through_cursor INTEGER NOT NULL DEFAULT 0 CHECK(through_cursor >= 0),
			turn_started_at TIMESTAMP NOT NULL,
			turn_ended_at TIMESTAMP,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			finalized_at TIMESTAMP,
			UNIQUE(session_id, turn_id)
		)`,
		`CREATE TABLE IF NOT EXISTS structured_daily_reports (
			report_date TEXT PRIMARY KEY,
			timezone TEXT NOT NULL,
			through_cursor INTEGER NOT NULL DEFAULT 0 CHECK(through_cursor >= 0),
			report_json TEXT NOT NULL CHECK(json_valid(report_json) AND json_type(report_json) = 'object'),
			content_sha256 TEXT NOT NULL CHECK(length(content_sha256) = 64),
			session_count INTEGER NOT NULL DEFAULT 0 CHECK(session_count >= 0),
			incomplete_session_count INTEGER NOT NULL DEFAULT 0 CHECK(incomplete_session_count >= 0),
			generated_at TIMESTAMP NOT NULL,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_structured_session_reports_date_session ON structured_session_reports(report_date, session_id, turn_started_at, turn_id)`,
		`CREATE INDEX IF NOT EXISTS idx_structured_session_reports_project_date ON structured_session_reports(project_id, report_date)`,
		`CREATE INDEX IF NOT EXISTS idx_structured_session_reports_task_date ON structured_session_reports(task_id, report_date)`,
		`CREATE INDEX IF NOT EXISTS idx_structured_session_reports_state_updated ON structured_session_reports(state, updated_at)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV51 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV52(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS plans (
			id TEXT PRIMARY KEY CHECK(length(id) = 36),
			external_ref TEXT NOT NULL UNIQUE,
			kind TEXT NOT NULL CHECK(kind IN ('daily', 'weekly')),
			title TEXT NOT NULL,
			period_start TEXT NOT NULL,
			period_end TEXT NOT NULL,
			timezone TEXT NOT NULL,
			version INTEGER NOT NULL DEFAULT 1 CHECK(version > 0),
			created_by_actor TEXT NOT NULL,
			updated_by_actor TEXT NOT NULL,
			correlation_id TEXT NOT NULL DEFAULT '',
			idempotency_key TEXT,
			created_at TIMESTAMP NOT NULL,
			updated_at TIMESTAMP NOT NULL,
			CHECK(period_start <= period_end)
		)`,
		`CREATE TABLE IF NOT EXISTS plan_items (
			id TEXT PRIMARY KEY CHECK(length(id) = 36),
			plan_id TEXT NOT NULL REFERENCES plans(id) ON DELETE CASCADE,
			external_ref TEXT NOT NULL UNIQUE,
			title TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL CHECK(status IN ('planned', 'active', 'completed', 'cancelled')),
			sort_order INTEGER NOT NULL DEFAULT 0,
			project_task_id INTEGER REFERENCES project_tasks(id) ON DELETE SET NULL,
			version INTEGER NOT NULL DEFAULT 1 CHECK(version > 0),
			updated_by_actor TEXT NOT NULL,
			created_at TIMESTAMP NOT NULL,
			updated_at TIMESTAMP NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS work_runs (
			id TEXT PRIMARY KEY CHECK(length(id) = 36),
			title TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '',
			source TEXT NOT NULL,
			status TEXT NOT NULL CHECK(status IN ('running', 'paused', 'completed', 'cancelled', 'indeterminate')),
			expected_minutes INTEGER NOT NULL CHECK(expected_minutes BETWEEN 1 AND 525600),
			accumulated_active_seconds INTEGER NOT NULL DEFAULT 0 CHECK(accumulated_active_seconds >= 0),
			started_at TIMESTAMP NOT NULL,
			active_started_at TIMESTAMP,
			paused_at TIMESTAMP,
			completed_at TIMESTAMP,
			cancelled_at TIMESTAMP,
			project_task_id INTEGER REFERENCES project_tasks(id) ON DELETE SET NULL,
			session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
			plan_item_ref TEXT REFERENCES plan_items(external_ref) ON DELETE SET NULL,
			execution_target_type TEXT NOT NULL DEFAULT '',
			execution_target_id TEXT NOT NULL DEFAULT '',
			version INTEGER NOT NULL DEFAULT 1 CHECK(version > 0),
			created_by_actor TEXT NOT NULL,
			updated_by_actor TEXT NOT NULL,
			correlation_id TEXT NOT NULL DEFAULT '',
			idempotency_key TEXT,
			created_at TIMESTAMP NOT NULL,
			updated_at TIMESTAMP NOT NULL,
			CHECK((status = 'running' AND active_started_at IS NOT NULL) OR (status != 'running' AND active_started_at IS NULL)),
			CHECK(status != 'paused' OR paused_at IS NOT NULL),
			CHECK(status != 'completed' OR completed_at IS NOT NULL),
			CHECK(status != 'cancelled' OR cancelled_at IS NOT NULL),
			CHECK((execution_target_type = '' AND execution_target_id = '') OR (execution_target_type != '' AND execution_target_id != ''))
		)`,
		`CREATE TABLE IF NOT EXISTS work_run_audit (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			work_run_id TEXT NOT NULL REFERENCES work_runs(id) ON DELETE CASCADE,
			action TEXT NOT NULL CHECK(action IN ('start', 'pause', 'resume', 'complete', 'cancel')),
			from_status TEXT NOT NULL DEFAULT '',
			to_status TEXT NOT NULL,
			actor TEXT NOT NULL,
			correlation_id TEXT NOT NULL DEFAULT '',
			idempotency_key TEXT,
			version INTEGER NOT NULL CHECK(version > 0),
			details_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(details_json) AND json_type(details_json) = 'object'),
			occurred_at TIMESTAMP NOT NULL
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_work_runs_start_idempotency ON work_runs(created_by_actor, idempotency_key) WHERE idempotency_key IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_work_run_audit_idempotency ON work_run_audit(work_run_id, idempotency_key) WHERE idempotency_key IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS idx_work_runs_status_started ON work_runs(status, started_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_work_runs_project_task ON work_runs(project_task_id, started_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_work_runs_session ON work_runs(session_id, started_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_work_runs_plan_item ON work_runs(plan_item_ref, started_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_work_run_audit_run ON work_run_audit(work_run_id, id DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_plans_period ON plans(kind, period_start, period_end)`,
		`CREATE INDEX IF NOT EXISTS idx_plan_items_plan_order ON plan_items(plan_id, sort_order, created_at)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV52 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV53(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS automation_approval_grants (
			id TEXT PRIMARY KEY,
			token_hash BLOB NOT NULL UNIQUE CHECK(length(token_hash) = 32),
			issued_by_client_id TEXT NOT NULL REFERENCES automation_clients(id) ON DELETE CASCADE,
			target_client_id TEXT NOT NULL REFERENCES automation_clients(id) ON DELETE CASCADE,
			capability TEXT NOT NULL CHECK(length(capability) BETWEEN 1 AND 200),
			command_id TEXT NOT NULL CHECK(length(command_id) BETWEEN 1 AND 200),
			authorization_ref TEXT NOT NULL CHECK(length(authorization_ref) BETWEEN 1 AND 200),
			expires_at TIMESTAMP NOT NULL,
			used_at TIMESTAMP,
			created_at TIMESTAMP NOT NULL,
			CHECK(expires_at > created_at),
			CHECK(used_at IS NULL OR used_at >= created_at)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_automation_approval_grants_target
			ON automation_approval_grants(target_client_id, capability, command_id)`,
		`CREATE INDEX IF NOT EXISTS idx_automation_approval_grants_expiry
			ON automation_approval_grants(expires_at, used_at)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV53 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV54(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE sessions ADD COLUMN requested_model TEXT NOT NULL DEFAULT ''`,
		`UPDATE sessions SET requested_model = model, model = CASE WHEN backend = 'claude_code' THEN 'unknown' ELSE model END`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV54 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV55(tx *sqlx.Tx) error {
	stmts := []string{
		`UPDATE projects SET backend_config = '{}' WHERE backend = 'claude_code' AND trim(backend_config) <> '{}'`,
		`UPDATE sessions SET requested_model = 'default', effort = 'default'
			WHERE backend = 'claude_code' AND lower(trim(requested_model)) LIKE 'gpt-%'`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("migrateV55 failed: %w", err)
		}
	}
	return nil
}

func migrateV56(tx *sqlx.Tx) error {
	_, err := tx.Exec(`ALTER TABLE projects ADD COLUMN task_auto_approve_verification TEXT NOT NULL DEFAULT 'inherit'
		CHECK(task_auto_approve_verification IN ('inherit', 'enabled', 'disabled'))`)
	if err != nil {
		return fmt.Errorf("migrateV56 failed: %w", err)
	}
	return nil
}

func migrateV57(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE sessions ADD COLUMN mcp_token_hash TEXT`,
		`ALTER TABLE sessions ADD COLUMN hook_token_hash TEXT`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV57 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV58(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS session_file_activity (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
			project_id INTEGER NOT NULL,
			path TEXT NOT NULL,
			kind TEXT NOT NULL CHECK(kind IN ('read', 'write', 'opaque')),
			first_touch_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			last_touch_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			touch_count INTEGER NOT NULL DEFAULT 1,
			last_tool TEXT NOT NULL DEFAULT '',
			source TEXT NOT NULL DEFAULT 'hook' CHECK(source IN ('hook', 'jsonl', 'acp', 'codex', 'git')),
			UNIQUE(session_id, path, kind)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_session_file_activity_project_path ON session_file_activity(project_id, path)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV58 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV59(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS coordinator_incidents (
			id TEXT PRIMARY KEY,
			rule TEXT NOT NULL CHECK(rule IN ('file_overlap', 'scope_overlap', 'same_task', 'divergent_plans', 'shared_claude_dir', 'unattributed_dirt')),
			severity TEXT NOT NULL CHECK(severity IN ('info', 'warn', 'critical')),
			project_id INTEGER NOT NULL,
			scope_key TEXT NOT NULL,
			sessions_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(sessions_json)),
			state TEXT NOT NULL DEFAULT 'open' CHECK(state IN ('open', 'acknowledged', 'resolved', 'expired')),
			first_detected_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			last_evidence_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			evidence_count INTEGER NOT NULL DEFAULT 1,
			details_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(details_json)),
			UNIQUE(rule, scope_key)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_coordinator_incidents_project_state ON coordinator_incidents(project_id, state)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV59 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV60(tx *sqlx.Tx) error {
	// Full phase-N schema from day one: SQLite CHECK constraints cannot be
	// widened additively, so the status/kind enums carry every future state
	// now (Phase 2 uses provisioning→ready→leased→failed→removed only).
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS workspaces (
			id TEXT PRIMARY KEY,
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			kind TEXT NOT NULL DEFAULT 'worktree' CHECK(kind IN ('worktree', 'copy', 'external')),
			name TEXT NOT NULL,
			branch TEXT NOT NULL,
			base_ref TEXT NOT NULL,
			path TEXT NOT NULL,
			task_id INTEGER REFERENCES project_tasks(id) ON DELETE SET NULL,
			status TEXT NOT NULL DEFAULT 'provisioning' CHECK(status IN ('provisioning', 'ready', 'leased', 'dirty', 'tearing_down', 'failed', 'merged', 'removed')),
			keep_on_exit INTEGER NOT NULL DEFAULT 0,
			leased_by_session_id TEXT,
			lease_expires_at TIMESTAMP,
			manifest_sha256 TEXT,
			resources_json TEXT CHECK(resources_json IS NULL OR json_valid(resources_json)),
			last_summary_json TEXT CHECK(last_summary_json IS NULL OR json_valid(last_summary_json)),
			version INTEGER NOT NULL DEFAULT 1,
			created_by_actor TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_workspaces_project_name_active ON workspaces(project_id, name) WHERE status NOT IN ('removed', 'failed')`,
		`CREATE INDEX IF NOT EXISTS idx_workspaces_project_status ON workspaces(project_id, status)`,
		`CREATE INDEX IF NOT EXISTS idx_workspaces_lease ON workspaces(leased_by_session_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV60 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV61(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE sessions ADD COLUMN work_dir TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN workspace_id TEXT REFERENCES workspaces(id) ON DELETE SET NULL`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV61 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV62(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE sessions ADD COLUMN parent_session_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN spawned_by TEXT NOT NULL DEFAULT ''`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV62 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV63(tx *sqlx.Tx) error {
	stmts := []string{
		// Per-project autonomy dial for the coordinator brain (task_auto_approve
		// precedent). 'off' = the brain never consults for this project.
		`ALTER TABLE projects ADD COLUMN coordinator_mode TEXT NOT NULL DEFAULT 'off'
			CHECK(coordinator_mode IN ('off', 'observe', 'assist', 'delegate'))`,
		// The 4th provider slot for the one-shot consult brain.
		`INSERT OR IGNORE INTO ai_config_assignments (slot, config_id) VALUES ('ai_coordinator', NULL)`,
		// The Coordinator persona: the closed-vocabulary system prompt.
		`INSERT OR IGNORE INTO ai_agents (name, system_prompt, tool_policy, project_filter, is_default, enabled)
			VALUES ('Coordinator',
				'You are OpenPoet''s fleet coordinator. When shown a conflict incident, respond with EXACTLY ONE JSON object choosing one action from this closed vocabulary: escalate_human, stop_session, spawn_session, message_session, set_model, dismiss. No prose, no markdown. Fields: {"action": <verb>, "reason": <string>, "session_id"?: <id>, "task_id"?: <int>, "brief"?: <string>, "model"?: <string>, "text"?: <string>}.',
				'{}', '{}', 0, 1)`,
		// Durable per-consult ledger: one row per brain consult, used for the
		// daily budget counter and the audit trail.
		`CREATE TABLE IF NOT EXISTS coordinator_consults (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			incident_id TEXT NOT NULL,
			project_id INTEGER NOT NULL,
			action TEXT NOT NULL DEFAULT '',
			decision TEXT NOT NULL DEFAULT '',
			cost_usd REAL NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_coordinator_consults_day ON coordinator_consults(project_id, created_at)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV63 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV64 — the conflict-enforcement dial, SEPARATE from coordinator_mode
// (V63, the brain autonomy dial). This governs the synchronous PreToolUse gate:
// observe/warn never block; gate denies contested write-class tool calls;
// enforce additionally pauses the deterministic loser. Default 'observe' so the
// gate is strictly opt-in per project — it can never block a project that did
// not choose it.
func migrateV64(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE projects ADD COLUMN conflict_policy TEXT NOT NULL DEFAULT 'observe'
			CHECK(conflict_policy IN ('observe', 'warn', 'gate', 'enforce'))`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV64 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV65 — cross-project reach. A coordination GROUP is just a tag with
// coordination=1 (membership stays project_tags), matching the ai_agents
// project_filter {project_ids, tag_ids} convention — no second grouping
// vocabulary. Automation clients gain an optional project_filter (same JSON
// shape) so "coordinator for group X" is a provisioning decision enforced
// centrally in DispatchPlatformCapability, not application logic.
func migrateV65(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE tags ADD COLUMN coordination INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE tags ADD COLUMN settings_json TEXT
			CHECK(settings_json IS NULL OR json_valid(settings_json))`,
		`ALTER TABLE automation_clients ADD COLUMN project_filter TEXT
			CHECK(project_filter IS NULL OR json_valid(project_filter))`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV65 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV66 — the blackboard: shared keyed memory + a lease/fence primitive in
// one table. Optimistic CAS on `version` (work_runs precedent), optional TTL via
// `expires_at`, and fencing = CAS on a lease key's version (a stale holder's
// fenced mutation fails closed). Scope is (scope_type, scope_id) so a global,
// per-group, or per-project board share one table. Written only through the
// blackboard.put capability under the single SQLite conn.
func migrateV66(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS blackboard_entries (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			scope_type TEXT NOT NULL CHECK(scope_type IN ('global','group','project')),
			scope_id INTEGER NOT NULL DEFAULT 0,
			key TEXT NOT NULL,
			value_json TEXT NOT NULL DEFAULT '{}' CHECK(json_valid(value_json)),
			version INTEGER NOT NULL DEFAULT 1 CHECK(version > 0),
			updated_by_actor TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			expires_at TIMESTAMP NULL,
			UNIQUE(scope_type, scope_id, key)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_blackboard_scope ON blackboard_entries(scope_type, scope_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV66 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV67 — the manifest content-hash approval ledger. `.openpoet/environment.yaml`
// turns repo content into commands OpenPoet runs as the server user, BEFORE any
// human watches. The provisioner refuses to execute a manifest whose SHA-256 is
// not recorded here as approved — the one load-bearing security gate of Phase 6.
func migrateV67(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS environment_manifests (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			source_path TEXT NOT NULL DEFAULT '.openpoet/environment.yaml',
			content TEXT NOT NULL DEFAULT '',
			content_sha256 TEXT NOT NULL,
			approved_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			approved_by TEXT NOT NULL DEFAULT '',
			UNIQUE(project_id, content_sha256)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_env_manifests_project ON environment_manifests(project_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV67 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV68 — the resource registry + DB-backed port allocator. Live port/service
// rows make allocation restart-safe (a partial-unique index forbids two live rows
// on the same port), and RESERVED rows encode prose conventions as data: the port
// allocator refuses to hand out the reserved ports (8080/8081/8090). A
// manifest that explicitly demands a reserved port is refused.
func migrateV68(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS environment_resources (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL DEFAULT 0,
			workspace_id TEXT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
			kind TEXT NOT NULL CHECK(kind IN ('port','service','database','url','volume')),
			name TEXT NOT NULL DEFAULT '',
			value TEXT NOT NULL DEFAULT '',
			driver TEXT NOT NULL DEFAULT 'none' CHECK(driver IN ('none','process','compose')),
			status TEXT NOT NULL DEFAULT 'allocating'
				CHECK(status IN ('allocating','reserved','ready','unhealthy','released','failed')),
			health_json TEXT NULL CHECK(health_json IS NULL OR json_valid(health_json)),
			runtime_ref TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		// A live port row (anything but released) is unique on its value, so no two
		// sandboxes ever claim the same port — including the reserved rows.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_env_resources_live_port
			ON environment_resources(value) WHERE kind='port' AND status != 'released'`,
		`CREATE INDEX IF NOT EXISTS idx_env_resources_ws ON environment_resources(workspace_id)`,
		// Reserved-port rows (8080, 8081, 8090). The allocator must never return
		// these; a manifest demanding one
		// is refused with port_reserved.
		`INSERT OR IGNORE INTO environment_resources (project_id, workspace_id, kind, name, value, driver, status)
			VALUES (0, NULL, 'port', 'reserved:8080', '8080', 'none', 'reserved'),
			       (0, NULL, 'port', 'reserved:8081', '8081', 'none', 'reserved'),
			       (0, NULL, 'port', 'reserved:8090', '8090', 'none', 'reserved')`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV68 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV69 — Phase 7.1 (Maestro): optional mission link on documents. Follows
// the V25 task_id precedent exactly: nullable column, no FK (the missions table
// lands in a later sub-phase; task_id has no declared FK either), plus an index
// so the mission panel can list its documents cheaply.
func migrateV69(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE temp_documents ADD COLUMN mission_id INTEGER`,
		`CREATE INDEX IF NOT EXISTS idx_temp_documents_mission ON temp_documents(mission_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV69 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV70 — Phase 7.2 (Maestro): the dense per-milestone report gains the two
// fields the coordinator actually routes on — "what I need from you" and "what
// I do next" — extending the V51 schema additively.
func migrateV70(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE structured_session_reports ADD COLUMN next_step TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE structured_session_reports ADD COLUMN needs_from_coordinator_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(needs_from_coordinator_json))`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV70 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV71 — Phase 7.3 (Maestro): the durable mission registry. A mission is a
// goal bound to a coordination group (tag with coordination=1) and its elected
// coordinator session; mission_workers is the rolling roster (one row per
// worker session: project, backend, workspace lane, role, last dense report).
// Everything the central mission panel (7.6) renders lives here — not in any
// session's context window.
func migrateV71(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS missions (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			goal TEXT NOT NULL CHECK(length(goal) BETWEEN 1 AND 4000),
			group_tag_id INTEGER NOT NULL,
			coordinator_session_id TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'active'
				CHECK(status IN ('active','paused','completed','failed','archived')),
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			completed_at TIMESTAMP NULL
		)`,
		// One ACTIVE mission per coordination group — mirrors "one coordinator
		// lease per group": deterministic ownership, no ambient mission soup.
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_missions_one_active_per_group
			ON missions(group_tag_id) WHERE status = 'active'`,
		`CREATE TABLE IF NOT EXISTS mission_workers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			mission_id INTEGER NOT NULL REFERENCES missions(id) ON DELETE CASCADE,
			project_id INTEGER NOT NULL DEFAULT 0,
			backend TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			workspace_id TEXT NOT NULL DEFAULT '',
			role TEXT NOT NULL DEFAULT 'worker',
			status TEXT NOT NULL DEFAULT 'spawned'
				CHECK(status IN ('spawned','running','done','failed','stopped')),
			last_report_ref TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(mission_id, session_id)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_mission_workers_mission ON mission_workers(mission_id)`,
		`CREATE INDEX IF NOT EXISTS idx_mission_workers_session ON mission_workers(session_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV71 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV72 — Phase 7.4 (SSH hardening): the trust-on-first-use host-key
// ledger. Every SSH surface records the host key fingerprint on first contact
// and fails CLOSED on later mismatch — replacing InsecureIgnoreHostKey on all
// three dial paths (session runner, file manager, config syncer).
func migrateV72(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS ssh_known_hosts (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			host TEXT NOT NULL,
			port INTEGER NOT NULL DEFAULT 22,
			key_type TEXT NOT NULL DEFAULT '',
			fingerprint_sha256 TEXT NOT NULL,
			first_seen_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(host, port, key_type)
		)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV72 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV73 — Phase 7.5 (Maestro integration): mission-scoped multi-use
// grants. The human pre-authorizes a capability (e.g. workspaces.merge) for a
// mission with a bounded use count and TTL; the coordinator spends the uses
// through the conversational merge gate instead of a per-command approval
// token. "Pré-grant por missão" is the locked-in default; per-step negotiation
// happens by granting fewer uses.
func migrateV73(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS mission_grants (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			mission_id INTEGER NOT NULL REFERENCES missions(id) ON DELETE CASCADE,
			capability TEXT NOT NULL CHECK(length(capability) BETWEEN 1 AND 200),
			uses_remaining INTEGER NOT NULL CHECK(uses_remaining >= 0),
			expires_at TIMESTAMP NOT NULL,
			granted_by TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_mission_grants_mission ON mission_grants(mission_id, capability)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV73 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV74 — retires the mission concept (Maestro phases 7.1–7.6). The
// registry was never adopted: goals lived in a coordinator session's prompt, no
// watchdog guaranteed progress, and the human-facing controls (grants, budgets)
// never reached the UI. The coordinator tier itself stays — electing a lease and
// spawning/steering group workers works without a mission wrapper.
//
// V71/V73 are left untouched (migrations are additive by contract); this drops
// what they created. temp_documents.mission_id (V69) survives as a vestigial
// nullable column: dropping it would rewrite the table for no gain and nothing
// writes it anymore.
func migrateV74(tx *sqlx.Tx) error {
	stmts := []string{
		`DROP TABLE IF EXISTS mission_grants`,
		`DROP TABLE IF EXISTS mission_workers`,
		`DROP TABLE IF EXISTS missions`,
		// The built-in coordinator playbook skill went with it. Deleting the row
		// is what removes the materialized copy from every synced project (the
		// config syncer prunes skill directories with no DB row).
		`DELETE FROM skills WHERE name = 'mission-coordinator'`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV74 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV75 — lets one global MCP server serve hosts with different operating
// systems. The stored command is a single absolute path, so a fleet mixing a
// Linux host with a Windows one could only ever satisfy one of them: the
// Windows sessions inherited the Linux path and died with "o sistema não pode
// encontrar o caminho especificado" (os error 3).
//
// The Windows columns are optional. Empty means "no variant", and the config
// syncer keeps writing the primary command for every host, which is the
// behavior every existing row already has.
func migrateV75(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE mcp_servers ADD COLUMN command_windows TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE mcp_servers ADD COLUMN args_windows TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE mcp_servers ADD COLUMN env_windows TEXT NOT NULL DEFAULT ''`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV75 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV76(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE sessions ADD COLUMN error_reason TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN last_output TEXT NOT NULL DEFAULT ''`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV76 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV77 — lets automation.commands.get find a command by the envelope's
// command_id, and report which capability it ran, without parsing the stored
// response. Rows from before this migration keep empty values and are still
// found by idempotency_key.
func migrateV77(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE automation_commands ADD COLUMN command_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE automation_commands ADD COLUMN capability TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_automation_commands_client_command ON automation_commands(client_id, command_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV77 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

func migrateV78(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS session_restart_state (
			session_id     TEXT PRIMARY KEY,
			turn_open      INTEGER NOT NULL DEFAULT 0,
			turn_since     TIMESTAMP,
			turn_reason    TEXT NOT NULL DEFAULT '',
			awaiting_input INTEGER NOT NULL DEFAULT 0,
			updated_at     TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV78 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV79 — retires the Maestro coordinator tier (session-elected
// coordinator, start_worker/send_to_worker, milestone reports) and workspace
// merge. None of it was ever used in production: no lease was ever written to
// the blackboard and every structured report is a system lifecycle report.
//
// Deleting the session-report skill row is what removes its materialized copy
// from every synced project (the config syncer prunes skill directories with no
// DB row). The blackboard keys are the tier's own: the group lease and the
// start_worker idempotency fences. V70's milestone columns on
// structured_session_reports stay (additive contract; nothing writes them).
func migrateV79(tx *sqlx.Tx) error {
	stmts := []string{
		`DELETE FROM project_skill_config WHERE skill_id IN (SELECT id FROM skills WHERE name = 'session-report')`,
		`DELETE FROM skill_versions WHERE skill_id IN (SELECT id FROM skills WHERE name = 'session-report')`,
		`DELETE FROM skills WHERE name = 'session-report'`,
		`DELETE FROM blackboard_entries WHERE scope_type = 'group' AND (key = 'coordinator-lease' OR key LIKE 'spawn:%')`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV79 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV80 — sessions always run an explicit model and effort. The row keeps
// where each came from (request, session, project, global) and the effort the
// runtime itself reported; model already holds the runtime-reported model.
// Older rows keep empty values: they ran before resolution existed.
func migrateV80(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE sessions ADD COLUMN effective_effort TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN model_source TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE sessions ADD COLUMN effort_source TEXT NOT NULL DEFAULT ''`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV80 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV81 adds HTML artifacts: a self-contained interactive HTML document an
// agent publishes into the database (never into the project directory). An
// artifact keeps every published version; annotations are the user's notes on
// a text range or element of one version, which the agent reads and resolves.
// Only new tables are created, so a binary from before V81 never reads them.
func migrateV81(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS artifacts (
			id TEXT PRIMARY KEY,
			project_id INTEGER,
			session_id TEXT NOT NULL DEFAULT '',
			task_id INTEGER,
			conversation_id INTEGER,
			title TEXT NOT NULL DEFAULT '',
			summary TEXT NOT NULL DEFAULT '',
			current_version INTEGER NOT NULL DEFAULT 1,
			status TEXT NOT NULL DEFAULT 'active',
			created_by TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_artifacts_project ON artifacts(project_id)`,
		`CREATE INDEX IF NOT EXISTS idx_artifacts_session ON artifacts(session_id)`,
		`CREATE INDEX IF NOT EXISTS idx_artifacts_task ON artifacts(task_id)`,
		`CREATE TABLE IF NOT EXISTS artifact_versions (
			artifact_id TEXT NOT NULL,
			version INTEGER NOT NULL,
			content TEXT NOT NULL,
			size_bytes INTEGER NOT NULL DEFAULT 0,
			sha256 TEXT NOT NULL DEFAULT '',
			change_note TEXT NOT NULL DEFAULT '',
			created_by TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (artifact_id, version)
		)`,
		`CREATE TABLE IF NOT EXISTS artifact_annotations (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			artifact_id TEXT NOT NULL,
			version INTEGER NOT NULL,
			anchor_json TEXT NOT NULL DEFAULT '{}',
			quote TEXT NOT NULL DEFAULT '',
			body TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'open',
			resolution_note TEXT NOT NULL DEFAULT '',
			resolved_by TEXT NOT NULL DEFAULT '',
			resolved_at TIMESTAMP,
			created_by TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_artifact_annotations_artifact ON artifact_annotations(artifact_id, status)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV81 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// artifactToolsFollowing maps each Docs tool to the HTML artifact tools that an
// allowlist granting it should also grant: publishing follows create_document,
// reading follows read_document.
var artifactToolsFollowing = map[string][]string{
	"create_document": {"create_artifact", "update_artifact", "resolve_artifact_annotation"},
	"read_document":   {"read_artifact", "list_artifacts", "list_artifact_annotations"},
}

// extendToolPolicyWithArtifactTools returns the policy JSON with the artifact
// tools added to its allowlist, and whether anything changed. Only policies
// that work as an allowlist are touched ("deny_all", or "custom" with a
// non-empty allowed list); a policy that allows everything by default already
// allows the new tools, and its denied list is left alone. Tool names are
// matched with or without the "openpoet_" prefix (session policies use it,
// chat policies do not), and the added names follow the same form. Every other
// field of the policy is preserved as it is.
func extendToolPolicyWithArtifactTools(policyJSON string) (string, bool) {
	var policy map[string]json.RawMessage
	if json.Unmarshal([]byte(policyJSON), &policy) != nil {
		return policyJSON, false
	}
	var mode string
	_ = json.Unmarshal(policy["mode"], &mode)
	var allowed []string
	if json.Unmarshal(policy["allowed"], &allowed) != nil {
		return policyJSON, false
	}
	if mode != "deny_all" && !(mode == "custom" && len(allowed) > 0) {
		return policyJSON, false
	}
	present := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		present[name] = true
	}
	changed := false
	for _, prefix := range []string{"openpoet_", ""} {
		for _, docTool := range []string{"create_document", "read_document"} {
			if !present[prefix+docTool] {
				continue
			}
			for _, artifactTool := range artifactToolsFollowing[docTool] {
				if name := prefix + artifactTool; !present[name] {
					allowed = append(allowed, name)
					present[name] = true
					changed = true
				}
			}
		}
	}
	if !changed {
		return policyJSON, false
	}
	encoded, err := json.Marshal(allowed)
	if err != nil {
		return policyJSON, false
	}
	policy["allowed"] = encoded
	updated, err := json.Marshal(policy)
	if err != nil {
		return policyJSON, false
	}
	return string(updated), true
}

// migrateV82 makes the HTML artifact tools available wherever the Docs tools
// already are. A project, agent or global tool policy written as an allowlist
// names every tool it grants, so tools added later stay unavailable until the
// user finds and ticks them; here the policies that grant create_document /
// read_document get the matching artifact tools added. The user can still
// remove them in the tool policy settings afterwards.
func migrateV82(tx *sqlx.Tx) error {
	type target struct {
		selectSQL string
		updateSQL string
	}
	targets := []target{
		{`SELECT key AS id, value AS policy FROM settings WHERE key IN ('mcp_tool_policy_session', 'mcp_tool_policy_chat', 'mcp_tool_policy_http')`,
			`UPDATE settings SET value = ? WHERE key = ?`},
		{`SELECT CAST(id AS TEXT) AS id, tool_policy AS policy FROM projects WHERE tool_policy != ''`,
			`UPDATE projects SET tool_policy = ? WHERE id = ?`},
		{`SELECT CAST(id AS TEXT) AS id, tool_policy AS policy FROM ai_agents WHERE tool_policy != ''`,
			`UPDATE ai_agents SET tool_policy = ? WHERE id = ?`},
	}
	for _, t := range targets {
		var rows []struct {
			ID     string `db:"id"`
			Policy string `db:"policy"`
		}
		if err := tx.Select(&rows, t.selectSQL); err != nil {
			return fmt.Errorf("migrateV82 failed: %w\nSQL: %s", err, t.selectSQL)
		}
		for _, row := range rows {
			updated, changed := extendToolPolicyWithArtifactTools(row.Policy)
			if !changed {
				continue
			}
			if _, err := tx.Exec(t.updateSQL, updated, row.ID); err != nil {
				return fmt.Errorf("migrateV82 failed: %w\nSQL: %s", err, t.updateSQL)
			}
		}
	}
	return nil
}

// linkToolFollowing maps the reading tools to get_link: an allowlist that lets
// an agent read Docs or artifacts also lets it ask for their link.
var linkToolFollowing = map[string][]string{
	"read_document": {"get_link"},
	"read_artifact": {"get_link"},
}

// extendToolPolicyAllowlist returns the policy JSON with, for every tool of
// following that its allowlist grants, the tools that follow it added, and
// whether anything changed. Only policies that work as an allowlist are
// touched ("deny_all", or "custom" with a non-empty allowed list); a policy
// that allows everything by default already allows the new tools, and its
// denied list is left alone. Tool names are matched with or without the
// "openpoet_" prefix (session policies use it, chat policies do not), and the
// added names follow the same form. Every other field is preserved.
func extendToolPolicyAllowlist(policyJSON string, following map[string][]string) (string, bool) {
	var policy map[string]json.RawMessage
	if json.Unmarshal([]byte(policyJSON), &policy) != nil {
		return policyJSON, false
	}
	var mode string
	_ = json.Unmarshal(policy["mode"], &mode)
	var allowed []string
	if json.Unmarshal(policy["allowed"], &allowed) != nil {
		return policyJSON, false
	}
	if mode != "deny_all" && !(mode == "custom" && len(allowed) > 0) {
		return policyJSON, false
	}
	present := make(map[string]bool, len(allowed))
	for _, name := range allowed {
		present[name] = true
	}
	granting := make([]string, 0, len(following))
	for name := range following {
		granting = append(granting, name)
	}
	sort.Strings(granting) // the order of the added names does not depend on map iteration
	changed := false
	for _, prefix := range []string{"openpoet_", ""} {
		for _, grantingTool := range granting {
			if !present[prefix+grantingTool] {
				continue
			}
			for _, followingTool := range following[grantingTool] {
				if name := prefix + followingTool; !present[name] {
					allowed = append(allowed, name)
					present[name] = true
					changed = true
				}
			}
		}
	}
	if !changed {
		return policyJSON, false
	}
	encoded, err := json.Marshal(allowed)
	if err != nil {
		return policyJSON, false
	}
	policy["allowed"] = encoded
	updated, err := json.Marshal(policy)
	if err != nil {
		return policyJSON, false
	}
	return string(updated), true
}

// migrateV83 makes get_link available wherever reading Docs or artifacts
// already is, for the same reason as V82: an allowlist names every tool it
// grants, so a tool added later stays unavailable until the user ticks it.
func migrateV83(tx *sqlx.Tx) error {
	targets := []struct{ selectSQL, updateSQL string }{
		{`SELECT key AS id, value AS policy FROM settings WHERE key IN ('mcp_tool_policy_session', 'mcp_tool_policy_chat', 'mcp_tool_policy_http')`,
			`UPDATE settings SET value = ? WHERE key = ?`},
		{`SELECT CAST(id AS TEXT) AS id, tool_policy AS policy FROM projects WHERE tool_policy != ''`,
			`UPDATE projects SET tool_policy = ? WHERE id = ?`},
		{`SELECT CAST(id AS TEXT) AS id, tool_policy AS policy FROM ai_agents WHERE tool_policy != ''`,
			`UPDATE ai_agents SET tool_policy = ? WHERE id = ?`},
	}
	for _, t := range targets {
		var rows []struct {
			ID     string `db:"id"`
			Policy string `db:"policy"`
		}
		if err := tx.Select(&rows, t.selectSQL); err != nil {
			return fmt.Errorf("migrateV83 failed: %w\nSQL: %s", err, t.selectSQL)
		}
		for _, row := range rows {
			updated, changed := extendToolPolicyAllowlist(row.Policy, linkToolFollowing)
			if !changed {
				continue
			}
			if _, err := tx.Exec(t.updateSQL, updated, row.ID); err != nil {
				return fmt.Errorf("migrateV83 failed: %w\nSQL: %s", err, t.updateSQL)
			}
		}
	}
	return nil
}

// migrateV84 lets an artifact ask the reader questions. A version declares its
// questions (artifact_questions), and each answer is an annotation of kind
// "answer" naming the question it answers. The partial unique index is what
// makes an answer replaceable instead of piling up: a question of an artifact
// has at most one open answer.
//
// The columns are added with defaults, and every reader of artifact_annotations
// names its columns, so a binary from before this migration keeps working on
// the migrated table (it sees an answer as a note without an anchor).
func migrateV84(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS artifact_questions (
			artifact_id TEXT NOT NULL,
			version INTEGER NOT NULL,
			position INTEGER NOT NULL DEFAULT 0,
			question_id TEXT NOT NULL,
			type TEXT NOT NULL DEFAULT 'single',
			prompt TEXT NOT NULL DEFAULT '',
			options_json TEXT NOT NULL DEFAULT '[]',
			allow_comment INTEGER NOT NULL DEFAULT 1,
			PRIMARY KEY (artifact_id, version, question_id)
		)`,
		`ALTER TABLE artifact_annotations ADD COLUMN kind TEXT NOT NULL DEFAULT 'note'`,
		`ALTER TABLE artifact_annotations ADD COLUMN question_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE artifact_annotations ADD COLUMN answer_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE artifact_annotations ADD COLUMN updated_at TIMESTAMP`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_artifact_annotations_open_answer
			ON artifact_annotations(artifact_id, question_id) WHERE kind = 'answer' AND status = 'open'`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV84 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// patchToolFollowing maps update_artifact to patch_artifact: an allowlist that
// lets an agent publish a new version also lets it publish one as a patch.
var patchToolFollowing = map[string][]string{
	"update_artifact": {"patch_artifact"},
}

// migrateV85 makes patch_artifact available wherever update_artifact already
// is, for the same reason as V82 and V83: an allowlist names every tool it
// grants, so a tool added later stays unavailable until the user ticks it. It
// changes stored policies only; the schema is the same as in V84.
func migrateV85(tx *sqlx.Tx) error {
	targets := []struct{ selectSQL, updateSQL string }{
		{`SELECT key AS id, value AS policy FROM settings WHERE key IN ('mcp_tool_policy_session', 'mcp_tool_policy_chat', 'mcp_tool_policy_http')`,
			`UPDATE settings SET value = ? WHERE key = ?`},
		{`SELECT CAST(id AS TEXT) AS id, tool_policy AS policy FROM projects WHERE tool_policy != ''`,
			`UPDATE projects SET tool_policy = ? WHERE id = ?`},
		{`SELECT CAST(id AS TEXT) AS id, tool_policy AS policy FROM ai_agents WHERE tool_policy != ''`,
			`UPDATE ai_agents SET tool_policy = ? WHERE id = ?`},
	}
	for _, t := range targets {
		var rows []struct {
			ID     string `db:"id"`
			Policy string `db:"policy"`
		}
		if err := tx.Select(&rows, t.selectSQL); err != nil {
			return fmt.Errorf("migrateV85 failed: %w\nSQL: %s", err, t.selectSQL)
		}
		for _, row := range rows {
			updated, changed := extendToolPolicyAllowlist(row.Policy, patchToolFollowing)
			if !changed {
				continue
			}
			if _, err := tx.Exec(t.updateSQL, updated, row.ID); err != nil {
				return fmt.Errorf("migrateV85 failed: %w\nSQL: %s", err, t.updateSQL)
			}
		}
	}
	return nil
}

// migrateV86 records "Send to agent" on the annotations it announced: when the
// session was told about an annotation, and which session that was. Until now
// the press left no trace, so the viewer could not tell a note the agent had
// been told about from one it had not.
//
// Both columns are added with defaults and every reader of artifact_annotations
// names its columns, so a binary from before this migration keeps working on
// the migrated table.
func migrateV86(tx *sqlx.Tx) error {
	stmts := []string{
		`ALTER TABLE artifact_annotations ADD COLUMN sent_at TIMESTAMP`,
		`ALTER TABLE artifact_annotations ADD COLUMN sent_session_id TEXT NOT NULL DEFAULT ''`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV86 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// migrateV87 records the format of each artifact version: "html" (a complete
// HTML document, what every version was until now) or "markdown" (the markdown
// source, rendered into a page when the version is shown).
//
// The column is added with a default and every reader of artifact_versions
// names its columns, so a binary from before this migration keeps working on
// the migrated table. The ALTER is skipped when the column is already there, so
// running the migration again (after schema_version was set back by hand) does
// not fail.
func migrateV87(tx *sqlx.Tx) error {
	var present int
	if err := tx.Get(&present, `SELECT COUNT(*) FROM pragma_table_info('artifact_versions') WHERE name = 'format'`); err != nil {
		return fmt.Errorf("migrateV87 failed: %w", err)
	}
	if present > 0 {
		return nil
	}
	const stmt = `ALTER TABLE artifact_versions ADD COLUMN format TEXT NOT NULL DEFAULT 'html'`
	if _, err := tx.Exec(stmt); err != nil {
		return fmt.Errorf("migrateV87 failed: %w\nSQL: %s", err, stmt)
	}
	return nil
}

// migrateV88 gives artifacts what the Docs table (temp_documents) carried
// besides documents, so proposals and verification documents can be artifacts:
//
//   - artifact_reviews: an artifact that waits for the user's decision. kind
//     says what is decided (a task's verification, or a memory, task, skill or
//     tool proposal of the chat assistant), status is pending, approved or
//     rejected, message_id is the chat message a proposal belongs to, and
//     feedback_ack records that the assistant was told about the decision. An
//     artifact with no row here is a plain document.
//   - artifact_legacy_docs: for each Doc copied into an artifact, the artifact
//     its id now stands for, so /app/doc/<id> links and stored ids keep
//     working.
//   - ai_chat_file_cards: the "file" cards a chat message shows. They were
//     rows of temp_documents and are not documents.
//
// Only tables and indexes are added, all with IF NOT EXISTS, so a binary from
// before this migration is unaffected and the migration can run again.
func migrateV88(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS artifact_reviews (
			artifact_id  TEXT PRIMARY KEY,
			kind         TEXT NOT NULL,
			status       TEXT NOT NULL DEFAULT 'pending',
			message_id   INTEGER NOT NULL DEFAULT 0,
			feedback_ack INTEGER NOT NULL DEFAULT 0,
			decided_at   TIMESTAMP,
			created_at   TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE IF NOT EXISTS artifact_legacy_docs (
			doc_id      TEXT PRIMARY KEY,
			artifact_id TEXT NOT NULL,
			migrated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_artifact_legacy_docs_artifact ON artifact_legacy_docs(artifact_id)`,
		`CREATE TABLE IF NOT EXISTS ai_chat_file_cards (
			id              TEXT PRIMARY KEY,
			conversation_id INTEGER NOT NULL,
			message_id      INTEGER NOT NULL DEFAULT 0,
			project_id      INTEGER NOT NULL DEFAULT 0,
			path            TEXT NOT NULL,
			created_at      TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_ai_chat_file_cards_conversation ON ai_chat_file_cards(conversation_id)`,
		`CREATE INDEX IF NOT EXISTS idx_artifacts_conversation ON artifacts(conversation_id)`,
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s); err != nil {
			return fmt.Errorf("migrateV88 failed: %w\nSQL: %s", err, s)
		}
	}
	return nil
}

// retiredDocToolsFollowing maps each retired Docs tool to the artifact tools
// that do its job now: an allowlist that let an agent create or read documents
// keeps letting it.
var retiredDocToolsFollowing = map[string][]string{
	"create_document": {"create_artifact", "update_artifact", "patch_artifact", "resolve_artifact_annotation"},
	"read_document":   {"read_artifact", "list_artifacts", "list_artifact_annotations", "get_link"},
}

// migrateV89 goes with the retirement of the Docs tools (create_document and
// read_document are no longer listed to any agent). An allowlist names every
// tool it grants, so one that granted the Docs tools would leave its agents
// with no way to create or read a document. V82, V83 and V85 already added the
// artifact tools to the allowlists that existed then; this covers the ones
// written or edited since. The retired names stay in the allowlist: a caller
// that still names a retired tool is answered, under the same policy.
//
// Only data is changed, and adding a name that is already there changes
// nothing, so the migration can run again.
func migrateV89(tx *sqlx.Tx) error {
	targets := []struct{ selectSQL, updateSQL string }{
		{`SELECT key AS id, value AS policy FROM settings WHERE key IN ('mcp_tool_policy_session', 'mcp_tool_policy_chat', 'mcp_tool_policy_http')`,
			`UPDATE settings SET value = ? WHERE key = ?`},
		{`SELECT CAST(id AS TEXT) AS id, tool_policy AS policy FROM projects WHERE tool_policy != ''`,
			`UPDATE projects SET tool_policy = ? WHERE id = ?`},
		{`SELECT CAST(id AS TEXT) AS id, tool_policy AS policy FROM ai_agents WHERE tool_policy != ''`,
			`UPDATE ai_agents SET tool_policy = ? WHERE id = ?`},
	}
	for _, t := range targets {
		var rows []struct {
			ID     string `db:"id"`
			Policy string `db:"policy"`
		}
		if err := tx.Select(&rows, t.selectSQL); err != nil {
			return fmt.Errorf("migrateV89 failed: %w\nSQL: %s", err, t.selectSQL)
		}
		for _, row := range rows {
			updated, changed := extendToolPolicyAllowlist(row.Policy, retiredDocToolsFollowing)
			if !changed {
				continue
			}
			if _, err := tx.Exec(t.updateSQL, updated, row.ID); err != nil {
				return fmt.Errorf("migrateV89 failed: %w\nSQL: %s", err, t.updateSQL)
			}
		}
	}
	return nil
}

// migrateV90 creates devbox_port_publications: one row per port an agent
// published from its devbox container (see internal/devboxpublish). app is the
// published name; host_port is the loopback relay port, unique across rows.
// A new table only: binaries older than v90 never read it.
func migrateV90(tx *sqlx.Tx) error {
	const stmt = `CREATE TABLE IF NOT EXISTS devbox_port_publications (
		app TEXT PRIMARY KEY,
		container TEXT NOT NULL,
		project_id INTEGER NOT NULL DEFAULT 0,
		session_id TEXT NOT NULL DEFAULT '',
		container_port INTEGER NOT NULL CHECK(container_port BETWEEN 1 AND 65535),
		host_port INTEGER NOT NULL UNIQUE CHECK(host_port BETWEEN 1 AND 65535),
		mode TEXT NOT NULL CHECK(mode IN ('ip', 'exec')),
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`
	if _, err := tx.Exec(stmt); err != nil {
		return fmt.Errorf("migrateV90 failed: %w\nSQL: %s", err, stmt)
	}
	return nil
}

func migrateV91(tx *sqlx.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS decision_cards (
			id TEXT PRIMARY KEY,
			number INTEGER NOT NULL UNIQUE,
			owner_type TEXT NOT NULL CHECK(owner_type IN ('automation_client', 'session', 'user')),
			owner_id TEXT NOT NULL,
			owner_agent TEXT NOT NULL DEFAULT '',
			project_id INTEGER REFERENCES projects(id) ON DELETE SET NULL,
			front TEXT NOT NULL DEFAULT '',
			question TEXT NOT NULL,
			context TEXT NOT NULL,
			kind TEXT NOT NULL CHECK(kind IN ('choice', 'yes_no', 'open', 'read')),
			options_json TEXT NOT NULL DEFAULT '[]' CHECK(json_valid(options_json)),
			recommended TEXT NOT NULL DEFAULT '',
			link_url TEXT NOT NULL DEFAULT '',
			artifact_id TEXT NOT NULL DEFAULT '',
			read_minutes INTEGER NOT NULL DEFAULT 0,
			urgency TEXT NOT NULL CHECK(urgency IN ('now', 'today', 'week', 'whenever')),
			effort TEXT NOT NULL CHECK(effort IN ('quick', 'medium', 'long')),
			due_at TIMESTAMP,
			blocks TEXT NOT NULL DEFAULT '',
			authorizes TEXT NOT NULL DEFAULT '',
			origin_ref TEXT NOT NULL DEFAULT '',
			dedupe_key TEXT NOT NULL DEFAULT '',
			source TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL CHECK(status IN ('queued', 'on_desk', 'snoozed', 'answered', 'cancelled')),
			queued_at TIMESTAMP NOT NULL,
			snoozed_until TIMESTAMP,
			presented_at TIMESTAMP,
			presented_via TEXT NOT NULL DEFAULT '',
			cancel_reason TEXT NOT NULL DEFAULT '',
			version INTEGER NOT NULL DEFAULT 1,
			created_by TEXT NOT NULL DEFAULT '',
			created_at TIMESTAMP NOT NULL,
			updated_at TIMESTAMP NOT NULL,
			closed_at TIMESTAMP
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS ux_decision_cards_dedupe
			ON decision_cards(owner_type, owner_id, dedupe_key)
			WHERE dedupe_key <> '' AND status IN ('queued', 'on_desk', 'snoozed')`,
		`CREATE UNIQUE INDEX IF NOT EXISTS ux_decision_cards_desk ON decision_cards(status) WHERE status = 'on_desk'`,
		`CREATE INDEX IF NOT EXISTS ix_decision_cards_status ON decision_cards(status, urgency)`,
		`CREATE INDEX IF NOT EXISTS ix_decision_cards_owner ON decision_cards(owner_type, owner_id, status)`,
		`CREATE INDEX IF NOT EXISTS ix_decision_cards_origin ON decision_cards(origin_ref)`,
		`CREATE TABLE IF NOT EXISTS decision_card_answers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			card_id TEXT NOT NULL REFERENCES decision_cards(id) ON DELETE CASCADE,
			kind TEXT NOT NULL CHECK(kind IN ('answer', 'complement')),
			option_id TEXT NOT NULL DEFAULT '',
			option_label TEXT NOT NULL DEFAULT '',
			text TEXT NOT NULL DEFAULT '',
			from_audio INTEGER NOT NULL DEFAULT 0,
			channel TEXT NOT NULL,
			answered_by TEXT NOT NULL,
			created_at TIMESTAMP NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS ix_decision_card_answers_card ON decision_card_answers(card_id, id)`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("migrateV91 failed: %w\nSQL: %s", err, stmt)
		}
	}
	return nil
}

// decisionCardV92Columns are the columns migrateV92 adds to decision_cards.
// Every one has a default and every reader of decision_cards names its
// columns, so a binary from before this migration keeps working on the
// migrated table.
var decisionCardV92Columns = []struct{ name, definition string }{
	{"context_request", "TEXT NOT NULL DEFAULT ''"},
	{"context_request_from_audio", "INTEGER NOT NULL DEFAULT 0"},
	{"context_request_channel", "TEXT NOT NULL DEFAULT ''"},
	{"context_requested_by", "TEXT NOT NULL DEFAULT ''"},
	{"context_requested_at", "TIMESTAMP"},
	{"context_request_count", "INTEGER NOT NULL DEFAULT 0"},
	{"context_delivery", "TEXT NOT NULL DEFAULT ''"},
	{"context_received_at", "TIMESTAMP"},
	{"context_return_by", "TIMESTAMP"},
	{"context_reply", "TEXT NOT NULL DEFAULT ''"},
	{"context_returned_at", "TIMESTAMP"},
	{"context_return_reason", "TEXT NOT NULL DEFAULT ''"},
	{"context_requestable", "INTEGER NOT NULL DEFAULT 1"},
	{"skip_count", "INTEGER NOT NULL DEFAULT 0"},
	{"skipped_at", "TIMESTAMP"},
	{"skip_hold", "INTEGER NOT NULL DEFAULT 0"},
	{"important", "INTEGER NOT NULL DEFAULT 0"},
}

// migrateV92 adds the context request, skip and important columns to
// decision_cards. A column already there is skipped, so running the
// migration again (after schema_version was set back by hand) does not fail.
func migrateV92(tx *sqlx.Tx) error {
	for _, column := range decisionCardV92Columns {
		var present int
		if err := tx.Get(&present, `SELECT COUNT(*) FROM pragma_table_info('decision_cards') WHERE name = ?`, column.name); err != nil {
			return fmt.Errorf("migrateV92 failed: %w", err)
		}
		if present > 0 {
			continue
		}
		stmt := `ALTER TABLE decision_cards ADD COLUMN ` + column.name + ` ` + column.definition
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("migrateV92 failed: %w\nSQL: %s", err, stmt)
		}
	}
	return nil
}

// migrateV93 adds the status a question declares: "open" (waits for the
// person), "deferred" or "decided" (recorded in the document, waits for
// nobody). The column is additive with a default, so a binary rolled back
// keeps inserting and reading questions (it lists its columns explicitly).
func migrateV93(tx *sqlx.Tx) error {
	var present int
	if err := tx.Get(&present, `SELECT COUNT(*) FROM pragma_table_info('artifact_questions') WHERE name = 'status'`); err != nil {
		return fmt.Errorf("migrateV93 failed: %w", err)
	}
	if present > 0 {
		return nil
	}
	if _, err := tx.Exec(`ALTER TABLE artifact_questions ADD COLUMN status TEXT NOT NULL DEFAULT 'open'`); err != nil {
		return fmt.Errorf("migrateV93 failed: %w", err)
	}
	return nil
}

// migrateV94 adds the dq/1 source tables: devices paired with the DeciQueue
// app (only the SHA-256 of each credential is kept), single-use pairing codes
// (hashed too) and the ledger that makes a repeated op_id return the first
// result instead of acting twice.
func migrateV94(tx *sqlx.Tx) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS dq_devices (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			platform TEXT NOT NULL DEFAULT '',
			credential_hash TEXT NOT NULL UNIQUE,
			scopes TEXT NOT NULL DEFAULT '[]',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			last_seen_at DATETIME,
			revoked_at DATETIME
		)`,
		`CREATE TABLE IF NOT EXISTS dq_pair_codes (
			code_hash TEXT PRIMARY KEY,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			expires_at DATETIME NOT NULL,
			used_at DATETIME,
			device_id TEXT
		)`,
		`CREATE TABLE IF NOT EXISTS dq_ops (
			op_id TEXT PRIMARY KEY,
			device_id TEXT NOT NULL,
			card_id TEXT NOT NULL,
			action TEXT NOT NULL,
			status INTEGER NOT NULL DEFAULT 0,
			response TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_dq_ops_created ON dq_ops(created_at)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrateV94 failed: %w", err)
		}
	}
	return nil
}

// migrateV95 adds named browser profiles. A project lists the browser
// accounts its sessions may drive (e.g. "personal", "work"); each enabled
// profile is injected as its own Playwright MCP server. extension_token holds
// a secretvalue envelope, never plaintext.
func migrateV95(tx *sqlx.Tx) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS browser_profiles (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
			name TEXT NOT NULL,
			mode TEXT NOT NULL DEFAULT 'dedicated',
			browser TEXT NOT NULL DEFAULT 'chrome',
			user_data_dir TEXT NOT NULL DEFAULT '',
			extension_token TEXT NOT NULL DEFAULT '',
			enabled INTEGER NOT NULL DEFAULT 1,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(project_id, name)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_browser_profiles_project ON browser_profiles(project_id)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrateV95 failed: %w", err)
		}
	}
	return nil
}

// migrateV96 adds dq/1 pairing by a code the app shows (spec §3.1): the app
// starts a request and polls it with a secret device code (only its SHA-256
// is kept); the owner approves it by typing the short user code in Settings.
func migrateV96(tx *sqlx.Tx) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS dq_pair_requests (
			id TEXT PRIMARY KEY,
			device_code_hash TEXT NOT NULL UNIQUE,
			user_code TEXT NOT NULL,
			device_name TEXT NOT NULL,
			platform TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			expires_at DATETIME NOT NULL,
			approved_at DATETIME,
			delivered_at DATETIME,
			device_id TEXT
		)`,
		`CREATE INDEX IF NOT EXISTS idx_dq_pair_requests_user_code ON dq_pair_requests(user_code)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrateV96 failed: %w", err)
		}
	}
	return nil
}

// migrateV97 adds OpenPoet's side of the DeciQueue contract v1: each
// connection the person made by pasting the app's link (the key and the relay
// token are kept in a secretvalue envelope) and the version of every card
// already sent to it, so only changes travel.
func migrateV97(tx *sqlx.Tx) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS deciqueue_connections (
			id TEXT PRIMARY KEY,
			relay TEXT NOT NULL,
			mailbox TEXT NOT NULL,
			secret TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			last_seq INTEGER NOT NULL DEFAULT 0,
			queue_digest TEXT NOT NULL DEFAULT '',
			last_error TEXT NOT NULL DEFAULT '',
			last_contact_at DATETIME,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			ended_at DATETIME,
			UNIQUE(relay, mailbox)
		)`,
		`CREATE TABLE IF NOT EXISTS deciqueue_sent (
			connection_id TEXT NOT NULL,
			card_id TEXT NOT NULL,
			version INTEGER NOT NULL,
			gone INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (connection_id, card_id)
		)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrateV97 failed: %w", err)
		}
	}
	return nil
}

// migrateV98 lets a browser profile serve every project on its project's
// host (a browser and its extension belong to the machine, not to one
// project), and records which profile a project uses by default: that one is
// also injected as the plain "playwright" server, shadowing a host-level
// server of the same name.
func migrateV98(tx *sqlx.Tx) error {
	statements := []string{
		`ALTER TABLE browser_profiles ADD COLUMN shared INTEGER NOT NULL DEFAULT 0`,
		`CREATE TABLE IF NOT EXISTS project_browser_settings (
			project_id INTEGER PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
			default_profile TEXT NOT NULL DEFAULT '',
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrateV98 failed: %w", err)
		}
	}
	return nil
}

// migrateV99 records, for an extension profile, which profile directory of
// the user's browser to connect to ("Profile 1"): without it the Playwright
// MCP server picks the last used profile that has the extension.
func migrateV99(tx *sqlx.Tx) error {
	if _, err := tx.Exec(`ALTER TABLE browser_profiles ADD COLUMN profile_dir_name TEXT NOT NULL DEFAULT ''`); err != nil {
		return fmt.Errorf("migrateV99 failed: %w", err)
	}
	return nil
}

// migrateV100 adds where a decision card comes from. decision_agent_names
// holds the name shown for each agent of an automation client (seeded from the
// agent's slug, editable); decision_card_origins keeps, per card, the origin
// line the client sent and a copy of the origin last derived, for when the
// session behind it is gone. Both are new tables: older binaries never read
// them.
func migrateV100(tx *sqlx.Tx) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS decision_agent_names (
			owner_id TEXT NOT NULL,
			slug TEXT NOT NULL,
			display_name TEXT NOT NULL,
			edited INTEGER NOT NULL DEFAULT 0,
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
			PRIMARY KEY (owner_id, slug)
		)`,
		`CREATE TABLE IF NOT EXISTS decision_card_origins (
			card_id TEXT PRIMARY KEY REFERENCES decision_cards(id) ON DELETE CASCADE,
			label TEXT NOT NULL DEFAULT '',
			project TEXT NOT NULL DEFAULT '',
			session TEXT NOT NULL DEFAULT '',
			task TEXT NOT NULL DEFAULT '',
			artifact TEXT NOT NULL DEFAULT '',
			session_id TEXT NOT NULL DEFAULT '',
			updated_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
	}
	for _, statement := range statements {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrateV100 failed: %w", err)
		}
	}
	return nil
}

// migrateV101 adds two columns to decision_cards. declined marks a card the
// person deleted without answering: it stays status 'cancelled' in the table
// (the CHECK on status would need a rebuild, and dropping the table cascades
// to the answers) and is shown as status declined. allow_custom_answer is 0
// only for a strict choice; every existing card takes free text. The card
// queries name their columns, so an older binary keeps working.
func migrateV101(tx *sqlx.Tx) error {
	for _, statement := range []string{
		`ALTER TABLE decision_cards ADD COLUMN declined INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE decision_cards ADD COLUMN allow_custom_answer INTEGER NOT NULL DEFAULT 1`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrateV101 failed: %w", err)
		}
	}
	return nil
}

// migrateV102 adds the options a declared question recommends. The column is
// additive with a default, and the question queries name their columns, so
// a binary rolled back keeps inserting and reading questions.
func migrateV102(tx *sqlx.Tx) error {
	var present int
	if err := tx.Get(&present, `SELECT COUNT(*) FROM pragma_table_info('artifact_questions') WHERE name = 'recommended_json'`); err != nil {
		return fmt.Errorf("migrateV102 failed: %w", err)
	}
	if present > 0 {
		return nil
	}
	if _, err := tx.Exec(`ALTER TABLE artifact_questions ADD COLUMN recommended_json TEXT NOT NULL DEFAULT '[]'`); err != nil {
		return fmt.Errorf("migrateV102 failed: %w", err)
	}
	return nil
}

// migrateV103 cancels the open decision cards made from session prompts that
// are not the person's decision. Those prompts are the session operator's to
// answer and no longer become cards. A card made from a parked hook keeps its
// tool in authorizes ("only this call of <tool>"): only AskUserQuestion and
// ExitPlanMode stay; a card made from a terminal dialog (prompt:t_) never was
// the person's decision. Data only: the schema is unchanged.
func migrateV103(tx *sqlx.Tx) error {
	now := time.Now().UTC()
	_, err := tx.Exec(`UPDATE decision_cards
		SET status = 'cancelled',
			cancel_reason = 'a session permission or terminal prompt is answered by the session operator, not by a decision card',
			closed_at = ?, updated_at = ?, version = version + 1
		WHERE source = 'session_prompt'
			AND status IN ('queued', 'on_desk', 'snoozed')
			AND NOT (dedupe_key LIKE 'prompt:h\_%' ESCAPE '\'
				AND authorizes IN ('only this call of AskUserQuestion', 'only this call of ExitPlanMode'))`, now, now)
	if err != nil {
		return fmt.Errorf("migrateV103 failed: %w", err)
	}
	return nil
}

// SettingArtifactCardsSince is the setting with the time from which a
// published artifact version can get a new decision card.
const SettingArtifactCardsSince = "decisions_artifact_cards_since"

// migrateV104 adds the record of the versions published with text that reads as
// open decisions, because the publisher stated they were already made. It is a
// table of its own, so a binary rolled back is not affected by it. It also
// records when this version of the server started: the versions of artifacts
// published before then get no new decision card.
func migrateV104(tx *sqlx.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE IF NOT EXISTS artifact_decision_exemptions (
		artifact_id TEXT NOT NULL,
		version INTEGER NOT NULL,
		reason TEXT NOT NULL,
		decisions_json TEXT NOT NULL DEFAULT '[]',
		created_by TEXT NOT NULL DEFAULT '',
		created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
		PRIMARY KEY (artifact_id, version)
	)`); err != nil {
		return fmt.Errorf("migrateV104 failed: %w", err)
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO settings (key, value) VALUES (?, strftime('%Y-%m-%dT%H:%M:%SZ', 'now'))`, SettingArtifactCardsSince); err != nil {
		return fmt.Errorf("migrateV104 failed: %w", err)
	}
	return nil
}

// migrateV139 adds the record of every change to the scopes of an automation
// client. It has no foreign key: the record outlives the client. It is a table
// of its own, so a binary rolled back is not affected by it.
func migrateV139(tx *sqlx.Tx) error {
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS automation_client_scope_changes (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			client_id TEXT NOT NULL,
			client_name TEXT NOT NULL,
			actor_type TEXT NOT NULL,
			actor_id TEXT NOT NULL,
			actor_name TEXT NOT NULL DEFAULT '',
			scopes_before TEXT NOT NULL CHECK(json_valid(scopes_before)),
			scopes_after TEXT NOT NULL CHECK(json_valid(scopes_after)),
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE INDEX IF NOT EXISTS idx_automation_client_scope_changes_client
			ON automation_client_scope_changes(client_id, id)`,
	} {
		if _, err := tx.Exec(statement); err != nil {
			return fmt.Errorf("migrateV139 failed: %w", err)
		}
	}
	return nil
}
