package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tamld/g8s/internal/cli"
	"github.com/tamld/g8s/internal/pathutil"
	"github.com/tamld/g8s/internal/quota"
)

const (
	quotaUsage   = "usage: g8s quota [--provider <name[,name]>] [--gate <provider>:<window>:<max_pct>] [--need <points>] [--max-age 15m] [--json]"
	quotaTimeout = 60 * time.Second
)

// runQuota shows quota snapshots, or answers a gate: 0 go, 1 stop, 2 usage.
func runQuota(args []string) {
	fs := flag.NewFlagSet("quota", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	providers := fs.String("provider", strings.Join(quota.Providers(), ","), "comma-separated providers to read")
	gateSpec := fs.String("gate", "", "ceiling to check, for example codex:5h:95; exits 1 when the job must wait")
	need := fs.Float64("need", 0, "expected cost of the job in percentage points of the gate's window")
	maxAge := fs.Duration("max-age", quota.DefaultMaxAge, "oldest provider sample a gate accepts")
	_, traceID, jsonl, jsonMode := cli.AddCommonFlagsWithDefaults(fs, false)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		exitUsage("quota", "", *traceID, err.Error(), quotaUsage, *jsonl)
	}
	names := strings.Split(*providers, ",")
	var gate *quota.Gate
	if *gateSpec != "" {
		g, err := quota.ParseGate(*gateSpec)
		if err != nil {
			exitUsage("quota", "gate", *traceID, err.Error(), quotaUsage, *jsonl)
		}
		g.Need, g.MaxAge, gate, names = *need, *maxAge, &g, []string{g.Provider}
	}
	if !(*need >= 0 && *need <= 100) || *maxAge <= 0 || fs.NArg() > 0 || (gate == nil && *need > 0) {
		exitUsage("quota", "", *traceID, "--need takes 0 to 100 together with --gate, --max-age must be positive, and no other argument is allowed", quotaUsage, *jsonl)
	}

	env := quotaEnv()
	ctx, cancel := context.WithTimeout(context.Background(), quotaTimeout)
	defer cancel()
	snaps := make([]quota.Snapshot, 0, len(names))
	for _, name := range names {
		snap, err := quota.Read(ctx, env, strings.TrimSpace(name))
		if err != nil {
			exitUsage("quota", "", *traceID, err.Error(), quotaUsage, *jsonl)
		}
		snaps = append(snaps, snap)
	}
	data := map[string]any{"providers": snaps}
	var decision quota.Decision
	if gate != nil {
		decision = gate.Check(snaps[0], env.Now())
		data["gate"] = decision
	}
	if *jsonMode || *jsonl {
		resp := cli.NewEnvelope("quota", "quota", "", data)
		resp.TraceID = *traceID
		if err := cli.WriteResponse(os.Stdout, resp, *jsonl); err != nil {
			exitRuntime("quota", "", *traceID, cli.CodeIO, err, "", *jsonl)
		}
	} else if gate == nil {
		fmt.Print(formatQuota(snaps, env.Now()))
	} else {
		fmt.Println(map[bool]string{true: "GO ", false: "STOP "}[decision.Go] + decision.Reason)
	}
	if gate != nil && !decision.Go {
		os.Exit(1)
	}
}

func formatQuota(snaps []quota.Snapshot, now time.Time) string {
	var b strings.Builder
	for _, s := range snaps {
		fmt.Fprintf(&b, "%s (%s)\n", s.Provider, strings.Join(slices.DeleteFunc([]string{s.Plan, string(s.Source)}, func(v string) bool { return v == "" }), ", "))
		for _, w := range s.Windows {
			fmt.Fprintf(&b, "  %-8s %5.1f%% used", w.Name, w.UsedPct)
			if w.Bucket != "" {
				fmt.Fprintf(&b, "  [%s]", w.Bucket)
			}
			if w.ResetsAt != nil {
				fmt.Fprintf(&b, "  resets %s", w.ResetsAt.Local().Format("2006-01-02 15:04"))
			}
			if age := now.Sub(w.SampledAt); age >= time.Minute {
				fmt.Fprintf(&b, "  (sample %s old)", age.Round(time.Minute))
			}
			b.WriteByte('\n')
		}
		if s.Note != "" {
			fmt.Fprintf(&b, "  note: %s\n", s.Note)
		}
	}
	return b.String()
}

func quotaEnv() quota.Env {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "" // every probe then reports a missing source
	}
	return quota.Env{
		Home:     home,
		CacheDir: filepath.Join(pathutil.DefaultStateDir(), "quota"),
		Now:      time.Now,
		Getenv:   os.Getenv,
		Run: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).Output()
		},
		Fetch: fetchPublic,
	}
}

func fetchPublic(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "g8s-quota/1.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s returned HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}
