package llm

import "encoding/json"

// ToolContext identifies where a tool is available.
type ToolContext string

const (
	ToolContextChat    ToolContext = "chat"    // AI chat assistant only
	ToolContextSession ToolContext = "session" // MCP session only
	ToolContextBoth    ToolContext = "both"    // Both chat and session
)

// ToolDef is the unified tool definition used across all paths.
// This is the SINGLE SOURCE OF TRUTH for all OpenPoet tools.
type ToolDef struct {
	Name           string              // Canonical name without prefix (e.g. "create_skill")
	MCPName        string              // Explicit MCP name (if empty, auto = "openpoet_" + Name)
	Description    string              // Default description
	MCPDescription string              // Override description for MCP context (if empty, uses Description)
	InputSchema    ToolDefinitionInput // Typed Go schema (single source of truth)
	Context        ToolContext         // Where this tool is available
	ChatOnly       bool                // If true, filtered out from MCP sessions (only available in MCP context "chat")
}

// MCPToolDef is the MCP protocol format with JSON raw schema.
type MCPToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// AllToolDefs returns the complete unified tool registry.
// All 37 tools are defined here — chat, session, and shared.
func AllToolDefs() []ToolDef {
	return []ToolDef{
		// ──── Shared tools (both chat + session) ────

		{
			Name:        "create_skill",
			Description: "Create a new skill in OpenPoet. Skills are markdown instructions synced to projects as .claude/skills/<name>/SKILL.md for Claude Code to follow.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"name":     {Type: "string", Description: "Unique name. MUST be lowercase with hyphens, no spaces (e.g. 'python-best-practices'). Max 64 chars."},
					"content":  {Type: "string", Description: "Markdown content with instructions. Do NOT include YAML frontmatter (---) — it is auto-generated."},
					"category": {Type: "string", Description: "Category label (e.g. coding, testing, deployment, documentation, workflow)"},
				},
				Required: []string{"name", "content"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "update_skill",
			Description: "Update an existing skill by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"id":       {Type: "string", Description: "The skill ID (number)"},
					"name":     {Type: "string", Description: "New name for the skill"},
					"content":  {Type: "string", Description: "New markdown content"},
					"category": {Type: "string", Description: "New category label"},
				},
				Required: []string{"id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "delete_skill",
			Description: "Delete a skill by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"id": {Type: "string", Description: "The skill ID (number)"},
				},
				Required: []string{"id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "get_skill",
			Description:    "Get the full content of a skill by ID. Returns name, content, category, and enabled status.",
			MCPDescription: "Get a skill's full content by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"id": {Type: "string", Description: "The skill ID (number)"},
				},
				Required: []string{"id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "list_skills",
			Description:    "List all skills in OpenPoet.",
			MCPDescription: "List all skills in OpenPoet. Skills are markdown instruction templates stored in the database.",
			InputSchema: ToolDefinitionInput{
				Type:       "object",
				Properties: map[string]ToolPropertySchema{},
			},
			Context: ToolContextBoth,
		},

		// ──── Project-scoped skill tools ────

		{
			Name:        "create_project_skill",
			Description: "Create a project-specific skill. Unlike global skills, project skills only apply to the specified project.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"name":       {Type: "string", Description: "Unique name within the project. MUST be lowercase with hyphens, no spaces (e.g. 'python-best-practices'). Max 64 chars."},
					"content":    {Type: "string", Description: "Markdown content with instructions. Do NOT include YAML frontmatter (---) — it is auto-generated."},
					"category":   {Type: "string", Description: "Category label (e.g. coding, testing, deployment, documentation, workflow)"},
				},
				Required: []string{"project_id", "name", "content"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "update_project_skill",
			Description: "Update an existing project-specific skill by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"id":         {Type: "string", Description: "The project skill ID (number)"},
					"name":       {Type: "string", Description: "New name for the skill"},
					"content":    {Type: "string", Description: "New markdown content"},
					"category":   {Type: "string", Description: "New category label"},
					"enabled":    {Type: "boolean", Description: "Whether the skill is enabled"},
				},
				Required: []string{"project_id", "id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "delete_project_skill",
			Description: "Delete a project-specific skill by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"id":         {Type: "string", Description: "The project skill ID (number)"},
				},
				Required: []string{"project_id", "id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "get_project_skill",
			Description:    "Get the full content of a project-specific skill by ID.",
			MCPDescription: "Get a project skill's full content by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"id":         {Type: "string", Description: "The project skill ID (number)"},
				},
				Required: []string{"project_id", "id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "list_project_skills",
			Description:    "List all skills for a project, including both global skills (with project-specific enabled state) and project-specific skills.",
			MCPDescription: "List all skills for a project. Returns global skills with project-level overrides and project-specific skills.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
				},
				Required: []string{"project_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "list_projects",
			Description:    "List all projects in OpenPoet.",
			MCPDescription: "List all projects managed by OpenPoet.",
			InputSchema: ToolDefinitionInput{
				Type:       "object",
				Properties: map[string]ToolPropertySchema{},
			},
			Context: ToolContextBoth,
		},
		{
			Name: "create_project",
			Description: "Create a new local project: creates its own folder inside the configured projects root directory on the server, writes a docker-compose.yml, and registers the project in OpenPoet. " +
				"Write the compose file for the stack the user described (choose sensible images and a host port). " +
				"NEVER use host ports 8080 or 8081, or any port reserved on this installation — they will be refused. " +
				"NEVER use privileged, network_mode/pid: host, cap_add, or bind-mount absolute host paths or the Docker socket — all are refused. " +
				"Use relative paths (./data) or named volumes instead. " +
				"The containers are NOT started: the user must review and approve the compose file before it can run.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"name":         {Type: "string", Description: "Project name, as the user would read it (e.g. 'Loja Online')"},
					"compose_yaml": {Type: "string", Description: "Full docker-compose.yml body for the stack. Do NOT wrap it in markdown fences."},
					"dir_name":     {Type: "string", Description: "Optional folder name. Lowercase letters, digits, '.', '_' and '-' only. Defaults to a slug of the name."},
					"readme":       {Type: "string", Description: "Optional README.md content describing the project and how to run it."},
					"git_init":     {Type: "string", Description: "'true' (default) to initialize a git repository in the new folder, 'false' to skip."},
				},
				Required: []string{"name", "compose_yaml"},
			},
			Context: ToolContextBoth,
		},
		{
			Name: "manage_project_containers",
			Description: "Inspect and control the docker-compose containers of a local project. " +
				"Actions: 'status' (services, state, ports, and whether the compose file is approved to run), " +
				"'logs' (recent output), 'up' (start — requires the compose file to have been approved by the user), " +
				"'down' (stop and remove containers; named volumes are kept), 'restart'. " +
				"If 'up' reports the file is not approved, tell the user to review and approve it in the project's Containers panel — you cannot approve it yourself.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"action":     {Type: "string", Description: "What to do", Enum: []string{"status", "logs", "up", "down", "restart"}},
					"service":    {Type: "string", Description: "Optional service name, for 'logs' only"},
					"tail":       {Type: "string", Description: "Optional number of log lines for 'logs' (default 200)"},
				},
				Required: []string{"project_id", "action"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "get_mcp_server",
			Description:    "Get the full details of a global MCP server by ID. Returns name, command, args, env, and enabled status.",
			MCPDescription: "Get a global MCP server's full details by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"id": {Type: "string", Description: "The MCP server ID (number)"},
				},
				Required: []string{"id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "list_mcp_servers",
			Description:    "List all MCP servers in OpenPoet.",
			MCPDescription: "List all MCP server configurations in OpenPoet.",
			InputSchema: ToolDefinitionInput{
				Type:       "object",
				Properties: map[string]ToolPropertySchema{},
			},
			Context: ToolContextBoth,
		},

		// ──── Project-scoped MCP server tools ────

		{
			Name:        "create_project_mcp_server",
			Description: "Create a project-specific MCP server configuration. Unlike global MCP servers, project MCP servers only apply to sessions of the specified project. If a project server has the same name as a global one, it overrides the global for that project.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"name":       {Type: "string", Description: "Name of the MCP server"},
					"command":    {Type: "string", Description: "Command to run the server"},
					"args":       {Type: "string", Description: "JSON array of arguments (e.g. '[\"--port\", \"3000\"]'). Can also be passed as a native array."},
					"env":        {Type: "string", Description: "JSON object of environment variables (e.g. '{\"KEY\": \"value\"}'). Can also be passed as a native object."},
				},
				Required: []string{"project_id", "name", "command"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "update_project_mcp_server",
			Description: "Update an existing project-specific MCP server configuration by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"id":         {Type: "string", Description: "The project MCP server ID (number)"},
					"name":       {Type: "string", Description: "New name"},
					"command":    {Type: "string", Description: "New command"},
					"args":       {Type: "string", Description: "JSON array of arguments. Can also be passed as a native array."},
					"env":        {Type: "string", Description: "JSON object of environment variables. Can also be passed as a native object."},
					"enabled":    {Type: "boolean", Description: "Whether the MCP server is enabled"},
				},
				Required: []string{"project_id", "id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "delete_project_mcp_server",
			Description: "Delete a project-specific MCP server configuration by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"id":         {Type: "string", Description: "The project MCP server ID (number)"},
				},
				Required: []string{"project_id", "id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "get_project_mcp_server",
			Description:    "Get the full details of a project-specific MCP server by ID.",
			MCPDescription: "Get a project MCP server's full details by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"id":         {Type: "string", Description: "The project MCP server ID (number)"},
				},
				Required: []string{"project_id", "id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "list_project_mcp_servers",
			Description:    "List all MCP servers for a project, including both global MCP servers and project-specific ones.",
			MCPDescription: "List all MCP server configurations for a project. Returns global servers and project-specific servers.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
				},
				Required: []string{"project_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "create_mcp_server",
			Description: "Create a new MCP server configuration.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"name":    {Type: "string", Description: "Name of the MCP server"},
					"command": {Type: "string", Description: "Command to run the server"},
					"args":    {Type: "string", Description: "JSON array of arguments (e.g. '[\"--port\", \"3000\"]'). Can also be passed as a native array."},
					"env":     {Type: "string", Description: "JSON object of environment variables (e.g. '{\"KEY\": \"value\"}'). Can also be passed as a native object."},
				},
				Required: []string{"name", "command"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "update_setting",
			Description: "Update a OpenPoet setting.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"key":   {Type: "string", Description: "Setting key"},
					"value": {Type: "string", Description: "Setting value"},
				},
				Required: []string{"key", "value"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "sync_config",
			Description:    "Sync configuration (skills, MCP servers, hooks) to all projects.",
			MCPDescription: "Sync configuration (skills and hooks) to all projects. MCP servers are injected via --mcp-config CLI flag at session start.",
			InputSchema: ToolDefinitionInput{
				Type:       "object",
				Properties: map[string]ToolPropertySchema{},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "get_memory_doc",
			Description:    "Get the memory doc (CLAUDE.md) for a project. Returns a viewer link + internal reference. IMPORTANT: Never paste the content in chat — only share the viewer link with the user.",
			MCPDescription: "Get the memory doc for a project. The memory doc tracks project goals, progress, and key decisions. Returns the markdown content or empty if none exists.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
				},
				Required: []string{"project_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "update_memory_doc",
			Description:    "Propose changes to the memory doc (CLAUDE.md) for a project. Creates a preview for user approval — changes are NOT applied immediately. Only use when the user explicitly asks.",
			MCPDescription: "Propose changes to a project's memory doc. Changes are NOT applied immediately — they create a proposal that the user must approve via the OpenPoet UI.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"content":    {Type: "string", Description: "Full markdown content for the memory doc"},
					"summary":    {Type: "string", Description: "Brief summary of what changed in this update"},
				},
				Required: []string{"project_id", "content"},
			},
			Context:  ToolContextBoth,
			ChatOnly: true,
		},
		{
			Name:           "list_tasks",
			Description:    "List all tasks for a project. Shows title, status, priority, due date.",
			MCPDescription: "List all tasks for a project. Returns task title, status, priority, due date, and subtask relationships.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
				},
				Required: []string{"project_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "get_task",
			Description:    "Get full details of a single task: title, description, status, priority, due date, parent, subtasks.",
			MCPDescription: "Get the full details of a task by project_id and task_id. Returns all metadata including description.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"task_id":    {Type: "string", Description: "The task ID (number)"},
				},
				Required: []string{"project_id", "task_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "create_task",
			Description: "Create a new task in a project.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id":  {Type: "string", Description: "The project ID (number)"},
					"title":       {Type: "string", Description: "Task title"},
					"description": {Type: "string", Description: "Task description"},
					"status":      {Type: "string", Description: "Status: todo, in_progress, awaiting_approval, done (default: todo)"},
					"priority":    {Type: "string", Description: "Priority: low, medium, high, urgent (default: medium)"},
					"due_date":    {Type: "string", Description: "Due date in ISO 8601 format (e.g. 2025-01-15T14:00)"},
					"parent_id":   {Type: "string", Description: "Parent task ID for existing subtasks"},
					"parent_ref":  {Type: "string", Description: "Reference to a parent task in the same planning batch (1-based index). Use this instead of parent_id when creating subtasks in planning mode — the parent doesn't exist yet. Example: if the parent is the 1st task you created, use parent_ref=1."},
					"sort_order":  {Type: "string", Description: "Sort order (integer). Lower numbers appear first. Use sequential values (1, 2, 3...) to define execution order."},
				},
				Required: []string{"project_id", "title"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "update_task",
			Description:    "Update an existing task.",
			MCPDescription: "Update an existing task by project_id and task_id.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id":  {Type: "string", Description: "The project ID (number)"},
					"task_id":     {Type: "string", Description: "The task ID (number)"},
					"title":       {Type: "string", Description: "New title"},
					"description": {Type: "string", Description: "New description"},
					"status":      {Type: "string", Description: "New status: todo, in_progress, awaiting_approval, done"},
					"priority":    {Type: "string", Description: "New priority: low, medium, high, urgent"},
					"due_date":    {Type: "string", Description: "New due date (empty string to clear)"},
				},
				Required: []string{"project_id", "task_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "delete_task",
			Description:    "Delete a task and its subtasks.",
			MCPDescription: "Delete a task by project_id and task_id. Also deletes subtasks.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"task_id":    {Type: "string", Description: "The task ID (number)"},
				},
				Required: []string{"project_id", "task_id"},
			},
			Context: ToolContextBoth,
		},
		// The Docs tools (create_document, read_document) are retired: artifacts
		// are the one format of documents. create_artifact publishes markdown and
		// read_artifact reads any document id. The two old names are not listed
		// anymore; a call that still names them is answered (see RetiredDocumentTools).
		{
			Name: "get_link",
			Description: "Get the link that opens an artifact, a session or a task directly in OpenPoet, ready to pass on to the user (for example in a message they will open on their phone). " +
				"Use it whenever a link is asked for: only the server knows the address this instance is published at, so never build a URL yourself and never use localhost or a port. " +
				"The result says whether the link works outside the machine OpenPoet runs on.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"kind":    {Type: "string", Description: "What the link opens", Enum: []string{"artifact", "session", "task"}},
					"id":      {Type: "string", Description: "The artifact ID, session ID or task ID. For kind \"session\" it can be omitted to mean the calling session"},
					"version": {Type: "string", Description: "Artifacts only: open this version instead of the current one"},
				},
				Required: []string{"kind"},
			},
			Context: ToolContextBoth,
		},
		// ──── Devbox ports (an app in the session's own devbox container, published to the private network) ────
		{
			Name: "devbox_publish_port",
			Description: "Publish a port of the devbox container this session runs in as an HTTPS URL reachable only from the private network (VPN). " +
				"Start the app first: it must already accept connections on the port. By default the app has to listen on 0.0.0.0; if it can only listen on 127.0.0.1, pass mode \"exec\". " +
				"The container is always the session's own: you cannot publish another container's ports. The app name must carry this devbox's prefix (the error says which) and becomes the first label of the host name; the result gives the URL, which is returned only once the name resolves on the private network. " +
				"Calling it again with the same app and port is safe and returns the same URL. The publication stays until it is removed with devbox_unpublish_port or the container is deleted, so remove it when it is no longer needed.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"app":  {Type: "string", Description: "Name of the app in the URL: lowercase letters, digits and hyphens, starting with this devbox's prefix (e.g. \"<prefix>-web\")"},
					"port": {Type: "integer", Description: "Port the app listens on inside the container (1024-65535)"},
					"mode": {Type: "string", Description: "ip (default): the app listens on 0.0.0.0. exec: the app listens on 127.0.0.1 only", Enum: []string{"ip", "exec"}},
				},
				Required: []string{"app", "port"},
			},
			Context: ToolContextSession,
		},
		{
			Name:        "devbox_list_ports",
			Description: "List the ports published from the devbox container this session runs in, with their URLs.",
			InputSchema: ToolDefinitionInput{Type: "object", Properties: map[string]ToolPropertySchema{}},
			Context:     ToolContextSession,
		},
		{
			Name:        "devbox_unpublish_port",
			Description: "Remove a port published from the devbox container this session runs in. The URL stops answering at once.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"app": {Type: "string", Description: "The app name it was published as"},
				},
				Required: []string{"app"},
			},
			Context: ToolContextSession,
		},
		// ──── Session harness switching ────
		{
			Name: "switch_session_harness",
			Description: "Switch an OpenPoet session (defaults to the current session) to another harness backend (claude_code, antigravity, codex, opencode, copilot, or acp) while keeping the same session ID, title, project, linked task, worktree lane, plan, and continuous transcript history. " +
				"Carries prior context deterministically without calling any LLM. Fails safely if the target fails to boot, leaving the previous session intact. Refuses while busy unless force=true.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id":            {Type: "string", Description: "Session ID to switch (defaults to the calling session)"},
					"backend":               {Type: "string", Description: "Target backend: claude_code, antigravity, or codex (opencode, copilot, and acp are disabled in this version because they either expose handoff context in process arguments or cannot receive a system prompt)", Enum: []string{"claude_code", "antigravity", "codex"}},
					"model":                 {Type: "string", Description: "Optional target model (defaults to target backend's configured default)"},
					"effort":                {Type: "string", Description: "Optional target reasoning effort (defaults to target backend's configured default)"},
					"prompt":                {Type: "string", Description: "Optional initial prompt to deliver after switching; omit to start idle with history loaded"},
					"reason":                {Type: "string", Description: "Optional reason recorded in segment metadata and task history (e.g. quota exhausted)"},
					"force":                 {Type: "boolean", Description: "Set true to stop the agent and switch even when a turn is active (default false). If the switch then fails the session stays stopped, with its history kept"},
					"allow_missing_history": {Type: "boolean", Description: "Set true to switch although the current agent's conversation was not found (default false: refuses with history_not_found)"},
				},
				Required: []string{"backend"},
			},
			Context: ToolContextSession,
		},
		// ──── Decision queue (questions for the person, one card at a time) ────
		{
			Name: "ask_decision",
			Description: "Put a question to the person through OpenPoet's decision queue instead of waiting in the terminal. " +
				"Use it for EVERYTHING that depends on the account owner's answer (approving a plan, choosing between options, an OK to deploy, a doubt): never ask them only in the chat or at the end of a turn. The card waits in a queue ordered by urgency, deadline and effort, and the person answers it in the web or mobile app (or another channel) when it reaches the desk. " +
				"Ask ONE short question with self-contained context (40-700 characters: what is at stake, what you found, what each option implies), so it can be answered without opening anything else. " +
				"It is read on a phone in seconds: put what is at stake first, one idea per line, and \"- \" items for parallel facts instead of one long paragraph; do not repeat the question, the project or the session in the context (the card shows them). " +
				"The answer comes back to this session as a message starting with \"[OpenPoet decision D-N answered]\" while it runs; if this session was stopped, read it with get_decision. " +
				"The answer authorizes only what the card asked (say it in authorizes), nothing more. Use urgency now only when the deadline is within 24 hours or work is blocked (blocked). " +
				"Calling it again with the same dedupe_key while the card is open does not create a second card: it updates urgency, deadline, context or blocked. " +
				"The person may ask for more context instead of deciding: a message starting with \"[OpenPoet decision D-N needs context]\". That is NOT an answer and authorizes nothing: acknowledge it with update_decision received=true (otherwise the card comes back in 30 minutes), then bring what is missing with update_decision (context, link, artifact_id, context_reply), which sends the card back to the queue. " +
				"Every card lets the person answer in their own words instead of an option (the answer then has text and no option): set allow_custom_answer=false only for a strict choice. " +
				"The person may also delete the card without answering: a message starting with \"[OpenPoet decision D-N declined]\" (\"Card excluído pelo usuário: ele optou por não responder.\"). It is NOT an answer, NOT your cancellation, and authorizes nothing: go on without it and do not ask the same question again on your own (the same dedupe_key is refused).",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"question": {Type: "string", Description: "One short question (up to 200 characters)"},
					"context":  {Type: "string", Description: "Self-contained context, 40 to 700 characters: short lines, \"- \" items for lists, without repeating the question"},
					"kind":     {Type: "string", Description: "choice (pick one option), yes_no, open (free answer) or read (read a document, then answer)", Enum: []string{"choice", "yes_no", "open", "read"}},
					"options": {Type: "array", Description: "2 to 5 options; required for choice, optional otherwise", MaxItems: 5, Items: &ToolPropertySchema{
						Type: "object",
						Properties: map[string]ToolPropertySchema{
							"label":       {Type: "string", Description: "What the person picks (up to 120 characters)"},
							"consequence": {Type: "string", Description: "What happens if this option is chosen (up to 300)"},
						},
						Required: []string{"label"},
					}},
					"recommended":         {Type: "string", Description: "The option you recommend: its position 1..n"},
					"urgency":             {Type: "string", Description: "now (deadline within 24h or blocked work; takes the desk), today, week or whenever", Enum: []string{"now", "today", "week", "whenever"}},
					"effort":              {Type: "string", Description: "Effort of answering: quick, medium or long", Enum: []string{"quick", "medium", "long"}},
					"deadline":            {Type: "string", Description: "ISO 8601 date-time with time zone, e.g. 2026-12-10T18:00:00-03:00"},
					"blocked":             {Type: "string", Description: "What is blocked until the answer"},
					"authorizes":          {Type: "string", Description: "What the answer authorizes, and nothing beyond it"},
					"link":                {Type: "string", Description: "Document to read (http(s) URL or /app/ path); required for read unless artifact_id is set"},
					"artifact_id":         {Type: "string", Description: "OpenPoet artifact to read instead of a link"},
					"front":               {Type: "string", Description: "Front or subject the card belongs to (defaults to nothing; the project is taken from this session)"},
					"dedupe_key":          {Type: "string", Description: "Stable key of this question, so asking again updates the open card"},
					"allow_custom_answer": {Type: "boolean", Description: "Default true: the person may answer with their own text instead of an option. false only for a strict choice"},
				},
				Required: []string{"question", "context", "kind", "urgency", "effort"},
			},
			Context: ToolContextSession,
		},
		{
			Name:        "list_decisions",
			Description: "List the decision cards this session asked, in queue order: open ones by default, or by status (answered, cancelled...).",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"status": {Type: "string", Description: "open (default), queued, on_desk, snoozed, answered, cancelled, declined (deleted by the person without answering); comma-separated for several"},
				},
			},
			Context: ToolContextSession,
		},
		{
			Name:        "get_decision",
			Description: "Read one decision card this session asked, with its answer and complements once answered.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"ref": {Type: "string", Description: "The card: D-N or its id"},
				},
				Required: []string{"ref"},
			},
			Context: ToolContextSession,
		},
		{
			Name: "update_decision",
			Description: "Change an open decision card this session asked: urgency, deadline, context, what is blocked, or the document to read. Raising it to now puts it on the desk. " +
				"When the person asked for more context (\"[OpenPoet decision D-N needs context]\"): send received=true first to acknowledge it (the card then waits up to 24 hours instead of 30 minutes), " +
				"then the context, link, artifact_id and/or context_reply (a short direct answer to the request): any of them sends the card back to the queue with its priority, unless hold=true.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"ref":           {Type: "string", Description: "The card: D-N or its id"},
					"urgency":       {Type: "string", Description: "now, today, week or whenever", Enum: []string{"now", "today", "week", "whenever"}},
					"deadline":      {Type: "string", Description: "ISO 8601 date-time with time zone; empty string clears it"},
					"context":       {Type: "string", Description: "New context, 40 to 700 characters"},
					"blocked":       {Type: "string", Description: "What is blocked; empty string clears it"},
					"link":          {Type: "string", Description: "Document or page to open (http(s) URL or /app/ path); empty string clears it"},
					"artifact_id":   {Type: "string", Description: "OpenPoet artifact to read; empty string clears it"},
					"context_reply": {Type: "string", Description: "Short answer to the person's context request (up to 700 characters), shown on top of the card when it comes back"},
					"received":      {Type: "boolean", Description: "true acknowledges the person's context request"},
					"hold":          {Type: "boolean", Description: "true keeps a card that waits for context waiting while you update it"},
				},
				Required: []string{"ref"},
			},
			Context: ToolContextSession,
		},
		{
			Name:        "cancel_decision",
			Description: "Withdraw an open decision card this session asked (for example, the question was settled another way).",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"ref":    {Type: "string", Description: "The card: D-N or its id"},
					"reason": {Type: "string", Description: "Why it is withdrawn"},
				},
				Required: []string{"ref", "reason"},
			},
			Context: ToolContextSession,
		},
		// ──── HTML artifacts (versioned interactive documents stored in OpenPoet) ────
		{
			Name: "create_artifact",
			Description: "Publish an interactive HTML artifact: one self-contained HTML document stored in OpenPoet (not in the project directory) and shown to the user in a sandboxed viewer. " +
				"Use it for plans, reports, documentation and any deliverable the user will read or review: build a small site with navigation, visual components, inline charts and restrained motion. " +
				"Rules: a complete HTML document with ALL CSS and JavaScript inline; no external scripts, stylesheets, fonts or images (the viewer blocks every network request, so use inline SVG/canvas and data: URIs); must work in light and dark themes and on a phone; at most 2 MiB. " +
				"One document: every page, tab and panel is a <section> with its own id in this HTML, and tabs only show and hide those sections (the hidden attribute); write content as markup, not as HTML strings in JSON or script injected at run time; scope a page's CSS under its section id instead of isolating it; put images in place as <img src=\"data:...\">, not placeholders filled in by script. No <iframe>, srcdoc, <object>, <embed>, shadow DOM or document.write: a publish that uses them is refused (the error gives the line of each), because the viewer blocks them and their content could not be annotated. " +
				"The user gets a card to open it — do not paste the HTML or a link in your reply. The user can annotate the artifact; read their notes with list_artifact_annotations. " +
				"When the user has to decide or answer something, declare questions in the page, each with the option you recommend (a JSON block with id openpoet-questions; the html-artifact skill shows how): the artifact gets one decision card for all of them, and the answers come back with the annotations. " +
				"A page that lists decisions for the user only as text, or declares fewer questions than it lists decisions, is refused, dry_run included. " +
				"In a session, write the page to an .html file and pass html_path instead of html: the document is then read from the file instead of being typed again as a tool argument. The result reports the exact size and SHA-256 of what was stored, and where credential-looking text was masked (line and kind). " +
				"Calling it again from the same session with the same title and identical HTML within a few minutes returns the artifact already created instead of a duplicate, so a call that timed out can be repeated. " +
				"A document that is plain prose, and any answer too long for the chat (more than about 5 lines: a list, an explanation, code), is published as markdown instead: pass markdown (or markdown_path, a .md file) in place of html. It is stored as markdown and shown as a formatted page, with ```mermaid blocks drawn as diagrams; the user annotates it the same way, but it cannot declare questions, so one that leaves decisions to the user is refused: publish it as HTML.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"title":             {Type: "string", Description: "Short title shown in the viewer and in listings"},
					"html_path":         {Type: "string", Description: "Preferred in a session: path of an .html file with the complete document, inside your workspace (relative paths resolve against it) or the temporary directory. OpenPoet reads the file; pass this or html, not both"},
					"html":              {Type: "string", Description: "The complete, self-contained HTML document (inline CSS and JS only). Use it when you cannot write a file"},
					"markdown_path":     {Type: "string", Description: "For a markdown artifact, in a session: path of a .md file with the markdown, inside your workspace or the temporary directory. Pass exactly one of html_path, html, markdown_path and markdown"},
					"markdown":          {Type: "string", Description: "For a markdown artifact: the markdown source (GitHub-flavored; ```mermaid blocks are drawn as diagrams)"},
					"summary":           {Type: "string", Description: "One or two sentences on what the artifact contains"},
					"task_id":           {Type: "string", Description: "Optional task ID to link the artifact to (defaults to the task of the current session)"},
					"dry_run":           {Type: "boolean", Description: "Check the document without publishing: reports whether it is accepted, its size and SHA-256, the questions it declares and what would be masked (default: false)"},
					"decisions_settled": {Type: "string", Description: "Only when a publish was refused for open decisions and nothing in the text waits for the user: who made each decision and when, or what the text is if it is no decision. It is recorded with the version. Never for decisions that still wait, not even in a decision card: declare those as questions"},
				},
				Required: []string{"title"},
			},
			Context: ToolContextBoth,
		},
		{
			Name: "update_artifact",
			Description: "Publish a new version of an existing HTML artifact (the full new HTML document, same rules as create_artifact). Earlier versions stay available to the user. " +
				"Before updating, read the open annotations with list_artifact_annotations and address them; afterwards resolve each one with resolve_artifact_annotation. " +
				"Pass base_version (the version you read) so a concurrent change is reported as a conflict instead of being overwritten. " +
				"For a change to part of the page, prefer patch_artifact, which sends only the replacements. For a rewrite in a session, edit the .html file and pass html_path instead of typing the document again in html. " +
				"A markdown artifact is updated with the full new markdown, in markdown or markdown_path.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"artifact_id":       {Type: "string", Description: "The artifact ID (8 characters)"},
					"html_path":         {Type: "string", Description: "Preferred in a session: path of an .html file with the complete new document, inside your workspace (relative paths resolve against it) or the temporary directory. OpenPoet reads the file; pass this or html, not both"},
					"html":              {Type: "string", Description: "The complete new HTML document. Use it when you cannot write a file"},
					"markdown_path":     {Type: "string", Description: "For a markdown artifact, in a session: path of a .md file with the complete new markdown, inside your workspace or the temporary directory"},
					"markdown":          {Type: "string", Description: "For a markdown artifact: the complete new markdown source"},
					"change_note":       {Type: "string", Description: "One line on what changed in this version"},
					"base_version":      {Type: "string", Description: "The version number this change is based on; the update is refused if the artifact has moved on"},
					"title":             {Type: "string", Description: "New title of the artifact. Passed without a document, it changes the title without publishing a version"},
					"summary":           {Type: "string", Description: "New summary of the artifact. Passed without a document, it changes the summary without publishing a version"},
					"dry_run":           {Type: "boolean", Description: "Check the document without publishing (default: false)"},
					"decisions_settled": {Type: "string", Description: "Only when a publish was refused for open decisions and nothing in the text waits for the user: who made each decision and when, or what the text is if it is no decision. It is recorded with the version. Never for decisions that still wait, not even in a decision card: declare those as questions"},
				},
				Required: []string{"artifact_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name: "patch_artifact",
			Description: "Publish a new version of an HTML artifact by replacing pieces of its current HTML, without sending the whole document: the cheapest way to make a change. " +
				"Each edit replaces old with new. old has to match the stored HTML exactly (whitespace, line breaks and entities included) and occur exactly once, unless replace_all is set; edits apply in order, each to the result of the previous one. " +
				"If any edit does not match, nothing is published and the error says which one. base_version is required: the version whose HTML the edits were written against (the update is refused if the artifact has moved on). " +
				"The result reports the exact size and SHA-256 of the new version. Before patching, read the open annotations with list_artifact_annotations; afterwards resolve each one you addressed with resolve_artifact_annotation. " +
				"On a markdown artifact the edits apply to its markdown source, in the same way.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"artifact_id":  {Type: "string", Description: "The artifact ID (8 characters)"},
					"base_version": {Type: "string", Description: "The version number the edits are based on (the current version)"},
					"edits": {Type: "array", Description: "The replacements, applied in order", Items: &ToolPropertySchema{
						Type: "object",
						Properties: map[string]ToolPropertySchema{
							"old":         {Type: "string", Description: "Exact text of the stored HTML to replace. Include enough surrounding text to be unique"},
							"new":         {Type: "string", Description: "The text that replaces it (empty to delete)"},
							"replace_all": {Type: "boolean", Description: "Replace every occurrence of old instead of requiring exactly one (default: false)"},
						},
						Required: []string{"old", "new"},
					}},
					"change_note":       {Type: "string", Description: "One line on what changed in this version"},
					"title":             {Type: "string", Description: "New title of the artifact, when the change calls for one"},
					"summary":           {Type: "string", Description: "New summary of the artifact, when the change calls for one"},
					"dry_run":           {Type: "boolean", Description: "Apply the edits and check the result without publishing (default: false)"},
					"decisions_settled": {Type: "string", Description: "Only when a publish was refused for open decisions and nothing in the text waits for the user: who made each decision and when, or what the text is if it is no decision. It is recorded with the version. Never for decisions that still wait, not even in a decision card: declare those as questions"},
				},
				Required: []string{"artifact_id", "base_version", "edits"},
			},
			Context: ToolContextBoth,
		},
		{
			Name: "read_artifact",
			Description: "Read an HTML artifact: title, its link, the version history (exact size and SHA-256 of each version) and its open annotations. " +
				"To get the HTML of a version (the current one by default), in a session pass output_path: the stored HTML is written byte for byte to a file in your workspace, ready to edit and publish again with update_artifact html_path, and is not returned in the result. " +
				"Set include_html to have it returned in the result instead. " +
				"The result says when the artifact is markdown: its versions are then markdown source, written to a .md file by output_path and returned by include_html. " +
				"It reads every document a task or a session lists: an artifact id, the id of a document from before artifacts (it names the artifact the document became), and 'plan:<sessionId>' for a session's plan.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"artifact_id":  {Type: "string", Description: "The artifact ID (8 characters; an 'artifact:' prefix is accepted), a document id, or 'plan:<sessionId>' for a session plan"},
					"version":      {Type: "string", Description: "Version number to read (default: the current version)"},
					"output_path":  {Type: "string", Description: "Write the HTML of that version to this .html file (a .md file for a markdown version), inside your workspace (relative paths resolve against it) or the temporary directory. The directory must exist; an existing file is replaced. Only in a session"},
					"include_html": {Type: "boolean", Description: "Also return the HTML of that version (its markdown, for a markdown version) in the result (default: false)"},
				},
				Required: []string{"artifact_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "list_artifacts",
			Description: "List HTML artifacts (id, title, current version, open annotation count), newest first. Without filters, a session gets the artifacts of its own project.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id":       {Type: "string", Description: "Only artifacts of this project"},
					"task_id":          {Type: "string", Description: "Only artifacts linked to this task"},
					"session_id":       {Type: "string", Description: "Only artifacts published by this session"},
					"include_archived": {Type: "boolean", Description: "Include archived artifacts (default: false)"},
				},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "list_artifact_annotations",
			Description: "List the user's annotations on an HTML artifact: for each, its id, the version it was made on, the quoted text or element it points at (with the id or data-id of the panel it sits in), and the user's note. A note made on an earlier version says whether its quoted text or element is still in the current version, and a resolved one the version it was resolved on. Answers to the questions the artifact asks are listed too (the question, the option chosen and the comment), with the questions still unanswered. Returns the open ones by default — these are the changes the user is asking for.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"artifact_id": {Type: "string", Description: "The artifact ID"},
					"status":      {Type: "string", Description: "Which annotations to list (default: open)", Enum: []string{"open", "resolved", "all"}},
				},
				Required: []string{"artifact_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name: "resolve_artifact_annotation",
			Description: "Mark annotations on an HTML artifact as resolved, each with a note telling the user what you did about it (usually after publishing the fix with patch_artifact or update_artifact). " +
				"Pass resolutions to resolve several in one call, or annotation_id and resolution_note for one. Resolve only what you actually addressed. The result names the ones that could not be resolved, if any; the others stay resolved.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"artifact_id": {Type: "string", Description: "The artifact ID the annotations belong to"},
					"resolutions": {Type: "array", Description: "The annotations to resolve, each with its own note", Items: &ToolPropertySchema{
						Type: "object",
						Properties: map[string]ToolPropertySchema{
							"annotation_id":   {Type: "string", Description: "The annotation ID (number) from list_artifact_annotations"},
							"resolution_note": {Type: "string", Description: "What you changed for this annotation, or why no change was needed"},
						},
						Required: []string{"annotation_id", "resolution_note"},
					}},
					"annotation_id":   {Type: "string", Description: "To resolve a single annotation: its ID (number) from list_artifact_annotations"},
					"resolution_note": {Type: "string", Description: "To resolve a single annotation: what you changed, or why no change was needed. With resolutions, the note for the entries that have none"},
				},
				Required: []string{"artifact_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "list_directory",
			MCPName:        "openpoet_list_project_files",
			Description:    "List files and directories in a project path. Returns names, sizes, and types. Use to browse the project structure.",
			MCPDescription: "List files and directories in a project. Returns names, sizes, and types. Use path parameter to navigate subdirectories.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"path":       {Type: "string", Description: "Relative path within the project (empty or omit for root directory)"},
				},
				Required: []string{"project_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:           "read_file",
			MCPName:        "openpoet_read_project_file",
			Description:    "Read the content of a text file from a project. Supports optional line offset and limit for reading specific sections of large files. Max 2MB file size.",
			MCPDescription: "Read the content of a text file from a project. Max 2MB, text files only. Returns the file content as text.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"path":       {Type: "string", Description: "Relative path to the file within the project"},
					"offset":     {Type: "string", Description: "Line number to start reading from (1-based, optional)"},
					"limit":      {Type: "string", Description: "Number of lines to read (optional, default: all lines)"},
				},
				Required: []string{"project_id", "path"},
			},
			Context: ToolContextBoth,
		},

		// ──── Shared project file access (session-only) ────

		{
			Name:           "list_shared_projects",
			MCPName:        "openpoet_list_shared_projects",
			Description:    "List projects that this session has read access to. Returns project IDs, names, paths, and types.",
			MCPDescription: "List projects that this session's project has been granted read access to.",
			InputSchema: ToolDefinitionInput{
				Type:       "object",
				Properties: map[string]ToolPropertySchema{},
			},
			Context: ToolContextSession,
		},
		{
			Name:           "list_shared_files",
			MCPName:        "openpoet_list_shared_files",
			Description:    "List files and directories in a shared project. Requires the target project to be in this project's shared access list.",
			MCPDescription: "List files in a shared project directory. Requires share access. Use path parameter to navigate subdirectories.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The shared project's ID (number)"},
					"path":       {Type: "string", Description: "Relative path within the shared project (empty for root)"},
				},
				Required: []string{"project_id"},
			},
			Context: ToolContextSession,
		},
		{
			Name:           "read_shared_file",
			MCPName:        "openpoet_read_shared_file",
			Description:    "Read a file from a shared project. Requires the target project to be in this project's shared access list. Max 2MB, text files only.",
			MCPDescription: "Read a text file from a shared project. Requires share access. Max 2MB.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The shared project's ID (number)"},
					"path":       {Type: "string", Description: "Relative path to the file within the shared project"},
				},
				Required: []string{"project_id", "path"},
			},
			Context: ToolContextSession,
		},
		{
			Name:           "copy_shared_file",
			MCPName:        "openpoet_copy_shared_file",
			Description:    "Copy a single file from a shared project into the current project. Reads from the source and writes to the destination path.",
			MCPDescription: "Copy a file from a shared project to the current project. Requires share access.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The shared project's ID (number)"},
					"src_path":   {Type: "string", Description: "Relative path to the file in the shared project"},
					"dest_path":  {Type: "string", Description: "Relative path where the file should be written in the current project"},
				},
				Required: []string{"project_id", "src_path", "dest_path"},
			},
			Context: ToolContextSession,
		},
		{
			Name:           "copy_shared_folder",
			MCPName:        "openpoet_copy_shared_folder",
			Description:    "Recursively copy an entire folder from a shared project into the current project. Copies all files preserving directory structure.",
			MCPDescription: "Copy a folder from a shared project to the current project. Requires share access. Copies all files recursively.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The shared project's ID (number)"},
					"src_path":   {Type: "string", Description: "Relative path to the folder in the shared project (empty for root)"},
					"dest_path":  {Type: "string", Description: "Relative path where the folder should be written in the current project"},
				},
				Required: []string{"project_id", "src_path", "dest_path"},
			},
			Context: ToolContextSession,
		},

		// ──── Project custom tools management ────

		{
			Name:           "list_project_custom_tools",
			Description:    "List all custom tools defined for a project. Custom tools are shell commands that the AI assistant can execute in the project context.",
			MCPDescription: "List all custom tools for a project. Returns tool names, descriptions, commands, and enabled status.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
				},
				Required: []string{"project_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "create_project_custom_tool",
			Description: "Create a custom tool for a project. Custom tools are shell commands executed in the project directory. Parameters are passed as TOOL_<NAME> environment variables.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id":  {Type: "string", Description: "The project ID (number)"},
					"name":        {Type: "string", Description: "Tool name (lowercase, underscores). Example: search_code"},
					"description": {Type: "string", Description: "What the tool does — the AI reads this to decide when to use it"},
					"command":     {Type: "string", Description: "Shell command to execute. Use $TOOL_<PARAM> for parameters (e.g. $TOOL_PATTERN)"},
					"parameters":  {Type: "string", Description: "JSON array of parameters: [{\"name\": \"pattern\", \"description\": \"Search pattern\", \"required\": true}]"},
					"working_dir": {Type: "string", Description: "Override working directory (optional, defaults to project path)"},
					"confirm":     {Type: "boolean", Description: "Require user confirmation before execution (default: false)"},
				},
				Required: []string{"project_id", "name", "description", "command"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "update_project_custom_tool",
			Description: "Update an existing custom tool by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id":  {Type: "string", Description: "The project ID (number)"},
					"id":          {Type: "string", Description: "The custom tool ID (number)"},
					"name":        {Type: "string", Description: "New tool name"},
					"description": {Type: "string", Description: "New description"},
					"command":     {Type: "string", Description: "New shell command"},
					"parameters":  {Type: "string", Description: "New JSON array of parameters"},
					"working_dir": {Type: "string", Description: "New working directory"},
					"confirm":     {Type: "boolean", Description: "Require user confirmation"},
					"enabled":     {Type: "boolean", Description: "Whether the tool is enabled"},
				},
				Required: []string{"project_id", "id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "delete_project_custom_tool",
			Description: "Delete a custom tool by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"id":         {Type: "string", Description: "The custom tool ID (number)"},
				},
				Required: []string{"project_id", "id"},
			},
			Context: ToolContextBoth,
		},

		// ──── Chat-only tools ────

		{
			Name:        "find_files",
			Description: "Find files matching a glob pattern recursively in a project. Returns matching file paths sorted alphabetically. Skips common non-essential directories (.git, node_modules, vendor, etc.). Max 100 results.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"pattern":    {Type: "string", Description: "Glob pattern to match file names (e.g. '*.go', '*.tsx', 'Makefile')"},
				},
				Required: []string{"project_id", "pattern"},
			},
			Context: ToolContextChat,
		},
		{
			Name:        "grep_content",
			Description: "Search file contents using a regex pattern in a project. Returns matching lines with file paths and line numbers. Skips binary files and files larger than 1MB. Max 50 results.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"pattern":    {Type: "string", Description: "Regular expression pattern to search for (e.g. 'func.*Handler', 'import.*react')"},
					"path":       {Type: "string", Description: "Subdirectory to restrict search to (optional, empty = entire project)"},
					"glob":       {Type: "string", Description: "File name filter pattern (e.g. '*.go', '*.ts') — optional"},
				},
				Required: []string{"project_id", "pattern"},
			},
			Context: ToolContextChat,
		},
		{
			Name:        "open_file",
			Description: "Open one or more project files for the user to view. Creates clickable file cards in chat. Does NOT return file content (saves context). Use read_file if you need to analyze content yourself.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
					"paths": {
						Type:        "array",
						Description: "File paths relative to the project root",
						Items:       &ToolPropertySchema{Type: "string"},
					},
				},
				Required: []string{"project_id", "paths"},
			},
			Context: ToolContextChat,
		},
		{
			Name:        "get_task_report",
			Description: "Get a task summary report for a project. Shows status counts, overdue tasks, and recommends the next task to work on.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id": {Type: "string", Description: "The project ID (number)"},
				},
				Required: []string{"project_id"},
			},
			Context: ToolContextChat,
		},
		// ──── Session-only tools ────

		{
			Name:        "update_mcp_server",
			Description: "Update a OpenPoet MCP server configuration by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"id":      {Type: "string", Description: "The MCP server ID (number)"},
					"name":    {Type: "string", Description: "New name"},
					"command": {Type: "string", Description: "New command"},
					"args":    {Type: "string", Description: "JSON array of arguments (e.g. '[\"--headless\"]'). Can also be passed as a native array."},
					"env":     {Type: "string", Description: "JSON object of environment variables. Can also be passed as a native object."},
					"enabled": {Type: "boolean", Description: "Whether the MCP server is enabled"},
				},
				Required: []string{"id"},
			},
			Context: ToolContextSession,
		},
		{
			Name:        "delete_mcp_server",
			Description: "Delete a OpenPoet MCP server configuration by ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"id": {Type: "string", Description: "The MCP server ID (number)"},
				},
				Required: []string{"id"},
			},
			Context: ToolContextSession,
		},
		{
			Name:        "get_my_task",
			Description: "Get the task linked to the current session (if any). Returns the task details including status, title, description. Only works within a OpenPoet session.",
			InputSchema: ToolDefinitionInput{
				Type:       "object",
				Properties: map[string]ToolPropertySchema{},
			},
			Context: ToolContextSession,
		},
		{
			Name:        "get_session_info",
			Description: "Get information about the current OpenPoet session, including session ID, project, status, and linked task. Only works within a OpenPoet session.",
			InputSchema: ToolDefinitionInput{
				Type:       "object",
				Properties: map[string]ToolPropertySchema{},
			},
			Context: ToolContextSession,
		},
		{
			Name:        "request_task_evaluation",
			Description: "Request the OpenPoet AI Assistant to evaluate the current session and proactively suggest task actions (create, update, link, or complete tasks). The AI Assistant will analyze the session output and suggest actions to the user via floating notification cards. Use this when you believe the session's work is relevant to task management.",
			InputSchema: ToolDefinitionInput{
				Type:       "object",
				Properties: map[string]ToolPropertySchema{},
			},
			Context: ToolContextSession,
		},
		{
			Name:        "dashboard",
			Description: "Compact state summary: projects with task counts, active sessions, recent changes. Use this first to understand the current state before making changes.",
			InputSchema: ToolDefinitionInput{
				Type:       "object",
				Properties: map[string]ToolPropertySchema{},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "batch",
			Description: "Execute multiple tools in one call. Returns array of results. Max 10 calls per batch.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"calls": {
						Type: "array",
						Items: &ToolPropertySchema{
							Type: "object",
							Properties: map[string]ToolPropertySchema{
								"tool": {Type: "string", Description: "Tool name"},
								"args": {Type: "object", Description: "Tool arguments"},
							},
							Required: []string{"tool"},
						},
						MaxItems: 10,
					},
				},
				Required: []string{"calls"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "start_session",
			Description: "Start an OpenPoet coding session for a project. Optionally link it to an existing task. Returns the session ID.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"project_id":                   {Type: "string", Description: "Project ID (number)"},
					"task_id":                      {Type: "string", Description: "Optional existing task ID to link to the new session"},
					"dangerously_skip_permissions": {Type: "boolean", Description: "Request skip-permissions mode. Only takes effect if the project allows it."},
					"auto_start_task_prompt":       {Type: "boolean", Description: "Legacy compatibility flag. MCP task-linked starts always begin immediately without UI confirmation."},
					"planning_mode":                {Type: "boolean", Description: "Start immediately with a planning prompt instead of the default task prompt."},
					"custom_prompt":                {Type: "string", Description: "Start immediately with this prompt instead of the default task prompt. Cannot be combined with planning_mode."},
					"workspace_id":                 {Type: "string", Description: "Run the session inside an existing ready workspace (isolated git-worktree lane) instead of the project's main checkout."},
					"isolation":                    {Type: "string", Description: "Let OpenPoet pick the working tree: 'auto' uses the project's main checkout while it is free and provisions an isolated git-worktree lane once another live session holds it; 'always' provisions a lane unconditionally (use when this work will touch the same files as another session); 'never' (default) always uses the main checkout. A lane is created on demand — no pre-provisioning needed — and the response carries its workspace_id for a later merge."},
				},
				Required: []string{"project_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "stop_session",
			Description: "Stop a running session.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id": {Type: "string", Description: "Session ID to stop"},
				},
				Required: []string{"session_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "list_sessions",
			Description: "List all sessions with status, current model, reasoning effort, and harness/backend runtime.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"status":     {Type: "string", Description: "Filter: running, stopped, completed"},
					"project_id": {Type: "string", Description: "Filter by project"},
				},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "get_session",
			Description: "Get details for a session, including project, status, name, current model, reasoning effort, harness/backend runtime, and linked task if any.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id": {Type: "string", Description: "Session ID"},
				},
				Required: []string{"session_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "set_session_model",
			Description: "Request a model for future turns of an active OpenPoet session. Codex app-server IDs are validated against its live catalog. Claude Code accepts only Anthropic aliases/IDs; the effective model is reconciled from the runtime hook/transcript.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id": {Type: "string", Description: "Active OpenPoet session ID"},
					"model":      {Type: "string", Description: "Explicit harness-compatible model ID or alias (default/reset are refused); Claude Code examples: fable, opus, claude-opus-5-5"},
				},
				Required: []string{"session_id", "model"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "set_session_effort",
			Description: "Change the reasoning/thinking effort used by future turns of an active OpenPoet session. Accepted levels are minimal, low, medium, high, xhigh, max and ultra (default/reset are refused: sessions never fall back to the account default); backend/model support is validated before applying when the live catalog is available.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id": {Type: "string", Description: "Active OpenPoet session ID"},
					"effort": {
						Type:        "string",
						Description: "Reasoning/thinking level for future turns",
						Enum:        []string{"minimal", "low", "medium", "high", "xhigh", "max", "ultra"},
					},
				},
				Required: []string{"session_id", "effort"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "set_session_permission_mode",
			Description: "Switch a running Claude Code session's permission mode (auto, acceptEdits, default, plan) with its own Shift+Tab cycle and report the mode read back from its screen. Never sets bypassPermissions or dontAsk. Needs the owner's authorization reference and a reason, both recorded with the change; session agents are refused.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id": {Type: "string", Description: "Running OpenPoet session ID"},
					"mode": {
						Type:        "string",
						Description: "Target permission mode (default is shown as manual mode)",
						Enum:        []string{"auto", "acceptEdits", "default", "plan"},
					},
					"authorization_ref": {Type: "string", Description: "Reference to the owner's authorization, e.g. ain:example-1"},
					"reason":            {Type: "string", Description: "Why the mode is being changed"},
				},
				Required: []string{"session_id", "mode", "authorization_ref", "reason"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "read_session_history",
			Description: "Read a compact slice of a session's terminal/message history without loading the full transcript. Supports tail, head, window, and search modes. To read what was said in the conversation, prefer session_messages.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id":     {Type: "string", Description: "Session ID"},
					"mode":           {Type: "string", Description: "Read mode: tail, head, window, or search. Defaults to tail. Providing query automatically uses search."},
					"lines":          {Type: "string", Description: "Number of lines for head/tail, or max matches for search. Default: 80."},
					"offset":         {Type: "string", Description: "1-based starting line for window mode."},
					"limit":          {Type: "string", Description: "Number of lines for window mode, or max matches for search."},
					"query":          {Type: "string", Description: "Plain text or regex query for search mode."},
					"regex":          {Type: "boolean", Description: "Treat query as a regular expression."},
					"case_sensitive": {Type: "boolean", Description: "Use case-sensitive search. Default false."},
					"context":        {Type: "string", Description: "Context lines before/after each search match. Default: 2."},
					"max_chars":      {Type: "string", Description: "Maximum returned characters. Default: 12000, hard cap: 50000."},
				},
				Required: []string{"session_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name: "session_messages",
			Description: "Read a session's conversation as clean text from its structured transcript (never the terminal screen): user prompts and assistant replies, without tool calls, tool output or thinking. " +
				"Default: the last_n latest messages (short id, role, time, size, text cut to max_chars); page back with before_id = the reported next_before_id. " +
				"With search: up to 10 matching messages as short snippets (case- and accent-insensitive). With expand: one message in full, in 8000-character chunks (offset = next_offset). " +
				"Not available for copilot, opencode or codex tui-runtime sessions.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id": {Type: "string", Description: "Session ID"},
					"role":       {Type: "string", Description: "Only user or only assistant messages. Default: both."},
					"last_n":     {Type: "string", Description: "Messages per page, 1-20. Default: 10. Search returns at most 10."},
					"before_id":  {Type: "string", Description: "Cursor: only messages older than this message id (next_before_id of the previous page)."},
					"search":     {Type: "string", Description: "Text to find (at most 200 characters). Returns snippets instead of messages."},
					"expand":     {Type: "string", Description: "Id of one message to read in full."},
					"offset":     {Type: "string", Description: "With expand: character offset of the chunk (next_offset of the previous one). Default: 0."},
					"max_chars":  {Type: "string", Description: "Characters kept per message in the list, 80-1500. Default: 500."},
				},
				Required: []string{"session_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "send_to_session",
			Description: "Send a prompt or text input to a running OpenPoet session terminal. Enter is appended automatically. Provide either text or prompt. When sending to another agent's session, set if_idle and await_ack: text typed while its turn is open (even during a long tool run) can be lost.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id": {Type: "string", Description: "Session ID"},
					"text":       {Type: "string", Description: "Text or prompt to send (Enter appended automatically)"},
					"prompt":     {Type: "string", Description: "Prompt to send. Alias for text."},
					"if_idle":    {Type: "boolean", Description: "Refuse (session_busy) while the session's turn is open, from the prompt it accepted until its turn completes. Default false."},
					"await_ack":  {Type: "boolean", Description: "Wait up to 8 s for the agent to accept the prompt and report whether it did. Default false."},
				},
				Required: []string{"session_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "link_session_task",
			Description: "Link a session to an existing task, or create a new task and link it to the session.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id":  {Type: "string", Description: "Session ID"},
					"task_id":     {Type: "string", Description: "Existing task ID to link"},
					"title":       {Type: "string", Description: "Title for a new task when task_id is omitted"},
					"description": {Type: "string", Description: "Description for a new task"},
					"priority":    {Type: "string", Description: "Priority for a new task: low, medium, high, urgent"},
				},
				Required: []string{"session_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "unlink_session_task",
			Description: "Remove the task link from a session without deleting the task.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id": {Type: "string", Description: "Session ID"},
				},
				Required: []string{"session_id"},
			},
			Context: ToolContextBoth,
		},
		{
			Name:        "stop_session_and_update_task",
			Description: "Stop a session and update its linked task in one operation. Use this when finishing or pausing work from an active session.",
			InputSchema: ToolDefinitionInput{
				Type: "object",
				Properties: map[string]ToolPropertySchema{
					"session_id":  {Type: "string", Description: "Session ID to stop"},
					"status":      {Type: "string", Description: "Optional new task status: todo, in_progress, awaiting_approval, done"},
					"title":       {Type: "string", Description: "Optional new task title"},
					"description": {Type: "string", Description: "Optional new task description"},
					"priority":    {Type: "string", Description: "Optional new task priority: low, medium, high, urgent"},
					"due_date":    {Type: "string", Description: "Optional new due date, or empty string to clear"},
				},
				Required: []string{"session_id"},
			},
			Context: ToolContextBoth,
		},
	}
}

// ──── Derived view functions ────

// ChatTools returns tool definitions for the AI chat assistant (no prefix).
// Filters to tools with Context == ToolContextChat or ToolContextBoth.
func ChatTools() []ToolDefinition {
	var result []ToolDefinition
	for _, td := range AllToolDefs() {
		if td.Context != ToolContextChat && td.Context != ToolContextBoth {
			continue
		}
		result = append(result, ToolDefinition{
			Name:        td.Name,
			Description: td.Description,
			InputSchema: td.InputSchema,
		})
	}
	return result
}

// MCPTools returns tool definitions for the MCP protocol (with openpoet_ prefix).
// The context parameter controls ChatOnly filtering:
//   - "chat": includes all tools (even ChatOnly ones)
//   - anything else: excludes ChatOnly tools (used by terminal sessions)
func MCPTools(context string) []MCPToolDef {
	var result []MCPToolDef
	for _, td := range AllToolDefs() {
		if td.Context != ToolContextSession && td.Context != ToolContextBoth {
			continue
		}
		if td.ChatOnly && context != "chat" {
			continue
		}
		mcpName := td.MCPName
		if mcpName == "" {
			mcpName = "openpoet_" + td.Name
		}
		desc := td.Description
		if td.MCPDescription != "" {
			desc = td.MCPDescription
		}
		result = append(result, MCPToolDef{
			Name:        mcpName,
			Description: desc,
			InputSchema: ConvertInputSchemaToJSON(td.InputSchema),
		})
	}
	return result
}

// ──── Schema conversion helpers ────

// ConvertInputSchema converts a ToolDefinitionInput to a generic map[string]any,
// suitable for use with the Go Agent SDK's MCP tool registration.
func ConvertInputSchema(schema ToolDefinitionInput) map[string]any {
	return convertPropertySchemaToMap(ToolPropertySchema{
		Type:       schema.Type,
		Properties: schema.Properties,
		Required:   schema.Required,
	})
}

// convertPropertySchemaToMap recursively converts a ToolPropertySchema to a map.
func convertPropertySchemaToMap(prop ToolPropertySchema) map[string]any {
	result := map[string]any{"type": prop.Type}
	if prop.Description != "" {
		result["description"] = prop.Description
	}
	if len(prop.Enum) > 0 {
		result["enum"] = prop.Enum
	}
	if len(prop.Properties) > 0 {
		props := make(map[string]any)
		for name, p := range prop.Properties {
			props[name] = convertPropertySchemaToMap(p)
		}
		result["properties"] = props
	}
	if prop.Items != nil {
		result["items"] = convertPropertySchemaToMap(*prop.Items)
	}
	if len(prop.Required) > 0 {
		result["required"] = prop.Required
	}
	if prop.MaxItems > 0 {
		result["maxItems"] = prop.MaxItems
	}
	return result
}

// ConvertInputSchemaToJSON converts a ToolDefinitionInput to json.RawMessage for MCP protocol.
func ConvertInputSchemaToJSON(schema ToolDefinitionInput) json.RawMessage {
	m := ConvertInputSchema(schema)
	b, _ := json.Marshal(m)
	return b
}
