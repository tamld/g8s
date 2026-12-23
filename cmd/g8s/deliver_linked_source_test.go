package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tamld/g8s/internal/harness"
)

// linkDir makes link point at target. A junction needs no privilege on Windows.
func linkDir(t *testing.T, target, link string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		return
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v\n%s", err, out)
	}
}

// A worker cannot read outside its worktree, but deliver runs as the operator.
// A link in the worktree must not make deliver copy an outside file.
func TestDeliverRefusesLinkedSources(t *testing.T) {
	binPath := buildG8sBinary(t)
	for _, kind := range []string{"file", "directory"} {
		t.Run(kind, func(t *testing.T) {
			if kind == "file" && runtime.GOOS == "windows" {
				t.Skip("file symlinks require elevated privileges on Windows")
			}
			repoDir := initGitRepo(t)
			wtDir := createWorktree(t, repoDir, "case-linked-"+kind)
			outside := t.TempDir()
			if err := os.WriteFile(filepath.Join(outside, "note.txt"), []byte("operator secret"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(wtDir, "regular.txt"), []byte("fine"), 0o600); err != nil {
				t.Fatal(err)
			}
			if kind == "file" {
				if err := os.Symlink(filepath.Join(outside, "note.txt"), filepath.Join(wtDir, "linked")); err != nil {
					t.Fatal(err)
				}
			} else {
				linkDir(t, outside, filepath.Join(wtDir, "linked"))
			}
			dir := t.TempDir()
			dbPath := filepath.Join(dir, "cp.db")
			rcID := issueTestReceipt(t, filepath.Join(dir, "receipts.db"), []string{"regular.txt", "linked", "linked/*"})
			res := runDeliverCmd(t, binPath, repoDir, dbPath, setupDeliverTask(t, dbPath, rcID, wtDir))

			if res.exitCode == 0 || !strings.Contains(res.stdout+res.stderr, "not a regular file") {
				t.Errorf("exit=%d, want a refusal\nstdout: %s\nstderr: %s", res.exitCode, res.stdout, res.stderr)
			}
			for _, name := range []string{"regular.txt", "linked", "linked/note.txt"} {
				if _, err := os.Lstat(filepath.Join(repoDir, name)); err == nil {
					t.Errorf("%s was delivered", name)
				}
			}
		})
	}
}

func TestSigningCommandIsATrustedFile(t *testing.T) {
	t.Chdir(t.TempDir()) // the built-in list, without the repository's own file
	for _, path := range []string{"cmd/g8s/deliver.go", "cmd/g8s/s0.go"} {
		if !harness.IsTCBPath(path) {
			t.Errorf("%s can change without an S0 approval", path)
		}
	}
}
