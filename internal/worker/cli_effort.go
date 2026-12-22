package worker

import (
	"strings"

	"github.com/tamld/g8s/internal/config"
	"github.com/tamld/g8s/internal/sandbox"
)

type providerResolver func(prompt, provider, model, timeout string, invocation ...*cliInvocation) ([]string, error)

// Keep the expansion evidence local to one attempt. Searching the finished
// argv could mistake a prompt or a hard-coded value for a forwarded level.
type cliInvocation struct {
	permission string
	effort     string
	baked      bool
	passed     bool
}

func newCLIInvocation(provider config.ProviderEntry, req taskRequest) *cliInvocation {
	cli := &cliInvocation{permission: req.Permission, effort: req.Effort}
	if req.Effort == "" {
		return cli
	}
	if req.Provider == "" && len(provider.Args) == 0 {
		provider = legacyTemplateProvider(req.Model, provider)
	}
	switch provider.CLIEffortStyle(req.Model) {
	case config.EffortStyleBakedName:
		cli.baked = strings.HasSuffix(req.Model, "-"+req.Effort)
		cli.effort = ""
	case config.EffortStyleNone:
		cli.effort = ""
	}
	return cli
}

// The queue CLI supplies model templates separately from the supervisor's
// built-ins. Follow its last-entry-wins lookup for legacy model-only tasks.
func legacyTemplateProvider(model string, fallback config.ProviderEntry) config.ProviderEntry {
	file, err := config.LoadProvidersConfig()
	if err != nil {
		return fallback
	}
	for i := len(file.Providers) - 1; i >= 0; i-- {
		p := file.Providers[i]
		if len(p.Args) > 0 && p.ServesModel(model) {
			return p
		}
	}
	return fallback
}

func (cli *cliInvocation) recordEffort(req *taskRequest) {
	if cli.passed {
		req.EffortApplied = req.Effort
	} else if req.Effort != "" || req.EffortApplied != "" {
		req.EffortApplied = ""
		req.EffortMismatch = true
	}
}

// SubstituteTemplate expands operator-supplied argv elements without a shell.
func SubstituteTemplate(tmpl []string, prompt, model, timeout string, effort ...string) []string {
	cli := cliInvocation{effort: firstOf(effort)}
	return cli.expand(tmpl, prompt, model, timeout)
}

func (cli *cliInvocation) variant(model string) string {
	if _, variant, pinned := strings.Cut(model, "#"); pinned {
		cli.passed = cli.passed || variant == cli.effort
		return model
	}
	cli.passed = true
	return model + "#" + cli.effort
}

func (cli *cliInvocation) expand(tmpl []string, prompt, model, timeout string) []string {
	out := make([]string, 0, len(tmpl))
	for i, part := range tmpl {
		if cli.effort == "" && strings.Contains(part, "{model}") {
			// The base model must survive a missing variant.
			part = strings.TrimSuffix(part, "#{effort}")
		}
		if cli.effort == "" && strings.Contains(part, "{effort}") {
			if i > 0 && (tmpl[i-1] == "-c" || part == "{effort}" && strings.HasPrefix(tmpl[i-1], "-")) {
				out = out[:len(out)-1]
			}
			continue
		}
		switch part {
		case "{prompt}":
			part = sandbox.PromptArgument(prompt)
		case "{model}":
			part = model
		case "{model}#{effort}":
			part = cli.variant(model)
		case "{timeout}":
			part = timeout
		default:
			// Only flags that contain a placeholder: the prompt is never joined.
			cli.passed = cli.passed || strings.Contains(part, "{effort}")
			part = strings.NewReplacer("{model}", model, "{effort}", cli.effort).Replace(part)
		}
		out = append(out, part)
	}
	return out
}
