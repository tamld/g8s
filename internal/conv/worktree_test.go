package conv

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func committedRepo(t *testing.T) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "code.go"), []byte("package code\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "."},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "commit", "-qm", "code"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return repo
}

// A reviewer who gets an empty directory instead of the code still writes a
// review. The failure must stop the run and name the reason.
func TestBlindWorktreeIsNeverAnEmptyDirectory(t *testing.T) {
	repo := committedRepo(t)
	cmd := exec.Command("git", "branch", "blind/1")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	base := t.TempDir()
	bw, err := CreateBlindWorktree(repo, base, "blind", "1")
	if err == nil {
		t.Fatalf("no error, and the worktree is %+v", *bw)
	}
	if !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("the reason is missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "wt-1")); !os.IsNotExist(err) {
		t.Fatalf("a directory is left: %v", err)
	}
}

func TestParallelBlindWorktreesAllHoldTheCode(t *testing.T) {
	repo, base := committedRepo(t), t.TempDir()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			bw, err := CreateBlindWorktree(repo, base, "blind", fmt.Sprint(i))
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := os.Stat(filepath.Join(bw.Path, "code.go")); err != nil {
				t.Errorf("worktree %d has no code: %v", i, err)
			}
		}()
	}
	wg.Wait()
}
