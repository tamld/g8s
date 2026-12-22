package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	openCodeCatalogURL = "https://opencode.ai/inference/go/v1/models"
	openCodeCatalogTTL = 24 * time.Hour
)

// openCodeModel is one entry of the public price list. Prices are USD per
// million tokens; MonthlyUsage is the USD allowance per plan.
type openCodeModel struct {
	ID   string `json:"id"`
	Cost struct {
		Text struct {
			Input struct {
				Price float64 `json:"price"`
				Cache struct {
					Read float64 `json:"read"`
				} `json:"cache"`
			} `json:"input"`
			Output struct {
				Price float64 `json:"price"`
			} `json:"output"`
		} `json:"text"`
		Multipliers []openCodeMultiplier `json:"multipliers"`
	} `json:"cost"`
	Go struct {
		MonthlyUsage map[string]float64 `json:"monthly_usage"`
	} `json:"go"`
}

type openCodeMultiplier struct {
	When   openCodeCondition `json:"when"`
	Factor *float64          `json:"factor"`
}

// openCodeCondition holds when every field that is present holds.
type openCodeCondition struct {
	All   []openCodeCondition    `json:"all"`
	Any   []openCodeCondition    `json:"any"`
	Days  *struct{ In []string } `json:"utc_days"`
	Hours *struct {
		GTE string `json:"gte"`
		LT  string `json:"lt"`
	} `json:"utc_hours"`
}

// UnmarshalJSON refuses unknown conditions: ignoring one would misprice usage.
func (c *openCodeCondition) UnmarshalJSON(data []byte) error {
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		return err
	}
	for key := range keys {
		if !slices.Contains([]string{"all", "any", "utc_days", "utc_hours"}, key) {
			return fmt.Errorf("unknown price condition %q", key)
		}
	}
	type plain openCodeCondition
	return json.Unmarshal(data, (*plain)(c))
}

func (c openCodeCondition) holds(t time.Time) bool {
	t = t.UTC()
	if c.Days != nil && !slices.Contains(c.Days.In, strings.ToLower(t.Format("Mon"))) {
		return false
	}
	if c.Hours != nil {
		clock := t.Format("15:04")
		if clock < c.Hours.GTE || (c.Hours.LT != "" && clock >= c.Hours.LT) {
			return false
		}
	}
	holds := func(sub openCodeCondition) bool { return sub.holds(t) }
	if c.Any != nil && !slices.ContainsFunc(c.Any, holds) {
		return false
	}
	return !slices.ContainsFunc(c.All, func(sub openCodeCondition) bool { return !sub.holds(t) })
}

func (m openCodeModel) usd(t openCodeTokens, at time.Time) float64 {
	price := m.Cost.Text
	usd := (t.Input*price.Input.Price + t.Cache.Read*price.Input.Cache.Read + (t.Output+t.Reasoning)*price.Output.Price) / 1e6
	for _, rule := range m.Cost.Multipliers {
		if rule.Factor != nil && rule.When.holds(at) {
			usd *= *rule.Factor
		}
	}
	return usd
}

// loadOpenCodeCatalog returns the models that have an allowance in plan. The
// note tells about a cache problem that did not prevent the answer.
func loadOpenCodeCatalog(ctx context.Context, env Env, plan string) (map[string]openCodeModel, string, error) {
	data, note, err := readOpenCodeCatalog(ctx, env)
	if err != nil {
		return nil, "", err
	}
	var list struct {
		Data []openCodeModel `json:"data"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, "", fmt.Errorf("parse opencode price list: %w", err)
	}
	models := map[string]openCodeModel{}
	for _, m := range list.Data {
		price := m.Cost.Text
		if m.Go.MonthlyUsage[plan] > 0 && price.Input.Price+price.Output.Price > 0 {
			models[m.ID] = m
		}
	}
	if len(models) == 0 {
		return nil, "", fmt.Errorf("opencode price list has no priced model for plan %q", plan)
	}
	return models, note, nil
}

func readOpenCodeCatalog(ctx context.Context, env Env) (data []byte, note string, err error) {
	path := filepath.Join(env.CacheDir, "opencode-go-models.json")
	if info, err := os.Stat(path); err == nil && env.Now().Sub(info.ModTime()) < openCodeCatalogTTL {
		if data, err := os.ReadFile(path); err == nil {
			return data, "", nil
		}
	}
	data, fetchErr := env.Fetch(ctx, openCodeCatalogURL)
	if fetchErr != nil {
		stale, err := os.ReadFile(path)
		if err != nil {
			return nil, "", errors.Join(fmt.Errorf("fetch opencode price list: %w", fetchErr), err)
		}
		return stale, "price list is a stale cache", nil
	}
	if !json.Valid(data) {
		return nil, "", errors.New("opencode price list is not JSON")
	}
	if err := writeCache(path, data); err != nil {
		note = "price list not cached: " + err.Error()
	}
	return data, note, nil
}
