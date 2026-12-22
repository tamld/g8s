package provider

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/tamld/g8s/internal/quota"
	"github.com/tamld/g8s/internal/sandbox"
)

func defaultProcessPolicyReport() *sandbox.PolicyEnforcementReport {
	rep := sandbox.EvaluatePolicyContract(
		sandbox.RequestedPolicy{TransportKind: string(TransportKindProcess)},
		sandbox.NewUnrestrictedProcessProof(sandbox.ModePolicyOnly, "direct_process"),
	)
	return &rep
}

// extractCLIAPIErrorLine scans stderr/stdout for silent CLI agent API error lines
// (such as qwen printing "[API Error: 404 ...]" on stderr while exiting 0).
func extractCLIAPIErrorLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.Contains(trimmed, "[API Error:") {
			return trimmed
		}
	}
	return ""
}

// execHandle implements Handle for an OS subprocess.
type execHandle struct {
	quotaUsage *quota.Usage
	mu         sync.Mutex
	provider   string
	cmd        *exec.Cmd
	start      time.Time
	stdout     *bytes.Buffer
	stderr     *bytes.Buffer
	exited     chan struct{} // the process ended; cleanup can still run
	done       chan struct{}
	waitErr    error
}

func newProcessHandle(provider string, cmd *exec.Cmd, start time.Time, stdout, stderr *bytes.Buffer) *execHandle {
	return newProcessHandleWithCleanup(provider, cmd, start, stdout, stderr, func() {})
}

// newProcessHandleWithCleanup runs cleanup before it reports the exit, because
// the caller may end the whole program right after Wait returns.
func newProcessHandleWithCleanup(provider string, cmd *exec.Cmd, start time.Time, stdout, stderr *bytes.Buffer, cleanup func()) *execHandle {
	h := &execHandle{
		provider: provider,
		cmd:      cmd,
		start:    start,
		stdout:   stdout,
		stderr:   stderr,
		exited:   make(chan struct{}),
		done:     make(chan struct{}),
	}
	go func() {
		h.waitErr = h.cmd.Wait()
		close(h.exited) // a slow cleanup is not a timeout of the CLI
		cleanup()
		close(h.done)
	}()
	return h
}

// PID returns the OS process ID.
func (h *execHandle) PID() int {
	if h.cmd != nil && h.cmd.Process != nil {
		return h.cmd.Process.Pid
	}
	return 0
}

// Wait blocks until the process exits or ctx is cancelled.
func (h *execHandle) Wait(ctx context.Context) (Receipt, error) {
	select {
	case <-h.exited:
		// fall through to the normal receipt path
	default:
		select {
		case <-ctx.Done():
			select {
			case <-h.exited:
				// exited between the two selects — real receipt wins (#859)
			default:
				_ = h.Cancel(context.Background())
				<-h.done
				return Receipt{
					QuotaUsage:        h.quotaUsage.Evidence(),
					Provider:          h.provider,
					Status:            "TIMEOUT",
					Stdout:            h.stdout.String(),
					Stderr:            h.stderr.String(),
					ExitCode:          -1,
					DurationMs:        time.Since(h.start).Milliseconds(),
					PolicyEnforcement: defaultProcessPolicyReport(),
				}, ctx.Err()
			}
		case <-h.exited:
		}
	}
	<-h.done

	duration := time.Since(h.start).Milliseconds()
	stdoutStr := h.stdout.String()
	stderrStr := h.stderr.String()
	exitCode := 0
	status := "COMPLETED"
	waitErr := h.waitErr
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
		status = "FAILED"
	} else if apiErr := extractCLIAPIErrorLine(stderrStr + "\n" + stdoutStr); apiErr != "" && strings.TrimSpace(stdoutStr) == "" {
		exitCode = 1
		status = "FAILED"
		waitErr = codedError(codeCLIAPIError, "cli agent reported API error with empty output: %s", apiErr)
	}
	if h.provider == "codex" {
		exitCode, status, waitErr = codexFinalizeReceipt(exitCode, status, waitErr, stderrStr)
	}

	return Receipt{
		QuotaUsage:        h.quotaUsage.Evidence(),
		Provider:          h.provider,
		TransportKind:     TransportKindProcess,
		Status:            status,
		Stdout:            stdoutStr,
		Stderr:            stderrStr,
		ExitCode:          exitCode,
		DurationMs:        duration,
		PolicyEnforcement: defaultProcessPolicyReport(),
	}, waitErr
}

// Cancel terminates the process group.
func (h *execHandle) Cancel(_ context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	pid := h.PID()
	if pid <= 0 {
		return nil
	}
	return killProcessGroup(pid)
}

// StdoutStream returns a stream of stdout bytes.
func (h *execHandle) StdoutStream() io.ReadCloser {
	if h.stdout == nil {
		return io.NopCloser(bytes.NewReader(nil))
	}
	return io.NopCloser(bytes.NewReader(h.stdout.Bytes()))
}
