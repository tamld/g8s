package outcome

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func sample() Entry {
	return Entry{TaskClass: "audit", Provider: "p", Model: "light", PacketFingerprint: "v", Verified: "fail", Missed: []string{"a", "b", "c"}, Attribution: "unknown"}
}

func TestAttribute(t *testing.T) {
	vl, vs, el, es := sample(), sample(), sample(), sample()
	vs.Model, es.Model = "strong", "strong"
	vs.Missed = []string{"b", "c", "a"}
	el.PacketExplicit, es.PacketExplicit = true, true
	el.PacketFingerprint, es.PacketFingerprint = "e", "e"
	el.Missed = []string{"a", "b"}
	es.Verified, es.Missed = "pass", nil
	runs := Runs{VagueLight: &vl, VagueStrong: &vs}
	require.Equal(t, "packet", Attribute(runs).Attribution)
	runs.ExplicitLight, runs.ExplicitStrong = &el, &es
	require.Equal(t, "capability", Attribute(runs).Attribution)
	runs.VagueLight, runs.VagueStrong = nil, nil
	result := Attribute(runs)
	require.Equal(t, "capability", result.Attribution)
	require.Contains(t, result.Reason, "explicit/light")
	require.Contains(t, result.Reason, "explicit/strong")
	require.Empty(t, result.NextRuns)
	el.Missed, el.WrongForm = nil, []string{"name"}
	require.Equal(t, "packet", Attribute(runs).Attribution)
	runs.ExplicitLight = nil
	result = Attribute(runs)
	require.Equal(t, "unknown", result.Attribution)
	require.Contains(t, result.NextRuns, "explicit/light")
}

func TestFloors(t *testing.T) {
	e := sample()
	e.Attribution = "capability"
	rows := []Entry{e, e}
	require.Empty(t, Floors(rows, 0))
	rows = append(rows, e)
	require.Len(t, Floors(rows, 0), 1)
	require.Equal(t, 3, Floors(rows, 3)[0].Misses)
	pass := e
	pass.Verified, pass.Missed, pass.Attribution = "pass", nil, "unknown"
	pass.Provider = "other"
	require.Len(t, Floors(append(rows, pass), 3), 1)
	pass.Provider = e.Provider
	rows = append(rows, pass)
	require.Empty(t, Floors(rows, 3))
	for range 10 {
		e.Attribution = "packet"
		rows = append(rows, e)
		e.Attribution = "unknown"
		rows = append(rows, e)
	}
	require.Empty(t, Floors(rows, 1))
	pass.RecordedAt = time.Unix(2, 0)
	e.RecordedAt, e.Attribution = time.Unix(1, 0), "capability"
	require.Empty(t, Floors([]Entry{pass, e}, 1))
}

func TestCost(t *testing.T) {
	e := sample()
	for _, cost := range []Cost{{"usd", "5h", 1}, {"window_pct", "api", 1}, {"usd", "api", -1}, {"usd", "api", math.NaN()}, {"window_pct", "month", math.Inf(1)}, {"credits", "week", 0}} {
		e.Cost = &cost
		require.Error(t, e.Validate())
	}
	for _, cost := range []Cost{{"usd", "api", 0}, {"window_pct", "5h", 1}, {"window_pct", "month", 1}, {"window_pct", "week", 1}} {
		e.Cost = &cost
		require.NoError(t, e.Validate())
	}
}

func TestValidation(t *testing.T) {
	for _, change := range []func(*Entry){
		func(e *Entry) { e.TaskClass = "" }, func(e *Entry) { e.Provider = " " },
		func(e *Entry) { e.Model = "" }, func(e *Entry) { e.PacketFingerprint = "" },
		func(e *Entry) { e.Verified = "maybe" }, func(e *Entry) { e.Missed = nil },
		func(e *Entry) { e.Verified = "pass" }, func(e *Entry) { e.Attribution = "other" },
	} {
		e := sample()
		change(&e)
		require.Error(t, e.Validate())
	}
}

func TestConcurrentAppend(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	done := make(chan error, 20)
	for i := range 20 {
		go func() {
			e := sample()
			e.TaskID = fmt.Sprint(i)
			e.Missed = []string{"c", " b", "b"}
			e.WrongForm = []string{"z", "x", "z"}
			done <- Append(dir, e)
		}()
	}
	for range 20 {
		require.NoError(t, <-done)
	}
	rows, err := Read(dir)
	require.NoError(t, err)
	require.Len(t, rows, 20)
	ids := map[string]bool{}
	for _, e := range rows {
		ids[e.TaskID] = true
		require.Equal(t, []string{"b", "c"}, e.Missed)
		require.Equal(t, []string{"x", "z"}, e.WrongForm)
	}
	require.Len(t, ids, 20)
}

func TestReadPartial(t *testing.T) {
	dir := t.TempDir()
	rows, err := Read(dir)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.NoError(t, Append(dir, sample()))
	path := filepath.Join(dir, "outcomes.jsonl")
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	raw = append(raw, '{')
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	rows, err = Read(dir)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NoError(t, os.WriteFile(path, append(raw, '\n'), 0o600))
	_, err = Read(dir)
	require.ErrorContains(t, err, "line 2")
}

func TestFingerprint(t *testing.T) {
	require.Equal(t, "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad", Fingerprint("abc \r\n"))
	require.Equal(t, Fingerprint("a\nb"), Fingerprint("a\r\nb \t\n"))
	require.NotEqual(t, Fingerprint(" a"), Fingerprint("a"))
}

func TestLint(t *testing.T) {
	for _, tc := range []struct {
		id                 string
		positive, negative []string
	}{
		{"no-file", []string{"Check the code", "Read the source.", "Summarize this", "List bugs"}, []string{"Read ./src", "Check main.go", "Inspect src/lib", "Open C:\\repo\\main"}},
		{"no-schema", []string{"Read main.go", "List bugs", "Review code", "Parse the input JSON file", "Return JSON"}, []string{"Use a JSON schema", "Return {\"name\":\"x\"}", "Output format: CSV", "Return a JSON array of strings", "Return a list of integers"}},
		{"open-list", []string{"List bugs", "Give me a list of paths", "Enumerate problems", "List items as JSON"}, []string{"Check code", "List IDs as strings", "Return a list of integers", "List bugs as [{\"id\":1}]"}},
	} {
		for _, prompt := range slices.Concat(tc.positive, tc.negative) {
			warnings := Lint(prompt)
			found := slices.ContainsFunc(warnings, func(w Warning) bool { return w.ID == tc.id && strings.HasSuffix(w.Text, ".") })
			require.Equal(t, slices.Contains(tc.positive, prompt), found, "%s: %s", tc.id, prompt)
		}
	}
}
