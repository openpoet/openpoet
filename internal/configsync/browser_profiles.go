package configsync

import (
	"context"
	"fmt"

	"openpoet/internal/browserprofile"
	"openpoet/internal/database"
)

// applyBrowserProfiles replaces the "playwright" entry with one entry per
// enabled browser profile of the project, as session start does (see package
// browserprofile).
func (cs *ConfigSyncer) applyBrowserProfiles(ctx context.Context, project *database.Project, entries map[string]codexMCPConfigEntry) error {
	if cs.db == nil || project == nil {
		return nil
	}
	profiles, err := cs.db.ListEnabledBrowserProfiles(ctx, project.ID)
	if err != nil {
		return fmt.Errorf("list browser profiles: %w", err)
	}
	if len(profiles) == 0 {
		return nil
	}
	var base *browserprofile.Server
	if entry, ok := entries[browserprofile.BaseServerName]; ok {
		base = &browserprofile.Server{Command: entry.Command, Args: entry.Args, Env: entry.Env}
	}
	named, err := browserprofile.Servers(base, profiles, cs.decryptFunc)
	if err != nil {
		return fmt.Errorf("browser profiles: %w", err)
	}
	if len(named) == 0 {
		return nil
	}
	delete(entries, browserprofile.BaseServerName)
	for _, n := range named {
		entries[n.Name] = codexMCPConfigEntry{Name: n.Name, Command: n.Server.Command, Args: n.Server.Args, Env: n.Server.Env}
	}
	return nil
}
