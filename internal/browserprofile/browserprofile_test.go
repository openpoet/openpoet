package browserprofile

import (
	"reflect"
	"strings"
	"testing"

	"openpoet/internal/database"
	"openpoet/internal/secretvalue"
	"openpoet/internal/security"
)

func TestServersBuildsOneServerPerEnabledProfile(t *testing.T) {
	encryptor, err := security.NewEncryptor("browser-profile-test")
	if err != nil {
		t.Fatal(err)
	}
	token, _ := secretvalue.Encrypt(encryptor, "ext-token-value")
	base := &Server{
		Command: "/home/dev/.nvm/current/bin/playwright-mcp",
		Args:    []string{"--extension", "--browser=chrome", "--viewport-size", "1280,720", "--user-data-dir", "/old"},
		Env:     map[string]string{ExtensionTokenEnv: "old-fixed-token", "DEBUG": "pw"},
	}
	profiles := []database.BrowserProfile{
		{Name: "work", Mode: database.BrowserProfileDedicated, Browser: "chrome", UserDataDir: "/home/dev/.cache/openpoet-browser/work", Enabled: true},
		{Name: "personal", Mode: database.BrowserProfileExtension, ExtensionToken: token, Enabled: true},
		{Name: "off", Mode: database.BrowserProfileDedicated, UserDataDir: "/x", Enabled: false},
	}
	got, err := Servers(base, profiles, encryptor.Decrypt)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d servers, want 2: %+v", len(got), got)
	}
	work, personal := got[0], got[1]
	if work.Name != "playwright-work" || personal.Name != "playwright-personal" {
		t.Fatalf("names: %q %q", work.Name, personal.Name)
	}
	wantDedicated := []string{"--viewport-size", "1280,720", "--browser", "chrome", "--user-data-dir", "/home/dev/.cache/openpoet-browser/work"}
	if !reflect.DeepEqual(work.Server.Args, wantDedicated) {
		t.Fatalf("dedicated args = %v, want %v", work.Server.Args, wantDedicated)
	}
	if _, ok := work.Server.Env[ExtensionTokenEnv]; ok {
		t.Fatal("dedicated profile inherited the base extension token")
	}
	if work.Server.Env["DEBUG"] != "pw" || work.Server.Command != base.Command {
		t.Fatalf("base command/env not kept: %+v", work.Server)
	}
	wantExtension := []string{"--viewport-size", "1280,720", "--extension"}
	if !reflect.DeepEqual(personal.Server.Args, wantExtension) {
		t.Fatalf("extension args = %v, want %v", personal.Server.Args, wantExtension)
	}
	if personal.Server.Env[ExtensionTokenEnv] != "ext-token-value" {
		t.Fatal("extension profile did not get its own decrypted token")
	}
}

func TestServersWithoutBaseUsesDefaultCommand(t *testing.T) {
	got, err := Servers(nil, []database.BrowserProfile{{Name: "a", Mode: database.BrowserProfileExtension, Enabled: true}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Server.Command != DefaultCommand || got[0].Server.Env != nil {
		t.Fatalf("got %+v", got[0])
	}
}

func TestServersRejectsDedicatedWithoutDirectory(t *testing.T) {
	_, err := Servers(nil, []database.BrowserProfile{{Name: "a", Mode: database.BrowserProfileDedicated, Enabled: true}}, nil)
	if err == nil || !strings.Contains(err.Error(), "data directory") {
		t.Fatalf("err = %v", err)
	}
}

func TestServersFailsClosedOnUnreadableToken(t *testing.T) {
	encryptor, _ := security.NewEncryptor("browser-profile-a")
	token, _ := secretvalue.Encrypt(encryptor, "x")
	other, _ := security.NewEncryptor("browser-profile-b")
	_, err := Servers(nil, []database.BrowserProfile{{Name: "a", Mode: database.BrowserProfileExtension, ExtensionToken: token, Enabled: true}}, other.Decrypt)
	if err == nil {
		t.Fatal("expected an error for a token the decryptor cannot read")
	}
}

func TestValidName(t *testing.T) {
	for name, want := range map[string]bool{"work": true, "personal-2": true, "": false, "-a": false, "Upper": false, "a b": false, strings.Repeat("a", 41): false} {
		if ValidName(name) != want {
			t.Errorf("ValidName(%q) = %v", name, !want)
		}
	}
}

func TestWithDefaultServesTheDefaultProfileAsPlaywright(t *testing.T) {
	named := []Named{{Name: "playwright-work", Server: Server{Command: "playwright-mcp", Args: []string{"--extension"}}}}
	got := WithDefault(named, "work")
	if len(got) != 2 || got[1].Name != BaseServerName || got[1].Server.Args[0] != "--extension" {
		t.Fatalf("WithDefault = %+v", got)
	}
	if len(WithDefault(named, "")) != 1 || len(WithDefault(named, "missing")) != 1 {
		t.Fatal("no default, or an unknown one, must not add playwright")
	}
}

func TestExtensionProfileNamesItsBrowserProfileDirectory(t *testing.T) {
	base := &Server{Command: "playwright-mcp", Args: []string{"--extension", "--profile-dir-name", "Default"}}
	got, err := Servers(base, []database.BrowserProfile{
		{Name: "personal", Mode: database.BrowserProfileExtension, ProfileDirName: "Profile 1", Enabled: true},
		{Name: "last-used", Mode: database.BrowserProfileExtension, Enabled: true},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"--extension", "--profile-dir-name", "Profile 1"}
	if strings.Join(got[0].Server.Args, "|") != strings.Join(want, "|") {
		t.Fatalf("args = %q, want %q (the base server's own profile directory must not leak)", got[0].Server.Args, want)
	}
	if strings.Join(got[1].Server.Args, "|") != "--extension" {
		t.Fatalf("args without a directory = %q, want only --extension", got[1].Server.Args)
	}
}
