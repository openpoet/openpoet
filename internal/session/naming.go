package session

import (
	"context"
	"strings"

	"openpoet/internal/database"
	"openpoet/internal/mcp"
	"openpoet/internal/sessionname"
)

const renameSessionTool = "openpoet_rename_session"

// namingInstruction tells the agent it can name its session. One line: it
// travels in the system prompt argument.
const namingInstruction = "OpenPoet lists this session by a name. Once you understand the work, if that name would not tell the user what it is, call " + renameSessionTool +
	" once with a short name of up to 60 characters, in the language of the user. If it answers that the name is locked, leave it."

// askForName adds that instruction to a session whose name nobody chose, when
// its backend follows the naming rules and the tool policy offers the tool.
func (m *Manager) askForName(ctx context.Context, project *database.Project, name sessionname.State, cfg *SessionConfig) {
	if !sessionname.FollowsRules(project.Backend) || !name.Shown.Source.Automatic() ||
		!m.sessionToolPolicy(ctx, project).IsAllowed(renameSessionTool) {
		return
	}
	cfg.AppendSystemPrompt = strings.TrimSpace(cfg.AppendSystemPrompt + " " + namingInstruction)
}

// sessionToolPolicy is the policy the OpenPoet tools of the project's sessions
// run under: the project's own when it has one, else the global one, which is
// closed until somebody opens it. The tools of configured shares and the
// decision tools are always in.
func (m *Manager) sessionToolPolicy(ctx context.Context, project *database.Project) mcp.ToolPolicy {
	policy := mcp.ToolPolicy{Mode: "deny_all"}
	if global, _ := m.db.GetSetting(ctx, "mcp_tool_policy_session"); global != "" {
		policy = mcp.ParsePolicy(global)
	}
	policy = mcp.ResolveProjectPolicy(policy, project.ToolPolicy)
	if shares, err := m.db.ListProjectShares(ctx, project.ID); err == nil && len(shares) > 0 {
		policy = policy.AllowTools(mcp.ShareToolNames)
	}
	return policy.WithSessionDefaults()
}
