package quota

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite" // read-only access to the opencode ledger

	"github.com/tamld/g8s/internal/pathutil"
)

type openCodeTokens struct {
	Input     float64 `json:"input"`
	Output    float64 `json:"output"`
	Reasoning float64 `json:"reasoning"`
	Cache     struct {
		Read float64 `json:"read"`
	} `json:"cache"`
}

type openCodeMessage struct {
	Model struct {
		ID         string `json:"id"`
		ProviderID string `json:"providerID"`
	} `json:"model"`
	Tokens openCodeTokens `json:"tokens"`
}

// openCodeWindow accumulates the used fraction of one window. Share is the part
// of the monthly allowance that the window grants.
type openCodeWindow struct {
	name       string
	start, end time.Time
	share      float64
	fraction   float64
}

// probeOpenCode estimates use from the local message ledger and the public
// price list, because the plan has no usage source without its API key.
func probeOpenCode(ctx context.Context, env Env) (Snapshot, error) {
	plan := env.Getenv("OPENCODE_GO_PLAN")
	if plan == "" {
		plan = "go"
	}
	if _, err := os.Stat(openCodeDatabase(env)); err != nil {
		return Snapshot{}, fmt.Errorf("opencode ledger: %w", err)
	}
	models, note, err := loadOpenCodeCatalog(ctx, env, plan)
	if err != nil {
		return Snapshot{}, err
	}
	now := env.Now().UTC()
	windows, windowNote := openCodeWindows(now, env.Getenv("OPENCODE_GO_RENEW_DAY"))
	unpriced := map[string]bool{}
	err = eachOpenCodeMessage(ctx, openCodeDatabase(env), now.AddDate(0, 0, -31), func(at time.Time, msg openCodeMessage) {
		model, ok := models[msg.Model.ID]
		if !ok {
			unpriced[msg.Model.ID] = true
			return
		}
		fraction := model.usd(msg.Tokens, at) / model.Go.MonthlyUsage[plan]
		for i := range windows {
			if !at.Before(windows[i].start) {
				windows[i].fraction += fraction
			}
		}
	})
	if err != nil {
		return Snapshot{}, err
	}
	snap := Snapshot{Provider: "opencode", Source: SourceEstimate, Plan: plan}
	for _, w := range windows {
		out := Window{Name: w.name, UsedPct: math.Round(1000*w.fraction/w.share) / 10, SampledAt: now}
		if !w.end.IsZero() {
			out.ResetsAt = &w.end
		}
		snap.Windows = append(snap.Windows, out)
	}
	notes := []string{note, windowNote}
	if len(unpriced) > 0 {
		notes = append(notes, "too low, no price for: "+strings.Join(slices.Sorted(maps.Keys(unpriced)), ", "))
	}
	snap.Note = strings.Join(slices.DeleteFunc(notes, func(s string) bool { return s == "" }), "; ")
	return snap, nil
}

// openCodeWindows returns the windows that contain now. The 5h window is
// trailing: the ledger does not show when the provider opened it.
func openCodeWindows(now time.Time, renewDay string) ([]openCodeWindow, string) {
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	monday := midnight.AddDate(0, 0, -(int(now.Weekday())+6)%7)
	windows := []openCodeWindow{
		{name: Window5h, start: now.Add(-5 * time.Hour), share: 0.2},
		{name: WindowWeekly, start: monday, end: monday.AddDate(0, 0, 7), share: 0.5},
	}
	day, err := strconv.Atoi(renewDay)
	if err != nil || day < 1 || day > 31 {
		return windows, "no monthly window: set OPENCODE_GO_RENEW_DAY to the day of the month the plan renews"
	}
	start := renewal(now.Year(), now.Month(), day)
	if now.Before(start) {
		start = renewal(now.Year(), now.Month()-1, day)
	}
	end := renewal(start.Year(), start.Month()+1, day)
	return append(windows, openCodeWindow{name: WindowMonthly, start: start, end: end, share: 1}), ""
}

// renewal is the renewal date in a month; short months use their last day.
func renewal(year int, month time.Month, day int) time.Time {
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC)
	return time.Date(last.Year(), last.Month(), min(day, last.Day()), 0, 0, 0, 0, time.UTC)
}

func eachOpenCodeMessage(ctx context.Context, path string, since time.Time, visit func(time.Time, openCodeMessage)) (err error) {
	db, err := sql.Open("sqlite", pathutil.SQLiteURI(path, "mode=ro"))
	if err != nil {
		return fmt.Errorf("open opencode ledger: %w", err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	rows, err := db.QueryContext(ctx, `SELECT time_created, data FROM session_message WHERE type = 'assistant' AND time_created >= ?`, since.UnixMilli())
	if err != nil {
		return fmt.Errorf("read opencode ledger: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var created int64
		var data []byte
		if err := rows.Scan(&created, &data); err != nil {
			return fmt.Errorf("read opencode ledger: %w", err)
		}
		var msg openCodeMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			return fmt.Errorf("parse opencode message: %w", err)
		}
		if msg.Model.ProviderID == "opencode-go" {
			visit(time.UnixMilli(created), msg)
		}
	}
	return rows.Err()
}
