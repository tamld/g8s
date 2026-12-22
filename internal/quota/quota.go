// Package quota reports how much of each subscription window a provider CLI has
// used. Every source is local or a public price list; no credential is read.
package quota

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Source tells how far a window can be trusted.
type Source string

const (
	SourceExact    Source = "exact"    // reported by the provider
	SourceEstimate Source = "estimate" // computed from a local usage ledger
	SourceNone     Source = "none"     // no headless source
)

// Window names shared by all providers.
const (
	Window5h      = "5h"
	WindowWeekly  = "weekly"
	WindowMonthly = "monthly"
)

// Window is the use of one rate window. SampledAt is when the provider reported
// the value, which can be long before the snapshot was taken.
type Window struct {
	Name      string     `json:"name"`
	Bucket    string     `json:"bucket,omitempty"`
	UsedPct   float64    `json:"used_pct"`
	ResetsAt  *time.Time `json:"resets_at,omitempty"`
	SampledAt time.Time  `json:"sampled_at"`
}

// Snapshot is the state of one provider. Without windows, Note says why.
type Snapshot struct {
	CooldownUntil *time.Time `json:"cooldown_until,omitempty"`
	Provider      string     `json:"provider"`
	Source        Source     `json:"source"`
	Plan          string     `json:"plan,omitempty"`
	Windows       []Window   `json:"windows,omitempty"`
	Note          string     `json:"note,omitempty"`
}

// Env is everything a probe may touch, so that tests need no real home
// directory, network or CLI.
type Env struct {
	Home     string
	StateDir string
	CacheDir string
	Now      func() time.Time
	Getenv   func(string) string
	// Run executes a provider's own read-only usage command.
	Run func(ctx context.Context, name string, args ...string) ([]byte, error)
	// Fetch reads a public URL.
	Fetch func(ctx context.Context, url string) ([]byte, error)
}

// Probe reads one provider. An error means the source exists but cannot be used.
type Probe func(context.Context, Env) (Snapshot, error)

var probes = []struct {
	name  string
	probe Probe
}{
	{"codex", probeCodex},
	{"agy", probeAgy},
	{"opencode", probeOpenCode},
	{"commandcode", probeCommandCode},
}

// Providers lists the supported provider names.
func Providers() []string {
	names := make([]string, 0, len(probes))
	for _, p := range probes {
		names = append(names, p.name)
	}
	return names
}

// ErrUnknownProvider reports a provider without a probe.
var ErrUnknownProvider = errors.New("no quota probe for provider")

// Read returns the snapshot of one provider. A probe failure is not an error:
// it is a snapshot with SourceNone, which every gate refuses.
func Read(ctx context.Context, env Env, provider string) (Snapshot, error) {
	for _, p := range probes {
		if p.name != provider {
			continue
		}
		snap, err := p.probe(ctx, env)
		if err != nil {
			snap = Snapshot{Provider: provider, Source: SourceNone, Note: err.Error()}
		}
		if env.StateDir != "" {
			if cd, ok := ActiveCooldown(env.StateDir, provider, env.Now()); ok {
				snap.CooldownUntil = &cd.Until
			}
		}
		return snap, nil
	}
	return Snapshot{}, fmt.Errorf("%w %q (have %s)", ErrUnknownProvider, provider, strings.Join(Providers(), ", "))
}

func probeCommandCode(context.Context, Env) (Snapshot, error) {
	return Snapshot{
		Provider: "commandcode", Source: SourceNone,
		Note: "no headless usage source; only failed provider calls report limits",
	}, nil
}

// DefaultMaxAge is how old a provider-reported sample may be for a gate.
const DefaultMaxAge = 15 * time.Minute

// Gate is a ceiling on one window. Need is the expected cost of the job in
// percentage points; with it, the job must fit below the ceiling.
type Gate struct {
	Provider string
	Window   string
	MaxPct   float64
	Need     float64
	MaxAge   time.Duration
}

// ParseGate reads "<provider>:<window>:<max_pct>".
func ParseGate(spec string) (Gate, error) {
	parts := strings.Split(spec, ":")
	if len(parts) != 3 {
		return Gate{}, fmt.Errorf("quota gate %q: want <provider>:<window>:<max_pct>", spec)
	}
	g := Gate{Provider: parts[0], Window: parts[1], MaxAge: DefaultMaxAge}
	maxPct, err := parsePercent(parts[2])
	if err != nil {
		return Gate{}, fmt.Errorf("quota gate %q: %w", spec, err)
	}
	g.MaxPct = maxPct
	if g.Window != Window5h && g.Window != WindowWeekly && g.Window != WindowMonthly {
		return Gate{}, fmt.Errorf("quota gate %q: window must be %s, %s or %s", spec, Window5h, WindowWeekly, WindowMonthly)
	}
	return g, nil
}

// Decision is the answer of a gate. Reason always names the numbers used.
type Decision struct {
	Go     bool   `json:"go"`
	Reason string `json:"reason"`
}

// Check decides whether a job may start. Anything unknown or stale is a stop.
func (g Gate) Check(snap Snapshot, now time.Time) Decision {
	head := g.Provider + " " + g.Window
	stop := func(format string, args ...any) Decision {
		return Decision{Reason: head + ": " + fmt.Sprintf(format, args...)}
	}
	if snap.CooldownUntil != nil && now.Before(*snap.CooldownUntil) {
		return stop("cooldown until %s", snap.CooldownUntil.Format(time.RFC3339))
	}
	if snap.Source != SourceExact && snap.Source != SourceEstimate {
		return stop("no usable source (%s)", snap.Note)
	}
	used, found := 0.0, false
	for _, w := range snap.Windows {
		if w.Name != g.Window {
			continue
		}
		if age := now.Sub(w.SampledAt); age > g.MaxAge {
			return stop("sample is %s old, limit %s; take a fresh one", age.Round(time.Second), g.MaxAge)
		}
		// Several buckets can share a window; the fullest one decides.
		used, found = max(used, w.UsedPct), true
	}
	switch {
	case !found:
		return stop("unknown")
	case g.Need > 0 && used+g.Need > g.MaxPct:
		return stop("%.1f%% used + %.1f needed > %.1f%% ceiling", used, g.Need, g.MaxPct)
	case used >= g.MaxPct:
		return stop("%.1f%% used >= %.1f%% ceiling", used, g.MaxPct)
	}
	return Decision{Go: true, Reason: fmt.Sprintf("%s: %.1f%% used + %.1f needed <= %.1f%% ceiling", head, used, g.Need, g.MaxPct)}
}

func codexSessionsDir(env Env) string {
	root := env.Getenv("CODEX_HOME")
	if root == "" {
		root = filepath.Join(env.Home, ".codex")
	}
	return filepath.Join(root, "sessions")
}

func openCodeDatabase(env Env) string {
	root := env.Getenv("XDG_DATA_HOME")
	if root == "" {
		root = filepath.Join(env.Home, ".local", "share")
	}
	return filepath.Join(root, "opencode", "opencode.db")
}

// writeCache replaces a cache file atomically.
func writeCache(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if err := errors.Join(werr, tmp.Close()); err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return errors.Join(err, os.Remove(tmp.Name()))
	}
	return nil
}
