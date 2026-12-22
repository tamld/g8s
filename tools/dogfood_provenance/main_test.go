package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tamld/g8s/internal/dogfood"
)

func TestCollectEpoch(t *testing.T) {
	for _, tc := range []struct {
		name, anchor, shallow  string
		baseline, broken, fail bool
		wantRange              string
		wantCount              int
	}{
		{name: "before convention", shallow: "false"},
		{name: "merge landing", anchor: "merge-sha", shallow: "false", wantRange: "merge-sha..origin/main", wantCount: 2},
		{name: "readded", anchor: "new-sha\nfirst-sha", shallow: "false", wantRange: "first-sha..origin/main", wantCount: 2},
		{name: "baseline", baseline: true, shallow: "false", wantRange: "origin/main", wantCount: 2},
		{name: "shallow", shallow: "true", fail: true},
		{name: "git failure", broken: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logRange string
			fakeGit := func(args ...string) (string, error) {
				if tc.broken {
					return "", fmt.Errorf("Git unavailable")
				}
				call := strings.Join(args, " ")
				switch {
				case strings.Contains(call, "--verify"):
					return "tip", nil
				case strings.Contains(call, "--is-shallow-repository"):
					return tc.shallow, nil
				case strings.Contains(call, "--diff-filter=A"):
					if !strings.Contains(call, "--first-parent --diff-merges=first-parent --no-patch") {
						t.Fatal("anchor must use first-parent landing diff without patch output")
					}
					return tc.anchor, nil
				case strings.HasPrefix(call, "cat-file"):
					return "", fmt.Errorf("ADR not present")
				case strings.HasPrefix(call, "log -200 --name-only --format=%x00%s%x01%B%x04 "):
					logRange = args[len(args)-1]
					// %B renders the full raw message: subject + blank + trailers.
					return "subject\x01subject\n\nReceipt: task-1\n\x04\npath/a.go\n\x00subject\x01subject\n\nProvenance: F0-direct — wiring\n\x04\ndocs/b.md\n", nil
				default:
					t.Fatalf("unexpected Git args %v", args)
					return "", nil
				}
			}
			report, _, err := collectFrom("origin/main", tc.baseline, fakeGit)
			if (err != nil) != tc.fail || logRange != tc.wantRange || len(report) != tc.wantCount {
				t.Fatalf("range=%q count=%d err=%v", logRange, len(report), err)
			}
			if len(report) > 0 && (report[0].Provenance.Kind != "receipt" || report[1].Provenance.Kind != "f0_direct") {
				t.Fatalf("multiline framing lost provenance: %+v", report)
			}
			if len(report) == 2 && (report[0].Lane != "F" || report[1].Lane != "D") {
				t.Fatalf("lane routing lost: %+v", report)
			}
		})
	}
}

// TestRenderLaneSplitSections asserts the #971 WP2 sections render with the
// Lane D auditability note and the insufficient_sample cohort label.
func TestRenderLaneSplitSections(t *testing.T) {
	records := []dogfood.CommitRecord{
		dogfood.NewCommitRecord("docs: guide", []string{"docs/guide.md"}, dogfood.Provenance{Kind: "receipt", Ref: "task-1"}),
		dogfood.NewCommitRecord("feat: lanes", []string{"internal/dogfood/lanes.go"}, dogfood.Provenance{Kind: "f0_direct", Ref: "wiring"}),
	}
	text := renderLaneSplitSections(records)
	for _, want := range []string{
		"Lane-split honesty ledger",
		"Lane D (prose) is auditable",
		"Provenance cohort quality",
		"insufficient_sample",
		"Escape rate by lane",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("lane-split sections missing %q:\n%s", want, text)
		}
	}
}

func TestEnforcementEpoch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		n, unknown  int
		landed      bool
		fail, error bool
	}{
		{name: "epoch not landed"},
		{name: "no landing yet", landed: true},
		{name: "young epoch tolerates two", n: 2, unknown: 2, landed: true},
		{name: "young epoch fails on the third", n: 3, unknown: 3, landed: true, fail: true},
		{name: "at budget", n: 40, unknown: 4, landed: true},
		{name: "over budget", n: 40, unknown: 5, landed: true, fail: true},
		{name: "git failure", landed: true, error: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeGit := func(args ...string) (string, error) {
				call := strings.Join(args, " ")
				switch {
				case tc.error:
					return "", fmt.Errorf("Git unavailable")
				case strings.HasPrefix(call, "cat-file"):
					return "", fmt.Errorf("ADR not present")
				case strings.Contains(call, "--diff-filter=A"):
					if args[len(args)-1] != epochPath {
						t.Fatalf("wrong anchor path: %s", call)
					}
					if tc.landed {
						return "readded-sha\nepoch-sha", nil
					}
					return "", nil
				}
				if args[len(args)-1] != "epoch-sha..tip" {
					t.Fatalf("wrong range: %s", call)
				}
				var out []string
				for i := range tc.n {
					trailer := "Receipt: task-1"
					if i < tc.unknown {
						trailer = "no trailer"
					}
					out = append(out, "s\x01s\n\n"+trailer+"\n\x04\na.go\n")
				}
				return strings.Join(out, "\x00"), nil
			}
			text, failed, err := enforceEpoch("tip", fakeGit)
			if failed != tc.fail || (err != nil) != tc.error {
				t.Fatalf("failed=%v err=%v, want %v %v: %s", failed, err, tc.fail, tc.error, text)
			}
			if !tc.error && tc.fail != strings.Contains(text, "FAIL") {
				t.Fatalf("verdict text disagrees: %s", text)
			}
		})
	}
}

func TestRenderPublishesHistory(t *testing.T) {
	for _, tc := range []struct {
		name       string
		n, unknown int
		baseline   bool
	}{
		{"empty", 0, 0, false},
		{"small", 19, 19, false},
		{"large gap stays visible", 20, 7, false},
		{"baseline", 200, 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := make([]dogfood.Provenance, tc.n)
			for i := range report {
				report[i].Kind = "receipt"
				if i < tc.unknown {
					report[i].Kind = "unclassified"
				}
			}
			records := make([]dogfood.CommitRecord, len(report))
			for i := range report {
				records[i] = dogfood.CommitRecord{Subject: "change", Provenance: report[i], Lane: "F"}
			}
			text := render(records, "test", tc.baseline)
			if !strings.Contains(text, "| Total |") || (tc.n > 0 && !strings.Contains(text, "Honesty gap")) {
				t.Fatalf("report=%s", text)
			}
			if tc.n < minWindow && !strings.Contains(text, "ratio not yet meaningful") {
				t.Fatal("small window not labeled")
			}
		})
	}
}
