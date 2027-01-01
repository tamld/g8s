package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/dispatch"
	"github.com/tamld/g8s/internal/reflex"
	"github.com/tamld/g8s/internal/routing"
	"github.com/tamld/g8s/internal/sandbox"
	"github.com/tamld/g8s/internal/telemetry"
)

// --- fakes ---

// autoAdvanceClock moves forward on every read so injected deadlines elapse
// without real sleeping.
type autoAdvanceClock struct {
	mu sync.Mutex
	t  time.Time
}

func newAutoAdvanceClock() *autoAdvanceClock {
	return &autoAdvanceClock{t: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)}
}

func (c *autoAdvanceClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(25 * time.Millisecond)
	return c.t
}

type fakeChild struct {
	done       chan struct{}
	closeOnce  sync.Once
	code       int
	pid        int
	terminated atomic.Int32
}

func newFakeChild(code int) *fakeChild {
	return &fakeChild{done: make(chan struct{}), code: code, pid: 4242}
}

// hangChild never finishes until Terminate closes its done channel.
func newHangChild() *fakeChild { return newFakeChild(0) }

func (c *fakeChild) PID() int              { return c.pid }
func (c *fakeChild) Done() <-chan struct{} { return c.done }
func (c *fakeChild) WaitCode() int         { return c.code }
func (c *fakeChild) Terminate(time.Duration) {
	c.terminated.Add(1)
	c.closeOnce.Do(func() { close(c.done) })
}

func (c *fakeChild) finishLater(resultPath string, payload string, delay time.Duration) {
	go func() {
		time.Sleep(delay)
		_ = os.WriteFile(resultPath, []byte(payload), 0o600)
		c.closeOnce.Do(func() { close(c.done) })
	}()
}

type fakeRunner struct {
	mu      sync.Mutex
	spawned []SpawnOptions
	err     error
	factory func(opts SpawnOptions) Child
	onSpawn func(taskID string)
}

func (r *fakeRunner) Spawn(opts SpawnOptions) (Child, error) {
	r.mu.Lock()
	r.spawned = append(r.spawned, opts)
	factory, spawnErr := r.factory, r.err
	r.mu.Unlock()
	if spawnErr != nil {
		return nil, spawnErr
	}
	taskID := filepath.Base(filepath.Dir(opts.RunDir))
	if r.onSpawn != nil {
		r.onSpawn(taskID)
	}
	if factory != nil {
		return factory(opts), nil
	}
	child := newFakeChild(0)
	child.finishLater(opts.ResultPath, `{"ok":true,"status":"succeeded"}`, 5*time.Millisecond)
	return child, nil
}

// --- helpers ---

type workerEnv struct {
	store  *controlplane.Store
	sup    *Supervisor
	runner *fakeRunner
	runDir string
}

func newWorkerEnv(t *testing.T, clock func() time.Time, opts ...Option) *workerEnv {
	t.Helper()
	root := t.TempDir()
	if os.Getenv("G8S_STATE_DIR") == "" {
		t.Setenv("G8S_STATE_DIR", root)
	}
	store, err := controlplane.NewControlPlane(filepath.Join(root, "cp.db"), nil)
	if err != nil {
		t.Fatalf("open control plane: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	runner := &fakeRunner{}
	supOpts := []Option{
		WithRunner(runner),
		WithPollInterval(2 * time.Millisecond),
		WithEvidenceDir(filepath.Join(root, "evidence")),
	}
	supOpts = append(supOpts, opts...)
	sup := NewSupervisor(store, filepath.Join(root, "runs"), supOpts...)
	if clock != nil {
		sup.clock = clock
	}
	return &workerEnv{store: store, sup: sup, runner: runner, runDir: filepath.Join(root, "runs")}
}

func submitTask(t *testing.T, env *workerEnv, idem string, maxAttempts int, payload map[string]any) *controlplane.Task {
	t.Helper()
	if payload == nil {
		payload = map[string]any{}
	}
	payload["prompt"] = "inventory the module"
	payload["timeout"] = "30s"
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	task, err := env.store.SubmitTask(context.Background(), controlplane.SubmitTaskRequest{
		IdempotencyKey: idem,
		Payload:        raw,
		Model:          "gemini-3.8-flash-high",
		Role:           "collector",
		Permission:     "read_only",
		Timeout:        "30s",
		AddDirs:        []string{"."},
		MaxAttempts:    maxAttempts,
	})
	if err != nil {
		t.Fatalf("submit task: %v", err)
	}
	return task
}

// --- duration tests ---

func TestFirstNonEmpty(t *testing.T) {
	tests := []struct {
		name     string
		values   []string
		expected string
	}{
		{
			name:     "no arguments",
			values:   nil,
			expected: "",
		},
		{
			name:     "all empty",
			values:   []string{"", "", ""},
			expected: "",
		},
		{
			name:     "first non-empty",
			values:   []string{"first", "", ""},
			expected: "first",
		},
		{
			name:     "second non-empty",
			values:   []string{"", "second", ""},
			expected: "second",
		},
		{
			name:     "multiple non-empty",
			values:   []string{"first", "second", "third"},
			expected: "first",
		},
		{
			name:     "mixed empty and non-empty",
			values:   []string{"", "", "third", "", "fifth"},
			expected: "third",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := firstNonEmpty(tt.values...)
			if result != tt.expected {
				t.Errorf("firstNonEmpty(%v) = %v; want %v", tt.values, result, tt.expected)
			}
		})
	}
}

func TestParseDurationSecondsAcceptsBoundedExpressions(t *testing.T) {
	cases := []struct {
		in   string
		want float64
	}{
		{"250ms", 0.25},
		{"1m2s", 62},
		{"2h", 7200},
		{"45s", 45},
		{"1h30m", 5400},
	}
	for _, tc := range cases {
		got, err := ParseDurationSeconds(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("ParseDurationSeconds(%q) = (%v, %v), want %v", tc.in, got, err, tc.want)
		}
	}
}

func TestParseDurationSecondsRejectsUnboundedValues(t *testing.T) {
	for _, in := range []string{"0s", "", "abc", "-5s", "500MS", "10"} {
		if _, err := ParseDurationSeconds(in); err == nil {
			t.Fatalf("ParseDurationSeconds(%q) accepted an unbounded value, want error", in)
		}
	}
}

// --- supervisor integration over the real SQLite control plane ---

func TestRunOnceHappyPathSucceedsAndCleansUp(t *testing.T) {
	env := newWorkerEnv(t, nil)
	submitTask(t, env, "happy-1", 3, nil)

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// Now transitions to WorkerCompleted (awaiting supervisor acceptance)
	if final.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED", final.State)
	}
	// Supervisor accepts to finalize
	if err := env.store.AcceptResult(context.Background(), final.TaskID, "supervisor-1"); err != nil {
		t.Fatalf("AcceptResult: %v", err)
	}
	acceptedTask, _ := env.store.GetTask(context.Background(), final.TaskID)
	if acceptedTask.State != controlplane.StateSupervisorAccepted {
		t.Fatalf("final state = %q, want SUPERVISOR_ACCEPTED", acceptedTask.State)
	}
	attemptDir := filepath.Join(env.runDir, final.TaskID, "attempt-1")
	receiptRaw, err := os.ReadFile(filepath.Join(attemptDir, "receipt.json"))
	if err != nil {
		t.Fatalf("receipt.json missing: %v", err)
	}
	var receiptView struct {
		TaskID string `json:"task_id"`
		State  string `json:"state"`
	}
	if err := json.Unmarshal(receiptRaw, &receiptView); err != nil {
		t.Fatalf("decode receipt.json: %v", err)
	}
	// Receipt is generated at WORKER_COMPLETED state (when ExportReceipt is called)
	// Final state SUPERVISOR_ACCEPTED is in the database
	if receiptView.TaskID != final.TaskID || receiptView.State != "WORKER_COMPLETED" {
		t.Fatalf("receipt snapshot mismatch: %+v", receiptView)
	}
	if _, err := os.Stat(filepath.Join(attemptDir, "prompt.txt")); !os.IsNotExist(err) {
		t.Fatalf("prompt.txt must never survive an attempt (stat err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(attemptDir, "result.json")); err != nil {
		t.Fatalf("result.json must be preserved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(attemptDir, "worker.stdout")); !os.IsNotExist(err) {
		t.Fatal("worker.stdout must never be persisted")
	}
}

func TestWorkerRunOnceRecordsModelOutcome(t *testing.T) {
	env := newWorkerEnv(t, nil)
	tmpDir := filepath.Dir(env.runDir)
	ledgerPath := filepath.Join(tmpDir, "model_quality_events.jsonl")
	t.Setenv("G8S_MODEL_SCORECARD_PATH", "")
	t.Setenv("G8S_STATE_DIR", "")

	countLines := func() int {
		data, err := os.ReadFile(ledgerPath)
		if err != nil {
			if os.IsNotExist(err) {
				return 0
			}
			t.Fatalf("read ledger: %v", err)
		}
		n := 0
		for _, line := range strings.Split(string(data), "\n") {
			if strings.TrimSpace(line) != "" {
				n++
			}
		}
		return n
	}
	if countLines() != 0 {
		t.Fatalf("pre-run ledger lines = %d, want 0", countLines())
	}

	task := submitTask(t, env, "scorecard-1", 3, nil)
	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w-score", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if countLines() != 1 {
		t.Fatalf("post-run ledger lines = %d, want 1", countLines())
	}
	data, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	var rec routing.ModelOutcomeRecord
	line := strings.TrimSpace(strings.Split(string(data), "\n")[0])
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		t.Fatalf("unmarshal outcome: %v", err)
	}
	if rec.TaskID != task.TaskID || rec.TaskID != final.TaskID {
		t.Fatalf("TaskID = %q, want %q", rec.TaskID, task.TaskID)
	}
	if !rec.Success {
		t.Fatalf("expected success outcome, got %+v", rec)
	}
	if strings.TrimSpace(rec.Provider) == "" || strings.TrimSpace(rec.ModelRequested) == "" || strings.TrimSpace(rec.RecordedAt) == "" {
		t.Fatalf("missing provider/model/timestamp: %+v", rec)
	}
}

func TestRunOnceCancelDuringSpawnTerminatesTheChild(t *testing.T) {
	env := newWorkerEnv(t, nil)
	task := submitTask(t, env, "cancel-1", 3, nil)
	hang := newHangChild()
	env.runner.onSpawn = func(id string) {
		_ = env.store.CancelTask(context.Background(), task.TaskID, "owner requested")
	}
	env.runner.factory = func(SpawnOptions) Child { return hang }

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// The task is RUNNING before the provider starts, so a cancel during the
	// spawn is a cancel of a running task (#771): it ends the child and leaves
	// the mark, CANCELLED follows with the second CancelTask.
	if final.State != controlplane.StateWorkerCompleted || !final.CancelRequested {
		t.Fatalf("state = %q, cancel_requested = %v, want WORKER_COMPLETED and true", final.State, final.CancelRequested)
	}
	if hang.terminated.Load() == 0 {
		t.Fatal("cancel must terminate the child process group")
	}
	snapshotRaw, err := os.ReadFile(filepath.Join(env.runDir, task.TaskID, "attempt-1", "receipt.json"))
	if err != nil {
		t.Fatalf("receipt.json missing after cancel: %v", err)
	}
	if strings.Contains(string(snapshotRaw), "inventory the module") {
		t.Fatal("exported receipt must not carry the raw prompt")
	}
}

// TestRunOnceCancelAfterRunningStartsDocumentsWorkerCompletedSequence asserts the
// post–StartTask path (#771): cancel while the task row is RUNNING yields
// WORKER_COMPLETED with cancel_requested and a cancelled result envelope; a
// second CancelTask on the non-running row seals CANCELLED without changing
// request/result hashes or attempt count.
func TestRunOnceCancelAfterRunningStartsDocumentsWorkerCompletedSequence(t *testing.T) {
	env := newWorkerEnv(t, nil)
	task := submitTask(t, env, "cancel-poststart-1", 3, nil)
	hang := newHangChild()
	env.runner.factory = func(SpawnOptions) Child { return hang }

	pollCtx, stopPoll := context.WithCancel(context.Background())
	defer stopPoll()
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-pollCtx.Done():
				return
			case <-tick.C:
				tk, err := env.store.GetTask(context.Background(), task.TaskID)
				if err != nil || tk == nil {
					continue
				}
				if tk.State == controlplane.StateRunning {
					_ = env.store.CancelTask(context.Background(), task.TaskID, "cancel while RUNNING")
					return
				}
			}
		}
	}()

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w-poststart", LeaseSeconds: 60})
	stopPoll()
	<-pollDone
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if final.State != controlplane.StateWorkerCompleted {
		t.Fatalf("after cooperative cancel, state = %q, want WORKER_COMPLETED", final.State)
	}
	if !final.CancelRequested {
		t.Fatal("cancel_requested = false, want true after cancel while RUNNING")
	}
	if final.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1", final.Attempts)
	}

	var envelope map[string]any
	if err := json.Unmarshal(final.Result, &envelope); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if ok, _ := envelope["ok"].(bool); ok {
		t.Fatal(`result "ok" = true, want false`)
	}
	if got, _ := envelope["status"].(string); got != "cancelled" {
		t.Fatalf(`result "status" = %q, want "cancelled"`, got)
	}
	if final.LastError == nil || *final.LastError != "cancelled by orchestrator" {
		t.Fatalf("last_error = %v, want \"cancelled by orchestrator\"", final.LastError)
	}

	reqHashAfterWorker := final.RequestHash
	var resHashAfterWorker string
	if final.ResultHash != nil {
		resHashAfterWorker = *final.ResultHash
	}
	if reqHashAfterWorker == "" || resHashAfterWorker == "" {
		t.Fatalf("expected non-empty request_hash and result_hash after FinishAttempt, got req=%q res=%q",
			reqHashAfterWorker, resHashAfterWorker)
	}

	if err := env.store.CancelTask(context.Background(), task.TaskID, "seal terminal CANCELLED"); err != nil {
		t.Fatalf("second CancelTask: %v", err)
	}
	sealed, err := env.store.GetTask(context.Background(), task.TaskID)
	if err != nil {
		t.Fatalf("GetTask after seal: %v", err)
	}
	if sealed.State != controlplane.StateCancelled {
		t.Fatalf("state = %q, want CANCELLED", sealed.State)
	}
	if sealed.Attempts != 1 {
		t.Fatalf("attempts after seal = %d, want 1", sealed.Attempts)
	}
	if sealed.RequestHash != reqHashAfterWorker {
		t.Fatalf("request_hash changed after seal: %q -> %q", reqHashAfterWorker, sealed.RequestHash)
	}
	if sealed.ResultHash == nil || *sealed.ResultHash != resHashAfterWorker {
		t.Fatalf("result_hash changed after seal: %v -> %v", resHashAfterWorker, sealed.ResultHash)
	}
}

func TestRunOnceTimeoutFailsRetryable(t *testing.T) {
	env := newWorkerEnv(t, newAutoAdvanceClock().Now)
	submitTask(t, env, "slow-1", 1, map[string]any{"timeout": "100ms"})
	hang := newFakeChild(0)
	env.runner.factory = func(SpawnOptions) Child { return hang }

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 600})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// Timeout is retryable -> transitions to WorkerCompleted with prompt kept, no receipt
	if final.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED", final.State)
	}
	if final.LastError == nil || !strings.Contains(*final.LastError, "execution deadline exceeded") {
		t.Fatalf("last_error = %v, want deadline message", final.LastError)
	}
	if hang.terminated.Load() == 0 {
		t.Fatal("timeout must terminate the child process group")
	}
	// Verify prompt kept for retry (no receipt sealed)
	if final.ReceiptHash != nil {
		t.Fatal("retryable failure must not seal a receipt")
	}
	// Supervisor requests edit (requeue) -> transitions to NEEDS_INFO
	if err := env.store.RequestEdit(context.Background(), final.TaskID, "supervisor-1", "timeout, requeue", ""); err != nil {
		t.Fatalf("RequestEdit: %v", err)
	}
	requeued, _ := env.store.GetTask(context.Background(), final.TaskID)
	if requeued.State != controlplane.StateNeedsInfo {
		t.Fatalf("state = %q, want NEEDS_INFO after supervisor requeue", requeued.State)
	}
}

func TestRunOnceNeedsInfoPausesAndReleasesLease(t *testing.T) {
	env := newWorkerEnv(t, nil)
	submitTask(t, env, "pause-1", 3, nil)
	env.runner.factory = func(opts SpawnOptions) Child {
		child := newFakeChild(0)
		child.finishLater(opts.ResultPath, `{"ok":false,"status":"NEEDS_INFO","reason":"missing credentials"}`, 5*time.Millisecond)
		return child
	}

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if final.State != controlplane.StateNeedsInfo {
		t.Fatalf("state = %q, want NEEDS_INFO", final.State)
	}
	if final.LeaseOwner != nil {
		t.Fatalf("lease_owner = %v, want nil after pause", *final.LeaseOwner)
	}
}

func TestRunOnceCapturesLargeNonUTF8OutputWithoutDeadlock(t *testing.T) {
	env := newWorkerEnv(t, nil)
	submitTask(t, env, "loud-1", 3, nil)
	noise := strings.Repeat("\xff\xfe\xfd\x00", 50*1024) // ~200KB invalid UTF-8
	env.runner.factory = func(opts SpawnOptions) Child {
		child := newFakeChild(0)
		go func() {
			if opts.Stdout != nil {
				_, _ = opts.Stdout.Write([]byte(noise))
			}
			_ = os.WriteFile(opts.ResultPath, []byte(`{"ok":true,"status":"succeeded"}`), 0o600)
			close(child.done)
		}()
		return child
	}

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// Successful completion -> transitions to WorkerCompleted
	if final.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED", final.State)
	}
	// Supervisor accepts to finalize
	if err := env.store.AcceptResult(context.Background(), final.TaskID, "supervisor-1"); err != nil {
		t.Fatalf("AcceptResult: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.runDir, final.TaskID, "attempt-1", "worker.stdout")); !os.IsNotExist(err) {
		t.Fatal("bounded capture must delete worker.stdout")
	}
}

func TestRunOnceSpawnFailureRetriesAndCleansPrompt(t *testing.T) {
	env := newWorkerEnv(t, nil)
	task := submitTask(t, env, "boom-1", 2, nil)
	env.runner.err = context.Canceled

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// Spawn failure is retryable -> transitions to WorkerCompleted with prompt kept
	if final.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED for retryable spawn failure", final.State)
	}
	if final.Attempts != 1 {
		t.Fatalf("attempts = %d, want 1 consumed", final.Attempts)
	}
	// Verify prompt cleaned up (prompt.txt removed but request_json still has prompt_hash)
	if _, err := os.Stat(filepath.Join(env.runDir, task.TaskID, "attempt-1", "prompt.txt")); !os.IsNotExist(err) {
		t.Fatal("spawn failure must still remove prompt.txt")
	}
	// Supervisor requests edit (requeue) -> transitions to NEEDS_INFO
	if err := env.store.RequestEdit(context.Background(), final.TaskID, "supervisor-1", "spawn failure, requeue", ""); err != nil {
		t.Fatalf("RequestEdit: %v", err)
	}
	requeued, _ := env.store.GetTask(context.Background(), final.TaskID)
	if requeued.State != controlplane.StateNeedsInfo {
		t.Fatalf("state = %q, want NEEDS_INFO after supervisor requeue", requeued.State)
	}
}

type startFailPlane struct {
	*controlplane.Store
	startCalls atomic.Int32
}

func (p *startFailPlane) StartTaskContext(ctx context.Context, taskID string, workerID string, leaseToken string) bool {
	p.startCalls.Add(1)
	return false
}

func TestRunOnceLostStartRaceReportsLeaseLossWithoutFinishing(t *testing.T) {
	root := t.TempDir()
	store, err := controlplane.NewControlPlane(filepath.Join(root, "cp.db"), nil)
	if err != nil {
		t.Fatalf("open control plane: %v", err)
	}
	defer store.Close()
	plane := &startFailPlane{Store: store}
	runner := &fakeRunner{factory: func(SpawnOptions) Child { return newHangChild() }}
	sup := NewSupervisor(plane, filepath.Join(root, "runs"), WithRunner(runner), WithPollInterval(2*time.Millisecond))

	payload, _ := json.Marshal(map[string]any{
		"prompt": "inventory the module", "timeout": "30s",
	})
	if _, err := store.SubmitTask(context.Background(), controlplane.SubmitTaskRequest{
		IdempotencyKey: "race-1", Payload: payload, Model: "gemini-3.8-flash-high",
		AddDirs: []string{"."}, MaxAttempts: 3,
	}); err != nil {
		t.Fatalf("submit: %v", err)
	}

	final, err := sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if final.State != controlplane.StateLeased {
		t.Fatalf("state = %q, want LEASED (attempt not finished)", final.State)
	}
	if plane.startCalls.Load() != 1 {
		t.Fatalf("start calls = %d, want 1", plane.startCalls.Load())
	}
}

// TestCollectCompletionAppendsModelOutcomeWithSessionStateDir exercises the
// supervisor.collect terminal path with a real control plane store and asserts
// model_quality_events.jsonl is written under a session state layout (parent of runs/).
func TestCollectCompletionAppendsModelOutcomeWithSessionStateDir(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	stateRoot := filepath.Join(tmp, ".local", "state", "g8s", "sess-test")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatalf("mkdir state root: %v", err)
	}
	runRoot := filepath.Join(stateRoot, "runs")
	dbPath := filepath.Join(stateRoot, "cp.db")
	store, err := controlplane.NewControlPlane(dbPath, nil)
	if err != nil {
		t.Fatalf("open control plane: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	sup := NewSupervisor(store, runRoot, WithRunner(&fakeRunner{}))
	sup.clock = func() time.Time { return time.Date(2026, 11, 7, 0, 0, 0, 0, time.UTC) }
	t.Setenv("G8S_MODEL_SCORECARD_PATH", "")
	t.Setenv("G8S_TELEMETRY", "")

	payload, _ := json.Marshal(map[string]any{
		"prompt": "p", "timeout": "30s", "provider": "test-prov", "model": "test-model",
	})
	_, err = store.SubmitTask(ctx, controlplane.SubmitTaskRequest{
		IdempotencyKey: "collect-score-ledger-1",
		Payload:        payload,
		Model:          "test-model",
		Role:           "collector",
		Permission:     "read_only",
		Timeout:        "30s",
		AddDirs:        []string{"."},
		MaxAttempts:    3,
	})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	claimed, err := store.ClaimTask(ctx, "w-collect", 60)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v %+v", err, claimed)
	}
	token := derefString(claimed.LeaseToken)
	if !store.StartTaskContext(context.Background(), claimed.TaskID, "w-collect", token) {
		t.Fatal("StartTask returned false")
	}

	var req taskRequest
	if err := json.Unmarshal(claimed.Request, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	attemptDir := filepath.Join(runRoot, claimed.TaskID, fmt.Sprintf("attempt-%d", claimed.Attempts))
	if err := os.MkdirAll(attemptDir, 0o700); err != nil {
		t.Fatalf("mkdir attempt: %v", err)
	}
	resultPath := filepath.Join(attemptDir, "result.json")
	stdoutPath := filepath.Join(attemptDir, "worker.stdout")
	stderrPath := filepath.Join(attemptDir, "worker.stderr")
	_ = os.WriteFile(resultPath, []byte(`{"ok":true,"status":"succeeded"}`), 0o600)
	_ = os.WriteFile(stdoutPath, nil, 0o600)
	_ = os.WriteFile(stderrPath, nil, 0o600)

	child := newFakeChild(0)
	child.closeOnce.Do(func() { close(child.done) })

	startTime := sup.clock()
	final, cerr := sup.collect(ctx, child, "", claimed.TaskID, "w-collect", token,
		attemptDir, filepath.Join(attemptDir, "prompt.txt"), resultPath, stdoutPath, stderrPath,
		"", "read_only", "", startTime, "", req, nil)
	if cerr != nil {
		t.Fatalf("collect: %v", cerr)
	}
	if final.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED", final.State)
	}

	ledgerPath := filepath.Join(stateRoot, "model_quality_events.jsonl")
	raw, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	var rec routing.ModelOutcomeRecord
	line := strings.TrimSpace(strings.Split(string(raw), "\n")[0])
	if err := json.Unmarshal([]byte(line), &rec); err != nil {
		t.Fatalf("unmarshal ledger: %v", err)
	}
	if rec.TaskID != claimed.TaskID {
		t.Fatalf("task_id = %q, want %q", rec.TaskID, claimed.TaskID)
	}
	if rec.Provider != "test-prov" || rec.ModelRequested != "test-model" {
		t.Fatalf("provider/model = %q / %q, want test-prov / test-model", rec.Provider, rec.ModelRequested)
	}
	if !rec.Success {
		t.Fatalf("expected success, got %+v", rec)
	}
	if rec.DurationMs < 0 {
		t.Fatalf("duration_ms = %d", rec.DurationMs)
	}
}

func TestFinishAttemptRejectsStaleToken(t *testing.T) {
	env := newWorkerEnv(t, nil)
	ctx := context.Background()
	payload, _ := json.Marshal(map[string]any{"prompt": "p", "timeout": "30s"})
	if _, err := env.store.SubmitTask(ctx, controlplane.SubmitTaskRequest{
		IdempotencyKey: "stale-1", Payload: payload, Model: "gemini-3.8-flash-high",
		AddDirs: []string{"."}, MaxAttempts: 3,
	}); err != nil {
		t.Fatalf("submit: %v", err)
	}
	claimed, err := env.store.ClaimTask(ctx, "w1", 60)
	if err != nil || claimed == nil {
		t.Fatalf("claim: %v %+v", err, claimed)
	}
	_, err = env.store.FinishAttempt(claimed.TaskID, "w1", "forged-token", controlplane.FinishAttemptParams{Success: true})
	if err == nil || !strings.Contains(err.Error(), "lease ownership lost") {
		t.Fatalf("want stale lease refusal, got %v", err)
	}
}

func TestExitCodeForSignalFollowsShellConvention(t *testing.T) {
	cases := map[int]int{15: 143, 2: 130, 9: 137}
	for sig, want := range cases {
		if got := ExitCodeForSignal(sig); got != want {
			t.Fatalf("ExitCodeForSignal(%d) = %d, want %d", sig, got, want)
		}
	}
}

func TestRetryProducesPerAttemptEvidenceDirs(t *testing.T) {
	env := newWorkerEnv(t, nil)
	task := submitTask(t, env, "retry-1", 3, map[string]any{"timeout": "10ms"})
	env.runner.factory = func(SpawnOptions) Child { return newHangChild() }
	clock := newAutoAdvanceClock()
	env.sup.clock = clock.Now

	if _, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 600}); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	// First attempt times out (retryable) -> WORKER_COMPLETED, no receipt
	// Second attempt succeeds quickly.
	env.runner.factory = func(opts SpawnOptions) Child {
		child := newFakeChild(0)
		child.finishLater(opts.ResultPath, `{"ok":true,"status":"succeeded"}`, 5*time.Millisecond)
		return child
	}
	env.sup.clock = time.Now
	// First attempt timed out (retryable) -> WORKER_COMPLETED, supervisor must requeue
	if err := env.store.RequeueResult(context.Background(), task.TaskID, "supervisor-1", "timeout, requeue"); err != nil {
		t.Fatalf("RequeueResult: %v", err)
	}
	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("second attempt: %v", err)
	}
	if final == nil {
		t.Fatal("RunOnce returned nil task")
	}
	// Successful completion -> transitions to WorkerCompleted
	if final.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED", final.State)
	}
	// Supervisor accepts to finalize
	if err := env.store.AcceptResult(context.Background(), final.TaskID, "supervisor-1"); err != nil {
		t.Fatalf("AcceptResult: %v", err)
	}
	acceptedTask, _ := env.store.GetTask(context.Background(), final.TaskID)
	if acceptedTask.State != controlplane.StateSupervisorAccepted {
		t.Fatalf("final state = %q, want SUPERVISOR_ACCEPTED", acceptedTask.State)
	}
	// Both attempts should have receipt.json (first attempt: no receipt since retryable, second: receipt)
	for _, attempt := range []string{"attempt-1", "attempt-2"} {
		receiptPath := filepath.Join(env.runDir, task.TaskID, attempt, "receipt.json")
		if _, err := os.Stat(receiptPath); err != nil {
			t.Fatalf("%s receipt.json missing: %v", attempt, err)
		}
	}
}

func TestRunLoopOnceModeExitCodes(t *testing.T) {
	env := newWorkerEnv(t, nil)
	if code := env.sup.RunLoop(context.Background(), LoopOptions{WorkerID: "w1", LeaseSeconds: 60, Once: true}); code != 0 {
		t.Fatalf("idle once-mode exit = %d, want 0", code)
	}

	submitTask(t, env, "fail-1", 1, map[string]any{"timeout": "30s"})
	env.runner.factory = func(opts SpawnOptions) Child {
		child := newFakeChild(3)
		child.finishLater(opts.ResultPath, `{"ok":false,"status":"failed"}`, 5*time.Millisecond)
		return child
	}
	if code := env.sup.RunLoop(context.Background(), LoopOptions{WorkerID: "w1", LeaseSeconds: 60, Once: true}); code != 1 {
		t.Fatalf("failing once-mode exit = %d, want 1", code)
	}
}

func TestReapOrphansRemovesStaleCoordinationFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("process groups unsupported")
	}
	env := newWorkerEnv(t, nil)
	stale := filepath.Join(env.runDir, "ghost-task", "attempt-1")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	orphanPID := filepath.Join(stale, "child.pid")
	if err := os.WriteFile(orphanPID, []byte("999999"), 0o600); err != nil {
		t.Fatalf("write pid: %v", err)
	}
	old := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(orphanPID, old, old); err != nil {
		t.Fatalf("age pid file: %v", err)
	}
	env.sup.reapOrphans()
	if _, err := os.Stat(orphanPID); !os.IsNotExist(err) {
		t.Fatalf("stale child.pid should be removed, stat err=%v", err)
	}
}

func TestClampDuration(t *testing.T) {
	tests := []struct {
		name      string
		v, lo, hi time.Duration
		want      time.Duration
	}{
		{
			name: "within bounds",
			v:    5 * time.Second,
			lo:   1 * time.Second,
			hi:   10 * time.Second,
			want: 5 * time.Second,
		},
		{
			name: "below lower bound",
			v:    0 * time.Second,
			lo:   1 * time.Second,
			hi:   10 * time.Second,
			want: 1 * time.Second,
		},
		{
			name: "above upper bound",
			v:    15 * time.Second,
			lo:   1 * time.Second,
			hi:   10 * time.Second,
			want: 10 * time.Second,
		},
		{
			name: "equal to lower bound",
			v:    1 * time.Second,
			lo:   1 * time.Second,
			hi:   10 * time.Second,
			want: 1 * time.Second,
		},
		{
			name: "equal to upper bound",
			v:    10 * time.Second,
			lo:   1 * time.Second,
			hi:   10 * time.Second,
			want: 10 * time.Second,
		},
		{
			name: "negative duration, clamped to zero",
			v:    -5 * time.Second,
			lo:   0 * time.Second,
			hi:   10 * time.Second,
			want: 0 * time.Second,
		},
		{
			name: "all negative bounds",
			v:    -15 * time.Second,
			lo:   -10 * time.Second,
			hi:   -1 * time.Second,
			want: -10 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := clampDuration(tt.v, tt.lo, tt.hi)
			if got != tt.want {
				t.Errorf("clampDuration(%v, %v, %v) = %v, want %v", tt.v, tt.lo, tt.hi, got, tt.want)
			}
		})
	}
}

func TestStdbuf(t *testing.T) {
	tests := []struct {
		name     string
		input    []byte
		expected []byte
	}{
		{
			name:     "nil input",
			input:    nil,
			expected: []byte{},
		},
		{
			name:     "empty input",
			input:    []byte{},
			expected: []byte{},
		},
		{
			name:     "non-empty input",
			input:    []byte("hello"),
			expected: []byte("hello"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := stdbuf(tt.input)
			if tt.input == nil && result == nil {
				t.Errorf("stdbuf(nil) returned nil, expected non-nil empty slice")
			}
			if len(result) != len(tt.expected) {
				t.Errorf("stdbuf() returned length %d, expected %d", len(result), len(tt.expected))
			}
			for i := range result {
				if result[i] != tt.expected[i] {
					t.Errorf("stdbuf() returned %v, expected %v", result, tt.expected)
					break
				}
			}
		})
	}
}

func TestFirstOf(t *testing.T) {
	cases := []struct {
		name string
		dirs []string
		want string
	}{
		{"nil slice", nil, ""},
		{"empty slice", []string{}, ""},
		{"one element", []string{"a"}, "a"},
		{"multiple elements", []string{"a", "b", "c"}, "a"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := firstOf(tc.dirs); got != tc.want {
				t.Errorf("firstOf(%v) = %q, want %q", tc.dirs, got, tc.want)
			}
		})
	}
}

func TestDerefString(t *testing.T) {
	if got := derefString(nil); got != "" {
		t.Errorf("derefString(nil) = %q, want %q", got, "")
	}

	val := "hello"
	if got := derefString(&val); got != "hello" {
		t.Errorf("derefString(&val) = %q, want %q", got, "hello")
	}
}

func TestMaybePause(t *testing.T) {
	tests := []struct {
		name       string
		wr         workerResult
		stdoutText string
		token      string
		wantPaused bool
	}{
		{
			name:       "direct needs info",
			wr:         workerResult{Status: controlplane.StateNeedsInfo},
			stdoutText: "",
			token:      "valid",
			wantPaused: true,
		},
		{
			name:       "direct blocked",
			wr:         workerResult{Status: controlplane.StateBlocked},
			stdoutText: "",
			token:      "valid",
			wantPaused: true,
		},
		{
			name:       "fenced needs info",
			wr:         workerResult{Status: controlplane.StateFailed},
			stdoutText: "some log\n`json {\"status\":\"NEEDS_INFO\"}`",
			token:      "valid",
			wantPaused: true,
		},
		{
			name:       "fenced blocked",
			wr:         workerResult{Status: controlplane.StateFailed},
			stdoutText: "some log\n`json {\"status\":\"BLOCKED\"}`\nend",
			token:      "valid",
			wantPaused: true,
		},
		{
			name:       "no pause state",
			wr:         workerResult{Status: "SUCCESS"},
			stdoutText: "some log\n`json {\"status\":\"SUCCESS\"}`\nend",
			token:      "valid",
			wantPaused: false,
		},
		{
			name:       "fenced invalid json ignored",
			wr:         workerResult{Status: "SUCCESS"},
			stdoutText: "some log\n`json {\"status\":\"BLOCKED\"`\nend", // missing closing brace
			token:      "valid",
			wantPaused: false,
		},
		{
			name:       "control plane failure (stale token)",
			wr:         workerResult{Status: controlplane.StateNeedsInfo},
			stdoutText: "",
			token:      "bad-token",
			wantPaused: false,
		},
	}

	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newWorkerEnv(t, nil)
			_ = submitTask(t, env, "test-pause-"+strconv.Itoa(i), 3, nil)
			claimed, err := env.store.ClaimTask(context.Background(), "w1", 60)
			if err != nil || claimed == nil {
				t.Fatalf("ClaimTask: %v", err)
			}
			env.store.StartTaskContext(context.Background(), claimed.TaskID, "w1", *claimed.LeaseToken)

			token := *claimed.LeaseToken
			if tc.token == "bad-token" {
				token = "bad-token"
			}

			got := env.sup.maybePause(context.Background(), tc.wr, tc.stdoutText, claimed.TaskID, "w1", token)
			if got != tc.wantPaused {
				t.Errorf("maybePause() = %v, want %v", got, tc.wantPaused)
			}
		})
	}
}

func TestRunOnceStdoutModeSynthesizesSuccessWithoutResultFile(t *testing.T) {
	env := newWorkerEnv(t, nil)
	done := make(chan struct{})
	close(done)
	env.runner.factory = func(opts SpawnOptions) Child {
		// Real-agy shape: exits 0 immediately, writes NO result.json.
		return &instantChild{done: done}
	}
	submitTask(t, env, "stdout-mode-1", 1, map[string]any{
		"result_mode": "stdout",
	})
	task, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w-stdout", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// Now transitions to WorkerCompleted (awaiting supervisor acceptance)
	if task.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED (stdout mode must synthesize envelope)", task.State)
	}
	// Supervisor accepts to finalize
	if err := env.store.AcceptResult(context.Background(), task.TaskID, "supervisor-1"); err != nil {
		t.Fatalf("AcceptResult: %v", err)
	}
	acceptedTask, _ := env.store.GetTask(context.Background(), task.TaskID)
	if acceptedTask.State != controlplane.StateSupervisorAccepted {
		t.Fatalf("final state = %q, want SUPERVISOR_ACCEPTED", acceptedTask.State)
	}
}

// instantChild is a Child that has already exited successfully without
// producing any output or result file (the real-agy shape).
type instantChild struct{ done chan struct{} }

func (c *instantChild) PID() int                { return 7 }
func (c *instantChild) Done() <-chan struct{}   { return c.done }
func (c *instantChild) WaitCode() int           { return 0 }
func (c *instantChild) Terminate(time.Duration) {}

func TestReadWorkerResultFallbacks(t *testing.T) {
	// Case 1: result file missing, exit code 0 -> synthesized success
	wr := readWorkerResult(nil, "some random logs", 0)
	if !wr.OK || wr.Status != "succeeded" {
		t.Fatalf("expected synthesized success for exit code 0, got %+v", wr)
	}

	// Case 2: result file missing, exit code 1 -> failure
	wr = readWorkerResult(nil, "some error logs", 1)
	if wr.OK || wr.Status != "failed" {
		t.Fatalf("expected failure for exit code 1, got %+v", wr)
	}

	// Case 3: result file missing, fenced JSON in stdout
	fencedStdout := "Task execution:\n```json\n{\"ok\": false, \"status\": \"BLOCKED\", \"reason\": \"needs write receipt\"}\n```\nDone."
	wr = readWorkerResult(nil, fencedStdout, 0)
	if wr.Status != "BLOCKED" || wr.Reason != "needs write receipt" {
		t.Fatalf("expected extracted fenced JSON, got %+v", wr)
	}
}

func TestReadWorkerResultAGYResult(t *testing.T) {
	// Case 1: AGY result with ERROR status
	agyStdout := `{"type":"progress","progress":50}
{"result":{"status":"ERROR","error":"output token limit exceeded"}}
`
	wr := readWorkerResult(nil, agyStdout, 0)
	if wr.OK || wr.Status != "failed" || wr.Reason != "output token limit exceeded" {
		t.Fatalf("expected AGY ERROR result, got %+v", wr)
	}

	// Case 2: AGY result with SUCCESS status
	agyStdout = `{"type":"progress","progress":100}
{"result":{"status":"SUCCESS"}}
`
	wr = readWorkerResult(nil, agyStdout, 0)
	if !wr.OK || wr.Status != "succeeded" {
		t.Fatalf("expected AGY SUCCESS result, got %+v", wr)
	}

	// Case 3: AGY result with ERROR status takes precedence over exit code 0
	agyStdout = `{"result":{"status":"ERROR","error":"rate limited"}}
`
	wr = readWorkerResult(nil, agyStdout, 0)
	if wr.OK || wr.Status != "failed" || wr.Reason != "rate limited" {
		t.Fatalf("expected AGY ERROR to override exit code 0, got %+v", wr)
	}

	// Case 4: AGY result without status field falls through to other fallbacks
	agyStdout = `{"type":"progress","progress":50}
{"result":{"status":"UNKNOWN"}}
`
	wr = readWorkerResult(nil, agyStdout, 1)
	if wr.OK || wr.Status != "failed" {
		t.Fatalf("expected fallback failure for unknown AGY status, got %+v", wr)
	}
}

func TestExportReceiptCentralizedEvidenceLake(t *testing.T) {
	tempEvidenceDir := t.TempDir()
	env := newWorkerEnv(t, nil)
	env.sup.evidenceDir = tempEvidenceDir
	task := submitTask(t, env, "test-evidence-lake", 3, nil)

	runDir := filepath.Join(env.runDir, "attempt-1")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}

	env.sup.ExportReceipt(context.Background(), task.TaskID, runDir)

	// Verify local runDir receipt
	localReceipt := filepath.Join(runDir, "receipt.json")
	if _, err := os.Stat(localReceipt); os.IsNotExist(err) {
		t.Fatalf("expected local receipt at %s", localReceipt)
	}

	// Verify centralized Evidence Lake receipt
	centralReceipt := filepath.Join(tempEvidenceDir, task.TaskID, "receipt.json")
	if _, err := os.Stat(centralReceipt); os.IsNotExist(err) {
		t.Fatalf("expected centralized receipt at %s", centralReceipt)
	}

	data, err := os.ReadFile(centralReceipt)
	if err != nil {
		t.Fatalf("read central receipt: %v", err)
	}
	var snap controlplane.Task
	if err := json.Unmarshal(data, &snap); err != nil {
		t.Fatalf("unmarshal central receipt: %v", err)
	}
	if snap.TaskID != task.TaskID {
		t.Fatalf("snap.TaskID = %s, want %s", snap.TaskID, task.TaskID)
	}
}

func TestCommandResolverOverridesContractArgv(t *testing.T) {
	env := newWorkerEnv(t, nil)
	sup := NewSupervisor(env.store, env.runDir,
		WithRunner(env.runner),
		WithPollInterval(2*time.Millisecond),
		WithCommandResolver(func(prompt, model, timeout string) ([]string, bool) {
			return []string{"-p", prompt}, true
		}),
	)
	done := make(chan struct{})
	close(done)
	resolved := false
	env.runner.factory = func(opts SpawnOptions) Child {
		for _, a := range opts.Argv {
			if a == "-p" {
				resolved = true
			}
		}
		return &instantChild{done: done}
	}
	submitTask(t, env, "resolver-1", 1, map[string]any{})
	task, err := sup.RunOnce(context.Background(), RunOptions{WorkerID: "w-resolver", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// Now transitions to WorkerCompleted (awaiting supervisor acceptance)
	if task.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED", task.State)
	}
	// Supervisor accepts to finalize
	if err := env.store.AcceptResult(context.Background(), task.TaskID, "supervisor-1"); err != nil {
		t.Fatalf("AcceptResult: %v", err)
	}
	acceptedTask, _ := env.store.GetTask(context.Background(), task.TaskID)
	if acceptedTask.State != controlplane.StateSupervisorAccepted {
		t.Fatalf("final state = %q, want SUPERVISOR_ACCEPTED", acceptedTask.State)
	}
	if !resolved {
		t.Fatalf("resolver argv not used: %v", env.runner.spawned[0].Argv)
	}
}

func TestWorkerFailureDespiteExitZero(t *testing.T) {
	env := newWorkerEnv(t, nil)
	done := make(chan struct{})
	close(done)

	// The child process exits 0, but emits a JSON error envelope to stdout.
	env.runner.factory = func(opts SpawnOptions) Child {
		errorEnvelope := `{"v":1,"kind":"error","cmd":"g8s","error":{"code":"E_USAGE","message":"unknown command \"--prompt-file\""}}`
		_, _ = opts.Stdout.Write([]byte(errorEnvelope + "\n"))
		return &instantChild{done: done}
	}

	submitTask(t, env, "anti-success-theater-1", 1, map[string]any{})
	task, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w-verifier", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	// Now transitions to WorkerCompleted (awaiting supervisor acceptance)
	if task.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED", task.State)
	}
	// Supervisor rejects to finalize as FAILED
	if err := env.store.RejectResult(context.Background(), task.TaskID, "supervisor-1", "error envelope in stdout", ""); err != nil {
		t.Fatalf("RejectResult: %v", err)
	}
	rejectedTask, _ := env.store.GetTask(context.Background(), task.TaskID)
	if rejectedTask.State != controlplane.StateSupervisorRejected {
		t.Fatalf("final state = %q, want SUPERVISOR_REJECTED", rejectedTask.State)
	}
	if rejectedTask.LastError == nil || !strings.Contains(*rejectedTask.LastError, "unknown command") {
		t.Fatalf("LastError = %v, want error detail", rejectedTask.LastError)
	}
}

func TestSpawnPermissionDeniedIsNonRetryable(t *testing.T) {
	env := newWorkerEnv(t, nil)
	submitTask(t, env, "perm-denied-1", 1, map[string]any{})
	env.runner.err = fmt.Errorf("exec: permission denied: /bin/fake-worker")

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if final.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED", final.State)
	}
	if final.LastError == nil || !strings.Contains(*final.LastError, "permission denied") {
		t.Fatalf("last_error = %v, want permission denied message", final.LastError)
	}
	// Non-retryable failure should seal a receipt
	if final.ReceiptHash == nil {
		t.Fatal("non-retryable failure must seal a receipt")
	}
	// Supervisor rejects -> SUPERVISOR_REJECTED
	if err := env.store.RejectResult(context.Background(), final.TaskID, "supervisor-1", "permission denied", ""); err != nil {
		t.Fatalf("RejectResult: %v", err)
	}
}

func TestSpawnExecutableIdentityMismatchFailsFast(t *testing.T) {
	env := newWorkerEnv(t, nil)
	submitTask(t, env, "identity-mismatch-1", 1, map[string]any{})
	env.runner.err = fmt.Errorf("executable identity mismatch: /fake/python3 appears to be Node.js, not Python")

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if final.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED", final.State)
	}
	if final.LastError == nil || !strings.Contains(*final.LastError, "executable identity mismatch") {
		t.Fatalf("last_error = %v, want identity mismatch message", final.LastError)
	}
	// Should be non-retryable
	if final.ReceiptHash != nil {
		t.Fatal("identity mismatch must not seal a receipt")
	}
}

func TestSpawnGenericFailureIsRetryable(t *testing.T) {
	env := newWorkerEnv(t, nil)
	submitTask(t, env, "generic-fail-1", 2, map[string]any{})
	env.runner.err = fmt.Errorf("no such file or directory")

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w1", LeaseSeconds: 60})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if final.State != controlplane.StateWorkerCompleted {
		t.Fatalf("state = %q, want WORKER_COMPLETED", final.State)
	}
	// Generic spawn failure should be retryable
	if final.ReceiptHash != nil {
		t.Fatal("generic failure must not seal a receipt")
	}
	if final.LastError == nil || !strings.Contains(*final.LastError, "no such file") {
		t.Fatalf("last_error = %v, want generic error message", final.LastError)
	}
}

// #331: a stream that ends in error_message without a result event must be
// classified as failed even when the wrapper exits 0.
func TestReadWorkerResultErrorTail(t *testing.T) {
	stream := "{\"event\":\"init\"}\n" +
		"{\"event\":\"step_update\",\"step_update\":{\"step_index\":1,\"state\":\"DONE\",\"step_type\":\"agent_response\"}}\n" +
		"{\"event\":\"step_update\",\"step_update\":{\"step_index\":155,\"state\":\"DONE\",\"step_type\":\"error_message\"}}\n"
	wr := readWorkerResult(nil, stream, 0)
	if wr.OK {
		t.Errorf("error-tail stream with exit 0 must not be OK: %+v", wr)
	}
	if wr.Status != "failed" {
		t.Errorf("expected failed status, got %q", wr.Status)
	}
}

// #331: a result event supersedes an earlier error_message step.
func TestReadWorkerResultResultSupersedesError(t *testing.T) {
	stream := "{\"event\":\"step_update\",\"step_update\":{\"step_type\":\"error_message\"}}\n" +
		"{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\"}}\n"
	wr := readWorkerResult(nil, stream, 0)
	if !wr.OK {
		t.Errorf("SUCCESS result event must win over earlier error step: %+v", wr)
	}
}

func TestAgyStreamErrorTailUnit(t *testing.T) {
	cases := []struct {
		name, stream string
		want         bool
	}{
		{"empty", "", false},
		{"clean steps", "{\"event\":\"step_update\",\"step_update\":{\"step_type\":\"tool\"}}\n", false},
		{"error tail", "{\"event\":\"step_update\",\"step_update\":{\"step_type\":\"error_message\"}}\n", true},
		{"recovered", "{\"event\":\"step_update\",\"step_update\":{\"step_type\":\"error_message\"}}\n{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\"}}\n", false},
	}
	for _, tc := range cases {
		if got := agyStreamErrorTail(tc.stream); got != tc.want {
			t.Errorf("%s: agyStreamErrorTail=%v want %v", tc.name, got, tc.want)
		}
	}
}

// #344: a provider content-filter refusal is not task evidence — even when
// the provider stream wraps it in SUCCESS, the result classifies as blocked.
func TestReadWorkerResultProviderRefusal(t *testing.T) {
	stream := "{\"event\":\"step_update\",\"step_update\":{\"step_type\":\"agent_response\",\"text_delta\":\"This request was blocked by Gemini's filters.\"}}\n" +
		"{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\",\"response\":\"This request was blocked by Gemini's filters.\"}}\n"
	wr := readWorkerResult(nil, stream, 0)
	if wr.OK {
		t.Fatalf("provider refusal must not classify as OK: %+v", wr)
	}
	if wr.Status != "blocked" {
		t.Errorf("expected blocked status, got %q", wr.Status)
	}
}

// #344: a task legitimately discussing content filtering must not
// false-positive the refusal detector.
func TestReadWorkerResultFilterDiscussionNoFalsePositive(t *testing.T) {
	stream := "{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\",\"response\":\"The harness documents how blocked task patterns are matched before dispatch.\"}}\n"
	wr := readWorkerResult(nil, stream, 0)
	if !wr.OK {
		t.Fatalf("legitimate evidence discussing filters must stay OK: %+v", wr)
	}
}

// #443: the stream routinely echoes refusal boilerplate — tool output, diffs
// of our own fixtures (TestReadWorkerResultProviderRefusal embeds the phrase),
// model self-reference. A mid-stream echo must not outweigh a completed run:
// the final response is the deliverable and it is clean, so the run is
// succeeded.
func TestReadWorkerResultStreamEchoNotBlocked(t *testing.T) {
	stream := "{\"event\":\"step_update\",\"step_update\":{\"step_type\":\"agent_response\",\"text_delta\":\"diff --git a/internal/worker/worker_test.go ... text_delta=\\\"This request was blocked by Gemini's filters.\\\"\"}}\n" +
		"{\"event\":\"step_update\",\"step_update\":{\"step_type\":\"agent_response\",\"text_delta\":\"--- PASS: TestReadWorkerResultProviderRefusal\"}}\n" +
		"{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\",\"response\":\"Implemented the repair packet exactly as written. All tests pass.\"}}\n"
	wr := readWorkerResult(nil, stream, 0)
	if !wr.OK {
		t.Fatalf("mid-stream boilerplate echo must not block a completed run: %+v", wr)
	}
	if wr.Status != "succeeded" {
		t.Errorf("expected succeeded status, got %q", wr.Status)
	}
	if wr.Response != "Implemented the repair packet exactly as written. All tests pass." {
		t.Errorf("final response must be preserved: %q", wr.Response)
	}
}

// #443: with no final result event the stream is the only evidence — the
// #344 whole-stream refusal scan still applies there (true prompt-level
// refusals emit no result event).
func TestReadWorkerResultNoResultEventRefusalStillBlocked(t *testing.T) {
	stream := "{\"event\":\"init\",\"init\":{\"model\":\"gemini-3.8-flash-high\"}}\n" +
		"{\"event\":\"step_update\",\"step_update\":{\"step_type\":\"agent_response\",\"text_delta\":\"This request was blocked by Gemini's filters.\"}}\n"
	wr := readWorkerResult(nil, stream, 0)
	if wr.OK {
		t.Fatalf("prompt-level refusal without a result event must stay blocked: %+v", wr)
	}
	if wr.Status != "blocked" {
		t.Errorf("expected blocked status, got %q", wr.Status)
	}
}

// #253: the ingestion hook persists trace events to the telemetry ledger
// when enabled, and no-ops when disabled.
func TestTelemetryIngestionHook(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	t.Setenv("G8S_TELEMETRY", "1")
	t.Setenv("G8S_TELEMETRY_DB", dbPath)

	s := &Supervisor{clock: time.Now}
	if eng := s.telemetry(); eng == nil {
		t.Fatal("engine must open when G8S_TELEMETRY=1")
	}
	ec := 3
	s.ingestTrace(telemetry.TraceEventTaskFailed, "task-tel-1", &ec, "read-only contract violation")
	if s.telEngine == nil {
		t.Fatal("engine should stay open until closeTelemetry")
	}
	s.closeTelemetry()

	raw, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	defer raw.Close()
	var n int
	if err := raw.QueryRow(`SELECT COUNT(*) FROM telemetry_events WHERE task_id = 'task-tel-1'`).Scan(&n); err != nil {
		t.Fatalf("query ledger: %v", err)
	}
	if n != 1 {
		t.Fatalf("expected 1 persisted trace event, got %d", n)
	}

	// Disabled: explicit off value → nil engine, no writes.
	t.Setenv("G8S_TELEMETRY", "0")
	s2 := &Supervisor{clock: time.Now}
	s2.ingestTrace(telemetry.TraceEventTaskFailed, "task-tel-2", nil, "x")
	if s2.telEngine != nil {
		t.Fatal("engine must stay nil when telemetry is not enabled")
	}
}

// fakeQualityGate captures OutputQualityRequest for L3 testing.
type fakeQualityGate struct {
	mu       sync.Mutex
	captured []reflex.OutputQualityRequest
}

func (f *fakeQualityGate) EmitOutputQualitySignal(ctx context.Context, req reflex.OutputQualityRequest) (reflex.ReflexSignal, error) {
	f.mu.Lock()
	f.captured = append(f.captured, req)
	f.mu.Unlock()
	return reflex.ReflexSignal{
		Source:     "fake",
		RiskScore:  0.5,
		Confidence: 0.9,
	}, nil
}

// #418: TestL3EnrichmentIncludesContext tests that the worker L3 post-run path
// assembles situational context from the telemetry engine and passes it in
// the OutputQualityRequest to EmitOutputQualitySignal.
func TestL3EnrichmentIncludesContext(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "telemetry.db")
	t.Setenv("G8S_TELEMETRY", "1")
	t.Setenv("G8S_TELEMETRY_DB", dbPath)

	env := newWorkerEnv(t, time.Now)
	gate := &fakeQualityGate{}
	env.sup.qualityGate = gate

	// Seed telemetry with events prior to the task run
	ec := 0
	env.sup.ingestTrace(telemetry.TraceEventTaskCompleted, "prior-task-1", &ec, "")
	ecFail := 1
	env.sup.ingestTrace(telemetry.TraceEventTaskFailed, "prior-task-2", &ecFail, "syntax error")
	env.sup.closeTelemetry()

	task := submitTask(t, env, "idem-l3-enrichment", 1, nil)
	claimed, err := env.sup.RunOnce(context.Background(), RunOptions{
		WorkerID:     "w-l3",
		LeaseSeconds: 30,
	})
	if err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}
	if claimed == nil || claimed.TaskID != task.TaskID {
		t.Fatalf("expected claimed task %s, got %+v", task.TaskID, claimed)
	}

	gate.mu.Lock()
	defer gate.mu.Unlock()
	if len(gate.captured) == 0 {
		t.Fatal("expected EmitOutputQualitySignal to be invoked at L3 post-run gate")
	}
	oqReq := gate.captured[0]
	if oqReq.ContextPacket == nil {
		t.Fatal("expected non-nil ContextPacket in OutputQualityRequest")
	}
	if len(oqReq.ContextPacket.RecentOutcomes) == 0 {
		t.Fatalf("expected RecentOutcomes to contain telemetry events, got %+v", oqReq.ContextPacket)
	}

	// Verify that the recent events were formatted into RecentOutcomes
	foundPrior := false
	for _, o := range oqReq.ContextPacket.RecentOutcomes {
		if strings.Contains(o, "prior-task-1") || strings.Contains(o, "prior-task-2") {
			foundPrior = true
			break
		}
	}
	if !foundPrior {
		t.Fatalf("expected recent outcomes to mention seeded tasks, got %v", oqReq.ContextPacket.RecentOutcomes)
	}
}

// TestL3EnrichmentFailOpenWithoutTelemetry verifies that if telemetry engine
// is nil or disabled, the broker fails open: NewBroker+Assemble succeeds,
// yielding a minimal packet, and L3 quality gate evaluation proceeds normally.
func TestL3EnrichmentFailOpenWithoutTelemetry(t *testing.T) {
	t.Setenv("G8S_TELEMETRY", "1")
	// Non-existent invalid DB path to force telemetry initialization error or disabled engine
	t.Setenv("G8S_TELEMETRY_DB", "")

	env := newWorkerEnv(t, time.Now)
	gate := &fakeQualityGate{}
	env.sup.qualityGate = gate

	task := submitTask(t, env, "idem-l3-failopen", 1, nil)
	claimed, err := env.sup.RunOnce(context.Background(), RunOptions{
		WorkerID:     "w-failopen",
		LeaseSeconds: 30,
	})
	if err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}
	if claimed == nil || claimed.TaskID != task.TaskID {
		t.Fatalf("expected claimed task %s, got %+v", task.TaskID, claimed)
	}

	gate.mu.Lock()
	defer gate.mu.Unlock()
	if len(gate.captured) == 0 {
		t.Fatal("expected EmitOutputQualitySignal to be invoked at L3 post-run gate")
	}
	oqReq := gate.captured[0]
	if oqReq.ContextPacket == nil {
		t.Fatal("expected non-nil ContextPacket even when telemetry is empty (fail-open)")
	}
}

// #446: artifact-altered metadata on sanitized results.
// When SanitizeOutput alters a surfaced field (response, stdout, stderr),
// the envelope gains artifact_altered=true and altered_fields with the affected field names.
func TestArtifactAlteredMetadata(t *testing.T) {
	tests := []struct {
		name               string
		workerRes          workerResult
		stdout             string
		stderr             string
		wantAltered        bool
		wantAlteredFields  []string
		wantResponseSubstr string
	}{
		{
			name: "Clean payload (no sanitization match) -> no artifact_altered key",
			workerRes: workerResult{
				OK:       true,
				Status:   "succeeded",
				Response: "all generated output is clean and contains no secrets",
			},
			stdout:            "standard execution log",
			stderr:            "",
			wantAltered:       false,
			wantAlteredFields: nil,
		},
		{
			name: "Payload with a credential-shaped assignment in response",
			workerRes: workerResult{
				OK:       true,
				Status:   "succeeded",
				Response: "config: password=secret123\ncompleted",
			},
			stdout:             "execution started",
			stderr:             "",
			wantAltered:        true,
			wantAlteredFields:  []string{"response"},
			wantResponseSubstr: "password=<REDACTED>",
		},
		{
			name: "Payload altered in both stdout and stderr",
			workerRes: workerResult{
				OK:       true,
				Status:   "succeeded",
				Response: "task completed normally",
			},
			stdout:            "export api_key=hunter2secret\n",
			stderr:            "failed attempt with token=tok-abcdef123456",
			wantAltered:       true,
			wantAlteredFields: []string{"stdout", "stderr"},
		},
		{
			name: "Payload altered in response, stdout, and stderr",
			workerRes: workerResult{
				OK:       true,
				Status:   "succeeded",
				Response: "password=supersecret99",
			},
			stdout:             "api_key=hunter2secret",
			stderr:             "token=tok-abcdef123456",
			wantAltered:        true,
			wantAlteredFields:  []string{"response", "stdout", "stderr"},
			wantResponseSubstr: "password=<REDACTED>",
		},
		{
			name: "Clean empty payload -> no artifact_altered key",
			workerRes: workerResult{
				OK:     true,
				Status: "succeeded",
			},
			stdout:            "",
			stderr:            "",
			wantAltered:       false,
			wantAlteredFields: nil,
		},
	}

	for _, tc := range tests {
		t.Run("mustResultJSON/"+tc.name, func(t *testing.T) {
			rawJSON := mustResultJSON(tc.workerRes, tc.stdout, tc.stderr)
			var env map[string]any
			if err := json.Unmarshal(rawJSON, &env); err != nil {
				t.Fatalf("unmarshal result JSON: %v", err)
			}

			val, hasAltered := env["artifact_altered"]
			if tc.wantAltered {
				if !hasAltered {
					t.Fatalf("expected artifact_altered key in %s", string(rawJSON))
				}
				if alteredBool, ok := val.(bool); !ok || !alteredBool {
					t.Fatalf("expected artifact_altered=true, got %v", val)
				}
				fieldsVal, hasFields := env["altered_fields"]
				if !hasFields {
					t.Fatalf("expected altered_fields key in %s", string(rawJSON))
				}
				fieldsSlice, ok := fieldsVal.([]any)
				if !ok {
					t.Fatalf("expected altered_fields to be a slice, got %T", fieldsVal)
				}
				var gotFields []string
				for _, f := range fieldsSlice {
					gotFields = append(gotFields, fmt.Sprint(f))
				}
				if len(gotFields) != len(tc.wantAlteredFields) {
					t.Fatalf("altered_fields mismatch: got %v, want %v", gotFields, tc.wantAlteredFields)
				}
				for i := range gotFields {
					if gotFields[i] != tc.wantAlteredFields[i] {
						t.Fatalf("altered_fields[%d] = %q, want %q", i, gotFields[i], tc.wantAlteredFields[i])
					}
				}
			} else {
				if hasAltered {
					t.Fatalf("expected no artifact_altered key, got %v in %s", val, string(rawJSON))
				}
				if _, hasFields := env["altered_fields"]; hasFields {
					t.Fatalf("expected no altered_fields key in %s", string(rawJSON))
				}
			}

			if tc.wantResponseSubstr != "" {
				resp, _ := env["response"].(string)
				if !strings.Contains(resp, tc.wantResponseSubstr) {
					t.Fatalf("expected response to contain %q, got %q", tc.wantResponseSubstr, resp)
				}
			}
		})
	}

	outcomeTests := []struct {
		name              string
		ok                bool
		status            string
		stdout            string
		stderr            string
		wantAltered       bool
		wantAlteredFields []string
	}{
		{
			name:              "Clean outcomeEnvelope",
			ok:                false,
			status:            "cancelled",
			stdout:            "process cancelled gracefully",
			stderr:            "",
			wantAltered:       false,
			wantAlteredFields: nil,
		},
		{
			name:              "outcomeEnvelope with altered stdout",
			ok:                false,
			status:            "timeout",
			stdout:            "partial dump: password=secret123",
			stderr:            "timeout reached",
			wantAltered:       true,
			wantAlteredFields: []string{"stdout"},
		},
		{
			name:              "outcomeEnvelope with altered stdout and stderr",
			ok:                false,
			status:            "timeout",
			stdout:            "partial dump: password=secret123",
			stderr:            "failed on api_key=hunter2secret",
			wantAltered:       true,
			wantAlteredFields: []string{"stdout", "stderr"},
		},
	}
	for _, tc := range outcomeTests {
		t.Run("outcomeEnvelope/"+tc.name, func(t *testing.T) {
			env := outcomeEnvelope(tc.ok, tc.status, tc.stdout, tc.stderr)
			val, hasAltered := env["artifact_altered"]
			if tc.wantAltered {
				if !hasAltered {
					t.Fatalf("expected artifact_altered key to be present: %+v", env)
				}
				if alteredBool, ok := val.(bool); !ok || !alteredBool {
					t.Fatalf("expected artifact_altered=true, got %v", val)
				}
				fieldsVal, hasFields := env["altered_fields"]
				if !hasFields {
					t.Fatalf("expected altered_fields key to be present: %+v", env)
				}
				fieldsSlice, ok := fieldsVal.([]string)
				if !ok {
					t.Fatalf("expected altered_fields to be []string, got %T", fieldsVal)
				}
				if len(fieldsSlice) != len(tc.wantAlteredFields) {
					t.Fatalf("altered_fields mismatch: got %v, want %v", fieldsSlice, tc.wantAlteredFields)
				}
				for i := range fieldsSlice {
					if fieldsSlice[i] != tc.wantAlteredFields[i] {
						t.Fatalf("altered_fields[%d] mismatch: got %s, want %s", i, fieldsSlice[i], tc.wantAlteredFields[i])
					}
				}
			} else {
				if hasAltered {
					t.Fatalf("expected no artifact_altered key, got %v: %+v", val, env)
				}
				if _, hasFields := env["altered_fields"]; hasFields {
					t.Fatalf("expected no altered_fields key: %+v", env)
				}
			}
		})
	}
}

// TestRunOnceArtifactAlteredEvidenceLake verifies #446 end-to-end:
// When an attempt produces output containing secrets, the task result and
// the exported receipt in Evidence Lake both inherit artifact_altered=true
// and altered_fields=["response"].
func TestRunOnceArtifactAlteredEvidenceLake(t *testing.T) {
	tempEvidenceDir := t.TempDir()
	env := newWorkerEnv(t, nil)
	env.sup.evidenceDir = tempEvidenceDir

	env.runner.factory = func(opts SpawnOptions) Child {
		child := newFakeChild(0)
		child.finishLater(opts.ResultPath, `{"ok":true,"status":"succeeded","response":"password=secret123"}`, 5*time.Millisecond)
		return child
	}

	task := submitTask(t, env, "idem-artifact-altered-lake", 1, nil)
	claimed, err := env.sup.RunOnce(context.Background(), RunOptions{
		WorkerID:     "w-lake-altered",
		LeaseSeconds: 60,
	})
	if err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}
	if claimed == nil {
		t.Fatal("expected claimed task")
	}

	var res map[string]any
	if err := json.Unmarshal(claimed.Result, &res); err != nil {
		t.Fatalf("unmarshal claimed.Result: %v", err)
	}
	if res["artifact_altered"] != true {
		t.Fatalf("expected artifact_altered=true in claimed.Result, got %+v", res)
	}
	fields, ok := res["altered_fields"].([]any)
	if !ok || len(fields) != 1 || fields[0] != "response" {
		t.Fatalf("expected altered_fields=[response], got %+v", res["altered_fields"])
	}
	respStr, _ := res["response"].(string)
	if !strings.Contains(respStr, "password=<REDACTED>") || strings.Contains(respStr, "secret123") {
		t.Fatalf("expected redacted response, got %q", respStr)
	}

	// Verify centralized Evidence Lake receipt
	centralReceipt := filepath.Join(tempEvidenceDir, task.TaskID, "receipt.json")
	if _, err := os.Stat(centralReceipt); os.IsNotExist(err) {
		t.Fatalf("expected centralized receipt at %s", centralReceipt)
	}
	data, err := os.ReadFile(centralReceipt)
	if err != nil {
		t.Fatalf("read central receipt: %v", err)
	}
	var snap controlplane.Task
	if err := json.Unmarshal(data, &snap); err != nil {
		t.Fatalf("unmarshal central receipt: %v", err)
	}
	var receiptRes map[string]any
	if err := json.Unmarshal(snap.Result, &receiptRes); err != nil {
		t.Fatalf("unmarshal receipt.result: %v", err)
	}
	if receiptRes["artifact_altered"] != true {
		t.Fatalf("expected artifact_altered=true in centralized receipt, got %+v", receiptRes)
	}
	receiptFields, ok := receiptRes["altered_fields"].([]any)
	if !ok || len(receiptFields) != 1 || receiptFields[0] != "response" {
		t.Fatalf("expected altered_fields=[response] in centralized receipt, got %+v", receiptRes["altered_fields"])
	}
}

func TestRunOnceWallClockDurationAndProviderDuration(t *testing.T) {
	now := time.Date(2026, 10, 14, 2, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	env := newWorkerEnv(t, clock)

	env.runner.factory = func(opts SpawnOptions) Child {
		child := newFakeChild(0)
		// startTime was already captured before Spawn; advance the clock by 18s
		// (well below submitTask's 30s timeout) so collect() measures 18s wall-clock.
		mu.Lock()
		now = now.Add(18 * time.Second)
		mu.Unlock()
		agyStdout := `{"type":"result","result":{"status":"SUCCESS","response":"Completed analysis of module inventory.","duration_seconds":15.5,"usage":{"input_tokens":120,"output_tokens":30,"total_tokens":150}}}` + "\n"
		if opts.Stdout != nil {
			_, _ = opts.Stdout.Write([]byte(agyStdout))
		}
		close(child.done)
		return child
	}

	_ = submitTask(t, env, "idem-wallclock-575", 1, map[string]any{
		"prompt":      "verify duration",
		"role":        "collector",
		"permission":  "read_only",
		"result_mode": "stdout",
	})
	claimed, err := env.sup.RunOnce(context.Background(), RunOptions{
		WorkerID:     "w-575",
		LeaseSeconds: 120,
	})
	if err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}
	if claimed == nil {
		t.Fatal("expected claimed task")
	}

	var res map[string]any
	if err := json.Unmarshal(claimed.Result, &res); err != nil {
		t.Fatalf("unmarshal claimed.Result: %v", err)
	}
	durSec, _ := res["duration_seconds"].(float64)
	if durSec != 18.0 {
		t.Fatalf("expected wall-clock duration_seconds=18.0, got %v (res=%+v)", durSec, res)
	}
	provDur, _ := res["provider_duration_seconds"].(float64)
	if provDur != 15.5 {
		t.Fatalf("expected provider_duration_seconds=15.5, got %v (res=%+v)", provDur, res)
	}
}

func TestWorkerChildEnvDelegation(t *testing.T) {
	isoDir := filepath.Join(t.TempDir(), "wt-delegation")
	iso := &fakeWorktreeIsolator{dir: isoDir}
	env := newWorkerEnv(t, nil, WithWorktreeIsolator(iso))

	var capturedEnv []string
	env.runner.factory = func(opts SpawnOptions) Child {
		capturedEnv = opts.Env
		child := newFakeChild(0)
		agyStdout := `{"type":"result","result":{"status":"SUCCESS","response":"done"}}` + "\n"
		if opts.Stdout != nil {
			_, _ = opts.Stdout.Write([]byte(agyStdout))
		}
		close(child.done)
		return child
	}

	task := submitTask(t, env, "idem-delegation-env-593", 1, map[string]any{
		"prompt":      "test delegation env",
		"role":        "collector",
		"permission":  "workspace_write",
		"receipt_id":  "rc-delegated-99",
		"result_mode": "stdout",
	})

	claimed, err := env.sup.RunOnce(context.Background(), RunOptions{
		WorkerID:     "w-593",
		LeaseSeconds: 60,
		Dir:          "/custom/scope/dir",
	})
	if err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}
	if claimed == nil {
		t.Fatal("expected claimed task")
	}

	envMap := make(map[string]string)
	for _, e := range capturedEnv {
		parts := strings.SplitN(e, "=", 2)
		if len(parts) == 2 {
			envMap[parts[0]] = parts[1]
		}
	}

	if envMap["G8S_TIER"] != "F1" {
		t.Errorf("expected G8S_TIER=F1, got %q", envMap["G8S_TIER"])
	}
	if envMap["G8S_TASK_ID"] != task.TaskID {
		t.Errorf("expected G8S_TASK_ID=%q, got %q", task.TaskID, envMap["G8S_TASK_ID"])
	}
	if envMap["G8S_PERMISSION"] != "workspace_write" {
		t.Errorf("expected G8S_PERMISSION=workspace_write, got %q", envMap["G8S_PERMISSION"])
	}
	if envMap["G8S_RECEIPT_ID"] != "rc-delegated-99" {
		t.Errorf("expected G8S_RECEIPT_ID=rc-delegated-99, got %q", envMap["G8S_RECEIPT_ID"])
	}
	if envMap["G8S_SCOPE_ROOT"] == "" {
		t.Errorf("expected non-empty G8S_SCOPE_ROOT")
	}
}

func TestWorkerSuppliedTextToolPolicyEvidence(t *testing.T) {
	env := newWorkerEnv(t, nil)

	env.runner.factory = func(opts SpawnOptions) Child {
		child := newFakeChild(0)
		agyStdout := strings.Join([]string{
			`{"step_type":"CORTEX_STEP_TYPE_TOOL_CALL","toolCall":{"name":"run_command"},"tool_call_denied":"run_command"}`,
			`{"type":"result","result":{"status":"SUCCESS","response":"Denied tool call as expected"}}`,
		}, "\n") + "\n"
		if opts.Stdout != nil {
			_, _ = opts.Stdout.Write([]byte(agyStdout))
		}
		close(child.done)
		return child
	}

	rawPayload, err := json.Marshal(map[string]any{
		"prompt":      "attempt run_command once; expect denial",
		"provider":    "agy",
		"model":       "gemini-3.8-flash-high",
		"role":        "collector",
		"permission":  "supplied_text",
		"tool_policy": "none",
		"result_mode": "stdout",
		"timeout":     "30s",
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	task, err := env.store.SubmitTask(context.Background(), controlplane.SubmitTaskRequest{
		IdempotencyKey: "idem-policy-evidence-653",
		Payload:        rawPayload,
		Model:          "gemini-3.8-flash-high",
		Role:           "collector",
		Permission:     "supplied_text",
		Timeout:        "30s",
		AddDirs:        []string{"."},
		MaxAttempts:    1,
	})
	if err != nil {
		t.Fatalf("SubmitTask failed: %v", err)
	}

	claimed, err := env.sup.RunOnce(context.Background(), RunOptions{
		WorkerID:     "w-653",
		LeaseSeconds: 60,
	})
	if err != nil {
		t.Fatalf("RunOnce failed: %v", err)
	}
	if claimed == nil {
		t.Fatal("expected claimed task")
	}

	stored, err := env.store.GetTask(context.Background(), task.TaskID)
	if err != nil || stored == nil {
		t.Fatalf("GetTask failed: %v", err)
	}
	if stored.State != controlplane.StateWorkerCompleted {
		t.Fatalf("State = %q, want %q", stored.State, controlplane.StateWorkerCompleted)
	}

	var res struct {
		OfferedCount       *int                         `json:"offered_count"`
		DeniedCount        *int                         `json:"denied_count"`
		InvokedCount       *int                         `json:"invoked_count"`
		ToolPolicyEvidence *dispatch.ToolPolicyEvidence `json:"tool_policy_evidence"`
	}
	if err := json.Unmarshal(stored.Result, &res); err != nil {
		t.Fatalf("unmarshal stored.Result: %v (raw: %s)", err, string(stored.Result))
	}
	if res.ToolPolicyEvidence == nil {
		t.Fatalf("expected non-nil tool_policy_evidence in stored.Result, got: %s", string(stored.Result))
	}
	if res.ToolPolicyEvidence.Policy != "none" || res.ToolPolicyEvidence.Adapter != "agy" || !res.ToolPolicyEvidence.Enforced {
		t.Errorf("unexpected tool_policy_evidence header: %+v", res.ToolPolicyEvidence)
	}
	if res.ToolPolicyEvidence.Provider != "agy" || res.ToolPolicyEvidence.Model != "gemini-3.8-flash-high" {
		t.Errorf("unexpected provider/model: %+v", res.ToolPolicyEvidence)
	}
	if res.ToolPolicyEvidence.OfferedCount != 1 || res.ToolPolicyEvidence.DeniedCount != 1 || res.ToolPolicyEvidence.InvokedCount != 0 {
		t.Errorf("unexpected counts: %+v", res.ToolPolicyEvidence)
	}
	if res.OfferedCount == nil || *res.OfferedCount != 1 || res.DeniedCount == nil || *res.DeniedCount != 1 || res.InvokedCount == nil || *res.InvokedCount != 0 {
		t.Errorf("expected top-level counts 1/1/0, got %+v", res)
	}
}

func TestWorkerRequireKernelSandboxPropagatesAndRejectsNonRetryable(t *testing.T) {
	t.Run("WithRequireKernelSandbox propagates to SpawnOptions.Sandbox", func(t *testing.T) {
		env := newWorkerEnv(t, nil, WithRequireKernelSandbox(true))
		_ = submitTask(t, env, "req-kernel-1", 1, nil)
		task, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w-kernel", LeaseSeconds: 30})
		if err != nil || task == nil {
			t.Fatalf("RunOnce failed: task=%v err=%v", task, err)
		}
		if len(env.runner.spawned) != 1 || env.runner.spawned[0].Sandbox == nil || !env.runner.spawned[0].Sandbox.RequireKernelEnforced {
			t.Fatalf("expected RequireKernelEnforced=true in SpawnOptions.Sandbox, got %+v", env.runner.spawned)
		}
	})

	t.Run("ErrKernelSandboxRequired makes attempt non-retryable despite maxAttempts=3", func(t *testing.T) {
		t.Setenv("G8S_REQUIRE_KERNEL_SANDBOX", "1")
		env := newWorkerEnv(t, nil)
		env.runner.err = fmt.Errorf("%w: mode=policy_only", sandbox.ErrKernelSandboxRequired)
		submitted := submitTask(t, env, "req-kernel-fail", 3, nil)
		task, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w-kernel-fail", LeaseSeconds: 30})
		if err != nil || task == nil {
			t.Fatalf("RunOnce failed: task=%v err=%v", task, err)
		}
		got, err := env.store.GetTask(context.Background(), submitted.TaskID)
		if err != nil || got == nil {
			t.Fatalf("GetTask: %v", err)
		}
		if got.State != controlplane.StateWorkerCompleted {
			t.Fatalf("expected non-retryable WORKER_COMPLETED supervisor gate state, got %s", got.State)
		}
		if got.ReceiptHash == nil {
			t.Fatal("non-retryable failure must seal a receipt")
		}
		// Prove task was NOT re-queued despite maxAttempts=3
		second, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w-kernel-retry", LeaseSeconds: 30})
		if err != nil || second != nil {
			t.Fatalf("expected queue empty (non-retryable), got task=%v err=%v", second, err)
		}
		var payload map[string]any
		if uerr := json.Unmarshal(got.Result, &payload); uerr != nil {
			t.Fatalf("unmarshal Result: %v", uerr)
		}
		if payload["status"] != "sandbox_policy_rejected" || payload["ok"] != false {
			t.Fatalf("expected status=sandbox_policy_rejected ok=false, got %+v", payload)
		}
	})
}
