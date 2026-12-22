package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

const npmShim = "@ECHO off\r\nGOTO start\r\n:start\r\nendLocal & goto #_undefined_# 2>NUL || \"%_prog%\"  \"%dp0%\\node_modules\\tool\\index.mjs\" %*\r\n"

func batchFixture(t *testing.T, content string) (string, func(string) (string, error)) {
	t.Helper()
	dir := t.TempDir()
	shim := filepath.Join(dir, "tool.cmd")
	script := filepath.Join(dir, "node_modules", "tool", "index.mjs")
	if err := os.MkdirAll(filepath.Dir(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string]string{shim: content, script: "", filepath.Join(dir, "node.exe"): ""} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir, func(name string) (string, error) {
		if name == "tool" {
			return shim, nil
		}
		return "", exec.ErrNotFound
	}
}

func TestResolveBatchArgvReplacesNPMShim(t *testing.T) {
	dir, lookPath := batchFixture(t, npmShim)
	prompt := "line 1\nline 2 & calc.exe %PATH%"
	got, err := resolveBatchArgv([]string{"tool", "-p", prompt}, lookPath)
	want := []string{filepath.Join(dir, "node.exe"), filepath.Join(dir, "node_modules", "tool", "index.mjs"), "-p", prompt}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %q, %v\nwant %q", got, err, want)
	}
}

// npm names the target after the package's "bin" entry, often without extension.
func TestResolveBatchArgvExtensionlessTarget(t *testing.T) {
	for prog, node := range map[string]bool{`"%dp0%\node.exe"`: true, "node": true, "sh": false} {
		shim := "@ECHO off\r\nSET \"_prog=" + strings.Trim(prog, `"`) + "\"\r\n\"%_prog%\"  \"%dp0%\\node_modules\\tool\\cli\" %*\r\n"
		dir, lookPath := batchFixture(t, shim)
		target := filepath.Join(dir, "node_modules", "tool", "cli")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := resolveBatchArgv([]string{"tool", "a\nb"}, lookPath)
		if node && (err != nil || !slices.Equal(got, []string{filepath.Join(dir, "node.exe"), target, "a\nb"})) {
			t.Errorf("%s: %q, %v", prog, got, err)
		}
		if !node && !errors.Is(err, ErrUnsafeBatchArgument) {
			t.Errorf("%s: %q, %v", prog, got, err)
		}
	}
}

func TestResolveBatchArgvRefusesUnsafeArguments(t *testing.T) {
	_, lookPath := batchFixture(t, "@echo off\r\npowershell -File x.ps1 %*\r\n")
	if got, err := resolveBatchArgv([]string{"tool", "-p", "plain words"}, lookPath); err != nil || got[0] != "tool" {
		t.Fatalf("safe argument: %q, %v", got, err)
	}
	for _, arg := range []string{"a\nb", "a\rb", "a&b", "a|b", "a<b", "a>b", "a^b", "%PATH%", "a!b", `a"b`} {
		if _, err := resolveBatchArgv([]string{"tool", arg}, lookPath); !errors.Is(err, ErrUnsafeBatchArgument) {
			t.Errorf("%q: got %v", arg, err)
		}
	}
}

func TestResolveBatchArgvLeavesOtherProgramsAlone(t *testing.T) {
	argv := []string{"tool", "a\nb & c"}
	for _, resolved := range []string{"/bin/tool", `C:\bin\tool.exe`} {
		got, err := resolveBatchArgv(argv, func(string) (string, error) { return resolved, nil })
		if err != nil || !slices.Equal(got, argv) {
			t.Fatalf("%s: %q, %v", resolved, got, err)
		}
	}
}

// The real cmd.exe path: the prompt must arrive whole.
func TestResolveBatchArgvEndToEnd(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("cmd.exe exists only on Windows")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}
	dir, _ := batchFixture(t, npmShim)
	if err := os.Remove(filepath.Join(dir, "node.exe")); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "node_modules", "tool", "index.mjs")
	if err := os.WriteFile(script, []byte("process.stdout.write(process.argv[2])"), 0o600); err != nil {
		t.Fatal(err)
	}
	prompt := "line 1\nline 2 & echo injected %OS%"
	argv, err := ResolveBatchArgv([]string{filepath.Join(dir, "tool.cmd"), prompt})
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(argv[0], argv[1:]...).Output()
	if err != nil || string(out) != prompt {
		t.Fatalf("got %q, %v", out, err)
	}
}
