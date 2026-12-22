package worker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestRunOnceProviderOutcome pins #1067 end to end: exit code 0 with nothing on
// stdout is not evidence of work, and the stored exit code is the provider's.
func TestRunOnceProviderOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, stdout, stderr, envelope string
		wantOK                         bool
		wantExit                       int
		wantReason                     string
	}{
		{"blank stdout with stderr diagnostic", " \r\n", "unknown model\n", `{"ok":true,"exit_code":0}`, false, 0, "E_WORKER_EMPTY_OUTPUT"},
		{"blank stdout and stderr", "", "", `{"ok":true,"exit_code":0}`, false, 0, "E_WORKER_EMPTY_OUTPUT"},
		{"output present", "answer\n", "progress\n", `{"ok":true,"exit_code":0}`, true, 0, ""},
		{"provider failed behind the wrapper", "partial\n", "boom\n", `{"ok":false,"exit_code":37}`, false, 37, "E_WORKER_PROCESS_EXIT"},
		{"result file describes the work", "", "", `{"ok":true,"status":"succeeded","response":"the answer"}`, true, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newWorkerEnv(t, nil)
			submitTask(t, env, "outcome-1067", 1, nil)
			env.runner.factory = func(opts SpawnOptions) Child {
				if _, err := opts.Stdout.Write([]byte(tc.stdout)); err != nil {
					t.Error(err)
				}
				if _, err := opts.Stderr.Write([]byte(tc.stderr)); err != nil {
					t.Error(err)
				}
				child := newFakeChild(0)
				child.finishLater(opts.ResultPath, tc.envelope, 5*time.Millisecond)
				return child
			}
			final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w-1067", LeaseSeconds: 60})
			if err != nil {
				t.Fatal(err)
			}
			var got struct {
				OK       bool   `json:"ok"`
				Reason   string `json:"reason"`
				ExitCode *int   `json:"exit_code"`
			}
			if err := json.Unmarshal(final.Result, &got); err != nil {
				t.Fatal(err)
			}
			if got.OK != tc.wantOK || !strings.HasPrefix(got.Reason, tc.wantReason) {
				t.Errorf("ok=%v reason=%q, want ok=%v reason prefix %q", got.OK, got.Reason, tc.wantOK, tc.wantReason)
			}
			if got.ExitCode == nil || *got.ExitCode != tc.wantExit {
				t.Errorf("exit_code=%v, want %d (result %s)", got.ExitCode, tc.wantExit, final.Result)
			}
		})
	}
}

func TestEmptyOutputGateExemptsWriteAttempts(t *testing.T) {
	inferred := workerResult{OK: true, Status: "succeeded", inferred: true}
	if wr := applyEmptyOutputGate(inferred, "", "", "workspace_write"); !wr.OK {
		t.Errorf("write attempt rejected: %q", wr.Reason)
	}
	if wr := applyEmptyOutputGate(inferred, "", "", "read_only"); wr.OK {
		t.Error("read-only attempt without output accepted")
	}
}
