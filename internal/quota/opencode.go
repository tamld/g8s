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
	"path/filepath"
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
		Read  float64 `json:"read"`
		Write float64 `json:"write,omitempty"`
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
	db := openCodeDatabase(env)
	_, dbErr := os.Stat(db)
	var ledger string
	ledgerErr := os.ErrNotExist
	if env.StateDir != "" {
		ledger = filepath.Join(env.StateDir, "quota", "opencode.jsonl")
		_, ledgerErr = os.Stat(ledger)
	}
	if dbErr != nil && ledgerErr != nil {
		return Snapshot{}, fmt.Errorf("opencode ledger: %w", dbErr)
	}
	models, note, err := loadOpenCodeCatalog(ctx, env, plan)
	if err != nil {
		return Snapshot{}, err
	}
	now := env.Now().UTC()
	windows, windowNote := openCodeWindows(now, env.Getenv("OPENCODE_GO_RENEW_DAY"))
	unpriced := map[string]bool{}
	visit := func(at time.Time, msg openCodeMessage) error {
		if msg.Model.ProviderID != "opencode-go" {
			return nil
		}
		model, ok := models[msg.Model.ID]
		if !ok {
			unpriced[msg.Model.ID] = true
			return nil
		}
		fraction := model.usd(msg.Tokens, at) / model.Go.MonthlyUsage[plan]
		for i := range windows {
			if !at.Before(windows[i].start) {
				windows[i].fraction += fraction
			}
		}
		return nil
	}
	since := now.AddDate(0, 0, -31)
	if dbErr == nil {
		dbErr = eachOpenCodeMessage(ctx, db, since, 0, visit)
	}
	if ledgerErr == nil {
		ledgerErr = readLedger(ctx, ledger, since, visit)
	}
	if dbErr != nil && ledgerErr != nil {
		return Snapshot{}, dbErr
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

func eachOpenCodeMessage(ctx context.Context, path string, since time.Time, limit int, visit func(time.Time, openCodeMessage) error) (err error) {
	db, err := sql.Open("sqlite", pathutil.SQLiteURI(path, "mode=ro&_pragma=trusted_schema(0)"))
	if err != nil {
		return fmt.Errorf("open opencode ledger: %w", err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	query := `SELECT time_created, data FROM session_message WHERE type = 'assistant' AND time_created >= ?`
	if limit > 0 {
		var kind string
		if err := db.QueryRowContext(ctx, `SELECT type FROM pragma_table_list WHERE name='session_message' AND schema='main'`).Scan(&kind); err != nil || kind != "table" {
			return errors.New("invalid opencode message table")
		}
		query += fmt.Sprintf(" AND length(CAST(data AS BLOB)) <= 1048576 LIMIT %d", limit)
	}
	rows, err := db.QueryContext(ctx, query, since.UnixMilli())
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
			if limit > 0 {
				continue
			}
			return fmt.Errorf("parse opencode message: %w", err)
		}
		if err := visit(time.UnixMilli(created), msg); err != nil {
			return err
		}
	}
	return rows.Err()
}
