package access

import (
	"context"
	"openpoet/internal/database"
	"strings"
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

type recordingGuard struct {
	emptyLabHost
	steps string
	fail  bool
}

func (g *recordingGuard) Hold(context.Context, int64, string, string) (func(), error) {
	g.steps += "H"
	return func() { g.steps += "R" }, nil
}
func (g *recordingGuard) VerifyClean(context.Context, int64, string, string) error {
	g.steps += "V"
	return nil
}
func (g *recordingGuard) ResyncAndRecycle(context.Context, int64) error {
	g.steps += "S"
	if g.fail {
		return ErrUnavailable
	}
	return nil
}

func TestCutoverChecksBeforeSync(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	g := &recordingGuard{}
	f.guard = g
	server := &database.MCPServer{Name: "playwright", Command: "tool", Args: "[]", Env: `{"SAMPLE":"invented"}`, Enabled: true}
	check(t, f.db.CreateMCPServer(ctx, server))
	bind := func() error { return f.BindDelivery(ctx, "owner", "tool", "credential", "v1", "profile", "work") }
	if bind() == nil || strings.Contains(g.steps, "S") {
		t.Fatal("inherited legacy data could reach regenerated files")
	}
	check(t, f.db.DeleteMCPServer(ctx, server.ID))
	g.steps = ""
	g.fail = true
	expect(t, bind(), ErrDenied)
	if g.steps != "HVSR" {
		t.Fatal("failed synchronization did not block activation")
	}
	g.steps = ""
	g.fail = false
	check(t, bind())
	if g.steps != "HVSVR" {
		t.Fatal("expected two cleanup checks around recycle")
	}
}
