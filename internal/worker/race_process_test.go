package worker

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/controlplane"
)

const raceHelperEnv = "G8S_RACE_PROCESS_HELPER"

// TestRaceProcessHelper is the long-running child used by the process tests.
// Without raceHelperEnv it does nothing.
func TestRaceProcessHelper(t *testing.T) {
	if os.Getenv(raceHelperEnv) == "" {
		return
	}
	time.Sleep(time.Minute)
}

type raceHelperProc struct {
	cmd  *exec.Cmd
	done chan struct{}
	err  error
}

func startRaceHelper(t *testing.T) *raceHelperProc {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRaceProcessHelper$")
	cmd.Env = append(os.Environ(), raceHelperEnv+"=1")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper process: %v", err)
	}
	h := &raceHelperProc{cmd: cmd, done: make(chan struct{})}
	go func() {
		h.err = cmd.Wait()
		close(h.done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		select {
		case <-h.done:
		case <-time.After(5 * time.Second):
		}
	})
	return h
}

// A result file that grows past the limit between the size check and the
// read must be refused as oversize (read once from one handle, capped).
func TestReadResultFileGrowthDuringReadIsOversize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "result.json")
	if err := os.WriteFile(path, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := resultFileReadPoint
	grown := false
	resultFileReadPoint = func() {
		if grown {
			return
		}
		grown = true
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Errorf("open result file: %v", err)
			return
		}
		_, werr := f.Write(bytes.Repeat([]byte("x"), maxResultFileBytes))
		cerr := f.Close()
		if werr != nil || cerr != nil {
			t.Errorf("grow result file: write=%v close=%v", werr, cerr)
		}
	}
	t.Cleanup(func() { resultFileReadPoint = old })

	raw, oversize := readResultFile(path)
	if !oversize {
		t.Fatalf("file grew past %d bytes during read: got %d bytes with oversize=false", maxResultFileBytes, len(raw))
	}
	if raw != nil {
		t.Fatalf("oversize result must not return bytes, got %d", len(raw))
	}
}

// A file whose length changes while it is read is read again; the third
// read is stable and its bytes are returned.
func TestReadResultFileRetriesWhenLengthChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "result.json")
	if err := os.WriteFile(path, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := resultFileReadPoint
	calls := 0
	resultFileReadPoint = func() {
		calls++
		if calls > 2 {
			return
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Errorf("open result file: %v", err)
			return
		}
		_, werr := f.Write([]byte(" "))
		cerr := f.Close()
		if werr != nil || cerr != nil {
			t.Errorf("grow result file: write=%v close=%v", werr, cerr)
		}
	}
	t.Cleanup(func() { resultFileReadPoint = old })

	raw, oversize := readResultFile(path)
	if oversize {
		t.Fatal("small result file reported oversize")
	}
	if string(raw) != `{"ok":true}  ` {
		t.Fatalf("raw = %q, want the stable third read", string(raw))
	}
	if calls != 3 {
		t.Fatalf("read attempts = %d, want 3", calls)
	}
}

// A file whose length keeps changing is tried at most 3 times and then
// treated as unreadable.
func TestReadResultFileKeepsChangingIsUnreadable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "result.json")
	if err := os.WriteFile(path, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	old := resultFileReadPoint
	calls := 0
	resultFileReadPoint = func() {
		calls++
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Errorf("open result file: %v", err)
			return
		}
		_, werr := f.Write([]byte(" "))
		cerr := f.Close()
		if werr != nil || cerr != nil {
			t.Errorf("grow result file: write=%v close=%v", werr, cerr)
		}
	}
	t.Cleanup(func() { resultFileReadPoint = old })

	raw, oversize := readResultFile(path)
	if raw != nil || oversize {
		t.Fatalf("changing file must be unreadable: raw=%d oversize=%v", len(raw), oversize)
	}
	if calls != 3 {
		t.Fatalf("read attempts = %d, want 3", calls)
	}
}

// leaseEndsAtClaim steals the lease right after the claim, before preparation.
type leaseEndsAtClaim struct {
	*controlplane.Store
	steal func()
}

func (c *leaseEndsAtClaim) ClaimTask(ctx context.Context, workerID string, leaseSeconds int) (*controlplane.Task, error) {
	task, err := c.Store.ClaimTask(ctx, workerID, leaseSeconds)
	if err == nil && task != nil {
		c.steal()
	}
	return task, err
}

// When the lease ends during preparation, the task is promoted before any
// provider starts; the failed promotion starts no provider.
func TestRunOnceLeaseEndedBeforeSpawnStartsNoProvider(t *testing.T) {
	env := newWorkerEnv(t, nil)
	task := submitTask(t, env, "lease-before-spawn", 2, nil)
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(env.runDir), "cp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	env.sup.cp = &leaseEndsAtClaim{Store: env.store, steal: func() {
		if _, err := db.Exec("UPDATE tasks SET lease_token=? WHERE task_id=?", "other", task.TaskID); err != nil {
			t.Errorf("steal lease: %v", err)
		}
	}}

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w", LeaseSeconds: 30})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if final == nil {
		t.Fatal("RunOnce returned no task")
	}
	if got := len(env.runner.spawned); got != 0 {
		t.Fatalf("provider was spawned %d time(s) after the lease ended during preparation", got)
	}
	if final.State != controlplane.StateLeased {
		t.Fatalf("state = %q, want LEASED", final.State)
	}
}

// startCounter counts StartTaskContext calls on top of the real store.
type startCounter struct {
	*controlplane.Store
	calls atomic.Int32
}

func (c *startCounter) StartTaskContext(ctx context.Context, taskID, workerID, leaseToken string) bool {
	c.calls.Add(1)
	return c.Store.StartTaskContext(ctx, taskID, workerID, leaseToken)
}

// A failed spawn after promotion finishes the attempt with the same
// spawn_failed result and does not promote the task a second time.
func TestRunOnceSpawnFailureStartsTaskOnce(t *testing.T) {
	env := newWorkerEnv(t, nil)
	submitTask(t, env, "spawn-fail-once", 2, nil)
	cp := &startCounter{Store: env.store}
	env.sup.cp = cp
	env.runner.err = errors.New("provider did not start")

	final, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w", LeaseSeconds: 30})
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if final == nil {
		t.Fatal("RunOnce returned no task")
	}
	if got := cp.calls.Load(); got != 1 {
		t.Fatalf("StartTaskContext calls = %d, want 1", got)
	}
	var res map[string]any
	if err := json.Unmarshal(final.Result, &res); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if res["status"] != "spawn_failed" {
		t.Fatalf("status = %v, want spawn_failed", res["status"])
	}
}

// The after-grace kill returns when the child has already ended.
func TestAfterGraceKillSkipsEndedChild(t *testing.T) {
	c := &processChild{exited: make(chan struct{})}
	oldKill := graceKillProcessGroup
	oldPoint := afterGracePoint
	calls := 0
	graceKillProcessGroup = func(int, syscall.Signal) error {
		calls++
		return nil
	}
	afterGracePoint = func() { close(c.exited) }
	t.Cleanup(func() {
		graceKillProcessGroup = oldKill
		afterGracePoint = oldPoint
	})

	c.killAfterGrace(4242)
	if calls != 0 {
		t.Fatalf("after-grace kill ran %d time(s) for a child that had already ended", calls)
	}
}

// A child that is still running is killed after the grace time.
func TestAfterGraceKillRunsForLiveChild(t *testing.T) {
	c := &processChild{exited: make(chan struct{})}
	oldKill := graceKillProcessGroup
	oldPoint := afterGracePoint
	calls := 0
	graceKillProcessGroup = func(int, syscall.Signal) error {
		calls++
		return nil
	}
	afterGracePoint = func() {}
	t.Cleanup(func() {
		graceKillProcessGroup = oldKill
		afterGracePoint = oldPoint
	})

	c.killAfterGrace(4242)
	if calls != 1 {
		t.Fatalf("after-grace kill ran %d time(s), want 1", calls)
	}
}

// On Windows, the child's process handle is held from spawn, stays
// valid after the child ended, is closed by closeJob, and closeJob is
// idempotent.
func TestWindowsChildHandleHeldUntilCloseJob(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows process handle")
	}
	dir := t.TempDir()
	child, err := (processRunner{}).Spawn(SpawnOptions{
		Argv:       []string{"cmd", "/c", "exit 0"},
		Dir:        dir,
		RunDir:     dir,
		ResultPath: filepath.Join(dir, "result.json"),
		Timeout:    time.Minute,
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	select {
	case <-child.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("child did not end")
	}
	pc, ok := child.(*processChild)
	if !ok {
		t.Fatalf("child is %T, want *processChild", child)
	}
	h := pc.pidHandle
	if h == 0 {
		t.Fatal("no child process handle was held from spawn")
	}
	if !processHandleValid(h) {
		t.Fatal("child handle is not valid after the child ended")
	}
	pc.closeJob()
	if processHandleValid(h) {
		t.Fatal("child handle is still open after closeJob")
	}
	pc.closeJob() // idempotent
	if pc.pidHandle != 0 {
		t.Fatalf("pidHandle = %d, want 0 after closeJob", pc.pidHandle)
	}
}

// The identity record child.run.json is written before child.pid,
// and child.pid is published whole.
func TestSpawnWritesIdentityRecordBeforePidFile(t *testing.T) {
	dir := t.TempDir()
	old := spawnPublishPoint
	var sawRecord, sawPid bool
	spawnPublishPoint = func() {
		_, recErr := os.Stat(filepath.Join(dir, childRunMarkerName))
		_, pidErr := os.Stat(filepath.Join(dir, "child.pid"))
		sawRecord = recErr == nil
		sawPid = pidErr == nil
	}
	t.Cleanup(func() { spawnPublishPoint = old })

	child, err := (processRunner{}).Spawn(SpawnOptions{
		Argv:       []string{os.Args[0], "-test.run=^TestRaceProcessHelper$"},
		Dir:        dir,
		RunDir:     dir,
		Env:        append(os.Environ(), raceHelperEnv+"=1"),
		ResultPath: filepath.Join(dir, "result.json"),
		Timeout:    time.Minute,
	})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	t.Cleanup(func() {
		_ = killProcessGroup(child.PID(), syscallSIGKILL)
		select {
		case <-child.Done():
		case <-time.After(5 * time.Second):
		}
		if pc, ok := child.(*processChild); ok {
			pc.closeJob()
			pc.closeSandbox()
		}
	})

	if !sawRecord {
		t.Fatal("child.run.json was not written before child.pid")
	}
	if sawPid {
		t.Fatal("child.pid existed before the identity record was written")
	}
	if !attemptFileExists(dir, childRunMarkerName) || !attemptFileExists(dir, "child.pid") {
		t.Fatal("spawn must leave both child.run.json and child.pid")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "child.pid.tmp*")); len(left) != 0 {
		t.Fatalf("temporary pid files left: %v", left)
	}
}

// The reaper leaves a young pid file without an identity record alone.
func TestReapOrphansLeavesYoungPidFileWithoutRecord(t *testing.T) {
	sup, runsDir := reapSup(t)
	attemptDir := filepath.Join(runsDir, "task-young-pid", "attempt-1")
	if err := os.MkdirAll(attemptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pidPath := filepath.Join(attemptDir, "child.pid")
	if err := os.WriteFile(pidPath, []byte("999999"), 0o600); err != nil {
		t.Fatal(err)
	}
	sup.reapOrphans()
	if !attemptFileExists(attemptDir, "child.pid") {
		t.Fatal("young child.pid without an identity record must be left alone")
	}
}

// An old pid file without an identity record is still cleaned up.
func TestReapOrphansRemovesOldPidFileWithoutRecord(t *testing.T) {
	sup, runsDir := reapSup(t)
	attemptDir := filepath.Join(runsDir, "task-old-pid", "attempt-1")
	if err := os.MkdirAll(attemptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pidPath := filepath.Join(attemptDir, "child.pid")
	if err := os.WriteFile(pidPath, []byte("999999"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(pidPath, old, old); err != nil {
		t.Fatal(err)
	}
	sup.reapOrphans()
	if attemptFileExists(attemptDir, "child.pid") {
		t.Fatal("old child.pid without an identity record must be removed")
	}
}

// The process handle is obtained before the marker check and the kill
// goes through that handle, verified with a real child process of this test.
func TestSweepCandidatePIDsFindsProcessBeforeMarkerCheck(t *testing.T) {
	t.Setenv("G8S_STATE_DIR", t.TempDir())
	helper := startRaceHelper(t)
	pid := helper.cmd.Process.Pid

	oldFind := findProcess
	var mu sync.Mutex
	var order []string
	findProcess = func(p int) (*os.Process, error) {
		mu.Lock()
		order = append(order, "find")
		mu.Unlock()
		return os.FindProcess(p)
	}
	t.Cleanup(func() { findProcess = oldFind })

	checked := false
	sup := &Supervisor{clock: time.Now}
	killed, examined := sup.sweepCandidatePIDs([]int{pid}, "race-process", "race-marker", func(p int, marker string) bool {
		mu.Lock()
		order = append(order, "check")
		mu.Unlock()
		checked = true
		return p == pid
	}, 0, 5*time.Second)

	if !checked {
		t.Fatal("check was not called for the live child process")
	}
	if killed != 1 || examined != 1 {
		t.Fatalf("killed=%d examined=%d, want 1 and 1", killed, examined)
	}
	mu.Lock()
	gotOrder := strings.Join(order, ",")
	mu.Unlock()
	if gotOrder != "find,check" {
		t.Fatalf("order = %s, want find before check", gotOrder)
	}
	select {
	case <-helper.done:
	case <-time.After(5 * time.Second):
		t.Fatal("real child survived the kill through its process handle")
	}
}
