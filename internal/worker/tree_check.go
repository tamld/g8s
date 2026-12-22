package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	treeCheckTimeout = 30 * time.Second
	treeCheckHead    = "HEAD"
	// A larger file is compared by size and time only.
	treeCheckHashBytes = 256 << 20
	treeCheckDepth     = 5 // nested repositories
)

// treeBaseline is the state of a shared checkout before a read attempt that
// runs in it. A provider that enforces read_only itself gets no worktree of
// its own, so comparing two states is the only way to see that it wrote.
type treeBaseline struct {
	root   string
	ownDir string // run files of the supervisor, which can be inside the checkout
	head   string
	stamps map[string]IgnoredFileStamp
	err    error // the state before the attempt is unknown
}

// newTreeBaseline returns nil when dir is not in a Git checkout. A checkout
// that git cannot read gives a baseline that never verifies.
func newTreeBaseline(ctx context.Context, dir, ownDir string) *treeBaseline {
	out, err := treeGit(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		var exit *exec.ExitError
		if errors.Is(err, exec.ErrNotFound) || errors.As(err, &exit) && bytes.Contains(exit.Stderr, []byte("not a git repository")) {
			return nil
		}
		return &treeBaseline{err: treeGitError(err)}
	}
	b := &treeBaseline{root: filepath.FromSlash(strings.TrimSpace(string(out))), ownDir: ownDir}
	b.head, b.stamps, b.err = b.read(ctx)
	return b
}

func treeGitError(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		line, _, _ := strings.Cut(strings.TrimSpace(string(exit.Stderr)), "\n")
		return fmt.Errorf("%w: %s", err, line)
	}
	return err
}

// read stamps every path that differs from HEAD. A path that was already
// modified before the attempt needs its content to show a second change.
func (b *treeBaseline) read(ctx context.Context) (string, map[string]IgnoredFileStamp, error) {
	stamps := make(map[string]IgnoredFileStamp)
	head, err := b.readInto(ctx, stamps, b.root, "", 0)
	return head, stamps, err
}

func (b *treeBaseline) readInto(ctx context.Context, stamps map[string]IgnoredFileStamp, root, prefix string, depth int) (string, error) {
	head, err := treeGit(ctx, root, "rev-parse", "--verify", "--quiet", treeCheckHead)
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) { // a repository without commits has no HEAD
		return "", err
	}
	out, err := treeGit(ctx, root, "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none", "--no-renames", "-z")
	if err != nil {
		return "", treeGitError(err)
	}
	for record := range bytes.SplitSeq(out, []byte{0}) {
		if len(record) < 4 {
			continue
		}
		rel := string(record[3:])
		path := filepath.Join(root, filepath.FromSlash(rel))
		if isExemptEphemeralRuntimePath(rel, "read_only") || b.isOwn(path) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		name := prefix + strings.TrimSuffix(rel, "/")
		// Git reports a changed submodule or a nested repository as one
		// directory, whatever changes inside it.
		if info, err := os.Lstat(path); err == nil && info.IsDir() {
			if depth == treeCheckDepth {
				return "", fmt.Errorf("repositories nested deeper than %d at %s", treeCheckDepth, name)
			}
			if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
				nested, err := b.readInto(ctx, stamps, path, name+"/", depth+1)
				if err != nil {
					return "", fmt.Errorf("nested repository %s: %w", name, err)
				}
				stamps[name] = IgnoredFileStamp{HasHash: true, SHA256: sha256.Sum256([]byte(nested))}
				continue
			}
		}
		stamp, _ := stampFile(path, treeCheckHashBytes) // a deleted file has the zero stamp
		stamps[name] = stamp
	}
	return strings.TrimSpace(string(head)), nil
}

func (b *treeBaseline) isOwn(path string) bool {
	if b.ownDir == "" {
		return false
	}
	rel, err := filepath.Rel(b.ownDir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// changes lists the paths whose state is no longer that of the baseline.
func (b *treeBaseline) changes(ctx context.Context) ([]string, error) {
	if b.err != nil {
		return nil, fmt.Errorf("the state before the attempt is unknown: %w", b.err)
	}
	head, now, err := b.read(ctx)
	if err != nil {
		return nil, err
	}
	var changed []string
	if head != b.head {
		changed = append(changed, treeCheckHead)
	}
	for path, stamp := range now {
		if before, ok := b.stamps[path]; !ok || !before.sameContent(stamp) {
			changed = append(changed, path)
		}
	}
	for path := range b.stamps {
		if _, ok := now[path]; !ok { // reverted or deleted
			changed = append(changed, path)
		}
	}
	slices.Sort(changed)
	return changed, nil
}

// verify returns nil when the checkout is unchanged. It cannot tell who wrote.
// G8S_SHARED_TREE_WRITES=report keeps the result of an attempt in a checkout
// that other processes edit at the same time.
func (b *treeBaseline) verify(ctx context.Context) (*pathSummary, *workerResult) {
	changed, err := b.changes(ctx)
	if err == nil && len(changed) == 0 {
		return nil, nil
	}
	summary := newPathSummary(changed)
	if strings.EqualFold(strings.TrimSpace(os.Getenv("G8S_SHARED_TREE_WRITES")), "report") {
		if err != nil {
			fmt.Fprintf(os.Stderr, "[warn] worker: shared checkout not verified: %v\n", err)
		}
		return summary, nil
	}
	reason := "E_SHARED_TREE_CHANGED: the checkout changed during a read-only attempt, by the worker or by another process: " + summarizePaths(changed)
	var violation json.RawMessage
	if err != nil {
		reason = "E_DIFF_FIREWALL_UNVERIFIABLE: " + err.Error()
	} else {
		violation = firewallViolation(changed)
	}
	return summary, &workerResult{
		Status:            "contract_violation",
		Reason:            reason,
		Summary:           "post-run check of the shared checkout found changes",
		ContractViolation: violation,
		TreeWrites:        summary,
	}
}

func treeGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, treeCheckTimeout)
	defer cancel()
	// Without optional locks, status cannot disturb a git command of the operator.
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "LC_ALL=C") // the message for "no repository" is compared
	out, err := cmd.Output()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("git %s: %w", args[0], ctxErr)
	}
	return out, err
}
