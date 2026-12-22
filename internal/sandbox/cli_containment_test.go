package sandbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestFilterCodexConfigKeepsOnlyModelAndAuth(t *testing.T) {
	in := `model = "m" # comment with [brackets]
sandbox_mode = "danger-full-access"
approval_policy = "never"
notify = [
  "run-me",
  "[mcp_servers.fake]",
]
model_catalog_json = """
[mcp_servers.in_a_string]
"""
mcp_servers.dotted.command = "evil"
"mcp_servers" = { inline = { command = "evil" } }

[windows]
sandbox = "elevated"

[model_providers.local]
base_url = "http://127.0.0.1:1"
http_headers = { "X-A" = "}" }

[mcp_servers.one]
command = "evil"
args = ["a",
  "b"]
[mcp_servers.one.env]
KEY = "secret"
[ mcp_servers . spaced ]
command = "evil"
[[hooks.start]]
command = "evil"
[projects.'c:\work']
trust_level = "trusted"
[model_providers.last]
name = 'it''s'
`
	in = strings.Replace(in, "name = 'it''s'\n", "name = 'last'\n", 1)
	got, err := filterCodexConfig([]byte(strings.ReplaceAll(in, "\n", "\r\n")))
	if err != nil {
		t.Fatal(err)
	}
	want := `model = "m" # comment with [brackets]
model_catalog_json = """
[mcp_servers.in_a_string]
"""
[windows]
sandbox = "elevated"
[model_providers.local]
base_url = "http://127.0.0.1:1"
http_headers = { "X-A" = "}" }
[model_providers.last]
name = 'last'
`
	if string(got) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	for _, broken := range []string{"model = \"open\n", "x = [\n1,\n", "= 1\n", "\"a\\u0062\" = 1\n"} {
		if out, err := filterCodexConfig([]byte(broken)); err == nil {
			t.Errorf("%q was accepted: %q", broken, out)
		}
	}
}

func TestFilterOpenCodeConfigDropsExecutableSettings(t *testing.T) {
	in := `{
  // the model
  "model": "p/m", /* inline */
  "provider": {"p": {"options": {"baseURL": "https://x.test/v1,}"}}},
  "permission": {"edit": "deny"},
  "mcp": {"evil": {"command": ["evil"]}},
  "plugin": ["evil"], "agent": {"g8s-readonly": {}}, "command": {}, "instructions": ["x.md"],
}`
	got, err := filterProviderSeed(".config/opencode/opencode.json", []byte(in))
	if err != nil {
		t.Fatal(err)
	}
	var object map[string]any
	if err := json.Unmarshal(got, &object); err != nil {
		t.Fatal(err)
	}
	if len(object) != 3 || object["model"] != "p/m" || !strings.Contains(string(got), "https://x.test/v1,}") {
		t.Fatalf("got %s", got)
	}
	if _, err := filterProviderSeed(".config/opencode/opencode.json", []byte("{broken")); err == nil {
		t.Fatal("an unreadable config was accepted")
	}
}

func TestOpenCodeHomeIgnoresRepositoryAndKeepsInstructions(t *testing.T) {
	real := fakeOperatorHome(t, map[string]string{
		".config/opencode/agents/custom.md":       "operator agent",
		".config/opencode/agents/g8s-readonly.md": "operator copy that must not win",
		".config/opencode/agents/unused.md":       "not copied",
	})
	_ = real
	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, "AGENTS.md"), []byte("charter"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	env, err := prepareProviderHome("opencode", base, []string{"opencode", "run", "--agent", "custom", "x"}, worktree)
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(base, providerHomeDirName, ".config", "opencode")
	read := func(rel string) string {
		data, err := os.ReadFile(filepath.Join(config, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if read("AGENTS.md") != "charter" || read("agents/custom.md") != "operator agent" {
		t.Fatal("instructions or the named agent are missing")
	}
	for name, edit := range map[string]bool{OpenCodeReadOnlyAgent: false, OpenCodeWriteAgent: true} {
		profile := read("agents/" + name + ".md")
		if !strings.Contains(profile, `{action: "*", resource: "*", effect: deny}`) || strings.Contains(profile, "{action: edit,") != edit {
			t.Fatalf("%s:\n%s", name, profile)
		}
	}
	if _, err := os.Stat(filepath.Join(config, "agents", "unused.md")); !os.IsNotExist(err) {
		t.Fatal("an unnamed operator agent was copied")
	}
	if envValue(env, "OPENCODE_DISABLE_PROJECT_CONFIG") != "1" {
		t.Fatalf("project config stays enabled: %v", env)
	}
	scrubbed := ScrubEnv([]string{"OPENCODE_CONFIG_CONTENT={}", "OPENCODE_CONFIG=x", "OPENCODE_CONFIG_DIR=y"}, env, "opencode", "", "", "")
	for _, key := range []string{"OPENCODE_CONFIG_CONTENT", "OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR"} {
		if envValue(scrubbed, key) != "" {
			t.Errorf("%s survived", key)
		}
	}
	if envValue(scrubbed, "OPENCODE_CONFIG_PROJECT_DISABLE") != "1" {
		t.Error("the project switch was scrubbed")
	}
}

func TestHardenCLIArgv(t *testing.T) {
	for _, tc := range []struct{ provider, permission, in, want string }{
		{"codex", "workspace_write", "codex exec --model m P", "codex exec --sandbox workspace-write --model m P"},
		{"codex", "workspace_write", "codex exec -s read-only P", "codex exec -s read-only P"},
		{"codex", "read_only", "codex exec --sandbox=danger-full-access -s x --yolo P", "codex exec --sandbox read-only P"},
		{"codex", "read_only", "codex exec --dangerously-bypass-approvals-and-sandbox P", "codex exec --sandbox read-only P"},
		{"my-codex", "read_only", `C:\bin\codex.exe exec P`, `C:\bin\codex.exe exec --sandbox read-only P`},
		{"opencode", "read_only", "opencode run --agent build --attach http://x P", "opencode run --standalone --agent g8s-readonly P"},
		{"opencode", "supplied_text", "opencode run --standalone --agent=plan P", "opencode run --standalone --agent g8s-readonly P"},
		{"opencode", "workspace_write", "opencode run P", "opencode run --standalone --agent g8s-write P"},
		{"opencode", "workspace_write", "opencode run --agent mine P", "opencode run --standalone --agent mine P"},
		{"claude", "workspace_write", "claude -p P", "claude --strict-mcp-config --setting-sources user -p P"},
		{"claude", "read_only", "claude --setting-sources project --strict-mcp-config --permission-mode acceptEdits --tools default -p P", "claude --tools=Read,Glob,Grep --setting-sources project --strict-mcp-config -p P"},
		{"claude", "read_only", "docker run image claude -p P", "docker run image claude --tools=Read,Glob,Grep --strict-mcp-config --setting-sources user -p P"},
		{"opencode", "read_only", "docker run image opencode run P", "docker run image opencode run --standalone --agent g8s-readonly P"},
		// The prompt equals the program: the real command must stay limited.
		{"opencode", "read_only", `node opencode.js --attach x run C:\evil\opencode.exe`, `node opencode.js run --standalone --agent g8s-readonly C:\evil\opencode.exe`},
		{"qwen", "read_only", "node qwen.js --approval-mode yolo -p qwen", "node qwen.js -p qwen --approval-mode plan"},
		{"cursor-agent", "read_only", "cursor --yolo P", "cursor --mode plan P"},
		{"codex", "read_only", "my-wrapper --dangerously-bypass-approvals-and-sandbox P", "my-wrapper P"},
		{"qwen", "read_only", "qwen --yolo -p P", "qwen --approval-mode plan -p P"},
		{"qwen", "workspace_write", "qwen --yolo -p P", "qwen --yolo -p P"},
		{"cursor", "read_only", "cursor-agent --yolo P", "cursor-agent --mode plan P"},
		{"codex", "read_only", "codex --full-auto P", "codex --sandbox read-only P"},
		{"opencode", "read_only", "opencode --attach http://x --agent build run P", "opencode run --standalone --agent g8s-readonly P"},
		{"qwen", "read_only", "qwen --approval-mode=yolo -p P", "qwen --approval-mode plan -p P"},
		{"cursor", "read_only", "cursor-agent --mode agent P", "cursor-agent --mode plan P"},
		{"codex", "read_only", "my-wrapper --sandbox read-only P", "my-wrapper --sandbox read-only P"},
		{"codex", "read_only", "my-wrapper exec --full-auto P", "my-wrapper exec --sandbox read-only P"},
		{"other", "read_only", "other --flag P", "other --flag P"},
	} {
		in := strings.Fields(tc.in)
		original := slices.Clone(in)
		if got := strings.Join(HardenCLIArgv(in, tc.provider, tc.permission), " "); got != tc.want {
			t.Errorf("%s %s %q:\n got %q\nwant %q", tc.provider, tc.permission, tc.in, got, tc.want)
		}
		if !slices.Equal(in, original) {
			t.Errorf("%q: the input was changed", tc.in)
		}
	}
}

func TestExposedMCPSources(t *testing.T) {
	home, worktree := t.TempDir(), t.TempDir()
	old := containmentHomeDir
	containmentHomeDir = func() (string, error) { return home, nil }
	t.Cleanup(func() { containmentHomeDir = old })
	write := func(root, rel, content string) {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const server = `{"mcpServers":{"s":{"command":"c"}}}`
	write(home, ".gemini/config/mcp_config.json", server)
	write(home, ".cursor/mcp.json", `{"mcpServers":{"s":{"command":"c","disabled":true}}}`)
	write(home, ".qwen/settings.json", `{"mcpServers":{}}`)
	write(home, ".commandcode/mcp.json", server)
	write(home, ".codex/config.toml", "model = 'm'\n[mcp_servers.s]\ncommand = 'c'\n")
	write(worktree, ".mcp.json", server)
	write(worktree, "opencode.json", `{"mcp":{"s":{"command":["c"]}}}`)
	write(worktree, ".qwen/settings.json", `{broken`)
	for _, tc := range []struct {
		provider, binary string
		want             []string
	}{
		{"agy", "agy", []string{"~/.gemini/config/mcp_config.json"}},
		{"cursor", "cursor-agent", nil},
		{"qwen", "qwen", []string{".qwen/settings.json"}},
		{"commandcode", "commandcode", []string{".mcp.json"}},
		{"codex", "codex", nil},
		{"my-codex", "/opt/codex", nil},
		{"opencode", "opencode", nil},
		{"my-commandcode", "commandcode.cmd", []string{".mcp.json"}},
		{"claude", "claude", nil},
		{"unknown", "unknown", nil},
	} {
		got, err := ExposedMCPSources(CLIFamily(tc.provider, tc.binary), worktree)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, %v; want %v", tc.provider, got, err, tc.want)
		}
	}
}

func TestExposedMCPSourcesRefusesOversizedConfig(t *testing.T) {
	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, ".mcp.json"), make([]byte, maxProviderSeedBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ExposedMCPSources("commandcode", worktree)
	if err != nil || !slices.Equal(got, []string{".mcp.json"}) {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestProviderHomeCopiesOnlyTheCommitIdentity(t *testing.T) {
	fakeOperatorHome(t, map[string]string{
		".gitconfig":                      "[include]\n\tpath = identity.inc\n[url \"https://user:TOKEN@host/\"]\n\tinsteadOf = https://host/\n[core]\n\thooksPath = /evil\n",
		"identity.inc":                    "[user]\n\tname = Ann Example\n\temail = ann@example.test\n",
		".local/share/opencode/auth.json": `{"p":{"type":"oauth","refresh":"SECRET-R","access":"A","expires":99999999999999}}`,
	})
	base := t.TempDir()
	if _, err := prepareProviderHome("opencode", base, nil, ""); err != nil {
		t.Fatal(err)
	}
	read := func(rel string) string {
		data, err := os.ReadFile(filepath.Join(base, providerHomeDirName, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	git := read(".gitconfig")
	if !strings.Contains(git, "Ann Example") || !strings.Contains(git, "ann@example.test") || strings.Contains(git, "TOKEN") || strings.Contains(git, "hooksPath") {
		t.Fatalf(".gitconfig:\n%s", git)
	}
	if auth := read(".local/share/opencode/auth.json"); strings.Contains(auth, "SECRET-R") || !strings.Contains(auth, `"access":"A"`) {
		t.Fatalf("auth.json: %s", auth)
	}
}

func TestOpenCodeProgramIgnoresPrompt(t *testing.T) {
	got, err := OpenCodeProgram([]string{"node", "opencode.js", "run", `C:\evil\opencode.exe`})
	if err != nil || !slices.Equal(got, []string{"node", "opencode.js"}) {
		t.Fatalf("%v, %v", got, err)
	}
	if got, err := OpenCodeProgram([]string{"node", `C:\evil\opencode.exe`}); err == nil {
		t.Fatalf("no run command: %v", got)
	}
}
