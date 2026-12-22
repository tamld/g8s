package worker

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/tamld/g8s/internal/config"
)

const workerCharterPath = "AGENTS.md"

var errWorkerContextCharterMissing = errors.New("E_WORKER_CONTEXT_CHARTER_MISSING")

type workerContextEvidence struct {
	StrippedPaths []string `json:"stripped_paths"`
	CharterSHA256 string   `json:"charter_sha256"`

	charterMode  os.FileMode
	charterSize  int64
	charterAlias string
}

func (e *workerContextEvidence) attach(result map[string]any) {
	if e != nil {
		result["worker_context"] = e
	}
}

func applyWorkerContext(dir string, cfg *config.WorkerContext) (*workerContextEvidence, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	charter, err := os.ReadFile(cfg.Charter)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: read charter: %w", errWorkerContextCharterMissing, err)
	}
	if err != nil {
		return nil, fmt.Errorf("read charter: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	git, err := root.Lstat(".git")
	if err != nil {
		return nil, fmt.Errorf("locate worktree Git metadata: %w", err)
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, fmt.Errorf("list worktree root: %w", err)
	}

	evidence := &workerContextEvidence{StrippedPaths: []string{}}
	if entry, err := root.Lstat(workerCharterPath); err == nil {
		if name := worktreeEntryName(entries, workerCharterPath, entry); name != workerCharterPath {
			evidence.charterAlias = name
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("locate worker charter destination: %w", err)
	}
	for _, name := range cfg.StripPaths() {
		entry, err := root.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("locate strip entry %q: %w", name, err)
		}
		if os.SameFile(git, entry) {
			return nil, fmt.Errorf("strip entry %q refers to worktree Git metadata", name)
		}
		actualName := worktreeEntryName(entries, name, entry)
		if err := root.RemoveAll(name); err != nil {
			return nil, fmt.Errorf("strip worktree entry %q: %w", name, err)
		}
		evidence.StrippedPaths = append(evidence.StrippedPaths, actualName)
	}

	// Replace the directory entry so a checkout's symlink cannot redirect the write.
	if err := root.Remove(workerCharterPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("replace worker charter: %w", err)
	}
	file, err := root.OpenFile(workerCharterPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, fmt.Errorf("create worker charter: %w", err)
	}
	_, err = file.Write(charter)
	if err := errors.Join(err, file.Close()); err != nil {
		return nil, fmt.Errorf("write worker charter: %w", err)
	}
	info, err := root.Lstat(workerCharterPath)
	if err != nil {
		return nil, fmt.Errorf("stat worker charter: %w", err)
	}
	evidence.CharterSHA256 = fmt.Sprintf("%x", sha256.Sum256(charter))
	evidence.charterMode = info.Mode()
	evidence.charterSize = info.Size()
	return evidence, nil
}

// Git status uses the checkout's spelling even when a case-insensitive
// filesystem accepts a different spelling from the configuration.
func worktreeEntryName(entries []fs.DirEntry, name string, target fs.FileInfo) string {
	for _, entry := range entries {
		if entry.Name() == name {
			return name
		}
		if strings.EqualFold(entry.Name(), name) {
			if info, err := entry.Info(); err == nil && os.SameFile(target, info) {
				return entry.Name()
			}
		}
	}
	return name
}

// allowsWorktreeStatus recognizes only unstaged Git changes made by the pack.
// checkWorktree also checks the filesystem so restoring the original checkout
// (which can disappear from git status) is detected.
func (e *workerContextEvidence) allowsWorktreeStatus(path, status string) bool {
	if path == workerCharterPath {
		return status == " M" || status == " T" || status == "??" || status == "!!"
	}
	if e.charterAlias != "" && path == e.charterAlias {
		return status == " M" || status == " T" || status == " D"
	}
	if status != " D" {
		return false
	}
	name, _, _ := strings.Cut(path, "/")
	for _, stripped := range e.StrippedPaths {
		if name == stripped {
			return true
		}
	}
	return false
}

func (e *workerContextEvidence) checkWorktree(dir string) ([]string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var changed []string
	for _, name := range e.StrippedPaths {
		if name == workerCharterPath || name == e.charterAlias {
			continue
		}
		if _, err := root.Lstat(name); err == nil {
			changed = append(changed, name)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if !e.charterUnchanged(root) {
		changed = append(changed, workerCharterPath)
	}
	return changed, nil
}

func (e *workerContextEvidence) charterUnchanged(root *os.Root) bool {
	info, err := root.Lstat(workerCharterPath)
	if err != nil || info.Mode() != e.charterMode || info.Size() != e.charterSize {
		return false
	}
	file, err := root.Open(workerCharterPath)
	if err != nil {
		return false
	}
	defer file.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	return err == nil && hex.EncodeToString(hash.Sum(nil)) == e.CharterSHA256
}
