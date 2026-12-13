package modelcatalog

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"openpoet/internal/agyterms"
)

func countingService(calls *int32, fail bool) *Service {
	return &Service{
		cache:   map[string]entry{},
		pending: map[string]chan struct{}{},
		probes: map[string]func(context.Context) ([]Model, error){
			"antigravity": func(context.Context) ([]Model, error) {
				atomic.AddInt32(calls, 1)
				if fail {
					return nil, errors.New("not signed in")
				}
				return []Model{{ID: "gemini-4-neon-high", Label: "Gemini 4 Neon (High)"}}, nil
			},
			"codex": func(context.Context) ([]Model, error) {
				atomic.AddInt32(calls, 1)
				return []Model{{ID: "gpt-5"}}, nil
			},
		},
		onDemand: onDemandHarnesses,
		bundled:  map[string][]Model{"antigravity": antigravityBundledModels},
	}
}

// Rendering a form or validating a setting asks for the catalog without
// refresh: for Antigravity that never starts agy, and the bundled list keeps
// the picker from being empty.
func TestOnDemandHarnessIsProbedOnlyOnRefresh(t *testing.T) {
	var calls int32
	s := countingService(&calls, false)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		c := s.Get(ctx, "antigravity", false)
		if !c.OnDemand || !c.Bundled || len(c.Models) != len(antigravityBundledModels) || c.Error != "" {
			t.Fatalf("catalog before a refresh = %+v", c)
		}
	}
	if calls != 0 {
		t.Fatalf("agy was probed %d times without an explicit refresh", calls)
	}

	c := s.Get(ctx, "antigravity", true)
	if calls != 1 || len(c.Models) != 1 || !c.OnDemand || c.Bundled {
		t.Fatalf("explicit refresh: calls=%d catalog=%+v", calls, c)
	}
	// Later reads reuse that list, even past its TTL, and never probe again.
	s.mu.Lock()
	e := s.cache["antigravity"]
	e.expires = e.expires.Add(-48 * successTTL)
	s.cache["antigravity"] = e
	s.mu.Unlock()
	if c := s.Get(ctx, "antigravity", false); calls != 1 || len(c.Models) != 1 {
		t.Fatalf("cached read: calls=%d catalog=%+v", calls, c)
	}
}

// A failed reload (not signed in, suspended) keeps the bundled list.
func TestOnDemandFailedRefreshKeepsBundledList(t *testing.T) {
	var calls int32
	s := countingService(&calls, true)
	c := s.Get(context.Background(), "antigravity", true)
	if calls != 1 || c.Error == "" || !c.Bundled || len(c.Models) != len(antigravityBundledModels) {
		t.Fatalf("failed refresh: calls=%d catalog=%+v", calls, c)
	}
	if c := s.Get(context.Background(), "antigravity", false); calls != 1 || len(c.Models) == 0 {
		t.Fatalf("read after a failed refresh: calls=%d catalog=%+v", calls, c)
	}
}

func TestOtherHarnessesStillProbeOnFirstRead(t *testing.T) {
	var calls int32
	s := countingService(&calls, false)
	if c := s.Get(context.Background(), "codex", false); calls != 1 || len(c.Models) != 1 || c.OnDemand || c.Bundled {
		t.Fatalf("codex: calls=%d catalog=%+v", calls, c)
	}
}

func TestNewServiceMarksAntigravityOnDemand(t *testing.T) {
	s := NewService()
	if !s.onDemand["antigravity"] || len(s.bundled["antigravity"]) == 0 {
		t.Fatal("the real service must not probe agy without an explicit refresh, and must ship a list")
	}
}

// fakeAgy puts an `agy` script first on PATH. The real CLI never runs.
func fakeAgy(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	return dir
}

// Without a reload, the real service never starts agy.
func TestAntigravityReadRunsNoProcess(t *testing.T) {
	dir := fakeAgy(t, `touch "$(dirname "$0")/ran"`)
	if c := NewService().Get(context.Background(), "antigravity", false); len(c.Models) == 0 {
		t.Fatalf("catalog = %+v", c)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); !os.IsNotExist(err) {
		t.Fatal("agy was started without a reload")
	}
}

func TestAntigravityProbeReportsSuspension(t *testing.T) {
	fakeAgy(t, `echo 'Fetching available models...'; echo 'This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product.' >&2; exit 1`)
	_, err := probeAntigravity(context.Background())
	if err == nil || !strings.Contains(err.Error(), agyterms.AppealURL) {
		t.Fatalf("err = %v", err)
	}
}

func TestAntigravityProbeReadsFakeListing(t *testing.T) {
	fakeAgy(t, `printf 'Fetching available models...\ngemini-4-neon-high\tGemini 4 Neon (High)\n'`)
	models, err := probeAntigravity(context.Background())
	if err != nil || len(models) != 1 || models[0].ID != "gemini-4-neon-high" || models[0].Label != "Gemini 4 Neon (High)" {
		t.Fatalf("models = %+v, err = %v", models, err)
	}
}
