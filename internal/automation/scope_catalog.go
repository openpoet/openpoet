package automation

// ScopeInfo describes a scope to the person who grants it.
type ScopeInfo struct {
	Name        Scope  `json:"name"`
	Group       string `json:"group"`
	Description string `json:"description"`
	// Sensitive marks a scope that runs commands, handles credentials or
	// takes a decision that is normally the person's.
	Sensitive bool `json:"sensitive"`
}

// scopeCatalog lists every scope, in the order it is shown. It is also what
// makes a scope known: a new scope needs its entry here to be granted.
var scopeCatalog = []ScopeInfo{
	{Name: ScopeProjectsRead, Group: "Projects", Description: "See projects, their settings and shares"},
	{Name: ScopeProjectsWrite, Group: "Projects", Description: "Create, change and delete projects"},
	{Name: ScopeTagsRead, Group: "Projects", Description: "See tags"},
	{Name: ScopeTagsWrite, Group: "Projects", Description: "Create, change and delete tags"},
	{Name: ScopeGroupsRead, Group: "Projects", Description: "See project groups (coordination tags)"},
	{Name: ScopeTasksRead, Group: "Tasks", Description: "See tasks and their history"},
	{Name: ScopeTasksWrite, Group: "Tasks", Description: "Create, change, approve and delete tasks"},
	{Name: ScopeWorkRunsRead, Group: "Tasks", Description: "See work runs"},
	{Name: ScopeWorkRunsWrite, Group: "Tasks", Description: "Start and update work runs"},
	{Name: ScopePlansRead, Group: "Tasks", Description: "See plans"},
	{Name: ScopePlansWrite, Group: "Tasks", Description: "Submit and change plans"},
	{Name: ScopeReportsRead, Group: "Tasks", Description: "Read the daily report"},
	{Name: ScopeSessionsRead, Group: "Sessions", Description: "See sessions, their status and messages"},
	{Name: ScopeSessionsWrite, Group: "Sessions", Description: "Start, stop and message sessions, and answer their prompts", Sensitive: true},
	{Name: ScopeSessionsControl, Group: "Sessions", Description: "Reserved: no command asks for it today"},
	{Name: ScopeSessionsUnsafe, Group: "Sessions", Description: "Reserved: no command asks for it today"},
	{Name: ScopeHooksRespond, Group: "Sessions", Description: "Answer the permission requests of sessions", Sensitive: true},
	{Name: ScopeConflictsRead, Group: "Sessions", Description: "See file conflicts between sessions"},
	{Name: ScopeWorkspacesRead, Group: "Sessions", Description: "See session workspaces (git worktrees)"},
	{Name: ScopeWorkspacesWrite, Group: "Sessions", Description: "Create, remove and discard session workspaces"},
	{Name: ScopeBlackboardRead, Group: "Sessions", Description: "Read the shared notes of coordinated sessions"},
	{Name: ScopeBlackboardWrite, Group: "Sessions", Description: "Write the shared notes of coordinated sessions"},
	{Name: ScopeDecisionsRead, Group: "Decisions and notifications", Description: "See decision cards"},
	{Name: ScopeDecisionsWrite, Group: "Decisions and notifications", Description: "Create, change and cancel decision cards"},
	{Name: ScopeDecisionsAnswer, Group: "Decisions and notifications", Description: "Answer decision cards on your behalf", Sensitive: true},
	{Name: ScopeNotificationsRead, Group: "Decisions and notifications", Description: "See notifications"},
	{Name: ScopeNotificationsWrite, Group: "Decisions and notifications", Description: "Mark notifications as read and manage push delivery"},
	{Name: ScopeNotificationsAck, Group: "Decisions and notifications", Description: "Reserved: no command asks for it today"},
	{Name: ScopeEventsRead, Group: "Decisions and notifications", Description: "Follow the event feed (what happens in OpenPoet, live)"},
	{Name: ScopeApprovalsGrant, Group: "Approvals", Description: "Approve actions that need approval, for other clients", Sensitive: true},
	{Name: ScopeApprovalsSelf, Group: "Approvals", Description: "Also approve its own actions (with approvals:grant)", Sensitive: true},
	{Name: ScopeApprovalsWaived, Group: "Approvals", Description: "Run actions that need approval without asking anyone", Sensitive: true},
	{Name: ScopeFilesRead, Group: "Files and code", Description: "Read files of projects and sessions"},
	{Name: ScopeFilesWrite, Group: "Files and code", Description: "Write and upload files in projects and sessions", Sensitive: true},
	{Name: ScopeGitRead, Group: "Files and code", Description: "See git status, history and diffs"},
	{Name: ScopeGitWrite, Group: "Files and code", Description: "Stage and commit changes"},
	{Name: ScopeDocumentsRead, Group: "Files and code", Description: "Read artifacts and documents"},
	{Name: ScopeDocumentsWrite, Group: "Files and code", Description: "Create and change artifacts and documents"},
	{Name: ScopeEnvironmentsRead, Group: "Files and code", Description: "See project containers and their logs"},
	{Name: ScopeEnvironmentsManage, Group: "Files and code", Description: "Approve, start and stop project containers", Sensitive: true},
	{Name: ScopeAIRead, Group: "AI and tools", Description: "See the status of the AI assistant"},
	{Name: ScopeAIUse, Group: "AI and tools", Description: "Use the AI assistant (spends tokens)"},
	{Name: ScopeAIWrite, Group: "AI and tools", Description: "Manage assistant conversations and suggestions"},
	{Name: ScopeAIConfigsRead, Group: "AI and tools", Description: "See AI provider settings, without keys"},
	{Name: ScopeAIConfigsWrite, Group: "AI and tools", Description: "Change AI providers and which one is used where"},
	{Name: ScopeAgentsRead, Group: "AI and tools", Description: "See assistant agents"},
	{Name: ScopeAgentsWrite, Group: "AI and tools", Description: "Create, change and delete assistant agents"},
	{Name: ScopeSkillsRead, Group: "AI and tools", Description: "See skills"},
	{Name: ScopeSkillsWrite, Group: "AI and tools", Description: "Create, change and delete skills"},
	{Name: ScopeMCPRead, Group: "AI and tools", Description: "See MCP servers"},
	{Name: ScopeMCPWrite, Group: "AI and tools", Description: "Change MCP servers, which run commands", Sensitive: true},
	{Name: ScopeToolsRead, Group: "AI and tools", Description: "See custom tools and tool policies"},
	{Name: ScopeToolsWrite, Group: "AI and tools", Description: "Create, change and delete custom tools, which run commands", Sensitive: true},
	{Name: ScopeToolsExecute, Group: "AI and tools", Description: "Run tools", Sensitive: true},
	{Name: ScopeToolsPolicy, Group: "AI and tools", Description: "Change which tools are allowed", Sensitive: true},
	{Name: ScopeVoiceUse, Group: "AI and tools", Description: "Transcribe audio"},
	{Name: ScopeTokenUsageRead, Group: "AI and tools", Description: "See token usage"},
	{Name: ScopeTokenUsageWrite, Group: "AI and tools", Description: "Clear the token usage history"},
	{Name: ScopeSettingsRead, Group: "System", Description: "See OpenPoet settings"},
	{Name: ScopeSettingsWrite, Group: "System", Description: "Change OpenPoet settings", Sensitive: true},
	{Name: ScopeConfigWrite, Group: "System", Description: "Send skills and configuration to the projects"},
	{Name: ScopeCredentialsRead, Group: "System", Description: "See whether the MCP API key is set, never its value"},
	{Name: ScopeCredentialsUse, Group: "System", Description: "Use stored credentials, such as SSH keys", Sensitive: true},
	{Name: ScopeCredentialsWrite, Group: "System", Description: "Store, replace and remove credentials", Sensitive: true},
	{Name: ScopeTunnelRead, Group: "System", Description: "See remote access and paired devices"},
	{Name: ScopeTunnelAdmin, Group: "System", Description: "Manage remote access and paired devices", Sensitive: true},
	{Name: ScopeUpdateRead, Group: "System", Description: "Check for OpenPoet updates"},
	{Name: ScopeUpdateExecute, Group: "System", Description: "Install OpenPoet updates", Sensitive: true},
}

// ScopeCatalog returns every scope that exists, grouped and described.
func ScopeCatalog() []ScopeInfo {
	return append([]ScopeInfo(nil), scopeCatalog...)
}
