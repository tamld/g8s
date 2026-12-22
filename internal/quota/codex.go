package quota

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// codexSessionFiles bounds how many recent session files are read.
const codexSessionFiles = 40

var errNoCodexSample = errors.New("no codex session with rate limits found; run codex once (codex exec --ephemeral writes no session file)")

type codexWindow struct {
	UsedPercent   *float64 `json:"used_percent"`
	WindowMinutes int      `json:"window_minutes"`
	ResetsAt      int64    `json:"resets_at"`
}

type codexLimits struct {
	Primary   *codexWindow `json:"primary"`
	Secondary *codexWindow `json:"secondary"`
	PlanType  string       `json:"plan_type"`
}

type codexRecord struct {
	Timestamp  time.Time    `json:"timestamp"`
	RateLimits *codexLimits `json:"rate_limits"`
	Payload    struct {
		RateLimits *codexLimits `json:"rate_limits"`
	} `json:"payload"`
}

type codexSample struct {
	at     time.Time
	limits *codexLimits
}

// probeCodex reads the newest rate_limits event that a codex run wrote to its
// session files.
func probeCodex(ctx context.Context, env Env) (Snapshot, error) {
	snap, err := localCodex(ctx, env)
	if env.StateDir == "" {
		return snap, err
	}
	stored, readErr := readWindows(filepath.Join(env.StateDir, "quota", "codex.json"))
	if readErr != nil || len(stored) == 0 {
		return snap, err
	}
	snap.Provider = "codex"
	snap.Source = SourceExact
	for _, w := range stored {
		i := slices.IndexFunc(snap.Windows, func(v Window) bool { return v.Name == w.Name })
		if i < 0 {
			snap.Windows = append(snap.Windows, w)
			continue
		}
		// The operator's own session is trusted: a newer one wins, which
		// mergeWindow does by refusing older samples.
		snap.Windows[i] = mergeWindow(snap.Windows[i], w)
	}
	return snap, nil
}

func localCodex(ctx context.Context, env Env) (Snapshot, error) {
	files, err := newestSessions(codexSessionsDir(env))
	if err != nil {
		return Snapshot{}, err
	}
	var best codexSample
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return Snapshot{}, err
		}
		sample, err := readCodexSession(file)
		if err != nil {
			return Snapshot{}, err
		}
		if sample.limits != nil && (best.limits == nil || sample.at.After(best.at)) {
			best = sample
		}
	}
	if best.limits == nil {
		return Snapshot{}, errNoCodexSample
	}
	return Snapshot{
		Provider: "codex", Source: SourceExact, Plan: best.limits.PlanType,
		Windows: codexWindows(best),
	}, nil
}

func codexWindows(sample codexSample) []Window {
	var out []Window
	for _, w := range []*codexWindow{sample.limits.Primary, sample.limits.Secondary} {
		if w == nil || w.UsedPercent == nil {
			continue
		}
		name := windowByMinutes(w.WindowMinutes)
		if name == "" {
			continue
		}
		window := Window{Name: name, UsedPct: *w.UsedPercent, SampledAt: sample.at}
		if w.ResetsAt > 0 {
			reset := time.Unix(w.ResetsAt, 0).UTC()
			window.ResetsAt = &reset
		}
		out = append(out, window)
	}
	return out
}

// windowByMinutes names a window by its length: the order of the windows in the
// record is not a contract.
func windowByMinutes(minutes int) string {
	switch {
	case minutes == 5*60:
		return Window5h
	case minutes == 7*24*60:
		return WindowWeekly
	case minutes >= 28*24*60:
		return WindowMonthly
	}
	return ""
}

func newestSessions(dir string) ([]string, error) {
	type file struct {
		path string
		mod  time.Time
	}
	var files []file
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || filepath.Ext(path) != ".jsonl" {
			return nil
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		files = append(files, file{path, info.ModTime()})
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNoCodexSample
	}
	if err != nil {
		return nil, fmt.Errorf("list codex sessions: %w", err)
	}
	slices.SortFunc(files, func(a, b file) int { return b.mod.Compare(a.mod) })
	paths := make([]string, 0, codexSessionFiles)
	for _, f := range files[:min(len(files), codexSessionFiles)] {
		paths = append(paths, f.path)
	}
	return paths, nil
}

func readCodexSession(path string) (codexSample, error) {
	f, err := os.Open(path)
	if err != nil {
		return codexSample{}, fmt.Errorf("read codex session: %w", err)
	}
	defer f.Close()
	var best codexSample
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		if s := parseCodexLine(line); s.limits != nil && !s.at.Before(best.at) {
			best = s
		}
		if errors.Is(err, io.EOF) {
			return best, nil
		}
		if err != nil {
			return codexSample{}, fmt.Errorf("read codex session: %w", err)
		}
	}
}

// parseCodexLine returns an empty sample for lines that carry no dated limits.
// The last line of a running session can be incomplete, so bad JSON is skipped.
func parseCodexLine(line []byte) codexSample {
	if !bytes.Contains(line, []byte(`"rate_limits"`)) {
		return codexSample{}
	}
	var rec codexRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return codexSample{}
	}
	limits := rec.RateLimits
	if limits == nil {
		limits = rec.Payload.RateLimits
	}
	if limits == nil || (limits.Primary == nil && limits.Secondary == nil) || rec.Timestamp.IsZero() {
		return codexSample{}
	}
	return codexSample{at: rec.Timestamp, limits: limits}
}

// probeAgy runs `agy usage`, which prints one tab-separated row per bucket.
func probeAgy(ctx context.Context, env Env) (Snapshot, error) {
	out, err := env.Run(ctx, "agy", "usage")
	if err != nil {
		return Snapshot{}, fmt.Errorf("agy usage: %w", err)
	}
	snap := Snapshot{Provider: "agy", Source: SourceExact}
	for line := range strings.Lines(string(out)) {
		if w, ok := parseAgyRow(line); ok {
			w.SampledAt = env.Now()
			snap.Windows = append(snap.Windows, w)
		}
	}
	if len(snap.Windows) == 0 {
		return Snapshot{}, errors.New("agy usage printed no usable row")
	}
	return snap, nil
}

func parseAgyRow(line string) (Window, bool) {
	var cells []string
	for cell := range strings.SplitSeq(line, "\t") {
		if cell = strings.TrimSpace(cell); cell != "" {
			cells = append(cells, cell)
		}
	}
	if len(cells) < 3 || !strings.HasSuffix(cells[2], "%") {
		return Window{}, false
	}
	name := windowByLabel(cells[1])
	remaining, err := parsePercent(cells[2])
	if name == "" || err != nil {
		return Window{}, false
	}
	w := Window{Name: name, Bucket: cells[0], UsedPct: 100 - remaining}
	if len(cells) > 3 {
		if reset, err := time.Parse(time.RFC3339, cells[3]); err == nil {
			w.ResetsAt = &reset
		}
	}
	return w, true
}

func windowByLabel(label string) string {
	label = strings.ToLower(label)
	switch {
	case strings.Contains(label, "week"):
		return WindowWeekly
	case strings.Contains(label, "month"):
		return WindowMonthly
	case strings.Contains(label, "5-hour"), strings.Contains(label, "5 hour"), strings.Contains(label, "5h"):
		return Window5h
	}
	return ""
}
