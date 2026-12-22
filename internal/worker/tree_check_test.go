package worker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func newSharedCheckout(t *testing.T) (string, func(args ...string)) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		all := append([]string{"-c", "user.name=t", "-c", "user.email=t@example.test", "-c", "core.autocrlf=false"}, args...)
		if out, err := treeGit(t.Context(), dir, all...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	writeTreeFile(t, dir, ".gitignore", "ignored/\n")
	writeTreeFile(t, dir, "clean.txt", "clean")
	writeTreeFile(t, dir, "dirty.txt", "committed")
	git("add", ".")
	git("commit", "-q", "-m", "init")
	writeTreeFile(t, dir, "dirty.txt", "edited before the attempt")
	writeTreeFile(t, dir, "notes/before.txt", "untracked before the attempt")
	return dir, git
}

func writeTreeFile(t *testing.T, dir, rel, text string) {
	t.Helper()
	path := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTreeBaselineChanges(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(t *testing.T, dir string, git func(...string))
		want []string
	}{
		{"nothing on a dirty tree", func(*testing.T, string, func(...string)) {}, nil},
		{"tracked file", func(t *testing.T, dir string, _ func(...string)) { writeTreeFile(t, dir, "clean.txt", "x") }, []string{"clean.txt"}},
		{"new file", func(t *testing.T, dir string, _ func(...string)) { writeTreeFile(t, dir, "sub/new.txt", "x") }, []string{"sub/new.txt"}},
		{"file that was already modified", func(t *testing.T, dir string, _ func(...string)) { writeTreeFile(t, dir, "dirty.txt", "again") }, []string{"dirty.txt"}},
		{"file that was already untracked", func(t *testing.T, dir string, _ func(...string)) { writeTreeFile(t, dir, "notes/before.txt", "again") }, []string{"notes/before.txt"}},
		{"reverted file", func(_ *testing.T, _ string, git func(...string)) { git("checkout", "--", "dirty.txt") }, []string{"dirty.txt"}},
		{"deleted file", func(t *testing.T, dir string, _ func(...string)) {
			if err := os.Remove(filepath.Join(dir, "clean.txt")); err != nil {
				t.Fatal(err)
			}
		}, []string{"clean.txt"}},
		{"commit of the earlier edit", func(_ *testing.T, _ string, git func(...string)) { git("commit", "-q", "-am", "x") }, []string{"HEAD", "dirty.txt"}},
		{"run files, ignored files and CLI state", func(t *testing.T, dir string, _ func(...string)) {
			writeTreeFile(t, dir, "runs/task/result.json", "x")
			writeTreeFile(t, dir, "ignored/cache", "x")
			writeTreeFile(t, dir, ".opencode/state", "x")
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, git := newSharedCheckout(t)
			// Start in a subdirectory: the check covers the whole checkout.
			b := newTreeBaseline(t.Context(), filepath.Join(dir, "notes"), "")
			if b == nil || b.err != nil {
				t.Fatalf("baseline: %+v", b)
			}
			b.ownDir = filepath.Join(b.root, "runs")
			tc.act(t, dir, git)
			got, err := b.changes(t.Context())
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("changes = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestTreeBaselineOutsideGit(t *testing.T) {
	t.Setenv("GIT_CEILING_DIRECTORIES", os.TempDir())
	if b := newTreeBaseline(t.Context(), t.TempDir(), ""); b != nil {
		t.Fatalf("baseline = %+v", b)
	}
}

// writingRunner is a provider that ignores read_only.
type writingRunner struct {
	*fakeRunner
	write func()
}

func (r writingRunner) Spawn(opts SpawnOptions) (Child, error) {
	r.write()
	return r.fakeRunner.Spawn(opts)
}

func TestSharedCheckoutWriteIsViolation(t *testing.T) {
	for _, tc := range []struct {
		name, policy, write, status string
	}{
		{"unchanged dirty tree", "", "", ""},
		{"new file", "", "planted.txt", "contract_violation"},
		{"report only", "report", "planted.txt", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("G8S_SHARED_TREE_WRITES", tc.policy)
			dir, _ := newSharedCheckout(t)
			env := newIsolationEnv(t, &fakeWorktreeIsolator{})
			env.sup.runner = writingRunner{env.runner, func() {
				if tc.write != "" {
					writeTreeFile(t, dir, tc.write, "x")
				}
			}}
			submitTask(t, env, "tree-1", 1, map[string]any{"add_dirs": []string{dir}})
			final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w", LeaseSeconds: 60, Dir: dir})
			if err != nil || final == nil {
				t.Fatalf("RunOnce: %+v, %v", final, err)
			}
			result := string(final.Result)
			if got := strings.Contains(result, `"contract_violation"`); got != (tc.status != "") {
				t.Fatalf("violation = %v, want %q: %s", got, tc.status, result)
			}
			if got := strings.Contains(result, "shared_tree_changes"); got != (tc.write != "") {
				t.Fatalf("shared_tree_changes = %v: %s", got, result)
			}
		})
	}
}

func TestTreeBaselineNestedRepository(t *testing.T) {
	dir, _ := newSharedCheckout(t)
	nested := filepath.Join(dir, "nested")
	git := func(args ...string) {
		t.Helper()
		all := append([]string{"-c", "user.name=t", "-c", "user.email=t@example.test"}, args...)
		if out, err := treeGit(t.Context(), nested, all...); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	writeTreeFile(t, dir, "nested/a.txt", "a")
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "init")
	writeTreeFile(t, dir, "nested/dirty.txt", "before")
	for _, tc := range []struct {
		name string
		act  func()
		want []string
	}{
		{"nothing", func() {}, nil},
		{"dirty file", func() { writeTreeFile(t, dir, "nested/dirty.txt", "again!") }, []string{"nested/dirty.txt"}},
		{"clean file", func() { writeTreeFile(t, dir, "nested/a.txt", "b") }, []string{"nested/a.txt"}},
		{"commit", func() { git("commit", "-q", "-am", "x") }, []string{"nested", "nested/a.txt"}},
	} {
		b := newTreeBaseline(t.Context(), dir, "")
		if b == nil || b.err != nil {
			t.Fatalf("baseline: %+v", b)
		}
		tc.act()
		if got, err := b.changes(t.Context()); err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}

func TestTreeBaselineLargeFileWithRestoredTime(t *testing.T) {
	dir, _ := newSharedCheckout(t)
	path := filepath.Join(dir, "large.bin")
	writeTreeFile(t, dir, "large.bin", strings.Repeat("a", maxIgnoredHashBytes+1))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	b := newTreeBaseline(t.Context(), dir, "")
	writeTreeFile(t, dir, "large.bin", strings.Repeat("b", maxIgnoredHashBytes+1))
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got, err := b.changes(t.Context()); err != nil || !slices.Equal(got, []string{"large.bin"}) {
		t.Fatalf("changes = %v, %v", got, err)
	}
}

// A checkout that git cannot read must not pass as unchanged.
func TestTreeBaselineUnreadableCheckout(t *testing.T) {
	dir, _ := newSharedCheckout(t)
	writeTreeFile(t, dir, ".git/config", "[broken")
	b := newTreeBaseline(t.Context(), dir, "")
	if b == nil || b.err == nil {
		t.Fatalf("baseline = %+v", b)
	}
	if _, result := b.verify(t.Context()); result == nil || !strings.HasPrefix(result.Reason, "E_DIFF_FIREWALL_UNVERIFIABLE") {
		t.Fatalf("result = %+v", result)
	}
	t.Setenv("G8S_SHARED_TREE_WRITES", "report")
	if _, result := b.verify(t.Context()); result != nil {
		t.Fatalf("report mode: %+v", result)
	}
}
