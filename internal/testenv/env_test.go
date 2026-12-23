package testenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestScrubAmbientDelegationEnv(t *testing.T) {
	for _, key := range AmbientDelegationEnvVars() {
		t.Setenv(key, "hostile")
	}
	t.Setenv("G8S_STATE_DIR", "keep-state-dir")
	t.Setenv("G8S_TESTENV_UNRELATED", "keep-unrelated")
	for range 2 {
		if err := ScrubAmbientDelegationEnv(); err != nil {
			t.Fatal(err)
		}
		for _, key := range AmbientDelegationEnvVars() {
			if _, present := os.LookupEnv(key); present {
				t.Errorf("%s remains set", key)
			}
		}
	}
	if os.Getenv("G8S_STATE_DIR") != "keep-state-dir" || os.Getenv("G8S_TESTENV_UNRELATED") != "keep-unrelated" {
		t.Fatal("scrubbing changed unrelated environment")
	}
}

func TestProductionPackagesDoNotImportTestenv(t *testing.T) {
	// Inspect only production imports; test imports intentionally use this package.
	cmd := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}}`, "../../...")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("list production imports: %v\n%s", err, out)
	}
	const testenvPath = "github.com/tamld/g8s/internal/testenv"
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		for _, imported := range fields[1:] {
			if imported == testenvPath {
				t.Errorf("production package %s imports test-only %s", fields[0], testenvPath)
			}
		}
	}
}

func TestRunIsolatedHidesTheOperatorsState(t *testing.T) {
	for _, key := range []string{
		"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "LOCALAPPDATA",
		"GOPATH", "GOMODCACHE", "GOCACHE", "GOENV", "G8S_STATE_DIR", "G8S_DB", "G8S_TIER",
	} {
		t.Setenv(key, os.Getenv(key))
	}
	t.Setenv("G8S_STATE_DIR", "operator-state")
	t.Setenv("G8S_TIER", "F1")
	var home string
	code, err := runIsolated(func() int {
		home = os.Getenv("HOME")
		for _, key := range []string{"USERPROFILE", "XDG_STATE_HOME", "XDG_DATA_HOME", "LOCALAPPDATA"} {
			if !strings.HasPrefix(os.Getenv(key), home) {
				t.Errorf("%s=%q is outside the test home", key, os.Getenv(key))
			}
		}
		if os.Getenv("G8S_STATE_DIR") != "" || os.Getenv("G8S_TIER") != "" {
			t.Error("operator values reached the tests")
		}
		return 3
	})
	if code != 3 || err != nil {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("test home was kept: %v", err)
	}
}

// A test binary that links pathutil can resolve the operator's state directory,
// and tests wrote rows there for months without failing.
func TestPackagesThatReachStateUseAnEmptyHome(t *testing.T) {
	const module = "github.com/tamld/g8s/"
	cmd := exec.Command("go", "list", "-test", "-f",
		`{{if .ForTest}}{{.ForTest}}|{{.Dir}}|{{join .Deps " "}}{{end}}`, "../../...")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("list test dependencies: %v", err)
	}
	checked := map[string]bool{}
	for line := range strings.SplitSeq(strings.ReplaceAll(string(out), "\r\n", "\n"), "\n") {
		pkg, rest, _ := strings.Cut(line, "|")
		dir, deps, _ := strings.Cut(rest, "|")
		if checked[pkg] || (pkg != module+"internal/pathutil" && !strings.Contains(deps, module+"internal/pathutil")) {
			continue
		}
		checked[pkg] = true
		files, err := filepath.Glob(filepath.Join(dir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		isolated := false
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			isolated = isolated || strings.Contains(string(data), "testenv.Main(m)") || strings.Contains(string(data), "testenv.UseEmptyHome()")
		}
		if !isolated {
			t.Errorf("%s can reach the g8s state: add func TestMain(m *testing.M) { testenv.Main(m) }", pkg)
		}
	}
	if len(checked) < 20 {
		t.Fatalf("only %d packages were checked", len(checked))
	}
}
