package access

import (
	"openpoet/internal/database"
	"testing"
)

func TestAccessReviewDowngrade(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	check(t, f.db.CreateProjectMCPServer(ctx, &database.ProjectMCPServer{ProjectID: f.g.Project, Name: "sample", Command: "tool", Args: "[]", Env: `{"SAMPLE":"invented"}`, Enabled: true}))
	if f.BindDelivery(ctx, "owner", "tool", "credential", "v1", "mcp", "sample") == nil {
		t.Fatal("old reader can still resolve legacy entry")
	}
}
func TestAccessReviewUnverifiedCutover(t *testing.T) {
	f := setup(t)
	b := New(f.db, f.mem, f.now)
	if b.BindDelivery(t.Context(), "owner", "tool", "credential", "v1", "mcp", "test") == nil {
		t.Fatal("no host cleanup proof")
	}
}
