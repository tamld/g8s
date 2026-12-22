package quota

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/lockfile"
	"github.com/tamld/g8s/internal/pathutil"
)

func harvestContext(t *testing.T) context.Context {
	return WithAttemptStart(t.Context(), testNow.Add(-time.Minute))
}

func harvestEnv(t *testing.T) Env {
	e := testEnv(t, nil)
	e.StateDir = t.TempDir()
	e.Fetch = func(context.Context, string) ([]byte, error) { return []byte(testCatalog), nil }
	return e
}

func sampleLine(at time.Time, pct string, reset time.Time) string {
	return fmt.Sprintf(`{"timestamp":%q,"rate_limits":{"primary":{"used_percent":%s,"window_minutes":300,"resets_at":%d}}}`, at.Format(time.RFC3339Nano), pct, reset.Unix())
}

func harvestHome(t *testing.T, e Env, family string) Usage {
	t.Helper()
	u, err := Harvest(harvestContext(t), e.StateDir, family, e.Home, testNow)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestHarvestCodex(t *testing.T) {
	host := harvestEnv(t)
	worker := host
	worker.Home = t.TempDir()
	reset := testNow.Add(time.Hour)
	writeSession(t, worker, "a.jsonl", testNow, sampleLine(testNow.Add(-time.Second), "3", reset), sampleLine(testNow, "91", reset))
	u := harvestHome(t, worker, "codex")
	if len(u.Windows) != 1 || u.Windows[0].UsedPct != 91 {
		t.Fatalf("usage %+v", u)
	}
	if used(t, mustRead(t, host, "codex"), Window5h) != 91 {
		t.Fatal("missing worker use")
	}
	writeSession(t, host, "host.jsonl", testNow, sampleLine(testNow.Add(-time.Second), "97", reset.Add(2*time.Minute)))
	if used(t, mustRead(t, host, "codex"), Window5h) != 97 {
		t.Fatal("worker lowered real use")
	}
	for _, delta := range []time.Duration{0, 2 * time.Minute, -3 * time.Minute, 10 * time.Minute} {
		at := testNow.Add(time.Second)
		writeSession(t, worker, "a.jsonl", testNow, sampleLine(at, "1", reset.Add(delta)))
		if _, err := Harvest(harvestContext(t), worker.StateDir, "codex", worker.Home, at); err != nil {
			t.Fatal(err)
		}
		cache := host
		cache.Home = t.TempDir()
		if used(t, mustRead(t, cache, "codex"), Window5h) != 91 {
			t.Fatalf("lowered use with delta %s", delta)
		}
	}
	next := reset.Add(time.Minute)
	writeSession(t, worker, "a.jsonl", testNow, sampleLine(next, "4", next.Add(5*time.Hour)))
	if _, err := Harvest(WithAttemptStart(t.Context(), reset), worker.StateDir, "codex", worker.Home, next); err != nil {
		t.Fatal(err)
	}
	if used(t, mustRead(t, worker, "codex"), Window5h) != 4 {
		t.Fatal("new period rejected")
	}
}

func TestHarvestOlderCannotReplaceOrMaskOperator(t *testing.T) {
	host := harvestEnv(t)
	worker := host
	worker.Home = t.TempDir()
	reset := testNow.Add(time.Hour)
	for i, pct := range []string{"10", "95"} {
		writeSession(t, worker, "sample.jsonl", testNow, sampleLine(testNow.Add(-time.Duration(i+1)*time.Second), pct, reset))
		harvestHome(t, worker, "codex")
	}
	if used(t, mustRead(t, host, "codex"), Window5h) != 10 {
		t.Fatal("old sample replaced newer data")
	}
	writeSession(t, host, "real.jsonl", testNow, sampleLine(testNow, "98", reset.Add(-3*time.Minute)))
	if used(t, mustRead(t, host, "codex"), Window5h) != 98 {
		t.Fatal("worker reset masked real usage")
	}
}

func TestHarvestConcurrent(t *testing.T) {
	env := harvestEnv(t)
	ctx := harvestContext(t)
	for _, family := range []string{"codex", "opencode"} {
		done := make(chan error, 2)
		ready := make(chan struct{})
		for i, pct := range []string{"82", "10"} {
			worker := env
			worker.Home = t.TempDir()
			at := testNow.Add(-time.Duration(i) * time.Second)
			writeSession(t, worker, "a.jsonl", testNow, sampleLine(at, pct, testNow.Add(time.Hour)))
			writeLedger(t, worker, map[time.Time]string{at: openCodeRow("opencode-go", "m")})
			go func() {
				<-ready
				_, err := Harvest(ctx, env.StateDir, family, worker.Home, testNow)
				done <- err
			}()
		}
		close(ready)
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
	}
	if used(t, mustRead(t, env, "codex"), Window5h) != 82 || used(t, mustRead(t, env, "opencode"), Window5h) != 40 {
		t.Fatal("lost concurrent write")
	}
	lock, err := lockfile.TryLock(filepath.Join(env.StateDir, "quota", "codex.json.lock"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	writeSession(t, env, "b.jsonl", testNow, sampleLine(testNow, "99", testNow.Add(time.Hour)))
	_, err = Harvest(ctx, env.StateDir, "codex", env.Home, testNow)
	if releaseErr := lock.Release(); releaseErr != nil {
		t.Fatal(releaseErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ignored lock: %v", err)
	}
}

func TestHarvestRejectsInvalidSamples(t *testing.T) {
	for _, tc := range []struct {
		pct           string
		offset, reset time.Duration
	}{
		{"-1", 0, time.Hour},
		{"101", 0, time.Hour},
		{"1e999", 0, time.Hour},
		{"NaN", 0, time.Hour},
		{"50", time.Second, time.Hour},
		{"50", -61 * time.Second, time.Hour},
		{"50", 0, -time.Hour},
		{"50", 0, 24 * time.Hour},
	} {
		env := harvestEnv(t)
		writeSession(t, env, "a.jsonl", testNow, sampleLine(testNow.Add(tc.offset), tc.pct, testNow.Add(tc.reset)))
		if len(harvestHome(t, env, "codex").Windows) > 0 {
			t.Errorf("accepted %+v", tc)
		}
	}
	for _, n := range []float64{-1, math.NaN(), math.Inf(1), math.Inf(-1), 1e15, 0.5} {
		if validTokens(openCodeTokens{Input: n}) {
			t.Errorf("accepted token count %v", n)
		}
	}
}

func TestHarvestRejectsInvalidWindows(t *testing.T) {
	env := harvestEnv(t)
	for _, minutes := range []int{-1, 1, 10000000} {
		line := sampleLine(testNow, "2", testNow.Add(time.Hour))
		line = strings.Replace(line, `"window_minutes":300`, fmt.Sprintf(`"window_minutes":%d`, minutes), 1)
		writeSession(t, env, "s.jsonl", testNow, line)
		if u := harvestHome(t, env, "codex"); len(u.Windows) > 0 {
			t.Fatalf("accepted %d minutes", minutes)
		}
	}
	if _, err := Harvest(context.Background(), env.StateDir, "codex", env.Home, testNow); err == nil {
		t.Fatal("missing trusted start accepted")
	}
	if _, err := Harvest(context.Background(), "", "other", "", testNow); err != nil {
		t.Fatal(err)
	}
}

func TestHarvestOpenCode(t *testing.T) {
	host := harvestEnv(t)
	worker := host
	worker.Home = t.TempDir()
	msg := openCodeRow("opencode-go", "m")
	writeLedger(t, worker, map[time.Time]string{
		testNow:                        strings.Replace(msg, `"model"`, `"text":"secret","model"`, 1),
		testNow.Add(-time.Second):      msg,
		testNow.Add(-2 * time.Second):  openCodeRow("other", "x"),
		testNow.Add(-3 * time.Second):  strings.Replace(msg, "500000", "-1", 1),
		testNow.Add(-4 * time.Second):  strings.Replace(msg, "2000000", "1e30", 1),
		testNow.Add(-5 * time.Second):  strings.Replace(msg, "1000000", "1e999", 1),
		testNow.Add(-6 * time.Second):  openCodeRow("opencode-go", strings.Repeat("x", 256)),
		testNow.Add(-61 * time.Second): msg, testNow.Add(time.Second): msg,
	})
	u := harvestHome(t, worker, "opencode")
	if len(u.Models) != 2 || u.Models["m"].Input != 2e6 || u.Models["m"].Cache.Read != 4e6 {
		t.Fatalf("usage %+v", u)
	}
	data, err := os.ReadFile(filepath.Join(host.StateDir, "quota", "opencode.jsonl"))
	if err != nil || strings.Contains(string(data), "secret") || strings.Count(string(data), "\n") != 3 {
		t.Fatalf("ledger %s: %v", data, err)
	}
	if used(t, mustRead(t, host, "opencode"), Window5h) != 40 {
		t.Fatal("missing worker messages")
	}
	writeLedger(t, host, map[time.Time]string{testNow: msg})
	if used(t, mustRead(t, host, "opencode"), Window5h) != 60 {
		t.Fatal("missing real messages")
	}
}

func TestHarvestUntrustedFiles(t *testing.T) {
	for _, family := range []string{"opencode", "codex"} {
		for _, kind := range []string{"file symlink", "parent symlink", "directory", "oversize"} {
			t.Run(family+"/"+kind, func(t *testing.T) {
				env := harvestEnv(t)
				path := openCodeDatabase(env)
				if family == "codex" {
					writeSession(t, env, "a.jsonl", testNow, sampleLine(testNow, "90", testNow.Add(time.Hour)), "")
					path = filepath.Join(codexSessionsDir(env), "2026", "12", "23", "a.jsonl")
				} else {
					writeLedger(t, env, map[time.Time]string{testNow: openCodeRow("opencode-go", "m")})
				}
				switch kind {
				case "oversize":
					limit := maxDatabaseBytes
					if family == "codex" {
						limit = maxSessionSize
					}
					if err := os.Truncate(path, int64(limit+1)); err != nil {
						t.Fatal(err)
					}
				case "directory":
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(path, 0o700); err != nil {
						t.Fatal(err)
					}
				default:
					if kind == "parent symlink" {
						path = filepath.Dir(path)
					}
					saved := filepath.Join(env.Home, "saved")
					if err := os.Rename(path, saved); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(saved, path); err != nil {
						t.Skip(err)
					}
				}
				u := harvestHome(t, env, family)
				if len(u.Models)+len(u.Windows) != 0 {
					t.Fatalf("accepted %s", kind)
				}
			})
		}
	}
}

func TestLedgerCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.jsonl")
	entry := func(days int) string {
		return fmt.Sprintf("{\"time\":%q,\"model\":{\"id\":\"m\",\"providerID\":\"opencode-go\"}}\n", testNow.AddDate(0, 0, -days).Format(time.RFC3339))
	}
	old := entry(33)
	if err := os.WriteFile(path, []byte(strings.Repeat(old, compactThreshold/len(old)+1)+entry(32)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendLedger(t.Context(), path, []byte(entry(0)), testNow); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), testNow.AddDate(0, 0, -33).Format(time.RFC3339)) || strings.Count(string(data), "\n") != 2 {
		t.Fatalf("compacted length=%d err=%v", len(data), err)
	}
}

func TestHarvestRejectsMessageViewAndLargeRows(t *testing.T) {
	env := harvestEnv(t)
	row := openCodeRow("opencode-go", "m")
	writeLedger(t, env, map[time.Time]string{testNow: row + strings.Repeat(" ", 1<<20)})
	if u := harvestHome(t, env, "opencode"); len(u.Models) != 0 {
		t.Fatal("oversized row accepted")
	}
	db, err := sql.Open("sqlite", pathutil.SQLiteURI(openCodeDatabase(env), ""))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`ALTER TABLE session_message RENAME TO messages; CREATE VIEW session_message AS SELECT time_created,type,trim(data) AS data FROM messages`); err != nil {
		t.Fatal(err)
	}
	if _, err := Harvest(harvestContext(t), env.StateDir, "opencode", env.Home, testNow); err == nil {
		t.Fatal("worker-supplied view accepted")
	}
}

func TestCodexPreservesOtherWindows(t *testing.T) {
	env := harvestEnv(t)
	reset := testNow.Add(time.Hour)
	line := sampleLine(testNow.Add(-time.Second), "96", reset)
	weekly := strings.Replace(sampleLine(testNow, "72", reset), "300,", "10080,", 1)
	writeSession(t, env, "a.jsonl", testNow, line, weekly)
	harvestHome(t, env, "codex")
	env.Home = t.TempDir()
	snap := mustRead(t, env, "codex")
	if used(t, snap, Window5h) != 96 || used(t, snap, WindowWeekly) != 72 {
		t.Fatalf("dropped window: %+v", snap)
	}
}

func TestHarvestCountLimits(t *testing.T) {
	env := harvestEnv(t)
	rows := map[time.Time]string{}
	for i := range maxMessages + 1 {
		rows[testNow.Add(-time.Duration(i)*time.Millisecond)] = openCodeRow("opencode-go", "m")
	}
	writeLedger(t, env, rows)
	if u := harvestHome(t, env, "opencode"); u.Models["m"].Input != maxMessages*1e6 {
		t.Fatalf("message count: %+v", u)
	}
	for i := range codexSessionFiles + 1 {
		writeSession(t, env, fmt.Sprintf("a%d.jsonl", i), testNow, sampleLine(testNow, "10", testNow.Add(time.Hour)))
	}
	root, err := os.OpenRoot(env.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	scan := sessionScan{start: testNow, now: testNow}
	if err := scan.walk(t.Context(), root, ".codex", 0); err != nil || scan.files != codexSessionFiles {
		t.Fatalf("file count %d: %v", scan.files, err)
	}
}

func TestMergeWindowKeepsHighestAndNewest(t *testing.T) {
	reset := testNow.Add(time.Hour)
	old := Window{Name: Window5h, UsedPct: 80, SampledAt: testNow, ResetsAt: &reset}
	for _, pct := range []float64{10, 80, 90} {
		got := mergeWindow(old, Window{Name: Window5h, UsedPct: pct, SampledAt: testNow.Add(time.Minute), ResetsAt: &reset})
		if got.UsedPct != max(pct, 80) || !got.SampledAt.Equal(testNow.Add(time.Minute)) {
			t.Errorf("%v: %+v", pct, got)
		}
	}
}

func TestReadLedgerSkipsPartialLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "opencode.jsonl")
	row, err := json.Marshal(ledgerEntry{At: testNow})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{\"time\":\n"+string(row)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	seen := 0
	err = readLedger(t.Context(), path, testNow.Add(-time.Hour), func(time.Time, openCodeMessage) error { seen++; return nil })
	if err != nil || seen != 1 {
		t.Fatalf("seen %d, %v", seen, err)
	}
}
