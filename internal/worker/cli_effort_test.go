package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestWorkerCLIEffort(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("G8S_PROVIDERS_CONFIG", "")
	path := filepath.Join(home, "providers.json")
	t.Setenv("G8S_PROVIDERS", path)
	const registry = `{"providers":[
		{"class":"platform_dispatch","name":"codex","models":[{"id":"fixed","effort_style":"none"},{"id":"baked-high","effort_style":"baked-name"}]},
		{"class":"platform_dispatch","name":"agy","models":[{"id":"plain","effort_style":"named"}]},
		{"class":"platform_dispatch","name":"legacy","args":["legacy","{effort}"],"models":[{"id":"legacy-model"}]},
		{"class":"platform_dispatch","name":"fixed-cli","effort_style":"none","models":[{"id":"fixed"}]}
	]}`
	if err := os.WriteFile(path, []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	// No CLI of the host may be found: its install form would change the argv.
	t.Setenv("PATH", home)
	const prompt = "inventory the module"
	custom := []string{`C:\Program Files\my cli.exe`, "-c", `depth="{effort}"`, "--effort", "{effort}", "--mode={effort}", "{prompt}"}
	for _, tt := range []struct {
		name, provider, model, effort string
		template, want                []string
		applied                       string
	}{
		{"codex", "codex", "m", "high", nil, []string{"codex", "exec", "--sandbox", "workspace-write", "-c", `model_reasoning_effort="high"`, "--model", "m", prompt}, "high"},
		{"codex default", "codex", "m", "", nil, []string{"codex", "exec", "--sandbox", "workspace-write", "--model", "m", prompt}, ""},
		{"commandcode", "commandcode", "m", "low", nil, []string{"commandcode", "--no-session", "--skip-onboarding", "--no-auto-update", "--yolo", "--model", "m", "--effort", "low", "-p", prompt}, "low"},
		{"commandcode default", "commandcode", "m", "", nil, []string{"commandcode", "--no-session", "--skip-onboarding", "--no-auto-update", "--yolo", "--model", "m", "-p", prompt}, ""},
		{"opencode", "opencode", "p/m", "high", nil, []string{"opencode", "run", "--standalone", "--agent", "g8s-write", "--model", "p/m#high", prompt}, "high"},
		{"opencode default", "opencode", "p/m", "", nil, []string{"opencode", "run", "--standalone", "--agent", "g8s-write", "--model", "p/m", prompt}, ""},
		{"opencode pinned", "opencode", "p/m#low", "high", nil, []string{"opencode", "run", "--standalone", "--agent", "g8s-write", "--model", "p/m#low", prompt}, ""},
		{"opencode same variant", "opencode", "p/m#low", "low", nil, []string{"opencode", "run", "--standalone", "--agent", "g8s-write", "--model", "p/m#low", prompt}, "low"},
		{"agy", "agy", "plain", "high", nil, []string{"agy", "--prompt", prompt, "--model", "plain", "--effort", "high", "--sandbox", "--output-format", "stream-json", "--print-timeout", "30m"}, "high"},
		{"agy default", "agy", "plain", "", nil, []string{"agy", "--prompt", prompt, "--model", "plain", "--sandbox", "--output-format", "stream-json", "--print-timeout", "30m"}, ""},
		{"agy catalog", "agy", "gemini-4-carbon-high", "high", nil, []string{"agy", "--prompt", prompt, "--model", "gemini-4-carbon-high", "--sandbox", "--output-format", "stream-json", "--print-timeout", "30m"}, "high"},
		{"fixed model", "codex", "fixed", "high", nil, []string{"codex", "exec", "--sandbox", "workspace-write", "--model", "fixed", prompt}, ""},
		{"baked model", "codex", "baked-high", "high", nil, []string{"codex", "exec", "--sandbox", "workspace-write", "--model", "baked-high", prompt}, "high"},
		{"fixed provider", "fixed-cli", "fixed", "high", custom, []string{custom[0], prompt}, ""},
		{"custom", "opencode", "p/m", "low", custom, []string{custom[0], "-c", `depth="low"`, "--effort", "low", "--mode=low", prompt}, "low"},
		{"custom default", "opencode", "p/m", "", custom, []string{custom[0], prompt}, ""},
		{"custom opt out", "opencode", "p/m", "high", []string{"custom", "{model}", "high", "{prompt}"}, []string{"custom", "p/m", "high", prompt}, ""},
		{"custom baked opt out", "codex", "baked-high", "high", []string{"custom", "--sandbox", "read-only", "{model}"}, []string{"custom", "--sandbox", "read-only", "baked-high"}, ""},
		{"legacy model", "", "legacy-model", "low", []string{"legacy", "{effort}"}, []string{"legacy", "low"}, "low"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opts := ProviderResolverOptions{PlatformDispatchNames: []string{tt.provider}}
			if tt.provider == "" {
				opts.ModelTemplates = map[string][]string{tt.model: tt.template}
			} else if tt.template != nil {
				opts.ProviderTemplates = map[string][]string{tt.provider: tt.template}
			}
			permission := "workspace_write"
			if tt.provider == "agy" {
				permission = "automation_read"
			}
			env := newWorkerEnv(t, nil, WithWorktreeIsolator(&fakeWorktreeIsolator{dir: t.TempDir()}), WithProviderCommandResolver(NewProviderCommandResolver(opts)))
			submitTask(t, env, "effort", 1, map[string]any{
				"permission": permission, "result_mode": "stdout", "provider": tt.provider, "model": tt.model,
				"effort": tt.effort, "effort_requested": tt.effort, "effort_applied": tt.effort,
			})
			task, err := env.sup.RunOnce(t.Context(), RunOptions{WorkerID: "worker", LeaseSeconds: 10})
			if err != nil || task == nil || len(env.runner.spawned) != 1 {
				t.Fatalf("RunOnce: task=%v err=%v", task, err)
			}
			if got := env.runner.spawned[0].Argv; !slices.Equal(got, tt.want) {
				t.Errorf("argv = %q, want %q", got, tt.want)
			}
			var result taskRequest
			if err := json.Unmarshal(task.Result, &result); err != nil {
				t.Fatal(err)
			}
			skipped := tt.effort != "" && tt.applied == ""
			if result.EffortRequested != tt.effort || result.EffortApplied != tt.applied || result.EffortMismatch != skipped {
				t.Errorf("want applied %q, mismatch %v, got %s", tt.applied, skipped, task.Result)
			}
		})
	}
}

func TestSubstituteEffortArgv(t *testing.T) {
	const prompt = `literal "{effort}" & C:\path with spaces`
	for _, tt := range []struct {
		effort string
		want   []string
	}{
		{"high", []string{"tool", "-c", "fixed", "p/m#high", "--other", "high", prompt}},
		{"", []string{"tool", "-c", "fixed", "p/m", prompt}},
	} {
		tmpl := []string{"tool", "-c", "fixed", "{model}#{effort}", "--other", "{effort}", "{prompt}"}
		got := SubstituteTemplate(tmpl, prompt, "p/m", "", tt.effort)
		if !slices.Equal(got, tt.want) {
			t.Errorf("argv = %q, want %q", got, tt.want)
		}
	}
}

// Without an effort, a custom template keeps its model and leaves no flag that
// would swallow the next argument.
func TestExpandWithoutEffortKeepsArgvAligned(t *testing.T) {
	for _, tc := range []struct{ tmpl, want string }{
		{"cli --model {model}#{effort} {prompt}", "cli --model m p"},
		{"cli --variant {effort} {prompt}", "cli p"},
		{"cli -c level={effort} {prompt}", "cli p"},
		{"cli --json {prompt}", "cli --json p"},
	} {
		got := strings.Join(SubstituteTemplate(strings.Fields(tc.tmpl), "p", "m", "1s"), " ")
		if got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.tmpl, got, tc.want)
		}
	}
}
