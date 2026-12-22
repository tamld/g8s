package quota

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	maxSessionSize    = 8 << 20
	maxSessionEntries = 512
)

type sessionScan struct {
	start, now     time.Time
	entries, files int
	windows        []Window
}

func harvestCodex(ctx context.Context, root *os.Root, path string, start, now time.Time) (Usage, error) {
	scan := sessionScan{start: start, now: now}
	if err := scan.walk(ctx, root, ".codex", 0); err != nil {
		return Usage{}, err
	}
	if len(scan.windows) == 0 {
		return Usage{}, nil
	}
	err := withQuotaLock(ctx, path, func() error {
		stored, err := readWindows(path)
		if err != nil {
			return err
		}
		merged := mergeWindows(stored, scan.windows)
		if slices.Equal(stored, merged) {
			return nil
		}
		data, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		return writeCache(path, data)
	})
	return Usage{Windows: scan.windows}, err
}

func (s *sessionScan) walk(ctx context.Context, root *os.Root, dir string, depth int) error {
	info, err := root.Lstat(dir)
	if err != nil || !info.IsDir() {
		return missingOK(err)
	}
	if depth == 0 {
		return s.walk(ctx, root, filepath.Join(dir, "sessions"), 1)
	}
	f, err := root.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	entries, err := f.ReadDir(maxSessionEntries - s.entries)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	s.entries += len(entries)
	for _, entry := range entries {
		if ctx.Err() != nil || s.files >= codexSessionFiles {
			return ctx.Err()
		}
		path := filepath.Join(dir, entry.Name())
		switch {
		case entry.IsDir() && depth < 6 && s.entries < maxSessionEntries:
			err = s.walk(ctx, root, path, depth+1)
		case entry.Type().IsRegular() && filepath.Ext(path) == ".jsonl":
			s.files++
			err = s.read(ctx, root, path)
		default:
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *sessionScan) read(ctx context.Context, root *os.Root, path string) error {
	f, err := openRegular(root, path, maxSessionSize)
	if err != nil || f == nil {
		return err
	}
	defer f.Close()
	reader := bufio.NewReader(io.LimitReader(f, maxSessionSize))
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := reader.ReadBytes('\n')
		sample := parseCodexLine(line)
		if sample.limits != nil && !sample.at.Before(s.start) && !sample.at.After(s.now) {
			s.accept(sample)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

func (s *sessionScan) accept(sample codexSample) {
	for _, w := range []*codexWindow{sample.limits.Primary, sample.limits.Secondary} {
		if w == nil || w.UsedPercent == nil || w.WindowMinutes > 32*24*60 {
			continue
		}
		name := windowByMinutes(w.WindowMinutes)
		pct := *w.UsedPercent
		reset := time.Unix(w.ResetsAt, 0).UTC()
		remaining := reset.Sub(sample.at)
		if name == "" || math.IsNaN(pct) || pct < 0 || pct > 100 || remaining <= 0 || remaining > time.Duration(w.WindowMinutes)*time.Minute+2*time.Minute {
			continue
		}
		v := Window{Name: name, UsedPct: pct, SampledAt: sample.at, ResetsAt: &reset}
		s.windows = mergeWindows(s.windows, []Window{v})
	}
}
