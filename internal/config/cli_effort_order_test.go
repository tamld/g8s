package config

import "testing"

// A baked sibling is more specific than a wildcard, in either order.
func TestCLIEffortStyleBakedBeatsWildcard(t *testing.T) {
	baked := ModelEntry{ID: "foo-high", EffortStyle: EffortStyleBakedName}
	wild := ModelEntry{ID: "foo*", EffortStyle: EffortStyleNone}
	for _, models := range [][]ModelEntry{{baked, wild}, {wild, baked}} {
		p := ProviderEntry{Name: "x", Models: models}
		if got := p.CLIEffortStyle("foo-low"); got != EffortStyleBakedName {
			t.Errorf("%v: got %q", models, got)
		}
	}
}
