package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
)

var openCodeRiskyActions = [...]string{
	"edit", "shell", "execute", "task", "subagent", "external_directory", "browser", "automation.create",
}

type openCodeRule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

type openCodeAgent struct {
	ID          string         `json:"id"`
	Permissions []openCodeRule `json:"permissions"`
}

// OpenCodeVerdict says which risky actions the rules of an agent leave open.
type OpenCodeVerdict struct {
	Agent         string   `json:"agent"`
	DeniedActions []string `json:"denied_actions"`
	OpenActions   []string `json:"open_actions"`
	Verdict       string   `json:"verdict"`
}

// OpenCodeAgentFromArgv returns the agent that a run command selects.
func OpenCodeAgentFromArgv(argv []string) (agent string, explicit bool, err error) {
	agent = "build"
	for i := 1; i < len(argv); i++ {
		flag, value, joined := strings.Cut(argv[i], "=")
		if argv[i] == "--" {
			break
		}
		if flag == "--dir" || flag == "--attach" {
			return agent, explicit, fmt.Errorf("cannot verify agent permissions with %s", flag)
		}
		if flag != "--agent" {
			continue
		}
		if explicit {
			return agent, explicit, errors.New("multiple --agent flags")
		}
		if !joined && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "-") {
			i++
			value = argv[i]
		}
		if strings.TrimSpace(value) == "" {
			return agent, explicit, errors.New("--agent requires a name")
		}
		agent, explicit = value, true
	}
	return agent, explicit, nil
}

// NewOpenCodeVerdict refuses until the rules prove otherwise.
func NewOpenCodeVerdict(agent string) OpenCodeVerdict {
	return OpenCodeVerdict{
		Agent: agent, DeniedActions: []string{}, OpenActions: slices.Clone(openCodeRiskyActions[:]), Verdict: "refuse",
	}
}

var errOpenCodeAgentMissing = errors.New("agent missing from debug output")

const openCodeListTries = 3

// ProbeOpenCodePermissions evaluates the agent list that list returns. A busy
// host sometimes gets a list from before opencode loaded its agents, so an
// empty list, or one without the agent, is read again. Anything else is final,
// and the verdict stays "refuse" until a list proves otherwise.
func ProbeOpenCodePermissions(agent string, list func() ([]byte, error)) (OpenCodeVerdict, error) {
	for try := 1; ; try++ {
		raw, err := list()
		if err != nil {
			return NewOpenCodeVerdict(agent), fmt.Errorf("run opencode debug agents: %w", err)
		}
		verdict, err := ResolveOpenCodePermissions(raw, agent)
		early := errors.Is(err, errOpenCodeAgentMissing) || len(bytes.TrimSpace(raw)) == 0
		if !early || try == openCodeListTries {
			return verdict, err
		}
	}
}

// ResolveOpenCodePermissions evaluates the output of "opencode debug agents".
func ResolveOpenCodePermissions(raw []byte, agent string) (OpenCodeVerdict, error) {
	verdict := NewOpenCodeVerdict(agent)
	var agents []openCodeAgent
	if err := json.Unmarshal(raw, &agents); err != nil {
		return verdict, fmt.Errorf("decode agent list: %w", err)
	}
	if agents == nil {
		return verdict, errors.New("expected an agent list")
	}
	var selected *openCodeAgent
	for i := range agents {
		if agents[i].ID == agent {
			if selected != nil {
				return verdict, errors.New("agent ID appears more than once")
			}
			selected = &agents[i]
		}
	}
	if selected == nil {
		return verdict, errOpenCodeAgentMissing
	}
	if selected.Permissions == nil {
		return verdict, errors.New("agent has no permission rule list")
	}

	var denied [len(openCodeRiskyActions)]bool
	for _, rule := range selected.Permissions {
		if rule.Action == "" || rule.Resource == "" || (rule.Effect != "allow" && rule.Effect != "ask" && rule.Effect != "deny") {
			return verdict, errors.New("invalid agent permission rule")
		}
		for i, action := range openCodeRiskyActions {
			match, err := path.Match(rule.Action, action)
			if err != nil {
				return verdict, fmt.Errorf("invalid action glob: %w", err)
			}
			if match && (rule.Resource == "*" || rule.Effect != "deny") {
				denied[i] = rule.Effect == "deny"
			}
		}
	}
	verdict.OpenActions = verdict.OpenActions[:0]
	for i, action := range openCodeRiskyActions {
		if denied[i] {
			verdict.DeniedActions = append(verdict.DeniedActions, action)
		} else {
			verdict.OpenActions = append(verdict.OpenActions, action)
		}
	}
	if len(verdict.OpenActions) == 0 {
		verdict.Verdict = "pass"
	}
	return verdict, nil
}

// OpenCodeProgram returns the part of a run command that starts opencode. An
// npm install starts as "node script.js run ...": without the script, node
// would execute a file named after the next argument. Everything behind "run"
// can be prompt text and must never become a program.
func OpenCodeProgram(argv []string) ([]string, error) {
	run := slices.Index(argv, "run")
	if run < 1 {
		return nil, errors.New("template has no run command")
	}
	return slices.Clone(argv[:run]), nil
}
