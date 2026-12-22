package provider

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDirectCallRefusesExposedMCPServers(t *testing.T) {
	home, worktree := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("G8S_PROVIDERS_CONFIG", "")
	registry := filepath.Join(home, "providers.json")
	t.Setenv("G8S_PROVIDERS", registry)
	if err := os.WriteFile(filepath.Join(worktree, ".mcp.json"), []byte(`{"mcpServers":{"x":{"command":"x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	start := func() error {
		_, err := startCLI("commandcode", filepath.Join(home, "missing-commandcode"), []string{"-p", "hi"}, Spec{Permission: "supplied_text", WorktreeDir: worktree})
		return err
	}
	if err := start(); err == nil || !strings.HasPrefix(err.Error(), "E_MCP_EXPOSED") || !strings.Contains(err.Error(), ".mcp.json") {
		t.Fatalf("err = %v", err)
	}
	const entry = `{"providers":[{"class":"platform_dispatch","name":"commandcode","models":[{"id":"m"}],"allow_mcp":true}]}`
	if err := os.WriteFile(registry, []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	// The exposure is accepted now, so the missing program is the next error.
	if err := start(); err == nil || strings.HasPrefix(err.Error(), "E_MCP_EXPOSED") {
		t.Fatalf("with allow_mcp: %v", err)
	}
}

const fakeOpenCodeSource = `package main

import (
	"fmt"
	"os"
	"path/filepath"
)

func main() {
	exe, _ := os.Executable()
	if os.Args[1] == "debug" {
		data, _ := os.ReadFile(filepath.Join(filepath.Dir(exe), "agents.json"))
		fmt.Print(string(data))
		return
	}
	dir, _ := os.Getwd()
	entries, _ := os.ReadDir(dir)
	fmt.Printf("%s|%d", dir, len(entries))
}
`

// A direct call must refuse an agent that can still write, and a call on
// supplied text must not run in the operator's current directory.
func TestDirectOpenCodeCallChecksRules(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	bin := filepath.Join(home, "opencode")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	source := filepath.Join(home, "main.go")
	if err := os.WriteFile(source, []byte(fakeOpenCodeSource), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", bin, source).CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	run := func(rules string) (Receipt, error) {
		agents := `[{"id":"g8s-readonly","permissions":[{"action":"*","resource":"*","effect":"deny"}` + rules + `]}]`
		if err := os.WriteFile(filepath.Join(home, "agents.json"), []byte(agents), 0o600); err != nil {
			t.Fatal(err)
		}
		h, err := startCLI("opencode", bin, []string{"run", "hi"}, Spec{Permission: "supplied_text"})
		if err != nil {
			return Receipt{}, err
		}
		return h.Wait(t.Context())
	}
	if _, err := run(`,{"action":"edit","resource":"*","effect":"allow"}`); err == nil || !strings.HasPrefix(err.Error(), "E_OPENCODE_PERMISSION_PREFLIGHT") {
		t.Fatalf("open rule: %v", err)
	}
	res, err := run("")
	if err != nil {
		t.Fatal(err)
	}
	dir, entries, _ := strings.Cut(res.Stdout, "|")
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if entries != "0" || dir == here {
		t.Fatalf("ran in %q with %s entries", dir, entries)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("directory left behind: %v", err)
	}
}
