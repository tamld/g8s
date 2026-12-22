package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/tamld/g8s/internal/controlplane"
)

type ignoredWritesResult struct {
	OK        bool         `json:"ok"`
	Status    string       `json:"status"`
	Ignored   *pathSummary `json:"ignored_paths_written"`
	Violation struct {
		Paths []string `json:"path_violations"`
		Total int      `json:"path_violations_total"`
	} `json:"contract_violation"`
}

// TestReadOnlyIgnoredWrites pins #1071: a provider that fills a git-ignored
// directory of its throwaway worktree did not mutate the repository, and no
// result carries a list of thousands of paths.
func TestReadOnlyIgnoredWrites(t *testing.T) {
	for _, tc := range []struct {
		name, dir, policy string
		wantOK            bool
	}{
		{"ignored only", ".venv/lib", "", true},
		{"ignored only, strict policy", ".venv/lib", "fail", false},
		{"not ignored", "src", "", false},
		{"governance path", ".g8s/ignored", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("G8S_IGNORED_WRITES", tc.policy)
			env, iso := newExternalCLIReadOnlyEnv(t)
			if err := os.WriteFile(filepath.Join(iso.dir, ".gitignore"), []byte(".venv/\n.g8s/ignored/\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runDiffFirewallGit(t, iso.dir, "add", ".gitignore")
			runDiffFirewallGit(t, iso.dir, "commit", "-m", "ignore")
			done := make(chan struct{})
			close(done)
			env.runner.factory = func(opts SpawnOptions) Child {
				dir := filepath.Join(opts.Dir, filepath.FromSlash(tc.dir))
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				for i := range 25 {
					if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d", i)), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				_, _ = opts.Stdout.Write([]byte("inventory complete\n"))
				return &instantChild{done: done}
			}
			submitTask(t, env, "ignored-writes", 1, map[string]any{"provider": "cursor", "permission": "read_only", "result_mode": "stdout"})
			final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w-ignored", LeaseSeconds: 60})
			if err != nil {
				t.Fatal(err)
			}
			var res ignoredWritesResult
			if err := json.Unmarshal(final.Result, &res); err != nil {
				t.Fatal(err)
			}
			if res.OK != tc.wantOK {
				t.Fatalf("ok=%v, want %v: %s", res.OK, tc.wantOK, final.Result)
			}
			if tc.wantOK {
				if res.Ignored == nil || res.Ignored.Count != 25 || len(res.Ignored.Sample) != maxPathSample || res.Ignored.TopDirs[".venv"] != 25 {
					t.Fatalf("ignored summary = %+v", res.Ignored)
				}
				return
			}
			if res.Status != "contract_violation" || res.Violation.Total != 25 || len(res.Violation.Paths) != maxPathSample {
				t.Fatalf("violation = %+v", res)
			}
		})
	}
}

// A task that no worker can isolate must end, not wait in the queue forever.
func TestIsolationRefusalsEndInTerminalFailure(t *testing.T) {
	prevDefer := claimRefusalDeferSeconds
	claimRefusalDeferSeconds = 0
	t.Cleanup(func() { claimRefusalDeferSeconds = prevDefer })
	env := newWorkerEnv(t, nil)
	env.sup = NewSupervisor(env.store, env.runDir, WithRunner(env.runner),
		WithProviderCommandResolver(NewProviderCommandResolver(ProviderResolverOptions{PlatformDispatchNames: []string{"codex"}})))
	task := submitTask(t, env, "refused-forever", 1, map[string]any{"provider": "codex", "permission": "read_only"})
	for range 100 {
		if _, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w-nogit", LeaseSeconds: 60}); err == nil {
			break
		} else if !errors.Is(err, ErrWorkerCwdNotGitRepo) {
			t.Fatal(err)
		}
	}
	got, err := env.store.GetTask(context.Background(), task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State == controlplane.StateQueued || got.Result == nil {
		t.Fatalf("task still waits: state=%s", got.State)
	}
	if len(env.runner.spawned) != 0 {
		t.Fatal("spawned without isolation")
	}
}
