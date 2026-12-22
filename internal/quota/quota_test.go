package quota

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/pathutil"
)

// A Wednesday.
var testNow = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

func testEnv(t *testing.T, vars map[string]string) Env {
	t.Helper()
	return Env{
		Home: t.TempDir(), CacheDir: t.TempDir(),
		Now:    func() time.Time { return testNow },
		Getenv: func(k string) string { return vars[k] },
		Run:    func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("not installed") },
		Fetch:  func(context.Context, string) ([]byte, error) { return nil, errors.New("offline") },
	}
}

func mustRead(t *testing.T, env Env, provider string) Snapshot {
	t.Helper()
	snap, err := Read(context.Background(), env, provider)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func used(t *testing.T, snap Snapshot, window string) float64 {
	t.Helper()
	for _, w := range snap.Windows {
		if w.Name == window {
			return w.UsedPct
		}
	}
	t.Fatalf("no %s window in %+v", window, snap)
	return 0
}

func writeSession(t *testing.T, env Env, name string, mod time.Time, lines ...string) {
	t.Helper()
	path := filepath.Join(env.Home, ".codex", "sessions", "2026", "12", "23", name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func codexLine(at time.Time, week, fiveHour string) string {
	return fmt.Sprintf(`{"timestamp":%q,"payload":{"rate_limits":{"plan_type":"plus",
		"primary":{"used_percent":%s,"window_minutes":10080,"resets_at":1798000000},
		"secondary":{"used_percent":%s,"window_minutes":300,"resets_at":1797900000}}}}`,
		at.Format(time.RFC3339Nano), week, fiveHour)
}

func TestCodexNewestSampleWins(t *testing.T) {
	env := testEnv(t, nil)
	oneLine := func(s string) string { return strings.ReplaceAll(s, "\n", "") }
	// The newer sample is in the older file, behind a line larger than any
	// default scanner buffer and before a truncated last line.
	writeSession(t, env, "a.jsonl", testNow.Add(-time.Hour),
		strings.Repeat("x", 1<<20), oneLine(codexLine(testNow.Add(-time.Minute), "20", "61.5")), `{"timestamp":"2026-12-23T12:00:00Z","rate_limits":{`)
	writeSession(t, env, "b.jsonl", testNow, oneLine(codexLine(testNow.Add(-2*time.Hour), "10", "5")))
	snap := mustRead(t, env, "codex")
	if snap.Source != SourceExact || snap.Plan != "plus" || used(t, snap, Window5h) != 61.5 || used(t, snap, WindowWeekly) != 20 {
		t.Fatalf("snapshot = %+v", snap)
	}
	if !snap.Windows[0].SampledAt.Equal(testNow.Add(-time.Minute)) {
		t.Fatalf("sampled at %s", snap.Windows[0].SampledAt)
	}
	if d := (Gate{Provider: "codex", Window: Window5h, MaxPct: 95, MaxAge: 30 * time.Second}).Check(snap, testNow); d.Go || !strings.Contains(d.Reason, "old") {
		t.Fatalf("stale sample: %+v", d)
	}
}

func TestCodexUnknownIsNotZero(t *testing.T) {
	env := testEnv(t, nil)
	if snap := mustRead(t, env, "codex"); snap.Source != SourceNone || snap.Note == "" {
		t.Fatalf("missing sessions: %+v", snap)
	}
	writeSession(t, env, "a.jsonl", testNow, strings.ReplaceAll(codexLine(testNow, "3", "null"), "\n", ""))
	d := (Gate{Provider: "codex", Window: Window5h, MaxPct: 95, MaxAge: time.Hour}).Check(mustRead(t, env, "codex"), testNow)
	if d.Go || !strings.Contains(d.Reason, "unknown") {
		t.Fatalf("null use: %+v", d)
	}
}

func TestAgyUsesFullestBucket(t *testing.T) {
	env := testEnv(t, nil)
	env.Run = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name != "agy" || strings.Join(args, " ") != "usage" {
			t.Errorf("ran %s %v", name, args)
		}
		return []byte("Bucket\tWindow\tLeft\nA\tWeekly Limit Remaining\t88%\t2026-12-27T00:00:00Z\r\nB\tWeekly Limit Remaining\t10%\n"), nil
	}
	snap := mustRead(t, env, "agy")
	if len(snap.Windows) != 2 || snap.Windows[0].UsedPct != 12 || snap.Windows[0].ResetsAt == nil {
		t.Fatalf("snapshot = %+v", snap)
	}
	if d := (Gate{Provider: "agy", Window: WindowWeekly, MaxPct: 85, MaxAge: time.Minute}).Check(snap, testNow); d.Go {
		t.Fatalf("second bucket is 90%% used: %+v", d)
	}
}

const testCatalog = `{"data":[
 {"id":"m","cost":{"text":{"input":{"price":1,"cache":{"read":0.5}},"output":{"price":2}},
   "multipliers":[{"when":{"utc_days":{"in":["wed"]},"utc_hours":{"gte":"10:00","lt":"11:00"}},"factor":3}]},"go":{"monthly_usage":{"go":100}}},
 {"id":"free","cost":{"text":{}},"go":{"monthly_usage":{"go":100}}}]}`

func writeLedger(t *testing.T, env Env, rows map[time.Time]string) {
	t.Helper()
	path := openCodeDatabase(env)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", pathutil.SQLiteURI(path, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE session_message (time_created INTEGER, type TEXT, data TEXT)`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for at, data := range rows {
		if _, err := tx.Exec(`INSERT INTO session_message VALUES (?, 'assistant', ?)`, at.UnixMilli(), data); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO session_message VALUES (?, 'user', ?)`, testNow.UnixMilli(), openCodeRow("opencode-go", "m")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func openCodeRow(provider, model string) string {
	return fmt.Sprintf(`{"model":{"providerID":%q,"id":%q},"tokens":{"input":1000000,"output":500000,"reasoning":500000,"cache":{"read":2000000}}}`, provider, model)
}

func TestOpenCodeEstimate(t *testing.T) {
	env := testEnv(t, map[string]string{"OPENCODE_GO_RENEW_DAY": "20"})
	env.Fetch = func(context.Context, string) ([]byte, error) { return []byte(testCatalog), nil }
	// One message costs 1 + 1 + 2 = 4 USD of an allowance of 100.
	writeLedger(t, env, map[time.Time]string{
		testNow.Add(-time.Hour):        openCodeRow("opencode-go", "m"), // 11:00: no multiplier
		testNow.Add(-90 * time.Minute): openCodeRow("opencode-go", "m"), // 10:30: factor 3
		testNow.Add(-48 * time.Hour):   openCodeRow("opencode-go", "m"), // Monday
		testNow.Add(-72 * time.Hour):   openCodeRow("opencode-go", "m"), // Sunday the 20th
		testNow.Add(-96 * time.Hour):   openCodeRow("opencode-go", "m"), // previous month cycle
		testNow.Add(-2 * time.Hour):    openCodeRow("other", "m"),
		testNow.Add(-3 * time.Hour):    openCodeRow("opencode-go", "free"),
	})
	snap := mustRead(t, env, "opencode")
	if snap.Source != SourceEstimate || !strings.Contains(snap.Note, "free") {
		t.Fatalf("snapshot = %+v", snap)
	}
	for window, want := range map[string]float64{Window5h: 80, WindowWeekly: 40, WindowMonthly: 24} {
		if got := used(t, snap, window); got != want {
			t.Errorf("%s = %v, want %v", window, got, want)
		}
	}
	// The second read must use the cache, also after it went stale.
	env.Fetch = func(context.Context, string) ([]byte, error) { return nil, errors.New("offline") }
	env.Now = func() time.Time { return time.Now().Add(48 * time.Hour) }
	if snap := mustRead(t, env, "opencode"); snap.Source != SourceEstimate || !strings.Contains(snap.Note, "stale") {
		t.Fatalf("stale cache: %+v", snap)
	}
}

func TestOpenCodeRefusesUnusablePrices(t *testing.T) {
	for name, catalog := range map[string]string{
		"empty":             `{"data":[]}`,
		"not json":          `<html>`,
		"unknown condition": strings.Replace(testCatalog, `"utc_days":{"in":["wed"]}`, `"moon":"full"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			env := testEnv(t, nil)
			env.Fetch = func(context.Context, string) ([]byte, error) { return []byte(catalog), nil }
			writeLedger(t, env, nil)
			if snap := mustRead(t, env, "opencode"); snap.Source != SourceNone {
				t.Fatalf("snapshot = %+v", snap)
			}
		})
	}
}

func TestOpenCodeWindows(t *testing.T) {
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	for _, tc := range []struct {
		now                time.Time
		renew              string
		monday, start, end time.Time
	}{
		{testNow, "20", day(2026, 12, 21), day(2026, 12, 20), day(2027, 1, 20)},
		{day(2027, 1, 3), "20", day(2026, 12, 28), day(2026, 12, 20), day(2027, 1, 20)}, // a Sunday
		{day(2027, 3, 1), "31", day(2027, 3, 1), day(2027, 2, 28), day(2027, 3, 31)},
	} {
		windows, note := openCodeWindows(tc.now, tc.renew)
		if note != "" || len(windows) != 3 || !windows[1].start.Equal(tc.monday) || !windows[2].start.Equal(tc.start) || !windows[2].end.Equal(tc.end) {
			t.Errorf("%s renew %s: %+v %q", tc.now, tc.renew, windows, note)
		}
	}
	if windows, note := openCodeWindows(testNow, ""); len(windows) != 2 || note == "" {
		t.Errorf("unset renewal day: %+v %q", windows, note)
	}
}

func TestGate(t *testing.T) {
	snap := Snapshot{Source: SourceEstimate, Windows: []Window{{Name: Window5h, UsedPct: 85, SampledAt: testNow}}}
	for _, tc := range []struct {
		spec string
		need float64
		want bool
	}{
		{"p:5h:95", 10, true}, {"p:5h:95", 11, false}, {"p:5h:95", 0, true}, {"p:5h:85", 0, false}, {"p:weekly:95", 0, false},
	} {
		g, err := ParseGate(tc.spec)
		if err != nil {
			t.Fatal(err)
		}
		g.Need = tc.need
		if d := g.Check(snap, testNow); d.Go != tc.want {
			t.Errorf("%s need %v: %+v", tc.spec, tc.need, d)
		}
	}
	for _, bad := range []string{"", "p:5h", "p:daily:95", "p:5h:101", "p:5h:NaN", "p:5h:x"} {
		if _, err := ParseGate(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := Read(context.Background(), testEnv(t, nil), "nope"); !errors.Is(err, ErrUnknownProvider) {
		t.Errorf("unknown provider: %v", err)
	}
}
