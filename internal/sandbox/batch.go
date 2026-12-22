package sandbox

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// ErrUnsafeBatchArgument reports an argument that cmd.exe would change or run.
var ErrUnsafeBatchArgument = errors.New("E_ARGV_UNSAFE_SHIM")

// npmShimTarget matches the last line of the .cmd files npm generates.
var npmShimTarget = regexp.MustCompile(`"%(?:~dp0|dp0%)\\([^"%]+)"\s+%\*`)

// npmNodeShim matches a shim that starts its target with node.
var npmNodeShim = regexp.MustCompile(`(?i)SET "?_prog=(?:%dp0%\\)?node(?:\.exe)?"?`)

// ResolveBatchArgv returns an argv that does not pass through cmd.exe.
//
// Windows starts a .cmd or .bat file through cmd.exe, which ends the command
// line at the first newline and interprets & | < > ^ and %NAME%. A prompt is
// untrusted text, so it must never get there. An npm shim is replaced with the
// program it starts. For any other batch file, unsafe arguments are refused.
func ResolveBatchArgv(argv []string) ([]string, error) {
	if runtime.GOOS != "windows" || len(argv) == 0 {
		return argv, nil
	}
	return resolveBatchArgv(argv, exec.LookPath)
}

func startsNPMTarget(target string, shim []byte) bool {
	switch strings.ToLower(filepath.Ext(target)) {
	case ".js", ".cjs", ".mjs", ".exe":
		return true
	}
	return npmNodeShim.Match(shim)
}

func resolveBatchArgv(argv []string, lookPath func(string) (string, error)) ([]string, error) {
	binary, err := lookPath(argv[0])
	if err != nil {
		return argv, nil // the launch itself reports a missing program
	}
	if ext := strings.ToLower(filepath.Ext(binary)); ext != ".cmd" && ext != ".bat" {
		return argv, nil
	}
	shim, err := os.ReadFile(binary)
	if err != nil {
		return nil, fmt.Errorf("read batch file %s: %w", filepath.Base(binary), err)
	}
	if m := npmShimTarget.FindSubmatch(shim); m != nil && startsNPMTarget(string(m[1]), shim) {
		dir := filepath.Dir(binary)
		target := filepath.Join(dir, filepath.FromSlash(strings.ReplaceAll(string(m[1]), `\`, "/")))
		if info, err := os.Stat(target); err == nil && info.Mode().IsRegular() {
			if strings.EqualFold(filepath.Ext(target), ".exe") {
				return append([]string{target}, argv[1:]...), nil
			}
			node := filepath.Join(dir, "node.exe")
			if _, err := os.Stat(node); err != nil {
				if node, err = lookPath("node"); err != nil {
					return nil, fmt.Errorf("resolve node for %s: %w", filepath.Base(binary), err)
				}
			}
			return append([]string{node, target}, argv[1:]...), nil
		}
	}
	for i, arg := range argv[1:] {
		if strings.ContainsAny(arg, "\r\n&|<>^%!\"") {
			return nil, fmt.Errorf("%w: argument %d has a newline or a cmd.exe metacharacter and %s is a batch file; configure the program behind it instead",
				ErrUnsafeBatchArgument, i+1, filepath.Base(binary))
		}
	}
	return argv, nil
}
