//go:build !windows

package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func configureDetachedHelper(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func isTestProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.EPERM) {
		return true
	}
	if err != nil {
		return false
	}
	if runtime.GOOS == "linux" {
		return aliveFromProcStat(os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat")))
	}
	return true
}

func aliveFromProcStat(raw []byte, err error) bool {
	if err != nil {
		// A zombie can be reaped between kill(pid, 0) and the stat read.
		return !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ESRCH)
	}
	// The process name can itself contain ") ".
	end := strings.LastIndex(string(raw), ") ")
	if end < 0 || end+2 >= len(raw) {
		return true
	}
	state := raw[end+2]
	return state != 'Z' && state != 'X'
}

func TestAliveFromProcStat(t *testing.T) {
	for _, tc := range []struct {
		name, stat string
		err        error
		want       bool
	}{
		{"missing", "", &os.PathError{Op: "open", Err: os.ErrNotExist}, false},
		{"reaped during read", "", &os.PathError{Op: "read", Err: syscall.ESRCH}, false},
		{"permission denied", "", os.ErrPermission, true},
		{"zombie", "42 (helper) Z 1", nil, false},
		{"dead", "42 (helper) X 1", nil, false},
		{"sleeping", "42 (helper) S 1", nil, true},
		{"embedded delimiter", "42 (helper) Z name) S 1", nil, true},
		{"truncated", "42 (helper) ", nil, true},
	} {
		if got := aliveFromProcStat([]byte(tc.stat), tc.err); got != tc.want {
			t.Errorf("%s: alive = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func forceKillTestPID(pid int) {
	if pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}
