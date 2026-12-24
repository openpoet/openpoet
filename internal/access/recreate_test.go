package access

import (
	"openpoet/internal/database"
	"testing"
)

func TestCannotResurrectLegacy(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	check(t, f.BindDelivery(ctx, "owner", "tool", "credential", "v1", "mcp", "sample"))
	if f.db.CreateMCPServer(ctx, &database.MCPServer{Name: "SAMPLE", Command: "tool", Env: "{}", Args: "[]", Enabled: true}) == nil {
		t.Error("legacy global reader sees a recreated source")
	}
	if f.db.CreateProjectMCPServer(ctx, &database.ProjectMCPServer{ProjectID: f.g.Project, Name: "sample", Command: "tool", Env: "{}", Args: "[]", Enabled: true}) == nil {
		t.Error("legacy project reader sees a recreated source")
	}
	if _, e := f.db.Exec("UPDATE mcp_servers SET name='sample' WHERE name='other'"); e != nil {
		t.Fatal(e)
	}
	check(t, f.db.CreateMCPServer(ctx, &database.MCPServer{Name: "other", Command: "tool", Env: "{}", Args: "[]", Enabled: true}))
	if _, e := f.db.Exec("UPDATE mcp_servers SET name='sample' WHERE name='other'"); e == nil {
		t.Fatal("rename bypass")
	}
}
