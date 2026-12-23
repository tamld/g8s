package sandbox

import "testing"

func TestProbeOpenCodePermissionsReadsAnEarlyListAgain(t *testing.T) {
	const early = `[{"id":"build","permissions":[]}]`
	ready := `[{"id":"g8s-readonly","permissions":[{"action":"*","resource":"*","effect":"deny"}]}]`
	open := `[{"id":"g8s-readonly","permissions":[{"action":"*","resource":"*","effect":"allow"}]}]`
	for name, tt := range map[string]struct {
		lists   []string
		calls   int
		verdict string
		failed  bool
	}{
		"ready":         {[]string{ready}, 1, "pass", false},
		"late":          {[]string{early, "", ready}, 3, "pass", false},
		"never":         {[]string{early, early, early, ready}, 3, "refuse", true},
		"open is final": {[]string{open, ready}, 1, "refuse", false},
		"malformed":     {[]string{"{", ready}, 1, "refuse", true},
	} {
		calls := 0
		verdict, err := ProbeOpenCodePermissions(OpenCodeReadOnlyAgent, func() ([]byte, error) {
			calls++
			return []byte(tt.lists[calls-1]), nil
		})
		if calls != tt.calls || verdict.Verdict != tt.verdict || (err != nil) != tt.failed {
			t.Errorf("%s: calls=%d verdict=%s err=%v", name, calls, verdict.Verdict, err)
		}
	}
}
