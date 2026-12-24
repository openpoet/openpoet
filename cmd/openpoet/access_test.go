package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"openpoet/internal/access"
	"openpoet/internal/database"
)

// A single instrumented installation for every configuration, including off.
type pilotSpy struct {
	installs, reads, probes int
	id                      access.Identity
	material                []byte
}

func (s *pilotSpy) install(context.Context) (pilotDependencies, error) {
	s.installs++
	return pilotDependencies{
		transport: s, executor: s,
		authenticate: func(*http.Request) (access.Caller, bool) { return access.Caller{Identity: s.id}, true },
	}, nil
}
func (s *pilotSpy) RoundTrip(req *http.Request) (*http.Response, error) {
	s.reads++
	const name = "projects/123456/secrets/openpoet-pilot-codex-version/versions/7"
	if req.URL.Path != "/v1/"+name+":access" {
		return nil, access.ErrDenied
	}
	payload, err := json.Marshal(map[string]any{"name": name, "payload": map[string]any{
		"data": s.material, "dataCrc32c": fmt.Sprint(crc32.Checksum(s.material, crc32.MakeTable(crc32.Castagnoli))),
	}})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(payload))}, nil
}
func (s *pilotSpy) Probe(_ context.Context, _ access.Destination, p []byte) (string, error) {
	s.probes++
	if !bytes.Equal(p, s.material) {
		return "", access.ErrDenied
	}
	return "2.3.4", nil
}

func TestAccessComposition(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := database.New(filepath.Join(t.TempDir(), "pilot.db"))
	check(err)
	defer db.Close()
	p := database.Project{Name: "sample", Type: "remote", Path: "/home/dev", SSHHost: sql.NullString{String: "192.0.2.1", Valid: true}, SSHUser: sql.NullString{String: "dev", Valid: true}}
	check(db.CreateProject(ctx, &p))
	id := access.Identity{Agent: "worker", Client: "bridge", Session: "first"}
	scope := access.Scope{Project: p.ID, Service: "tool", Operation: "codex.version", Purpose: "compatibility"}
	b := access.New(db, nil, nil)
	e := access.Enrollment{
		Destinations: []access.Destination{{Host: "host", Target: "target", Address: p.SSHHost.String, Account: "account", Login: "dev", Service: scope.Service, Executor: "probe", Revision: "v1", OS: "linux", Environment: "dev", Owner: "owner", Pin: "test-pin", Project: p.ID, Port: 22}},
		Bindings:     []access.Binding{{Identity: id, Project: p.ID}},
		Credentials:  []access.Credential{{ID: "credential", Owner: "owner", Account: "account", Provider: "ssh", ExternalID: "dev", Handle: "gsm:123456:openpoet-pilot-codex-version:7"}},
		Permissions:  []access.Permission{{Principal: id.Agent, Service: scope.Service, Operation: scope.Operation}, {Principal: id.Client, Service: scope.Service, Operation: scope.Operation}},
	}
	for subject, kind := range map[string]string{"owner": "owner", "laptop": "device", id.Agent: "agent", id.Session: "session", id.Client: "client"} {
		e.Principals = append(e.Principals, access.Principal{ID: subject, Kind: kind, Issuer: "example.com", Subject: subject})
	}
	check(b.Enroll(ctx, e))
	check(b.BindDevice(ctx, "owner", id.Session, "laptop"))
	check(b.Grant(ctx, "owner", access.Grant{ID: "grant", Scope: scope, Credential: "credential", Consumer: id.Agent, Client: id.Client, Delivery: "mediated"}))
	body, err := json.Marshal(access.Use{Scope: scope, GrantID: "grant", RequestID: "intent"})
	check(err)
	t.Setenv("OPENPOET_ACCESS_PROJECT_NUMBER", "123456")
	t.Setenv("OPENPOET_ACCESS_VERSION", "7")
	t.Setenv("OPENPOET_ACCESS_EXPIRES_AT", time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	for _, tc := range []struct {
		name, flag, mode string
		status           int
		refuse           bool
	}{
		{"default", "", "", 404, false},
		{"disabled", "", "secret-manager", 404, false},
		{"off", "1", "off", 404, false},
		{"legacyLab", "1", "", 403, false},
		{"lab", "1", "lab", 403, false},
		{"unknown", "1", "other", 404, true},
		{"missingInstaller", "1", "secret-manager", 404, true},
		{"missingAuth", "1", "secret-manager", 404, true},
		{"alias", "1", "secret-manager", 404, true},
		{"pilot", "1", "secret-manager", 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OPENPOET_ACCESS_DEV", tc.flag)
			t.Setenv("OPENPOET_ACCESS_MODE", tc.mode)
			spy := &pilotSpy{id: id, material: []byte(rand.Text())}
			install := spy.install
			switch tc.name {
			case "missingInstaller":
				install = nil
			case "missingAuth":
				install = func(context.Context) (pilotDependencies, error) {
					return pilotDependencies{transport: spy, executor: spy}, nil
				}
			case "alias":
				t.Setenv("OPENPOET_ACCESS_VERSION", "latest")
			}
			r := chi.NewRouter()
			closeLab, err := mountAccess(ctx, r, db, "127.0.0.1", 8080, install)
			if closeLab != nil {
				defer closeLab()
			}
			if (err != nil) != tc.refuse {
				t.Fatal("unexpected configuration outcome")
			}
			if spy.reads != 0 {
				t.Fatal("eager read")
			}
			w := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/api/access/v1/uses", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			r.ServeHTTP(w, req)
			if w.Code != tc.status {
				t.Fatalf("status %d", w.Code)
			}
			if tc.name == "pilot" {
				var receipt access.Receipt
				if spy.installs != 1 || spy.reads != 1 || spy.probes != 1 || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.Result != "2.3.4" || bytes.Contains(w.Body.Bytes(), spy.material) {
					t.Fatal("incorrect pilot dispatch")
				}
			} else if spy.reads != 0 || spy.probes != 0 || (!tc.refuse && spy.installs != 0) {
				t.Fatal("unexpected connector activity")
			}
		})
	}
}
