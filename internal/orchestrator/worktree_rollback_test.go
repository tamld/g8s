package orchestrator

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func branchList(t *testing.T, repo, branch string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", repo, "branch", "--list", branch).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// TestFailedWorktreeAddLeavesNothingBehind drives a real git failure after the
// branch and the directory exist: a required smudge filter fails at checkout,
// as "Filename too long" does on Windows (#1068).
func TestFailedWorktreeAddLeavesNothingBehind(t *testing.T) {
	repo := setupGitRepo(t)
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	for name, body := range map[string]string{".gitattributes": "*.bin filter=broken\n", "a.bin": "x\n"} {
		if err := os.WriteFile(filepath.Join(repo, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", ".")
	git("-c", "user.name=t", "-c", "user.email=t@example.invalid", "commit", "-q", "-m", "filtered file")
	git("config", "filter.broken.smudge", "false")
	git("config", "filter.broken.required", "true")

	path := filepath.Join(t.TempDir(), "wt")
	const branch = "wt/task-1068"
	err := gitAddWorktree(context.Background(), repo, path, branch, "HEAD")
	if err == nil {
		t.Fatal("expected the checkout to fail")
	}
	if !strings.Contains(err.Error(), "fatal:") || strings.Contains(err.Error(), "Preparing worktree") {
		t.Errorf("error is not git's reason: %v", err)
	}
	if got := branchList(t, repo, branch); got != "" {
		t.Errorf("branch left behind: %q", got)
	}
	if _, serr := os.Lstat(path); !os.IsNotExist(serr) {
		t.Errorf("directory left behind: %v", serr)
	}
}

// A failure must not delete what existed before the call.
func TestFailedWorktreeAddKeepsForeignBranchAndPath(t *testing.T) {
	repo := setupGitRepo(t)
	const branch = "wt/already-here"
	if out, err := exec.Command("git", "-C", repo, "branch", branch).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	path := t.TempDir()
	keep := filepath.Join(path, "keep.txt")
	if err := os.WriteFile(keep, []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := gitAddWorktree(context.Background(), repo, path, branch, "HEAD"); err == nil {
		t.Fatal("expected failure for an existing branch")
	}
	if branchList(t, repo, branch) == "" {
		t.Error("pre-existing branch was deleted")
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("pre-existing file was deleted: %v", err)
	}
}

func TestWorktreeAddReasonDropsProgress(t *testing.T) {
	out := "Preparing worktree (new branch 'wt/x')\nUpdating files:  10% (1/10)\rUpdating files:  90% (9/10)\r" +
		"error: unable to create file a/b.txt: Filename too long\nUpdating files: 100% (10/10), done.\nfatal: Could not reset index file to revision 'HEAD'.\n"
	got := worktreeAddReason(out)
	want := "error: unable to create file a/b.txt: Filename too long; fatal: Could not reset index file to revision 'HEAD'."
	if !strings.HasPrefix(got, want) || strings.Contains(got, "Updating") || !strings.Contains(got, "core.longpaths") {
		t.Errorf("reason = %q", got)
	}
}
