package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/config"
	"github.com/tamld/g8s/internal/quota"
)

func TestSubmitQuota(t *testing.T) {
	now := time.Now()
	env := quota.Env{Home: t.TempDir(), StateDir: t.TempDir(), Now: func() time.Time { return now }, Getenv: func(string) string { return "" }}
	var calls atomic.Int32
	env.Run = func(context.Context, string, ...string) ([]byte, error) {
		calls.Add(1)
		return []byte("A\tWeekly Limit Remaining\t12%\n"), nil
	}
	if err := quota.SetCooldown(env.StateDir, quota.Cooldown{Provider: "commandcode", Until: now.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	manifest := &config.File{Providers: []config.ProviderEntry{{Name: "agy"}, {Name: "agy"}, {Name: "codex"}, {Name: "other"}, {Name: "commandcode"}}}
	excluded, warnings := submitQuota(t.Context(), env, manifest, "manual", "commandcode", 88)
	if calls.Load() != 0 || len(excluded) != 0 || len(warnings) != 1 || !strings.Contains(warnings[0], "cooldown") {
		t.Fatalf("manual: %v %v", excluded, warnings)
	}
	excluded, warnings = submitQuota(t.Context(), env, manifest, "auto", "", 88)
	if calls.Load() != 1 || len(excluded) != 2 || excluded["agy"] == "" || excluded["commandcode"] == "" || len(warnings) != 1 || !strings.Contains(warnings[0], "codex") {
		t.Fatalf("auto: %v %v", excluded, warnings)
	}
	if got := formatQuota([]quota.Snapshot{{Provider: "commandcode", CooldownUntil: &now}}, now); !strings.Contains(got, "cooldown") {
		t.Fatal(got)
	}
}

func TestSubmitQuotaSharedDeadline(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".local", "share", "opencode", "opencode.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env := quota.Env{Home: home, CacheDir: t.TempDir(), StateDir: t.TempDir(), Now: time.Now, Getenv: func(string) string { return "" }}
	started := make(chan string, 2)
	wait := func(ctx context.Context, name string) ([]byte, error) {
		started <- name
		<-ctx.Done()
		return nil, ctx.Err()
	}
	env.Run = func(ctx context.Context, name string, _ ...string) ([]byte, error) { return wait(ctx, name) }
	env.Fetch = wait
	manifest := &config.File{Providers: []config.ProviderEntry{{Name: "agy"}, {Name: "opencode"}}}
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	excluded, warnings := submitQuota(ctx, env, manifest, "auto", "", 90)
	if len(started) != 2 || len(excluded) != 0 || len(warnings) != 2 {
		t.Fatalf("started %d, %v %v", len(started), excluded, warnings)
	}
}

func TestSubmitQuotaCLI(t *testing.T) {
	bin := buildG8sBinary(t)
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "LOCALAPPDATA", "APPDATA", "XDG_CONFIG_HOME", "CODEX_HOME", "G8S_STATE_DIR"} {
		t.Setenv(key, home)
	}
	t.Setenv("G8S_ROUTER_MODE", "off")
	t.Setenv("G8S_PROVIDERS_CONFIG", "")
	state := filepath.Join(home, "cp.db")
	manifest := filepath.Join(home, "providers.json")
	data := `{"providers":[{"class":"platform_dispatch","name":"commandcode","models":[{"id":"free"}]},{"class":"platform_dispatch","name":"codex","models":[{"id":"m"}]}]}`
	if err := os.WriteFile(manifest, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	env := []string{"G8S_DB=" + state, "G8S_PROVIDERS=" + manifest}
	if err := quota.SetCooldown(home, quota.Cooldown{Provider: "commandcode", Until: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	_, code, raw := runSubmitCLI(t, bin, env, "--idempotency-key", "auto-quota", "--route", "auto", "--prompt", "Inventory the module", "--add-dir", ".")
	if code != 0 || strings.Count(raw, "codex quota unknown") != 1 {
		t.Fatalf("auto: %s", raw)
	}
	var req struct {
		Provider string `json:"provider"`
	}
	if err := json.Unmarshal([]byte(getTaskRequestJSON(t, state, "auto-quota")), &req); err != nil || req.Provider != "codex" {
		t.Fatalf("selected %s: %v", req.Provider, err)
	}
	_, code, raw = runSubmitCLI(t, bin, env, "--idempotency-key", "manual-quota", "--route", "manual", "--provider", "commandcode", "--model", "free", "--prompt", "Inventory the module", "--add-dir", ".")
	if code != 0 || !strings.Contains(raw, "commandcode cooldown until") || strings.Contains(raw, "quota unknown") {
		t.Fatalf("manual: %s", raw)
	}
}

func TestQuotaExclusionIgnoresFinishedPeriod(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		reset time.Time
		want  bool
	}{{now.Add(time.Minute), true}, {now, false}, {now.Add(-time.Hour), false}} {
		s := quota.Snapshot{Windows: []quota.Window{{Name: quota.Window5h, UsedPct: 100, ResetsAt: &tc.reset}}}
		if got := quotaExclusion(s, 90, now) != ""; got != tc.want {
			t.Errorf("reset %s: excluded %v", tc.reset, got)
		}
	}
}
