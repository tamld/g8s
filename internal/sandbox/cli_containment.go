package sandbox

import (
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// containmentHomeDir is swappable in tests.
var containmentHomeDir = os.UserHomeDir

// CLIFamily names the CLI an attempt starts, also when the operator registered
// it under another provider name.
func CLIFamily(providerName, binary string) string {
	base := strings.ToLower(path.Base(strings.ReplaceAll(binary, `\`, "/")))
	for _, ext := range []string{".exe", ".cmd", ".bat"} {
		base = strings.TrimSuffix(base, ext)
	}
	switch base {
	case "codex", "opencode", "commandcode", "qwen", "claude", "agy":
		return base
	case "cursor-agent":
		return "cursor"
	}
	name := strings.ToLower(strings.TrimSpace(providerName))
	if name == "cursor-agent" {
		return "cursor"
	}
	return name
}

// HardenCLIArgv makes the task permission explicit on the command line, so the
// attempt never depends on the operator's own CLI defaults.
func HardenCLIArgv(argv []string, providerName, permission string) []string {
	if len(argv) == 0 {
		return argv
	}
	readOnly := IsReadPermission(permission)
	if readOnly {
		argv = dropFlags(argv, nil, []string{"--yolo", "--dangerously-skip-permissions", "--dangerously-bypass-approvals-and-sandbox", "--full-auto"})
	}
	family := CLIFamily(providerName, argv[0])
	if sub := cliSubcommand[family]; sub != "" && CLIFamily("", argv[0]) == "" && !slices.Contains(argv, sub) {
		return argv // a wrapper program with unknown flags
	}
	switch family {
	case "qwen":
		if readOnly {
			argv = dropFlags(argv, []string{"--approval-mode"}, nil)
			return insertFlags(argv, family, "--approval-mode", "plan")
		}
	case "cursor":
		if readOnly {
			argv = dropFlags(argv, []string{"--mode"}, nil)
			return insertFlags(argv, family, "--mode", "plan")
		}
	case "codex":
		if readOnly {
			argv = dropFlags(argv, []string{"--sandbox", "-s"}, nil)
			return insertFlags(argv, family, "--sandbox", "read-only")
		}
		if !hasFlag(argv, "--sandbox", "-s", "--dangerously-bypass-approvals-and-sandbox") {
			return insertFlags(argv, family, "--sandbox", "workspace-write")
		}
	case "opencode":
		// Without --standalone the run executes in the operator's background
		// service, outside this attempt's process tree and environment.
		argv = dropFlags(argv, []string{"--server", "--attach"}, []string{"--standalone"})
		insert := []string{"--standalone"}
		if readOnly {
			argv = dropFlags(argv, []string{"--agent"}, nil)
			insert = append(insert, "--agent", OpenCodeReadOnlyAgent)
		} else if !hasFlag(argv, "--agent") {
			insert = append(insert, "--agent", OpenCodeWriteAgent)
		}
		return insertFlags(argv, family, insert...)
	case "claude":
		var insert []string
		if readOnly {
			// Without this, the operator's own allow rules decide what a
			// read-only worker may do. The joined form keeps the flag, which
			// takes several values, from consuming the next argument.
			argv = dropFlags(argv, []string{"--tools", "--permission-mode"}, []string{"--allow-dangerously-skip-permissions"})
			insert = append(insert, "--tools=Read,Glob,Grep")
		}
		if !hasFlag(argv, "--strict-mcp-config") {
			insert = append(insert, "--strict-mcp-config")
		}
		// The settings of a repository can start programs through hooks, and
		// print mode does not ask whether to trust the directory.
		if !hasFlag(argv, "--setting-sources") {
			insert = append(insert, "--setting-sources", "user")
		}
		return insertFlags(argv, family, insert...)
	}
	return argv
}

var cliSubcommand = map[string]string{"codex": "exec", "opencode": "run"}

// insertFlags puts flags behind the subcommand, or behind the program when the
// template has no subcommand. A wrapper such as "docker run image opencode run"
// has arguments of its own, so the search starts at the CLI's name. The prompt
// can equal that name: then no subcommand follows, and the first one counts.
func insertFlags(argv []string, family string, flags ...string) []string {
	program := max(slices.IndexFunc(argv, func(arg string) bool { return CLIFamily("", arg) == family }), 0)
	at := program + 1
	if sub := cliSubcommand[family]; sub != "" {
		if i := slices.Index(argv[program:], sub); i >= 0 {
			at = program + i + 1
		} else {
			at = max(slices.Index(argv, sub)+1, 1)
		}
	}
	return slices.Insert(slices.Clone(argv), at, flags...)
}

// IsReadPermission reports whether a permission forbids every write.
func IsReadPermission(permission string) bool {
	switch strings.ToLower(strings.TrimSpace(permission)) {
	case "read_only", "automation_read", "supplied_text":
		return true
	}
	return false
}

// PromptArgument keeps a prompt that starts with a dash from becoming a flag.
func PromptArgument(prompt string) string {
	if strings.HasPrefix(prompt, "-") {
		return " " + prompt
	}
	return prompt
}

func hasFlag(argv []string, names ...string) bool {
	for _, arg := range argv {
		name, _, _ := strings.Cut(arg, "=")
		if slices.Contains(names, name) {
			return true
		}
	}
	return false
}

// dropFlags returns argv without the named flags; valued flags also lose
// their value.
func dropFlags(argv, valued, plain []string) []string {
	out := make([]string, 0, len(argv)+3)
	for i := 0; i < len(argv); i++ {
		name, _, joined := strings.Cut(argv[i], "=")
		if slices.Contains(plain, name) {
			continue
		}
		if slices.Contains(valued, name) {
			if !joined {
				i++
			}
			continue
		}
		out = append(out, argv[i])
	}
	return out
}

// mcpSource is a config file from which a CLI loads MCP servers.
type mcpSource struct{ user, project []string }

var mcpSources = map[string]mcpSource{
	"agy":         {user: []string{".gemini/config/mcp_config.json", ".gemini/settings.json"}, project: []string{".gemini/settings.json"}},
	"qwen":        {user: []string{".qwen/settings.json"}, project: []string{".qwen/settings.json"}},
	"cursor":      {user: []string{".cursor/mcp.json"}, project: []string{".cursor/mcp.json"}},
	"commandcode": {user: []string{".commandcode/mcp.json", ".commandcode/settings.json"}, project: []string{".mcp.json", ".commandcode/mcp.json", ".commandcode/settings.json"}},
	"codex":       {user: []string{".codex/config.toml"}, project: []string{".codex/config.toml"}},
	"opencode":    {user: []string{".config/opencode/opencode.json"}, project: []string{"opencode.json", "opencode.jsonc", ".opencode/opencode.json"}},
}

// ExposedMCPSources lists the config files that would start MCP servers in an
// attempt. Those servers run with the operator's credentials, and neither the
// permission profile nor the diff firewall sees what they do.
func ExposedMCPSources(family, worktreeDir string) ([]string, error) {
	src := mcpSources[family]
	if RedirectsProviderHome(family) {
		// The disposable home holds a filtered copy. codex ignores project
		// config of an untrusted directory and opencode is told to skip it;
		// commandcode has no switch for its project files.
		src.user = nil
		if family != "commandcode" {
			src.project = nil
		}
	}
	var found []string
	if len(src.user) > 0 {
		home, err := containmentHomeDir()
		if err != nil {
			return nil, err
		}
		for _, rel := range src.user {
			if declaresMCPServers(filepath.Join(home, rel)) {
				found = append(found, "~/"+rel)
			}
		}
	}
	if strings.TrimSpace(worktreeDir) != "" {
		for _, rel := range src.project {
			if declaresMCPServers(filepath.Join(worktreeDir, rel)) {
				found = append(found, rel)
			}
		}
	}
	return found, nil
}

var tomlMCPServers = regexp.MustCompile(`(?m)^\s*\[*\s*["']?mcp_servers["']?\s*[.=\]]`)

// declaresMCPServers counts a file that it cannot read or parse, or that is too
// large for a config, as a declaration.
func declaresMCPServers(file string) bool {
	info, err := os.Stat(file)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxProviderSeedBytes {
		return true
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return true
	}
	if strings.HasSuffix(file, ".toml") {
		return tomlMCPServers.Match(data)
	}
	var object map[string]json.RawMessage
	if err := json.Unmarshal(StripJSONComments(data), &object); err != nil {
		return len(strings.TrimSpace(string(data))) > 0
	}
	for _, key := range []string{"mcpServers", "mcp", "servers"} {
		var servers map[string]struct {
			Disabled bool `json:"disabled"`
		}
		raw, ok := object[key]
		if !ok || string(raw) == "null" {
			continue
		}
		if err := json.Unmarshal(raw, &servers); err != nil {
			return true
		}
		for _, server := range servers {
			if !server.Disabled {
				return true
			}
		}
	}
	return false
}
