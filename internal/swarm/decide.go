package swarm

import "fmt"

const (
	AnyFlag  = "any-flag"
	Majority = "majority"
)

type Decision struct {
	Item         string   `json:"item"`
	Decision     string   `json:"decision"`
	Flagged      []string `json:"flagged"`
	Passed       []string `json:"passed"`
	Held         []string `json:"held"`
	Disagreement bool     `json:"disagreement"`
}

// Decide uses all observed verifiers in first-seen order when wantVerifiers is empty.
func Decide(records []Record, mode string, wantVerifiers []string) ([]Decision, error) {
	if mode != AnyFlag && mode != Majority {
		return nil, fmt.Errorf("unknown decision mode %q", mode)
	}
	groups := make(map[string]map[string]Record)
	var items []string
	seen := make(map[string]bool)
	infer := len(wantVerifiers) == 0
	for _, r := range records {
		if groups[r.Item] == nil {
			groups[r.Item] = make(map[string]Record)
			items = append(items, r.Item)
		}
		if _, ok := groups[r.Item][r.Verifier]; ok {
			return nil, fmt.Errorf("duplicate record for item %q and verifier %q", r.Item, r.Verifier)
		}
		groups[r.Item][r.Verifier] = r
		if infer && !seen[r.Verifier] {
			seen[r.Verifier] = true
			wantVerifiers = append(wantVerifiers, r.Verifier)
		}
	}
	out := make([]Decision, 0, len(items))
	for _, item := range items {
		out = append(out, decideItem(item, groups[item], mode, wantVerifiers))
	}
	return out, nil
}

func decideItem(item string, votes map[string]Record, mode string, want []string) Decision {
	d := Decision{Item: item, Decision: "hold", Flagged: []string{}, Passed: []string{}, Held: []string{}}
	for _, v := range want {
		r := votes[v]
		switch {
		case r.Error == "" && r.Verdict == "pass":
			d.Passed = append(d.Passed, v)
		case r.Error == "" && r.Verdict == "flagged" && len(r.Claims) > 0:
			d.Flagged = append(d.Flagged, v)
		default:
			d.Held = append(d.Held, v)
		}
	}
	d.Disagreement = len(d.Flagged) > 0 && len(d.Passed) > 0
	flagThreshold, passThreshold := 1, len(want)
	if mode == Majority {
		flagThreshold = len(want)/2 + 1
		passThreshold = flagThreshold
	}
	switch {
	case len(d.Flagged) >= flagThreshold:
		d.Decision = "flagged"
	case len(d.Passed) >= passThreshold:
		d.Decision = "pass"
	}
	return d
}
