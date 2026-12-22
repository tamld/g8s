package quota

import (
	"strings"
	"testing"
	"time"
)

func TestParseLimit(t *testing.T) {
	const hit = "You've hit your usage limit"
	const reached = "You've reached your 5-hour usage limit."
	for _, tc := range []struct {
		family, line, window string
		delay                time.Duration
	}{
		{"commandcode", "other\n Error: " + reached + " Resets in 2h 41m\r\n", Window5h, 161 * time.Minute},
		{"commandcode", "ERROR: You've reached your weekly usage limit. Resets in 2 days 1 hour 5 minutes", WindowWeekly, 49*time.Hour + 5*time.Minute},
		{"commandcode", "You've reached your monthly usage limit. Resets in 14d", WindowMonthly, 7 * 24 * time.Hour},
		{"commandcode", reached + " Resets in soon", Window5h, 15 * time.Minute},
		{"commandcode", reached + " Resets in 7 days", Window5h, 5 * time.Hour},
		{"commandcode", reached + "\nlater output", "", 0},
		{"codex", hit, "", 15 * time.Minute},
		{"codex", "ERROR: " + hit + ". Upgrade for more usage, or try again at 9:57 PM.", "", 9*time.Hour + 57*time.Minute},
		{"codex", "ERROR: You\u2019ve hit your usage limit. Upgrade to Pro (https://example.com/pro), visit https://example.com/usage to purchase more credits or try again at 9:57 PM.", "", 9*time.Hour + 57*time.Minute},
		{"codex", hit + ". Try again at 01:10.", "", 13*time.Hour + 10*time.Minute},
		{"codex", hit + ", try again in 2h 1m", "", 121 * time.Minute},
		{"codex", hit + ". Try again in 11 days.", "", 7 * 24 * time.Hour},
		{"codex", hit + ". Try again at noon.", "", 15 * time.Minute},
		{"codex", "quoted: " + hit, "", 0},
		{"codex", "You hit your usage limit", "", 0},
		{"codex", hit + "s", "", 0},
		{"codex", "error: " + hit, "", 0},
		{"commandcode", "example " + reached, "", 0},
		{"commandcode", "You've reached your daily usage limit.", "", 0},
		{"agy", hit, "", 0},
		{"commandcode", hit, "", 0},
		{"codex", reached, "", 0},
	} {
		cd, ok := ParseLimit(tc.family, tc.line, testNow)
		if ok != (tc.delay > 0) || ok && (cd.Provider != tc.family || cd.Window != tc.window || cd.Message == "" || !cd.Until.Equal(testNow.Add(tc.delay))) {
			t.Errorf("%q: %+v %v", tc.line, cd, ok)
		}
	}
}

func TestGateCooldown(t *testing.T) {
	env := harvestEnv(t)
	until := testNow.Add(10 * time.Minute)
	writeSession(t, env, "a.jsonl", testNow, sampleLine(testNow, "10", testNow.Add(time.Hour)))
	for _, family := range []string{"codex", "commandcode"} {
		gate := Gate{Provider: family, Window: Window5h, MaxPct: 90, MaxAge: time.Hour}
		for _, end := range []time.Time{until, until.Add(-time.Minute)} {
			if err := SetCooldown(env.StateDir, Cooldown{Provider: family, Until: end}); err != nil {
				t.Fatal(err)
			}
		}
		snap := mustRead(t, env, family)
		if snap.CooldownUntil == nil || !snap.CooldownUntil.Equal(until) {
			t.Fatalf("snapshot %+v", snap)
		}
		if d := gate.Check(snap, testNow); d.Go || !strings.Contains(d.Reason, "cooldown") {
			t.Errorf("cooldown: %+v", d)
		}
		if d := gate.Check(snap, until); d.Go != (family == "codex") {
			t.Errorf("expired: %+v", d)
		}
		if _, ok := ActiveCooldown(env.StateDir, family, until); ok {
			t.Error("expired still active")
		}
	}
	if err := SetCooldown(env.StateDir, Cooldown{Provider: "../codex", Until: until}); err == nil {
		t.Error("invalid family accepted")
	}
}
