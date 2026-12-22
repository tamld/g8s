package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Agent names g8s writes into the disposable opencode home. opencode's own
// agents are not a permission boundary: build and plan both allow shell, Code
// Mode and subagents.
const (
	OpenCodeReadOnlyAgent = "g8s-readonly"
	OpenCodeWriteAgent    = "g8s-write"
)

// The profiles deny every action and then allow a few by name, so a tool that
// a later opencode version adds stays denied.
const openCodeAgentTemplate = `---
description: %s
mode: primary
permissions:
  - {action: "*", resource: "*", effect: deny}
  - {action: glob, resource: "*", effect: allow}
  - {action: grep, resource: "*", effect: allow}
  - {action: list, resource: "*", effect: allow}
  - {action: read, resource: "*", effect: allow}
  - {action: read, resource: "*.env", effect: deny}
  - {action: read, resource: "*.env.*", effect: deny}
  - {action: read, resource: "*.env.example", effect: allow}
%s---
Do the task in the prompt with the tools you have. If a tool you need is missing, say so in the answer.
`

var openCodeAgents = map[string]string{
	OpenCodeReadOnlyAgent: fmt.Sprintf(openCodeAgentTemplate, "g8s read-only worker", ""),
	OpenCodeWriteAgent: fmt.Sprintf(openCodeAgentTemplate, "g8s worker that may edit files in its worktree",
		"  - {action: edit, resource: \"*\", effect: allow}\n"),
}

var openCodeAgentName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// openCodeHomeEnv stops opencode from reading the checked-out repository's
// config. A repository could otherwise start MCP servers, or replace a g8s
// agent with one of the same name that allows everything. Both names are set
// because opencode accepts either.
var openCodeHomeEnv = []string{
	"OPENCODE_DISABLE_PROJECT_CONFIG=1",
	"OPENCODE_CONFIG_PROJECT_DISABLE=1",
}

// prepareOpenCodeHome writes the g8s agents, copies the agent the operator's
// template names, and hands over the repository's AGENTS.md, which opencode
// skips together with the project config.
func prepareOpenCodeHome(realHome, home string, argv []string, worktreeDir string) error {
	const configDir = ".config/opencode"
	agentsDir := filepath.Join(home, configDir, "agents")
	if err := os.MkdirAll(agentsDir, 0o700); err != nil {
		return err
	}
	for name, content := range openCodeAgents {
		if err := os.WriteFile(filepath.Join(agentsDir, name+".md"), []byte(content), 0o600); err != nil {
			return err
		}
	}
	if name := openCodeAgentFlag(argv); name != "" && openCodeAgents[name] == "" && openCodeAgentName.MatchString(name) {
		src := filepath.Join(realHome, configDir, "agents", name+".md")
		if err := copyProviderSeed(src, filepath.Join(agentsDir, name+".md")); err != nil {
			return err
		}
	}
	if strings.TrimSpace(worktreeDir) == "" {
		return nil
	}
	root, err := os.OpenRoot(worktreeDir)
	if err != nil {
		return err
	}
	defer root.Close()
	info, err := root.Lstat("AGENTS.md")
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.Mode().IsRegular()) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Size() > maxProviderSeedBytes {
		return fmt.Errorf("AGENTS.md exceeds %d bytes", maxProviderSeedBytes)
	}
	data, err := root.ReadFile("AGENTS.md")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(home, configDir, "AGENTS.md"), data, 0o600)
}

func openCodeAgentFlag(argv []string) string {
	for i, arg := range argv {
		if value, ok := strings.CutPrefix(arg, "--agent="); ok {
			return value
		}
		if arg == "--agent" && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

// dropOpenCodeConfigEnv removes ambient variables that would load a config the
// worker must not see.
func dropOpenCodeConfigEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if !strings.HasPrefix(strings.ToUpper(entry), "OPENCODE_CONFIG") {
			out = append(out, entry)
		}
	}
	return out
}
