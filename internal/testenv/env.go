// Package testenv provides helpers imported only by test files.
// Go does not make a dependency's _test.go files available to importing tests;
// TestProductionPackagesDoNotImportTestenv enforces the test-only boundary.
package testenv

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

var ambientDelegationEnvVars = []string{
	"G8S_TIER",
	"G8S_STRATUM",
	"G8S_SCOPE_ROOT",
	"G8S_RECEIPT_ID",
	"G8S_PERMISSION",
	"G8S_TASK_ID",
	"G8S_ROLE",
	"AGY_MCP_ALLOW_WORKSPACE_WRITE",
}

// AmbientDelegationEnvVars returns a copy of the harness-injected variables.
// G8S_STATE_DIR is excluded because tests manage it themselves.
func AmbientDelegationEnvVars() []string {
	return append([]string(nil), ambientDelegationEnvVars...)
}

// ScrubAmbientDelegationEnv clears worker hydration before TestMain runs tests.
// Tests requiring delegation values should set them explicitly with t.Setenv.
func ScrubAmbientDelegationEnv() error {
	for _, key := range ambientDelegationEnvVars {
		if err := os.Unsetenv(key); err != nil {
			return fmt.Errorf("os.Unsetenv(%q): %w", key, err)
		}
	}
	return nil
}

// Main is the TestMain of a package that can reach the operator's g8s state. It
// runs the tests without delegation values and with an empty home.
func Main(m interface{ Run() int }) {
	code, err := runIsolated(m.Run)
	if err != nil {
		fmt.Fprintf(os.Stderr, "TestMain: %v\n", err)
		code = max(code, 1)
	}
	os.Exit(code)
}

func runIsolated(run func() int) (int, error) {
	if err := ScrubAmbientDelegationEnv(); err != nil {
		return 1, err
	}
	home, err := UseEmptyHome()
	if err != nil {
		return 1, err
	}
	code := run()
	if err := os.RemoveAll(home); err != nil {
		// Windows keeps a file locked while a child process is still ending.
		fmt.Fprintf(os.Stderr, "[warn] testenv: %v\n", err)
	}
	return code, nil
}

// UseEmptyHome points the process at an empty home directory, so no test reads
// or copies the developer's own CLI configuration and credentials, or writes to
// their g8s state. A state directory set by the developer is dropped. It keeps the
// Go caches, which default to directories under the home. The caller removes
// the returned directory after the tests.
func UseEmptyHome() (string, error) {
	goKeys := []string{"GOPATH", "GOMODCACHE", "GOCACHE", "GOENV"}
	out, err := exec.Command("go", append([]string{"env"}, goKeys...)...).Output()
	if err != nil {
		return "", fmt.Errorf("go env: %w", err)
	}
	values := strings.Split(strings.ReplaceAll(strings.TrimSpace(string(out)), "\r\n", "\n"), "\n")
	if len(values) != len(goKeys) {
		return "", fmt.Errorf("go env: got %d values, want %d", len(values), len(goKeys))
	}
	home, err := os.MkdirTemp("", "g8s-test-home-*")
	if err != nil {
		return "", err
	}
	env := map[string]string{
		"HOME": home, "USERPROFILE": home, "XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		// g8s keeps its state here. Tests used to add rows to the developer's own.
		"XDG_STATE_HOME": filepath.Join(home, ".local", "state"),
		"XDG_DATA_HOME":  filepath.Join(home, ".local", "share"),
		"LOCALAPPDATA":   filepath.Join(home, "AppData", "Local"),
	}
	for i, key := range goKeys {
		env[key] = values[i]
	}
	for key, value := range env {
		if err := os.Setenv(key, value); err != nil {
			return "", err
		}
	}
	for _, key := range []string{"G8S_STATE_DIR", "G8S_DB"} {
		if err := os.Unsetenv(key); err != nil {
			return "", err
		}
	}
	return home, nil
}
