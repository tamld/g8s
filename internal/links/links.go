// Package links resolves symlinks and Windows directory junctions for checks that compare a path with a scope.
package links

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

// maxLinks is the limit that filepath.EvalSymlinks uses as well.
const maxLinks = 255

// Is reports whether info, taken with os.Lstat, describes something that can lead to another place: a symlink, or
// on Windows a directory junction. Go reports junctions as irregular and not as symlinks.
func Is(info os.FileInfo) bool {
	return info.Mode()&os.ModeSymlink != 0 || (runtime.GOOS == "windows" && info.Mode()&os.ModeIrregular != 0)
}

// Eval is filepath.EvalSymlinks that also follows directory junctions. Since Go 1.23 EvalSymlinks returns a
// junction unresolved and fails for every path that leads through one. A scope check that then falls back to the
// unresolved path takes a folder outside for one inside, and anyone may create a junction without a privilege.
// On Windows the result is absolute.
func Eval(path string) (string, error) {
	if runtime.GOOS != "windows" {
		return filepath.EvalSymlinks(path)
	}
	current, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	for range maxLinks {
		next, found, err := followFirstLink(current)
		if err != nil {
			return "", err
		}
		if !found {
			return filepath.EvalSymlinks(current) // also gives names their case on disk
		}
		current = next
	}
	return "", fmt.Errorf("too many links resolving %q", path)
}

// followFirstLink replaces the first link in path by its target and reports whether there was one.
func followFirstLink(path string) (string, bool, error) {
	root := filepath.VolumeName(path) + string(filepath.Separator)
	for i := len(root); i <= len(path); i++ {
		if i < len(path) && !os.IsPathSeparator(path[i]) {
			continue
		}
		part := path[:i]
		if !strings.HasPrefix(part, root) {
			return "", false, fmt.Errorf("resolve links: %q is not an absolute path", path)
		}
		info, err := os.Lstat(part)
		if err != nil {
			return "", false, err
		}
		if !Is(info) {
			continue
		}
		target, err := os.Readlink(part)
		if errors.Is(err, syscall.ENOENT) {
			continue // another reparse point, such as a cloud file: it has no target
		}
		if err != nil {
			return "", false, err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(part), target)
		}
		if filepath.Clean(target) == filepath.Clean(part) {
			continue // a volume mounted in a folder names itself
		}
		return filepath.Join(target, path[i:]), true, nil
	}
	return path, false, nil
}
