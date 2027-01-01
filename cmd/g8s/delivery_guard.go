package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/tamld/g8s/internal/lockfile"
	"github.com/tamld/g8s/internal/mesh"
	"github.com/tamld/g8s/internal/receipt"
)

// The mesh transaction excludes release, revision changes and new owners.
// The lease can still expire while we own the transaction.
func underClaim(b *receipt.ClaimBinding, publish func(int64) error) error {
	if b == nil {
		return publish(0)
	}
	if err := b.Validate(time.Now()); err != nil {
		return err
	}
	ledger, err := mesh.Open(os.Getenv("G8S_MESH_DIR"))
	if err != nil {
		return fmt.Errorf("%w: mesh unavailable: %v", receipt.ErrClaimFenceStale, err)
	}
	defer ledger.Close()
	expected := mesh.Claim{
		TaskID: b.TaskID, NodeID: b.NodeID, Incarnation: b.Incarnation,
		Resource: b.Resource, Paths: b.Paths, ContextRevision: b.ContextRevision,
		ExpiresAt: b.ExpiresAt.Unix(),
	}
	return ledger.WithActiveClaim(context.Background(), expected, publish)
}

// Use the checkout's own Git metadata, independent of state dir and aliases.
// A linked worktree has its own git dir. Keep its lock outside that directory
// so git worktree remove cannot detach the lock from other users.
func checkoutPaths(dir string) (lock, journal string, err error) {
	if dir == "" {
		dir = "."
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--absolute-git-dir").Output()
	if err != nil {
		return "", "", fmt.Errorf("locate Git metadata for %s: %w", dir, err)
	}
	meta := filepath.Clean(strings.TrimSpace(string(out)))
	if !filepath.IsAbs(meta) {
		return "", "", errors.New("invalid git directory")
	}
	lock = filepath.Join(meta, "g8s-deliver.lock")
	if filepath.Base(filepath.Dir(meta)) == "worktrees" {
		lock = filepath.Join(filepath.Dir(filepath.Dir(meta)), "g8s-worktree-"+filepath.Base(meta)+".lock")
	}
	return lock, filepath.Join(meta, "g8s-delivery"), nil
}

// verifyWait is how long verify waits for another command in the same
// checkout. Two checks of one repository follow each other.
var verifyWait = 2 * time.Minute

func lockReader(dir string, wait time.Duration) (*lockfile.Lock, error) {
	path, journal, err := checkoutPaths(dir)
	if err != nil {
		// Verification also supports plain directories outside Git.
		if dir == "" {
			dir = "."
		}
		if fi, e := os.Stat(dir); e != nil || !fi.IsDir() {
			return nil, err
		}
		if _, statErr := os.Stat(filepath.Join(dir, ".git")); os.IsNotExist(statErr) {
			return nil, nil
		}
		return nil, err
	}
	l, err := lockfile.WaitLock(path, wait)
	if err != nil {
		return nil, fmt.Errorf("workspace lock %s: %w", path, err)
	}
	if _, err = os.Lstat(filepath.Join(journal, "plan")); !os.IsNotExist(err) {
		giveBack(l)
		return nil, fmt.Errorf("unfinished delivery in %s, resume with g8s deliver before reading", journal)
	}
	return l, nil
}

// giveBack reports a lock that could not be released; the system drops it
// when the process ends.
func giveBack(l *lockfile.Lock) {
	if err := l.Release(); err != nil {
		fmt.Fprintf(os.Stderr, "[warn] release workspace lock: %v\n", err)
	}
}

// checkOneDrive fails before anything is consumed when files cannot be linked
// from the Git directory into the checkout.
func checkOneDrive(stage, root string) error {
	probe := filepath.Join(stage, "probe")
	if err := stageBytes(probe, nil, 0o600); err != nil {
		return err
	}
	target := filepath.Join(root, "."+filepath.Base(stage))
	if err := os.Link(probe, target); err != nil {
		return fmt.Errorf("the Git directory %s and the checkout %s must be on one drive that supports hard links, nothing was delivered: %w", filepath.Dir(stage), root, err)
	}
	return errors.Join(os.Remove(target), os.Remove(probe))
}

func sameDirectory(a, b string) bool {
	x, e := os.Stat(a)
	y, f := os.Stat(b)
	return e == nil && f == nil && os.SameFile(x, y)
}
