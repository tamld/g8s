package provider

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/tamld/g8s/internal/config"
	"github.com/tamld/g8s/internal/pathutil"
	"github.com/tamld/g8s/internal/quota"
	"github.com/tamld/g8s/internal/sandbox"
)

// startCLI launches a CLI agent for a direct call. It applies the same limits
// as a queued worker: explicit permission flags, no cmd.exe in between, a
// scrubbed environment and, where the CLI supports it, a disposable home.
func startCLI(name, bin string, args []string, spec Spec, extraEnv ...string) (Handle, error) {
	argv, err := sandbox.ResolveBatchArgv(sandbox.HardenCLIArgv(append([]string{bin}, args...), name, spec.Permission))
	if err != nil {
		return nil, codedError(codeSpawnFailed, "%w", err)
	}
	dir, removeDir, err := directCallDir(spec)
	if err != nil {
		return nil, codedError(codeSpawnFailed, "%w", err)
	}
	if err := refuseExposedMCP(name, bin, dir); err != nil {
		removeDir()
		return nil, err
	}
	var usage quota.Usage
	hook := usage.HomeHook(pathutil.DefaultStateDir(), time.Now(), time.Now)
	homeEnv, removeHome, err := sandbox.TemporaryProviderHome(name, argv, dir, hook)
	if err != nil {
		removeDir()
		return nil, codedError(codeSpawnFailed, "%w", err)
	}
	cleanup := func() {
		removeHome()
		removeDir()
	}
	env := scrubProviderEnv(name, spec.Env, append(extraEnv, homeEnv...)...)
	if sandbox.CLIFamily(name, bin) == "opencode" && sandbox.IsReadPermission(spec.Permission) {
		if err := checkOpenCodeRules(argv, dir, env); err != nil {
			cleanup()
			return nil, err
		}
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	configureSysProcAttr(cmd)
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	start := time.Now()
	if err := cmd.Start(); err != nil {
		cleanup()
		return nil, codedError(codeSpawnFailed, "failed to start %s process: %w", name, err)
	}
	h := newProcessHandleWithCleanup(name, cmd, start, &stdoutBuf, &stderrBuf, cleanup)
	h.quotaUsage = &usage
	return h, nil
}

// directCallDir returns the working directory of a direct call. A call that
// works on supplied text gets an empty one: it has no reason to see, or to
// change, the directory the operator happens to be in.
func directCallDir(spec Spec) (string, func(), error) {
	if spec.WorktreeDir != "" {
		return spec.WorktreeDir, func() {}, nil
	}
	if !textOnly(spec) {
		dir, err := os.Getwd()
		return dir, func() {}, err
	}
	dir, err := os.MkdirTemp("", "g8s-call-*")
	if err != nil {
		return "", nil, err
	}
	return dir, func() {
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintf(os.Stderr, "[warn] provider: remove %s: %v\n", dir, err)
		}
	}, nil
}

func textOnly(spec Spec) bool {
	return spec.WorktreeDir == "" && strings.EqualFold(strings.TrimSpace(spec.Permission), "supplied_text")
}

const openCodeRulesTimeout = 30 * time.Second

// checkOpenCodeRules is the permission preflight of the queued worker: the
// operator's own rules are merged into the g8s agent, so only the result shows
// whether the call could write.
func checkOpenCodeRules(argv []string, dir string, env []string) error {
	agent, _, err := sandbox.OpenCodeAgentFromArgv(argv)
	if err != nil {
		return codedError(codeOpenCodePermission, "%w", err)
	}
	program, err := sandbox.OpenCodeProgram(argv)
	if err != nil {
		return codedError(codeOpenCodePermission, "%w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), openCodeRulesTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program[0], append(program[1:], "debug", "agents", "--standalone")...)
	cmd.Dir, cmd.Env = dir, env
	cmd.WaitDelay = time.Second
	configureSysProcAttr(cmd)
	cmd.Cancel = func() error { return killProcessGroup(cmd.Process.Pid) }
	out, err := cmd.Output()
	if err != nil {
		return codedError(codeOpenCodePermission, "opencode debug agents: %w", err)
	}
	verdict, err := sandbox.ResolveOpenCodePermissions(out, agent)
	if err != nil {
		return codedError(codeOpenCodePermission, "%w", err)
	}
	if verdict.Verdict != "pass" {
		return codedError(codeOpenCodePermission, "agent %q may still use: %s", agent, strings.Join(verdict.OpenActions, ", "))
	}
	return nil
}

// refuseExposedMCP is the check that the queued worker makes before an attempt.
func refuseExposedMCP(name, bin, worktreeDir string) error {
	exposed, err := sandbox.ExposedMCPSources(sandbox.CLIFamily(name, bin), worktreeDir)
	if err != nil {
		return codedError(codeMCPExposed, "%w", err)
	}
	if len(exposed) == 0 {
		return nil
	}
	if file, err := config.LoadProvidersConfig(); err == nil {
		if entry, ok := config.FindProvider(file, name); ok && entry.AllowMCP {
			return nil
		}
	}
	return codedError(codeMCPExposed, "%s would load MCP servers from %s; remove them there, or accept the exposure with \"allow_mcp\": true in its providers.json entry",
		name, strings.Join(exposed, ", "))
}
