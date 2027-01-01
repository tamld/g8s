package links

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// link joins name to the folder target: a junction on Windows, which needs no privilege, a symlink elsewhere.
func link(t *testing.T, target, name string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
		return
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", name, target).CombinedOutput(); err != nil {
		t.Fatalf("mklink: %v: %s", err, out)
	}
}

func mustEval(t *testing.T, path string) string {
	t.Helper()
	got, err := Eval(path)
	if err != nil {
		t.Fatalf("Eval(%q): %v", path, err)
	}
	return got
}

func TestEval(t *testing.T) {
	root := mustEval(t, t.TempDir())
	target := filepath.Join(root, "target")
	if err := os.MkdirAll(filepath.Join(target, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(target, "sub", "a.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	link(t, target, filepath.Join(root, "one"))
	link(t, filepath.Join(root, "one", "sub"), filepath.Join(root, "two"))

	for path, want := range map[string]string{
		file:                       file,
		filepath.Join(root, "one"): target,
		filepath.Join(root, "one", "sub", "a.txt"): file,
		filepath.Join(root, "two", "a.txt"):        file,
		root:                                       root,
	} {
		if got := mustEval(t, path); got != want {
			t.Errorf("Eval(%q) = %q, want %q", path, got, want)
		}
	}
	if _, err := Eval(filepath.Join(root, "one", "missing")); !os.IsNotExist(err) {
		t.Errorf("a missing file must be reported as missing, got %v", err)
	}

	link(t, filepath.Join(root, "b"), filepath.Join(root, "a"))
	link(t, filepath.Join(root, "a"), filepath.Join(root, "b"))
	if got, err := Eval(filepath.Join(root, "a")); err == nil {
		t.Errorf("a circle of links was resolved to %q", got)
	}
}

func TestIs(t *testing.T) {
	root := t.TempDir()
	dir, name := filepath.Join(root, "dir"), filepath.Join(root, "link")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	link(t, dir, name)
	for path, want := range map[string]bool{dir: false, name: true} {
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := Is(info); got != want {
			t.Errorf("Is(%q) = %v (%v), want %v", path, got, info.Mode(), want)
		}
	}
}
