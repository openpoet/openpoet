package session

import (
	"context"
	"fmt"

	"openpoet/internal/browserprofile"
	"openpoet/internal/database"
	"openpoet/internal/secretvalue"
)

// applyBrowserProfiles replaces the session's "playwright" MCP server with one
// server per enabled browser profile of the project (see package
// browserprofile). servers holds buildMCPConfigJSON's entries.
func (m *Manager) applyBrowserProfiles(ctx context.Context, project *database.Project, servers map[string]interface{}, decrypt secretvalue.DecryptFunc) error {
	if m.db == nil || project == nil {
		return nil
	}
	profiles, err := m.db.ListEnabledBrowserProfiles(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("list browser profiles: %w", err)
	}
	if len(profiles) == 0 {
		return nil
	}
	var base *browserprofile.Server
	if raw, ok := servers[browserprofile.BaseServerName].(map[string]interface{}); ok {
		base = &browserprofile.Server{}
		base.Command, _ = raw["command"].(string)
		base.Args, _ = raw["args"].([]string)
		base.Env, _ = raw["env"].(map[string]string)
	}
	named, err := browserprofile.Servers(base, profiles, decrypt)
	if err != nil {
		return err
	}
	if len(named) == 0 {
		return nil
	}
	delete(servers, browserprofile.BaseServerName)
	for _, n := range named {
		entry := map[string]interface{}{"command": n.Server.Command}
		if len(n.Server.Args) > 0 {
			entry["args"] = n.Server.Args
		}
		if len(n.Server.Env) > 0 {
			entry["env"] = n.Server.Env
		}
		servers[n.Name] = entry
	}
	return nil
}
