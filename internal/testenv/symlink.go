package testenv

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

// windowsPrivilegeNotHeld is ERROR_PRIVILEGE_NOT_HELD: an account without developer mode may not create symlinks.
const windowsPrivilegeNotHeld = syscall.Errno(1314)

// Symlink creates a link, or skips the test on a computer whose account may
// not create one. CI never skips: there the error fails the test.
func Symlink(t testing.TB, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if errors.Is(err, windowsPrivilegeNotHeld) && os.Getenv("CI") == "" {
		t.Skipf("this account may not create symlinks, CI runs this test: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
}
