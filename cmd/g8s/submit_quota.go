package main

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/tamld/g8s/internal/config"
	"github.com/tamld/g8s/internal/quota"
	"github.com/tamld/g8s/internal/routing"
)

func submitQuota(ctx context.Context, env quota.Env, manifest *config.File, mode, chosen string, ceiling float64) (map[string]string, []string) {
	if mode != "auto" {
		if cd, ok := quota.ActiveCooldown(env.StateDir, chosen, env.Now()); ok {
			return nil, []string{fmt.Sprintf("%s cooldown until %s", chosen, cd.Until.Format(time.RFC3339))}
		}
		return nil, nil
	}
	if manifest == nil || len(manifest.Providers) == 0 {
		manifest = routing.DefaultManifest()
	}
	var names []string
	for _, p := range manifest.Providers {
		if slices.Contains(quota.Providers(), p.Name) && !slices.Contains(names, p.Name) {
			names = append(names, p.Name)
		}
	}
	snapshots := routeSnapshots(ctx, env, names)
	exclude := map[string]string{}
	var warnings []string
	for _, name := range names {
		snap := snapshots[name]
		if reason := quotaExclusion(snap, ceiling, env.Now()); reason != "" {
			exclude[name] = reason
		} else if len(snap.Windows) == 0 {
			warnings = append(warnings, name+" quota unknown: "+snap.Note)
		}
	}
	return exclude, warnings
}

func quotaExclusion(s quota.Snapshot, ceiling float64, now time.Time) string {
	if s.CooldownUntil != nil {
		return "cooldown until " + s.CooldownUntil.Format(time.RFC3339)
	}
	for _, w := range s.Windows {
		if w.ResetsAt != nil && !w.ResetsAt.After(now) {
			continue // the period of this sample is over
		}
		if w.UsedPct >= ceiling {
			return fmt.Sprintf("%s %.1f%% used >= %g%% ceiling", w.Name, w.UsedPct, ceiling)
		}
	}
	return ""
}

func routeSnapshots(parent context.Context, env quota.Env, names []string) map[string]quota.Snapshot {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	snapshots := make(map[string]quota.Snapshot, len(names))
	results := make(chan quota.Snapshot, len(names))
	for _, name := range names {
		go func() {
			snap, err := quota.Read(ctx, env, name)
			if err != nil {
				snap = quota.Snapshot{Provider: name, Note: err.Error()}
			}
			results <- snap
		}()
	}
	for range names {
		select {
		case snap := <-results:
			snapshots[snap.Provider] = snap
		case <-ctx.Done():
			for _, name := range names {
				if _, ok := snapshots[name]; ok {
					continue
				}
				snap := quota.Snapshot{Provider: name, Note: ctx.Err().Error()}
				if cd, ok := quota.ActiveCooldown(env.StateDir, name, env.Now()); ok {
					snap.CooldownUntil = &cd.Until
				}
				snapshots[name] = snap
			}
			return snapshots
		}
	}
	return snapshots
}
