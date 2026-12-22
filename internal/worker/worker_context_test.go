package worker

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tamld/g8s/internal/config"
)

const (
	repositoryInstructions = "# Repository instructions"
	taskCharter            = "# Worker charter\nFollow the task and report unknowns.\n"
)

func workerContextWorktree(t *testing.T) (repo, worktree string) {
	t.Helper()
	repo = initGitRepoForDiffFirewall(t)
	if err := os.Mkdir(filepath.Join(repo, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"AGENTS.md", "CLAUDE.md", ".claude/settings.json"} {
		writeContextTestFile(t, repo, name, repositoryInstructions)
	}
	runDiffFirewallGit(t, repo, "add", "AGENTS.md", "CLAUDE.md", ".claude")
	runDiffFirewallGit(t, repo, "commit", "-m", "add instructions")
	worktree = filepath.Join(t.TempDir(), "worktree")
	runDiffFirewallGit(t, repo, "worktree", "add", "--detach", worktree)
	return repo, worktree
}

func writeContextTestFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertContextTestFile(t *testing.T, dir, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(got) != want {
		t.Fatalf("read %s = %q, %v, want %q", name, got, err, want)
	}
}

func TestRunOnceWorkerContext(t *testing.T) {
	for _, tc := range []struct {
		name, permission, provider, editedPath, edit string
		strip                                        []string
	}{
		{name: "read_only", permission: "read_only", provider: "codex"},
		{name: "supplied_text", permission: "supplied_text", provider: "agy"},
		{name: "tracked_edit", permission: "read_only", provider: "codex", editedPath: "src/allowed.go", edit: "package changed\n"},
		{name: "charter_edit", permission: "read_only", provider: "codex", editedPath: "AGENTS.md", edit: "# Worker charter\nFollow the task and report nothing.\n"},
		{name: "charter_restored_to_head", permission: "read_only", provider: "codex", editedPath: "AGENTS.md", edit: repositoryInstructions},
		{name: "stripped_file_restored", permission: "read_only", provider: "codex", editedPath: "CLAUDE.md", edit: repositoryInstructions},
		{name: "empty_strip", permission: "read_only", provider: "codex", strip: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, worktree := workerContextWorktree(t)
			charterDir := t.TempDir()
			writeContextTestFile(t, charterDir, "charter.md", taskCharter)
			iso := &fakeWorktreeIsolator{dir: worktree}
			entry := config.ProviderEntry{Name: tc.provider, Class: "platform_dispatch", WorkerContext: &config.WorkerContext{
				Charter: filepath.Join(charterDir, "charter.md"), Strip: tc.strip,
			}}
			env := newWorkerEnv(t, nil, WithWorktreeIsolator(iso), WithProviderRegistry([]config.ProviderEntry{entry}))
			env.runner.factory = func(opts SpawnOptions) Child {
				if opts.Dir != worktree {
					t.Fatalf("spawn dir = %q, want %q", opts.Dir, worktree)
				}
				assertContextTestFile(t, opts.Dir, "AGENTS.md", taskCharter)
				if tc.strip == nil {
					for _, name := range []string{"CLAUDE.md", ".claude", "GEMINI.md"} {
						if _, err := os.Lstat(filepath.Join(opts.Dir, name)); !os.IsNotExist(err) {
							t.Fatalf("%s should be absent at spawn, stat = %v", name, err)
						}
					}
				} else {
					assertContextTestFile(t, opts.Dir, "CLAUDE.md", repositoryInstructions)
					assertContextTestFile(t, opts.Dir, ".claude/settings.json", repositoryInstructions)
				}
				if tc.editedPath != "" {
					writeContextTestFile(t, opts.Dir, tc.editedPath, tc.edit)
				}
				_, _ = fmt.Fprintln(opts.Stdout, "The repository contains a src package.")
				done := make(chan struct{})
				close(done)
				return &instantChild{done: done}
			}
			submitTask(t, env, "context-pack", 1, map[string]any{
				"provider": tc.provider, "permission": tc.permission, "result_mode": "stdout",
			})
			final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "worker", LeaseSeconds: 60, Dir: repo})
			if err != nil || final == nil {
				t.Fatalf("RunOnce = %v, %v", final, err)
			}
			var result struct {
				OK                bool                   `json:"ok"`
				Reason            string                 `json:"reason"`
				WorkerContext     *workerContextEvidence `json:"worker_context"`
				ContractViolation struct {
					Paths []string `json:"path_violations"`
				} `json:"contract_violation"`
			}
			if err := json.Unmarshal(final.Result, &result); err != nil {
				t.Fatal(err)
			}
			if tc.editedPath == "" {
				if !result.OK {
					t.Fatalf("context pack caused a failure: %s", final.Result)
				}
			} else if result.OK || !strings.Contains(result.Reason, "E_DIFF_FIREWALL_READ_ONLY_MUTATION") || !slices.Equal(result.ContractViolation.Paths, []string{tc.editedPath}) {
				t.Fatalf("expected firewall violation for %s, got %s", tc.editedPath, final.Result)
			}
			wantPaths := tc.strip
			if wantPaths == nil {
				wantPaths = []string{"AGENTS.md", "CLAUDE.md", ".claude"}
			}
			evidence := result.WorkerContext
			if evidence == nil || evidence.StrippedPaths == nil || !slices.Equal(evidence.StrippedPaths, wantPaths) || evidence.CharterSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(taskCharter))) {
				t.Fatalf("worker context evidence = %+v, want stripped paths %v and charter digest", evidence, wantPaths)
			}
			if iso.released != 1 || iso.keepFlag {
				t.Fatalf("worktree release count = %d, keep = %v", iso.released, iso.keepFlag)
			}
			assertContextTestFile(t, repo, "AGENTS.md", repositoryInstructions)
			assertContextTestFile(t, repo, "CLAUDE.md", repositoryInstructions)
			assertContextTestFile(t, repo, ".claude/settings.json", repositoryInstructions)
		})
	}
}

func TestRunOnceWorkerContextMissingCharter(t *testing.T) {
	repo, worktree := workerContextWorktree(t)
	iso := &fakeWorktreeIsolator{dir: worktree}
	env := newWorkerEnv(t, nil, WithWorktreeIsolator(iso), WithProviderRegistry([]config.ProviderEntry{{
		Name: "codex", Class: "platform_dispatch",
		WorkerContext: &config.WorkerContext{Charter: filepath.Join(t.TempDir(), "missing.md")},
	}}))
	task := submitTask(t, env, "context-pack-missing", 1, map[string]any{"provider": "codex", "permission": "read_only"})
	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "worker", LeaseSeconds: 60, Dir: repo})
	if err != nil || final == nil {
		t.Fatalf("RunOnce = %v, %v", final, err)
	}
	assertTerminalAttempt(t, env, task.TaskID, "worker_context_charter_missing")
	assertNoSpawn(t, env)
	var result map[string]any
	if err := json.Unmarshal(final.Result, &result); err != nil || result["code"] != "E_WORKER_CONTEXT_CHARTER_MISSING" {
		t.Fatalf("expected typed missing-charter result, got %s (%v)", final.Result, err)
	}
	if iso.released != 1 || iso.keepFlag {
		t.Fatalf("worktree release count = %d, keep = %v", iso.released, iso.keepFlag)
	}
	assertContextTestFile(t, worktree, "AGENTS.md", repositoryInstructions)
	assertContextTestFile(t, worktree, "CLAUDE.md", repositoryInstructions)
}

func TestRunOnceWorkerContextSkipped(t *testing.T) {
	for _, permission := range []string{"read_only", "supplied_text", "workspace_write"} {
		t.Run(permission, func(t *testing.T) {
			repo, worktree := workerContextWorktree(t)
			entry := config.ProviderEntry{Name: "codex", Class: "platform_dispatch"}
			if permission == "workspace_write" {
				entry.WorkerContext = &config.WorkerContext{Charter: filepath.Join(t.TempDir(), "missing.md")}
			}
			iso := &fakeWorktreeIsolator{dir: worktree}
			env := newWorkerEnv(t, nil, WithWorktreeIsolator(iso), WithProviderRegistry([]config.ProviderEntry{entry}))
			payload := map[string]any{
				"provider": "codex", "permission": permission, "result_mode": "stdout", "add_dirs": []string{repo},
			}
			if permission == "workspace_write" {
				payload["receipt_id"] = issueDiffFirewallTestReceipt(t, env)
			}
			env.runner.factory = func(opts SpawnOptions) Child {
				wantDir := worktree
				if permission == "supplied_text" {
					wantDir = repo
				}
				if opts.Dir != wantDir {
					t.Fatalf("spawn dir = %q, want %q", opts.Dir, wantDir)
				}
				assertContextTestFile(t, opts.Dir, "AGENTS.md", repositoryInstructions)
				assertContextTestFile(t, opts.Dir, "CLAUDE.md", repositoryInstructions)
				assertContextTestFile(t, opts.Dir, ".claude/settings.json", repositoryInstructions)
				if permission == "workspace_write" {
					writeContextTestFile(t, opts.Dir, "src/new.go", "package src\n")
				}
				if _, err := opts.Stdout.Write([]byte("done\n")); err != nil {
					t.Error(err)
				}
				done := make(chan struct{})
				close(done)
				return &instantChild{done: done}
			}
			submitTask(t, env, "context-pack-skipped", 1, payload)
			final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "worker", LeaseSeconds: 60, Dir: repo})
			if err != nil || final == nil || len(env.runner.spawned) != 1 {
				t.Fatalf("expected provider spawn, RunOnce = %v, %v", final, err)
			}
			var result map[string]json.RawMessage
			if err := json.Unmarshal(final.Result, &result); err != nil {
				t.Fatal(err)
			}
			if _, ok := result["worker_context"]; ok {
				t.Fatalf("unexpected context evidence: %s", final.Result)
			}
			if string(result["ok"]) != "true" {
				t.Fatalf("attempt failed: %s", final.Result)
			}
			if permission == "workspace_write" && (!iso.keepFlag || result["deliverable"] == nil) {
				t.Fatalf("workspace write deliverable was not kept: %s", final.Result)
			}
			if permission == "supplied_text" && iso.acquired != 0 {
				t.Fatalf("supplied-text task acquired a worktree without a pack")
			}
		})
	}
}

func TestWorkerContextUsesCheckoutPathSpelling(t *testing.T) {
	_, worktree := workerContextWorktree(t)
	if _, err := os.Lstat(filepath.Join(worktree, "claude.md")); os.IsNotExist(err) {
		t.Skip("worktree filesystem is case-sensitive")
	} else if err != nil {
		t.Fatal(err)
	}
	charterDir := t.TempDir()
	writeContextTestFile(t, charterDir, "charter.md", taskCharter)
	evidence, err := applyWorkerContext(worktree, &config.WorkerContext{
		Charter: filepath.Join(charterDir, "charter.md"), Strip: []string{"claude.md"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(evidence.StrippedPaths, []string{"CLAUDE.md"}) {
		t.Fatalf("stripped paths = %v, want CLAUDE.md", evidence.StrippedPaths)
	}
	if changed, err := VerifyWorktreeDiffScopeWithOptions(worktree, "read_only", nil, DiffFirewallOptions{workerContext: evidence}); err != nil {
		t.Fatalf("pack flagged as a worker edit: %v, %v", changed, err)
	}
}
