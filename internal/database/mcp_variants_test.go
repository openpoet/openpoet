package database

import "testing"

func TestProjectTargetsWindowsFromStoredPathShape(t *testing.T) {
	cases := []struct {
		name    string
		project Project
		want    bool
	}{
		{"native windows path", Project{Type: "remote", Path: `C:\Users\dev\projects\sample`}, true},
		{"sftp windows path", Project{Type: "remote", Path: "/C:/Users/dev/sample"}, true},
		{"lowercase drive", Project{Type: "remote", Path: `d:\srv\app`}, true},
		{"posix remote", Project{Type: "remote", Path: "/home/dev/openpoet"}, false},
		{"posix remote root", Project{Type: "remote", Path: "/"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.project.TargetsWindows(); got != tc.want {
				t.Fatalf("TargetsWindows(%q) = %v, want %v", tc.project.Path, got, tc.want)
			}
		})
	}
}

func TestMCPServerPartsForSelectsVariantPerOS(t *testing.T) {
	server := MCPServer{
		Command: "/home/dev/.nvm/current/bin/playwright-mcp",
		Args:    `["--headless"]`,
		Env:     `{"PLAYWRIGHT_CHROMIUM_SANDBOX":"false"}`,
	}

	// Without a variant the primary command serves every host, which is what
	// every server that predates the variants relies on.
	for _, windows := range []bool{false, true} {
		command, args, env := server.PartsFor(windows)
		if command != server.Command || args != server.Args || env != server.Env {
			t.Fatalf("windows=%v changed a variant-less server: %q %q %q", windows, command, args, env)
		}
	}

	server.CommandWindows = "node"
	server.ArgsWindows = `["C:\\Users\\dev\\AppData\\Roaming\\npm\\node_modules\\@playwright\\mcp\\cli.js","--headless"]`

	command, args, env := server.PartsFor(false)
	if command != server.Command || args != server.Args {
		t.Fatalf("linux target got the windows variant: %q %q", command, args)
	}

	command, args, env = server.PartsFor(true)
	if command != "node" || args != server.ArgsWindows {
		t.Fatalf("windows target did not get the variant: %q %q", command, args)
	}
	// Env has no Windows counterpart here, so it falls back individually.
	if env != server.Env {
		t.Fatalf("windows env did not fall back to the primary one: %q", env)
	}
}

func TestProjectTargetsMacFromStoredPathShape(t *testing.T) {
	cases := []struct {
		name    string
		project *Project
		want    bool
	}{
		{"mac remote", &Project{Type: "remote", Path: "/Users/dev/sample"}, true},
		{"linux remote", &Project{Type: "remote", Path: "/home/dev/sample"}, false},
		{"container remote", &Project{Type: "remote", Path: "/workspace"}, false},
		{"windows remote", &Project{Type: "remote", Path: `C:\Users\dev`}, false},
		{"sftp windows remote", &Project{Type: "remote", Path: "/C:/Users/dev"}, false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.project.TargetsMac(); got != tc.want {
				t.Fatalf("TargetsMac() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGlobalCommandRunsOnLeavesLinuxPathsOutOfMacProjects(t *testing.T) {
	mac := &Project{Type: "remote", Path: "/Users/dev/sample"}
	linux := &Project{Type: "remote", Path: "/home/dev/sample"}
	cases := []struct {
		name    string
		project *Project
		command string
		want    bool
	}{
		{"linux home path on mac", mac, "/home/dev/.nvm/current/bin/playwright-mcp", false},
		{"root home path on mac", mac, "/root/bin/server", false},
		{"snap path on mac", mac, "/snap/bin/node", false},
		{"bare command on mac", mac, "npx", true},
		{"shared path on mac", mac, "/usr/local/bin/playwright-mcp", true},
		{"mac path on mac", mac, "/Users/dev/.nvm/versions/node/v20/bin/playwright-mcp", true},
		{"linux home path on linux", linux, "/home/dev/.nvm/current/bin/playwright-mcp", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := GlobalCommandRunsOn(tc.project, tc.command); got != tc.want {
				t.Fatalf("GlobalCommandRunsOn(%q) = %v, want %v", tc.command, got, tc.want)
			}
		})
	}
}
