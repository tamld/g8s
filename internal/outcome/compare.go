package outcome

import (
	"cmp"
	"slices"
	"strings"
)

// Runs names the cells of one comparison. A nil cell means no verification is available.
type Runs struct {
	VagueLight, VagueStrong       *Entry
	ExplicitLight, ExplicitStrong *Entry
}

type Result struct {
	Attribution string   `json:"attribution"`
	Reason      string   `json:"reason"`
	NextRuns    []string `json:"next_runs"`
}

func sameMisses(light, strong *Entry) bool {
	if light == nil || strong == nil {
		return false
	}
	missed := fields(light.Missed)
	return len(missed) > 0 && slices.Equal(missed, fields(strong.Missed))
}

// Attribute applies the rules in order, so a form error takes precedence over model differences.
func Attribute(r Runs) Result {
	missing := []string{}
	used := []string{}
	for _, cell := range []struct {
		name  string
		entry *Entry
	}{
		{"vague/light", r.VagueLight},
		{"vague/strong", r.VagueStrong},
		{"explicit/light", r.ExplicitLight},
		{"explicit/strong", r.ExplicitStrong},
	} {
		e := cell.entry
		if e == nil {
			missing = append(missing, cell.name)
			continue
		}
		used = append(used, cell.name)
		if len(e.WrongForm) > 0 && len(e.Missed) == 0 {
			return Result{"packet", cell.name + " returned the right fields in the wrong form.", []string{}}
		}
	}
	if r.ExplicitLight != nil && r.ExplicitStrong != nil && r.ExplicitLight.Verified == "fail" && r.ExplicitStrong.Verified == "pass" {
		return Result{"capability", "explicit/light failed and explicit/strong passed.", []string{}}
	}
	if sameMisses(r.ExplicitLight, r.ExplicitStrong) {
		return Result{"packet", "explicit/light and explicit/strong missed the same fields.", []string{}}
	}
	if sameMisses(r.VagueLight, r.VagueStrong) {
		return Result{"packet", "vague/light and vague/strong missed the same fields.", []string{}}
	}
	if len(used) == 0 {
		return Result{"unknown", "No runs are available for comparison.", missing}
	}
	return Result{"unknown", "The evidence from " + strings.Join(used, ", ") + " is inconclusive.", missing}
}

const DefaultMisses = 3

type Floor struct {
	TaskClass string `json:"task_class"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Misses    int    `json:"misses"`
}

func chronological(entries []Entry) []Entry {
	rows := slices.Clone(entries)
	slices.SortStableFunc(rows, func(a, b Entry) int { return a.RecordedAt.Compare(b.RecordedAt) })
	return rows
}

// NewestFirst breaks timestamp ties by preferring the later ledger line.
func NewestFirst(entries []Entry) []Entry {
	rows := chronological(entries)
	slices.Reverse(rows)
	return rows
}

// Floors counts only capability failures since the last pass for each class and model.
func Floors(entries []Entry, n int) []Floor {
	if n <= 0 {
		n = DefaultMisses
	}
	type key struct{ class, provider, model string }
	counts := map[key]int{}
	for _, e := range chronological(entries) {
		k := key{e.TaskClass, e.Provider, e.Model}
		if e.Verified == "pass" {
			delete(counts, k)
		} else if e.Verified == "fail" && e.Attribution == "capability" {
			counts[k]++
		}
	}
	floors := []Floor{}
	for k, count := range counts {
		if count >= n {
			floors = append(floors, Floor{k.class, k.provider, k.model, count})
		}
	}
	slices.SortFunc(floors, func(a, b Floor) int {
		return cmp.Or(strings.Compare(a.TaskClass, b.TaskClass), strings.Compare(a.Provider, b.Provider), strings.Compare(a.Model, b.Model))
	})
	return floors
}
