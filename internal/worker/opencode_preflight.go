package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tamld/g8s/internal/sandbox"
)

const (
	openCodePreflightCode    = "E_OPENCODE_PERMISSION_PREFLIGHT"
	openCodeAgentOutputLimit = 4 << 20
)

// The probe starts a private opencode server; tests shorten the limit.
var openCodePreflightTimeout = 30 * time.Second

// ErrOpenCodePermissionPreflight reports a claim refused before provider execution.
var ErrOpenCodePermissionPreflight = errors.New(openCodePreflightCode + ": OpenCode permission preflight refused")

func needsOpenCodePreflight(family, permission string) bool {
	return family == "opencode" && isDiffFirewallReadPermission(permission)
}

// Resolve the provider executable once for both launches.
func pinOpenCodeBinary(binary, dir string) (string, error) {
	if !filepath.IsAbs(binary) && strings.ContainsAny(binary, `/\`) {
		var err error
		binary, err = filepath.Abs(filepath.Join(dir, binary))
		if err != nil {
			return "", err
		}
	}
	return exec.LookPath(binary)
}

func runOpenCodePreflight(ctx context.Context, opts *SpawnOptions, providerArgv []string) (sandbox.OpenCodeVerdict, error) {
	agent, explicit, err := sandbox.OpenCodeAgentFromArgv(providerArgv)
	verdict := sandbox.NewOpenCodeVerdict(agent)
	if err != nil {
		return verdict, err
	}
	binary, err := pinOpenCodeBinary(providerArgv[0], opts.Dir)
	if err != nil {
		return verdict, fmt.Errorf("resolve OpenCode binary: %w", err)
	}
	opts.Argv = slices.Clone(opts.Argv)
	providerStart := len(opts.Argv) - len(providerArgv)
	program, err := sandbox.OpenCodeProgram(providerArgv)
	if err != nil {
		return verdict, err
	}
	program[0] = binary
	opts.Argv[providerStart] = binary
	if !explicit {
		// Pin the checked default even if the CLI config sets a different default agent.
		insert := slices.Index(providerArgv[1:], "--")
		if insert < 0 {
			insert = len(providerArgv) - 1
		}
		opts.Argv = slices.Insert(opts.Argv, providerStart+1+insert, "--agent="+agent)
	}
	prep, err := prepareProcessSandbox(*opts)
	if err != nil {
		return verdict, fmt.Errorf("prepare OpenCode sandbox: %w", err)
	}
	opts.preparedSandbox = prep
	timeout := openCodePreflightTimeout
	if opts.Timeout > 0 {
		timeout = min(timeout, opts.Timeout)
	}
	raw, err := probeOpenCodeAgents(ctx, prep, opts.Argv, program, opts.Dir, timeout)
	if err != nil {
		return verdict, fmt.Errorf("run OpenCode debug agents: %w", err)
	}
	return sandbox.ResolveOpenCodePermissions(raw, agent)
}

type openCodeAgentOutput struct {
	data []byte
}

func (out *openCodeAgentOutput) Write(p []byte) (int, error) {
	if len(p) > openCodeAgentOutputLimit-len(out.data) {
		return 0, errors.New("OpenCode agent list exceeds output limit")
	}
	out.data = append(out.data, p...)
	return len(p), nil
}

func probeOpenCodeAgents(ctx context.Context, prep *sandbox.PreparedLaunch, workerArgv, program []string, dir string, timeout time.Duration) ([]byte, error) {
	// Sandbox backends prepend their launcher to the original command. Reuse
	// that prefix and the prepared environment for the diagnostic invocation.
	prefix := len(prep.Argv) - len(workerArgv)
	if prefix < 0 || !slices.Equal(prep.Argv[prefix:], workerArgv) {
		return nil, errors.New("cannot reuse sandbox launcher for OpenCode debug agents")
	}
	argv := append(slices.Clone(prep.Argv[:prefix]), program...)
	argv = append(argv, "debug", "agents", "--standalone")
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, prep.Env
	cmd.WaitDelay = 250 * time.Millisecond
	var out openCodeAgentOutput
	cmd.Stdout = &out
	configureSysProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	job, err := spawnJobHandle(cmd)
	if err != nil {
		_ = cmd.Wait()
		return nil, err
	}
	defer closeJobHandle(job)
	err = cmd.Wait()
	if groupAlive(cmd.Process.Pid) {
		_ = killProcessGroup(cmd.Process.Pid, syscallSIGKILL)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out.data, err
}

func writeOpenCodePreflightEvidence(runDir string, verdict sandbox.OpenCodeVerdict) error {
	// Refused claims restore the attempt number. Keep evidence for each claim
	// even when a different worker later runs that same numbered attempt.
	f, err := os.CreateTemp(runDir, "opencode-preflight-*.json")
	if err != nil {
		return err
	}
	return errors.Join(json.NewEncoder(f).Encode(verdict), f.Close())
}
