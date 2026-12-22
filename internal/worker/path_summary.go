package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// maxPathSample bounds the paths quoted in a result: a provider that builds a
// virtualenv can touch more than ten thousand files (#1071).
const maxPathSample = 10

// pathSummary describes a path list of any length.
type pathSummary struct {
	Count   int            `json:"count"`
	Sample  []string       `json:"sample"`
	TopDirs map[string]int `json:"top_dirs"`
}

// newPathSummary returns nil for an empty list. Top-level files count under ".".
func newPathSummary(paths []string) *pathSummary {
	if len(paths) == 0 {
		return nil
	}
	s := &pathSummary{Count: len(paths), Sample: paths[:min(len(paths), maxPathSample)], TopDirs: map[string]int{}}
	for _, p := range paths {
		top, _, nested := strings.Cut(p, "/")
		if !nested {
			top = "."
		}
		s.TopDirs[top]++
	}
	return s
}

func summarizePaths(paths []string) string {
	text := strings.Join(paths[:min(len(paths), maxPathSample)], ", ")
	if more := len(paths) - maxPathSample; more > 0 {
		text += fmt.Sprintf(" and %d more", more)
	}
	return text
}

func firewallViolation(violations []string) json.RawMessage {
	fields := map[string]any{"policy": "worktree_diff_firewall", "path_violations": violations}
	if len(violations) > maxPathSample {
		s := newPathSummary(violations)
		fields["path_violations"] = s.Sample
		fields["path_violations_total"] = s.Count
		fields["path_violations_top_dirs"] = s.TopDirs
	}
	return mustJSON(fields)
}

// ignoredWriteSink separates git-ignored writes for read attempts, whose
// worktree is discarded. G8S_IGNORED_WRITES=fail keeps them fatal.
func ignoredWriteSink(permission string, sink *[]string) *[]string {
	if !isDiffFirewallReadPermission(permission) || strings.EqualFold(strings.TrimSpace(os.Getenv("G8S_IGNORED_WRITES")), "fail") {
		return nil
	}
	return sink
}

// isGovernancePath reports paths that stay fatal even when Git ignores them.
func isGovernancePath(relSlash string) bool {
	top, _, _ := strings.Cut(relSlash, "/")
	return strings.EqualFold(top, ".g8s")
}
