package worker

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/quota"
)

func TestWorkerExitBeforeHomeCleanup(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	child := newProcessChild(cmd, 0, "", "", "", func() {
		close(entered)
		<-release
	}, nil, nil)
	<-entered
	select {
	case <-child.Done():
	default:
		t.Error("cleanup counts against the worker timeout")
	}
	close(release)
	if code := child.WaitCode(); code != 0 {
		t.Fatalf("exit=%d", code)
	}
}

func TestQueuedQuotaHarvest(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("G8S_PROVIDERS_CONFIG", "")
	t.Setenv("G8S_PROVIDERS", filepath.Join(home, "providers.json"))
	t.Setenv("G8S_MODEL_SCORECARD_PATH", "")
	t.Setenv("G8S_STATE_DIR", "")
	now := time.Now().UTC()
	env := newWorkerEnv(t, func() time.Time { return now }, WithProviderCommandResolver(NewProviderCommandResolver(ProviderResolverOptions{PlatformDispatchNames: []string{"codex"}})))
	submitTask(t, env, "usage", 1, map[string]any{"provider": "codex", "model": "m", "permission": "automation_read", "result_mode": "stdout"})
	env.runner.factory = func(opts SpawnOptions) Child {
		if opts.Sandbox == nil || opts.Sandbox.BeforeHomeRemoval == nil {
			t.Fatal("missing hook")
		}
		workerHome := t.TempDir()
		dir := filepath.Join(workerHome, ".codex", "sessions")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		data := fmt.Sprintf(`{"timestamp":%q,"rate_limits":{"primary":{"used_percent":76,"window_minutes":300,"resets_at":%d}}}`, now.Format(time.RFC3339Nano), now.Add(time.Hour).Unix())
		if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := opts.Sandbox.BeforeHomeRemoval("codex", workerHome); err != nil {
			t.Fatal(err)
		}
		child := newFakeChild(0)
		child.finishLater(opts.ResultPath, `{"ok":true,"status":"succeeded"}`, time.Millisecond)
		return child
	}
	task, err := env.sup.RunOnce(t.Context(), RunOptions{WorkerID: "w", LeaseSeconds: 60})
	if err != nil || task == nil {
		t.Fatalf("run: %v", err)
	}
	var result struct {
		Usage quota.Usage `json:"quota_usage"`
	}
	if err := json.Unmarshal(task.Result, &result); err != nil || len(result.Usage.Windows) != 1 || result.Usage.Windows[0].UsedPct != 76 {
		t.Fatalf("result %s, %v", task.Result, err)
	}
}

func TestQuotaAttempt(t *testing.T) {
	const msg = "You've reached your 5-hour usage limit. Resets in 2h 41m"
	for _, tc := range []struct {
		family, stdout, stderr string
		code                   int
		want                   bool
	}{
		{"commandcode", "", msg, 2, true},
		{"commandcode", msg, "", 2, false},
		{"commandcode", "done", msg, 0, false},
		{"codex", "done", "You've hit your usage limit", 0, false},
		{"codex", "You've hit your usage limit", "", 1, false},
		{"codex", "\x60\x60\x60json\n{\"status\":\"NEEDS_INFO\"}\n\x60\x60\x60", "You've hit your usage limit", 2, true},
		{"codex", "", "You've hit your usage limit", 1, true},
		{"codex", "", "ERROR: You\u2019ve hit your usage limit. Upgrade to Pro (https://example.com/pro) or try again at 7:46 AM.", 1, true},
		{"codex", "", "OpenAI Codex\ncodex\nYou've hit your usage limit\ntokens used\n1", 1, false},
	} {
		t.Run(tc.family, func(t *testing.T) {
			t.Setenv("G8S_MODEL_SCORECARD_PATH", "")
			t.Setenv("G8S_TELEMETRY", "")
			now := time.Now()
			t.Setenv("G8S_STATE_DIR", "")
			env := newWorkerEnv(t, func() time.Time { return now })
			submitTask(t, env, "quota", 2, nil)
			task, err := env.store.ClaimTask(t.Context(), "quota-worker", 60)
			if err != nil || task == nil {
				t.Fatalf("claim %v %v", task, err)
			}
			token := derefString(task.LeaseToken)
			if !env.store.StartTaskContext(t.Context(), task.TaskID, "quota-worker", token) {
				t.Fatal("start")
			}
			dir := t.TempDir()
			out, diag := filepath.Join(dir, "stdout"), filepath.Join(dir, "stderr")
			for path, data := range map[string]string{out: tc.stdout, diag: tc.stderr} {
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			child := newFakeChild(tc.code)
			close(child.done)
			req := taskRequest{Provider: tc.family, Permission: "read_only", quotaUsage: &quota.Usage{Windows: []quota.Window{{Name: "5h", UsedPct: 80, SampledAt: now}}}}
			final, err := env.sup.collect(t.Context(), child, "", task.TaskID, "quota-worker", token, dir, filepath.Join(dir, "prompt"), filepath.Join(dir, "result"), out, diag, "stdout", "read_only", "", now, "", req, nil)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal(final.Result, &m); err != nil {
				t.Fatal(err)
			}
			_, active := quota.ActiveCooldown(filepath.Dir(env.runDir), tc.family, now)
			if active != tc.want || (m["code"] == "E_PROVIDER_QUOTA") != tc.want || (m["cooldown_until"] != nil) != tc.want || m["quota_usage"] == nil {
				t.Fatalf("active=%v result %s", active, final.Result)
			}
			if tc.want {
				if err := env.store.RequeueResult(t.Context(), task.TaskID, "supervisor", "retry"); err != nil {
					t.Fatal(err)
				}
				if claimed, err := env.store.ClaimTask(t.Context(), "early", 60); err != nil || claimed != nil {
					t.Fatalf("early retry %v %v", claimed, err)
				}
			}
		})
	}
}
