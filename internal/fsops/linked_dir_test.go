package fsops

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// A folder link in the scope must not lead out of it, for a file that exists, a file that is still to be written, and
// a link whose target is gone. On Windows the link is a junction, which every account may create.
func TestVerifyScopeFollowsFolderLinks(t *testing.T) {
	scope, outside := t.TempDir(), t.TempDir()
	gone := filepath.Join(outside, "gone")
	if err := os.Mkdir(gone, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(scope, "inside"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "file.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"out": outside, "dangling": gone, "in": filepath.Join(scope, "inside")} {
		link := filepath.Join(scope, name)
		if runtime.GOOS != "windows" {
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
		} else if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			t.Fatalf("mklink: %v: %s", err, out)
		}
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"out", "out/file.txt", "out/new.txt", "out/new/deeper.txt", "dangling", "dangling/new.txt"} {
		if rel, err := VerifyScope(filepath.Join(scope, filepath.FromSlash(path)), scope, nil); err == nil {
			t.Errorf("VerifyScope accepted %s as %q", path, rel)
		}
	}
	if rel, err := VerifyScope(filepath.Join(scope, "in", "new.txt"), scope, nil); err != nil || rel != "inside/new.txt" {
		t.Errorf("a link that stays in the scope: %q, %v; want inside/new.txt", rel, err)
	}
}
