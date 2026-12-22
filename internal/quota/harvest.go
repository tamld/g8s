package quota

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/tamld/g8s/internal/lockfile"
)

// Usage is evidence from one disposable home. Windows are account samples,
// not the difference between two observations.
type Usage struct {
	Windows []Window                  `json:"windows,omitempty"`
	Models  map[string]openCodeTokens `json:"models,omitempty"`
}

type attemptStartKey struct{}

// HomeHook records evidence even when the attempt context was cancelled.
func (u *Usage) HomeHook(stateDir string, start time.Time, clock func() time.Time) func(string, string) error {
	return func(family, home string) error {
		ctx := WithAttemptStart(context.Background(), start)
		usage, err := Harvest(ctx, stateDir, family, home, clock())
		*u = usage
		return err
	}
}

// Evidence omits empty quota_usage fields for attempts without observations.
func (u *Usage) Evidence() *Usage {
	if u == nil || len(u.Models)+len(u.Windows) == 0 {
		return nil
	}
	return u
}

// WithAttemptStart supplies the trusted lower bound from the launcher.
func WithAttemptStart(ctx context.Context, start time.Time) context.Context {
	return context.WithValue(ctx, attemptStartKey{}, start)
}

// Harvest reads a completed CLI attempt. Supply the launcher's trusted
// timestamp with WithAttemptStart. Never infer it from worker files.
func Harvest(ctx context.Context, stateDir, family, home string, now time.Time) (Usage, error) {
	if family != "codex" && family != "opencode" {
		return Usage{}, nil
	}
	start, ok := ctx.Value(attemptStartKey{}).(time.Time)
	if !ok || start.IsZero() || start.After(now) || stateDir == "" {
		return Usage{}, errors.New("quota: missing state directory or invalid attempt interval")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	info, err := os.Lstat(home)
	if err != nil || !info.IsDir() {
		return Usage{}, err
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return Usage{}, err
	}
	defer root.Close()
	dir := filepath.Join(stateDir, "quota")
	if family == "opencode" {
		return harvestOpenCode(ctx, root, filepath.Join(dir, "opencode.jsonl"), start, now)
	}
	return harvestCodex(ctx, root, filepath.Join(dir, "codex.json"), start, now)
}

func withQuotaLock(ctx context.Context, path string, update func() error) (err error) {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var lock *lockfile.Lock
		lock, err = lockfile.TryLock(path + ".lock")
		if errors.Is(err, lockfile.ErrContended) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
				continue
			}
		}
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, lock.Release()) }()
		return update()
	}
}

func readWindows(path string) ([]Window, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var windows []Window
	err = json.Unmarshal(data, &windows)
	return windows, err
}

func mergeWindows(base, extra []Window) []Window {
	out := slices.Clone(base)
	for _, w := range extra {
		i := slices.IndexFunc(out, func(v Window) bool { return v.Name == w.Name })
		if i < 0 {
			out = append(out, w)
			continue
		}
		out[i] = mergeWindow(out[i], w)
	}
	return out
}

// A claimed later reset cannot clear a live period. Keep the original
// boundary across small reporting variations so repeated drift cannot reset it.
func mergeWindow(old, w Window) Window {
	if w.SampledAt.Before(old.SampledAt) {
		return old
	}
	if old.ResetsAt != nil && w.ResetsAt != nil {
		delta := w.ResetsAt.Sub(*old.ResetsAt)
		if delta < -2*time.Minute {
			return old
		}
		if delta > 2*time.Minute && !w.SampledAt.Before(*old.ResetsAt) {
			return w
		}
	}
	// Usage only grows within a period; the newer sample still proves freshness.
	w.UsedPct = max(w.UsedPct, old.UsedPct)
	w.ResetsAt = old.ResetsAt
	return w
}

// openRegular refuses links at every level, pins opens inside the home,
// and checks the opened file against the inspected directory entry.
func openRegular(root *os.Root, path string, limit int64) (*os.File, error) {
	for dir := filepath.Dir(path); dir != "."; dir = filepath.Dir(dir) {
		if info, err := root.Lstat(dir); err != nil || !info.IsDir() {
			return nil, missingOK(err)
		}
	}
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, missingOK(err)
	}
	f, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(opened, info) || opened.Size() > limit {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func missingOK(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
