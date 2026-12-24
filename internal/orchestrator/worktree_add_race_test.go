package orchestrator

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestIsWorktreeAddRace(t *testing.T) {
	cases := map[string]bool{
		"Preparing worktree (new branch 'race/task-b')\nfatal: failed to read .git/worktrees/wt-24835376/commondir: Undefined error: 0": true,
		"fatal: a branch named 'race/task-b' already exists":                                                                            false,
		"fatal: '/tmp/x' already exists": false,
		"":                               false,
	}
	for out, want := range cases {
		if got := isWorktreeAddRace(out); got != want {
			t.Errorf("isWorktreeAddRace(%q) = %v, want %v", out, got, want)
		}
	}
}

// A raced add can leave the path, its admin entry and the new branch; the
// undo must clear all three so the retry's `-b` succeeds.
func TestUndoRacedWorktreeAddAllowsRetry(t *testing.T) {
	repo := setupGitRepo(t)
	path := filepath.Join(t.TempDir(), "wt-raced")
	const branch = "race/task-x"
	ctx := context.Background()
	if err := gitAddWorktree(ctx, repo, path, branch, "HEAD"); err != nil {
		t.Fatalf("seed add: %v", err)
	}
	undoFailedWorktreeAdd(ctx, repo, path, branch, true, true)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("path survived undo: %v", err)
	}
	out, _ := exec.Command("git", "-C", repo, "branch", "--list", branch).Output()
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("branch survived undo: %q", out)
	}
	if err := gitAddWorktree(ctx, repo, path, branch, "HEAD"); err != nil {
		t.Fatalf("retry add after undo: %v", err)
	}
}

// While another add has created its commondir file but not filled it, `git branch
// -D` fails for every branch. The undo must remove the branch all the same.
func TestUndoRemovesBranchDuringAnotherAdd(t *testing.T) {
	repo := setupGitRepo(t)
	const branch = "race/task-y"
	if out, err := exec.Command("git", "-C", repo, "branch", branch).CombinedOutput(); err != nil {
		t.Fatalf("branch: %v: %s", err, out)
	}
	other := filepath.Join(repo, ".git", "worktrees", "wt-other")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"locked": "initializing", "gitdir": filepath.Join(t.TempDir(), ".git") + "\n", "HEAD": "ref: refs/heads/other\n", "commondir": "",
	} {
		if err := os.WriteFile(filepath.Join(other, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	undoFailedWorktreeAdd(context.Background(), repo, filepath.Join(t.TempDir(), "wt-raced"), branch, true, true)
	if gitBranchExists(context.Background(), repo, branch) {
		t.Fatal("branch survived the undo, so the retry would fail with 'already exists'")
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("the undo removed the other add's entry: %v", err)
	}
}

// A shim git fails the first `worktree add` with the race signature after
// creating the branch, as the racing real git can; Acquire must still succeed.
func TestAcquireRetriesWorktreeAddRace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell shim")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not found")
	}
	repo := setupGitRepo(t)
	shimDir := t.TempDir()
	marker := filepath.Join(shimDir, "raced")
	shim := "#!/bin/sh\n" +
		"if [ \"$1\" = worktree ] && [ \"$2\" = add ] && [ ! -e '" + marker + "' ]; then\n" +
		"  touch '" + marker + "'\n" +
		"  '" + realGit + "' branch \"$4\" HEAD >/dev/null 2>&1\n" +
		"  echo \"fatal: failed to read .git/worktrees/wt-0/commondir: Undefined error: 0\" >&2\n" +
		"  exit 128\n" +
		"fi\n" +
		"exec '" + realGit + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	pool, err := NewPool(PoolOptions{Repo: repo, Root: t.TempDir(), Prefix: "race"})
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	wt, err := pool.Acquire(context.Background(), "task-r")
	if err != nil {
		t.Fatalf("Acquire did not recover from the add race: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("shim never injected the race")
	}
	if !isLiveWorktree(wt.Path) {
		t.Fatalf("worktree %s not live after retry", wt.Path)
	}
}
