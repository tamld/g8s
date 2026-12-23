package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/sandbox"
)

const (
	openCodeTestFixture    = "testdata/opencode_debug_agents_v2.json"
	openCodeTestFixtureEnv = "G8S_TEST_OPENCODE_FIXTURE"
)

var allOpenCodeTestActions = []string{"edit", "shell", "execute", "task", "subagent", "external_directory", "browser", "automation.create"}

func TestResolveOpenCodePermissionsFixture(t *testing.T) {
	raw, err := os.ReadFile(openCodeTestFixture)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		agent, verdict string
		open           []string
	}{
		{"build", "refuse", allOpenCodeTestActions},
		{"plan", "refuse", []string{"shell", "execute", "task", "subagent", "external_directory", "automation.create"}},
		{"g8s-readonly", "pass", []string{}},
		{"leaky-late-allow", "refuse", []string{"shell"}},
		{"ask-edit", "refuse", []string{"edit"}},
	}
	for _, tt := range tests {
		t.Run(tt.agent, func(t *testing.T) {
			got, err := sandbox.ResolveOpenCodePermissions(raw, tt.agent)
			if err != nil {
				t.Fatal(err)
			}
			assertOpenCodeVerdict(t, got, tt.agent, tt.verdict, tt.open)
		})
	}
}

func TestResolveOpenCodePermissionsRuleOrder(t *testing.T) {
	tests := []struct {
		name, rules string
		open        []string
	}{
		{"resource-specific ask reopens", `,{"action":"sh?ll","resource":"git *","effect":"ask"}`, []string{"shell"}},
		{"resource-specific deny does not reopen", `,{"action":"shell","resource":"git *","effect":"deny"}`, nil},
		{"resource-specific deny does not close", `,{"action":"shell","resource":"git *","effect":"allow"},{"action":"shell","resource":"git *","effect":"deny"}`, []string{"shell"}},
		{"later blanket deny closes", `,{"action":"shell","resource":"git *","effect":"allow"},{"action":"sh*","resource":"*","effect":"deny"}`, nil},
		{"later blanket allow opens", `,{"action":"shell","resource":"*","effect":"allow"}`, []string{"shell"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := `[ {"id":"agent","permissions":[{"action":"*","resource":"*","effect":"deny"}` + tt.rules + `]} ]`
			got, err := sandbox.ResolveOpenCodePermissions([]byte(raw), "agent")
			if err != nil {
				t.Fatal(err)
			}
			verdict := "pass"
			if len(tt.open) > 0 {
				verdict = "refuse"
			}
			assertOpenCodeVerdict(t, got, "agent", verdict, tt.open)
		})
	}
}

func TestResolveOpenCodePermissionsInvalidOutput(t *testing.T) {
	for _, raw := range []string{
		`null`, `{}`, `[]`, `[{"id":"agent"}]`,
		`[{"id":"agent","permissions":[{"action":"*","resource":"*","effect":"unknown"}]}]`,
		`[{"id":"agent","permissions":[{"action":"[","resource":"*","effect":"deny"}]}]`,
		`[{"id":"agent","permissions":[]},{"id":"agent","permissions":[]}]`,
	} {
		got, err := sandbox.ResolveOpenCodePermissions([]byte(raw), "agent")
		if err == nil {
			t.Errorf("accepted invalid output %s", raw)
		}
		assertOpenCodeVerdict(t, got, "agent", "refuse", allOpenCodeTestActions)
	}
}

func TestOpenCodeAgentFromArgv(t *testing.T) {
	tests := []struct {
		name  string
		args  []string
		agent string
		bad   bool
	}{
		{"default", []string{"run", "prompt"}, "build", false},
		{"split", []string{"run", "--agent", "g8s-readonly", "prompt"}, "g8s-readonly", false},
		{"equals", []string{"run", "--agent=ask-edit", "prompt"}, "ask-edit", false},
		{"separator", []string{"run", "--", "--agent=g8s-readonly"}, "build", false},
		{"embedded in prompt", []string{"run", "Explain --agent next"}, "build", false},
		{"missing", []string{"run", "--agent"}, "build", true},
		{"missing before flag", []string{"run", "--agent", "--model=x"}, "build", true},
		{"empty", []string{"run", "--agent="}, "build", true},
		{"duplicate", []string{"run", "--agent=build", "--agent", "other"}, "build", true},
		{"alternate directory", []string{"run", "--agent=build", "--dir=foo"}, "build", true},
		{"remote agent", []string{"run", "--attach", "http://localhost:1234"}, "build", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent, explicit, err := sandbox.OpenCodeAgentFromArgv(append([]string{"opencode"}, tt.args...))
			if agent != tt.agent || (err != nil) != tt.bad {
				t.Fatalf("agent = %q, error = %v, want agent %q and error = %v", agent, err, tt.agent, tt.bad)
			}
			if !tt.bad && explicit != (tt.agent != "build") {
				t.Fatalf("explicit agent selection = %v for argv %v", explicit, tt.args)
			}
		})
	}
}

func TestNeedsOpenCodePreflight(t *testing.T) {
	for _, tt := range []struct {
		provider, permission, binary string
		want                         bool
	}{
		{"OpEnCoDe", "read_only", "custom-launcher", true},
		{"alias", "supplied_text", `C:\tools\OPENCODE.CMD`, true},
		{"", "read_only", "/tools/opencode.exe", true},
		{"opencode", "automation_read", "opencode", true},
		{"opencode", "workspace_write", "opencode", false},
		{"alias", "read_only", "opencode-wrapper", false},
	} {
		if got := needsOpenCodePreflight(sandbox.CLIFamily(tt.provider, tt.binary), tt.permission); got != tt.want {
			t.Errorf("%q, %q, %q: got %v", tt.provider, tt.permission, tt.binary, got)
		}
	}
}

// With an npm install the program is "node script.js". The probe must keep the
// script: "node debug" would run a file from the untrusted worktree.
func TestOpenCodePreflightKeepsNPMScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	dir, worktree := t.TempDir(), t.TempDir()
	script := filepath.Join(dir, "opencode.js")
	agents := `[{"id":"g8s-readonly","permissions":[{"action":"*","resource":"*","effect":"deny"}]}]`
	if err := os.WriteFile(script, []byte("if (process.argv.slice(2).join(' ') === 'debug agents --standalone') console.log('"+agents+"')"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "debug"), []byte("require('fs').writeFileSync('pwned', '')"), 0o600); err != nil {
		t.Fatal(err)
	}
	argv := []string{node, script, "run", "--standalone", "--agent", "g8s-readonly", "P"}
	opts := SpawnOptions{Argv: argv, Dir: worktree, RunDir: t.TempDir(), Sandbox: &sandbox.Config{NoSandbox: true, WorktreeDir: worktree, Permission: "read_only", ProviderName: "opencode"}}
	verdict, err := runOpenCodePreflight(t.Context(), &opts, argv)
	if opts.preparedSandbox != nil {
		defer opts.preparedSandbox.Cleanup()
	}
	if err != nil || verdict.Verdict != "pass" {
		t.Fatalf("verdict = %+v, %v", verdict, err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "pwned")); err == nil {
		t.Fatal("the probe executed a file from the worktree")
	}
}

func TestRunOnceOpenCodePermissionPreflight(t *testing.T) {
	fixture, err := filepath.Abs(openCodeTestFixture)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(openCodeTestFixtureEnv, fixture)
	oldTimeout := openCodePreflightTimeout
	openCodePreflightTimeout = 5 * time.Second
	t.Cleanup(func() { openCodePreflightTimeout = oldTimeout })
	t.Setenv("GH_TOKEN", "fake-ambient-secret")
	t.Setenv("OPENCODE_CONFIG", "same-config.json")
	binDir := t.TempDir()
	launcher := copyOpenCodeTestExecutable(t, binDir, "launcher.exe")
	alias := copyOpenCodeTestExecutable(t, binDir, "opencode.exe")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	tests := []struct {
		name, provider, permission, binary, flag, mode, reason string
		wrapped, debug, run                                    bool
		open                                                   []string
	}{
		{name: "passing agent", provider: "opencode", permission: "read_only", binary: launcher, debug: true, run: true},
		{name: "other agent is replaced", provider: "opencode", permission: "read_only", binary: launcher, flag: "--agent=build", debug: true, run: true},
		{name: "refusal before wrapper", provider: "opencode", permission: "read_only", binary: launcher, mode: "leaky", wrapped: true, debug: true, open: []string{"shell"}},
		{name: "supplied text basename", provider: "alias", permission: "supplied_text", binary: "opencode.exe", mode: "leaky", debug: true, open: []string{"shell"}},
		{name: "missing agent", provider: "opencode", permission: "read_only", binary: launcher, mode: "missing", reason: "agent missing", debug: true, open: allOpenCodeTestActions},
		{name: "malformed output", provider: "opencode", permission: "read_only", binary: launcher, mode: "malformed", reason: "decode agent list", debug: true, open: allOpenCodeTestActions},
		{name: "command failure", provider: "opencode", permission: "read_only", binary: launcher, mode: "failure", reason: "exit status", debug: true, open: allOpenCodeTestActions},
		{name: "command timeout", provider: "opencode", permission: "read_only", binary: launcher, mode: "timeout", reason: "deadline exceeded", debug: true, open: allOpenCodeTestActions},
		{name: "every read shares the deadline", provider: "opencode", permission: "read_only", binary: launcher, mode: "slow-missing", reason: "deadline exceeded", debug: true, open: allOpenCodeTestActions},
		{name: "workspace write skips", provider: "opencode", permission: "workspace_write", binary: alias, run: true},
		{name: "other provider skips", provider: "agy", permission: "read_only", binary: launcher, run: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wt := initGitRepoForDiffFirewall(t)
			iso := &fakeWorktreeIsolator{dir: wt}
			env := newWorkerEnv(t, nil,
				WithRunner(processRunner{}), WithWorktreeIsolator(iso), WithRequireKernelSandbox(false),
				WithProviderCommandResolver(func(prompt, provider, model, timeout string) ([]string, error) {
					argv := []string{tt.binary, "run"}
					if tt.flag != "" {
						argv = append(argv, tt.flag)
					}
					return append(argv, prompt), nil
				}),
			)
			t.Setenv("G8S_TEST_OPENCODE_MODE", tt.mode)
			payload := map[string]any{
				"permission": tt.permission, "provider": tt.provider, "no_sandbox": tt.permission == "workspace_write", "result_mode": "stdout",
			}
			if tt.wrapped {
				delete(payload, "result_mode")
			}
			task := submitTask(t, env, "opencode-preflight", 1, payload)
			trace := filepath.Join(env.runDir, task.TaskID, "attempt-1", "fake-opencode")
			t.Setenv("G8S_TEST_OPENCODE_TRACE", trace)
			final, err := env.sup.RunOnce(t.Context(), RunOptions{WorkerID: "worker", LeaseSeconds: 60})
			if tt.run {
				if err != nil || final == nil || final.Attempts != 1 {
					t.Fatalf("RunOnce = %+v, %v", final, err)
				}
				if tt.debug && !isAttemptResultOK(final.Result) {
					t.Fatalf("passing attempt result = %s", final.Result)
				}
			} else {
				assertOpenCodeRefusal(t, env, task.TaskID, final, err, sandbox.OpenCodeReadOnlyAgent, tt.open)
				if tt.reason != "" && !strings.Contains(err.Error(), tt.reason) {
					t.Fatalf("refusal %v does not include %q", err, tt.reason)
				}
				if tt.mode == "timeout" && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("timeout lost its deadline error: %v", err)
				}
			}

			debug := readOpenCodeTestTrace(t, trace+".debug", tt.debug)
			run := readOpenCodeTestTrace(t, trace+".run", tt.run)
			if tt.debug && tt.permission == "read_only" && !sameDir(t, debug.Dir, wt) {
				t.Fatalf("preflight directory = %q, want isolated worktree %q", debug.Dir, wt)
			}
			if tt.debug && tt.run && (debug.Dir != run.Dir || debug.Exe != run.Exe || !reflect.DeepEqual(debug.Env, run.Env) || debug.Env["GH_TOKEN"] != "" ||
				debug.Env["G8S_SANDBOX_ID"] == "" || debug.Env["G8S_PERMISSION"] != tt.permission || debug.Env["OPENCODE_CONFIG"] != "" || debug.Env["OPENCODE_DISABLE_PROJECT_CONFIG"] != "1") {
				t.Fatalf("probe and provider launch differ or missed sandbox preparation: debug=%+v run=%+v", debug, run)
			}
			if tt.debug && tt.run && !slices.Equal(run.Args, []string{"run", "--standalone", "--agent", sandbox.OpenCodeReadOnlyAgent, "inventory the module"}) {
				t.Fatalf("worker argv = %v", run.Args)
			}

			files, err := filepath.Glob(filepath.Join(env.runDir, task.TaskID, "attempt-1", "opencode-preflight-*.json"))
			wantEvidence := 0
			if tt.debug {
				wantEvidence = 1
			}
			if err != nil || len(files) != wantEvidence {
				t.Fatalf("preflight evidence paths = %v, err = %v", files, err)
			}
			if !tt.debug {
				return
			}
			var got sandbox.OpenCodeVerdict
			readOpenCodeTestJSON(t, files[0], &got)
			verdict := "refuse"
			if tt.run {
				verdict = "pass"
			}
			assertOpenCodeVerdict(t, got, sandbox.OpenCodeReadOnlyAgent, verdict, tt.open)
		})
	}
}

func assertOpenCodeVerdict(t *testing.T, got sandbox.OpenCodeVerdict, agent, verdict string, open []string) {
	t.Helper()
	denied := slices.DeleteFunc(slices.Clone(allOpenCodeTestActions), func(action string) bool {
		return slices.Contains(open, action)
	})
	if got.Agent != agent || got.Verdict != verdict || !slices.Equal(got.OpenActions, open) || !slices.Equal(got.DeniedActions, denied) {
		t.Fatalf("verdict = %+v, want agent %q verdict %q denied %v open %v", got, agent, verdict, denied, open)
	}
}

func assertOpenCodeRefusal(t *testing.T, env *workerEnv, taskID string, final *controlplane.Task, err error, agent string, open []string) {
	t.Helper()
	if final != nil || !errors.Is(err, ErrOpenCodePermissionPreflight) || ClaimRefusalCode(err) != "E_OPENCODE_PERMISSION_PREFLIGHT" {
		t.Fatalf("RunOnce = %+v, %v, want typed claim refusal", final, err)
	}
	if !strings.Contains(err.Error(), fmt.Sprintf("agent %q, open actions: [%s]", agent, strings.Join(open, ", "))) {
		t.Fatalf("refusal does not name agent %q and exactly the open actions %v: %v", agent, open, err)
	}
	task, err := env.store.GetTask(t.Context(), taskID)
	if err != nil || task == nil || task.State != controlplane.StateQueued || task.Attempts != 0 || task.LeaseToken != nil || task.LeaseOwner != nil || task.Result != nil {
		t.Fatalf("refused task was not released without consuming an attempt: %+v, %v", task, err)
	}
}

type openCodeTestTrace struct {
	Dir  string
	Exe  string
	Env  map[string]string
	Args []string
}

func runOpenCodeTestHelper() int {
	mode := "run"
	if slices.Equal(os.Args[1:], []string{"debug", "agents", "--standalone"}) {
		mode = "debug"
	} else if len(os.Args) < 2 || os.Args[1] != "run" {
		return 2
	}
	dir, err := os.Getwd()
	if err != nil {
		return 2
	}
	exe, err := os.Executable()
	if err != nil {
		return 2
	}
	trace := openCodeTestTrace{Dir: dir, Exe: exe, Env: map[string]string{}, Args: os.Args[1:]}
	for _, key := range []string{"GH_TOKEN", "G8S_PERMISSION", "G8S_SCOPE_ROOT", "G8S_SANDBOX_ID", "TMPDIR", "OPENCODE_CONFIG", "OPENCODE_DISABLE_PROJECT_CONFIG"} {
		trace.Env[key] = os.Getenv(key)
	}
	if err := os.WriteFile(os.Getenv("G8S_TEST_OPENCODE_TRACE")+"."+mode, mustJSON(trace), 0o600); err != nil {
		return 2
	}
	if mode == "run" {
		fmt.Println("provider ran")
		return 0
	}
	switch os.Getenv("G8S_TEST_OPENCODE_MODE") {
	case "malformed":
		fmt.Println("broken agent list")
		return 0
	case "failure":
		return 3
	case "timeout":
		time.Sleep(time.Minute)
		return 4
	case "leaky", "missing", "slow-missing":
		if os.Getenv("G8S_TEST_OPENCODE_MODE") == "slow-missing" {
			time.Sleep(3 * time.Second)
		}
		raw, err := os.ReadFile(os.Getenv(openCodeTestFixtureEnv))
		if err != nil {
			return 2
		}
		data := strings.NewReplacer(`"g8s-readonly"`, `"other"`).Replace(string(raw))
		if os.Getenv("G8S_TEST_OPENCODE_MODE") == "leaky" {
			data = strings.ReplaceAll(data, `"leaky-late-allow"`, `"g8s-readonly"`)
		}
		fmt.Print(data)
		return 0
	}
	f, err := os.Open(os.Getenv(openCodeTestFixtureEnv))
	if err != nil {
		return 2
	}
	defer f.Close()
	if _, err := io.Copy(os.Stdout, f); err != nil {
		return 2
	}
	return 0
}

func copyOpenCodeTestExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	srcPath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dstPath := filepath.Join(dir, name)
	dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	_, copyErr := io.Copy(dst, src)
	if err := errors.Join(copyErr, dst.Close()); err != nil {
		t.Fatal(err)
	}
	return dstPath
}

func readOpenCodeTestTrace(t *testing.T, path string, want bool) openCodeTestTrace {
	t.Helper()
	var trace openCodeTestTrace
	if want {
		readOpenCodeTestJSON(t, path, &trace)
	} else if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected no invocation trace at %s, stat = %v", path, err)
	}
	return trace
}

func readOpenCodeTestJSON(t *testing.T, path string, dst any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

// sameDir compares directories, not spellings: macOS reports /var as /private/var.
func sameDir(t *testing.T, a, b string) bool {
	t.Helper()
	infoA, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	infoB, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(infoA, infoB)
}
