package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/lockfile"
)

func raceFilesEnableGitCommit(t *testing.T) {
	t.Helper()
	orig := gitCommitHostOS
	gitCommitHostOS = "linux"
	t.Cleanup(func() { gitCommitHostOS = orig })
}

func raceFilesGit(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if env != nil {
		cmd.Env = env
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func raceFilesCaptureStderr(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stderr = w
	defer func() { os.Stderr = old }()
	fn()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// Two supervisors see the same request without a result; the lock lets
// exactly one of them commit it.
func TestRaceCommitSweepOneCommitForTwoSupervisors(t *testing.T) {
	raceFilesEnableGitCommit(t)
	dir := initScratchGitRepo(t)
	stateDir := t.TempDir()
	t.Setenv("G8S_STATE_DIR", stateDir)
	receiptID := issueCommitTestReceipt(t, stateDir, []string{"src/**"})
	if err := os.WriteFile(filepath.Join(dir, "src", "b.txt"), []byte("more"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := gitCommitRequestFile{V: 1, Op: "commit", Message: "worker commit", AddPaths: []string{"src/b.txt"}}
	writeCommitRequest(t, dir, "dedupe", req)
	task := taskRequest{Permission: "workspace_write", AllowWorkerCommit: true, ReceiptID: receiptID, Provider: "codex"}
	sup1 := &Supervisor{clock: time.Now}
	sup2 := &Supervisor{clock: time.Now}

	orig := gitCommitSweepPoint
	t.Cleanup(func() { gitCommitSweepPoint = orig })
	second := make(chan struct{})
	gitCommitSweepPoint = func() {
		gitCommitSweepPoint = func() {}
		go func() {
			defer close(second)
			sup2.sweepGitCommitRequests(dir, "task-dedupe", task)
		}()
		select {
		case <-second:
		case <-time.After(300 * time.Millisecond):
		}
	}
	sup1.sweepGitCommitRequests(dir, "task-dedupe", task)
	<-second

	res := readCommitResult(t, dir, "dedupe")
	if !res.OK {
		t.Fatalf("commit request not answered: %+v", res)
	}
	if got := raceFilesGit(t, dir, nil, "rev-list", "--count", "HEAD"); got != "2" {
		t.Fatalf("two supervisors made %s commits, want 2 (seed + one worker commit)", got)
	}
}

// When the worktree lock is held past the wait limit, the sweep is
// skipped and the request stays for the next tick.
func TestRaceCommitSweepSkipsWhenLockIsBusy(t *testing.T) {
	raceFilesEnableGitCommit(t)
	dir := initScratchGitRepo(t)
	stateDir := t.TempDir()
	t.Setenv("G8S_STATE_DIR", stateDir)
	receiptID := issueCommitTestReceipt(t, stateDir, []string{"src/**"})
	req := gitCommitRequestFile{V: 1, Op: "commit", Message: "m", AddPaths: []string{"src/a.txt"}}
	writeCommitRequest(t, dir, "busy", req)

	lock, err := lockfile.WaitLock(filepath.Join(gitCommitRequestsPath(dir), gitCommitSweepLockName), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Errorf("release lock: %v", err)
		}
	})
	origWait := gitCommitSweepLockWait
	gitCommitSweepLockWait = 20 * time.Millisecond
	t.Cleanup(func() { gitCommitSweepLockWait = origWait })

	sup := &Supervisor{clock: time.Now}
	task := taskRequest{Permission: "workspace_write", AllowWorkerCommit: true, ReceiptID: receiptID, Provider: "codex"}
	sup.sweepGitCommitRequests(dir, "task-busy", task)
	resPath := filepath.Join(gitCommitRequestsPath(dir), "busy.result.json")
	if _, err := os.Stat(resPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sweep wrote a result while another supervisor held the lock: %v", err)
	}
}

// A request is committed only under the same lease with at least 30 s
// left; the final sweep after the child ended obeys the same rule.
func TestRaceCommitSweepRefusesWithoutLease(t *testing.T) {
	raceFilesEnableGitCommit(t)
	env := newWorkerEnv(t, nil)
	ctx := context.Background()
	submitted := submitTask(t, env, "commit-lease", 2, map[string]any{"permission": "workspace_write"})
	claimed, err := env.store.ClaimTask(ctx, "w-old", 120)
	if err != nil || claimed == nil || claimed.TaskID != submitted.TaskID || claimed.LeaseToken == nil || claimed.LeaseExpiresAt == nil {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	token := *claimed.LeaseToken
	if !env.store.StartTaskContext(ctx, claimed.TaskID, "w-old", token) {
		t.Fatal("start task")
	}
	expiry := *claimed.LeaseExpiresAt
	validClock := func() time.Time { return time.Unix(int64(expiry), 0).Add(-60 * time.Second) }
	shortClock := func() time.Time { return time.Unix(int64(expiry), 0).Add(-10 * time.Second) }

	dir := initScratchGitRepo(t)
	stateDir := t.TempDir()
	t.Setenv("G8S_STATE_DIR", stateDir)
	receiptID := issueCommitTestReceipt(t, stateDir, []string{"src/**"})
	if err := os.WriteFile(filepath.Join(dir, "src", "b.txt"), []byte("more"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := gitCommitRequestFile{V: 1, Op: "commit", Message: "worker commit", AddPaths: []string{"src/b.txt"}}
	writeCommitRequest(t, dir, "lease", req)
	task := taskRequest{Permission: "workspace_write", AllowWorkerCommit: true, ReceiptID: receiptID, Provider: "codex"}
	resPath := filepath.Join(gitCommitRequestsPath(dir), "lease.result.json")

	badOwner := &Supervisor{cp: env.store, clock: validClock}
	badOwner.sweepGitCommitRequests(dir, claimed.TaskID, task, "w-other", "wrong-token")
	if _, err := os.Stat(resPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("another owner's sweep answered the request: %v", err)
	}

	shortLease := &Supervisor{cp: env.store, clock: shortClock}
	shortLease.sweepGitCommitRequests(dir, claimed.TaskID, task, "w-old", token)
	if _, err := os.Stat(resPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a sweep with under 30 s of lease left answered the request: %v", err)
	}
	if got := raceFilesGit(t, dir, nil, "rev-list", "--count", "HEAD"); got != "1" {
		t.Fatalf("refused sweeps still committed: %s commits", got)
	}

	owner := &Supervisor{cp: env.store, clock: validClock}
	owner.sweepGitCommitRequests(dir, claimed.TaskID, task, "w-old", token)
	res := readCommitResult(t, dir, "lease")
	if !res.OK || res.Commit == "" {
		t.Fatalf("the lease owner's sweep did not commit: %+v", res)
	}

	otherDir := initScratchGitRepo(t)
	if err := os.WriteFile(filepath.Join(otherDir, "src", "c.txt"), []byte("c"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeCommitRequest(t, otherDir, "final", gitCommitRequestFile{V: 1, Op: "commit", Message: "late", AddPaths: []string{"src/c.txt"}})
	closed := make(chan struct{})
	close(closed)
	shortLease.superviseGitCommitRequests(ctx, otherDir, claimed.TaskID, task, closed, "w-old", token)
	if _, err := os.Stat(filepath.Join(gitCommitRequestsPath(otherDir), "final.result.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the final sweep committed without a valid lease: %v", err)
	}
}

// The commit id is the worker's own commit even when somebody else
// commits right after it.
func TestRaceCommitIDIgnoresAnotherCommit(t *testing.T) {
	raceFilesEnableGitCommit(t)
	dir := initScratchGitRepo(t)
	stateDir := t.TempDir()
	t.Setenv("G8S_STATE_DIR", stateDir)
	receiptID := issueCommitTestReceipt(t, stateDir, []string{"src/**"})
	if err := os.WriteFile(filepath.Join(dir, "src", "mine.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := gitCommitRequestFile{V: 1, Op: "commit", Message: "worker commit", AddPaths: []string{"src/mine.txt"}}
	reqPath := writeCommitRequest(t, dir, "mine", req)
	resPath := resultMarkerPath(reqPath)
	task := taskRequest{Permission: "workspace_write", AllowWorkerCommit: true, ReceiptID: receiptID, Provider: "codex"}

	orig := gitCommitAfterCommitPoint
	t.Cleanup(func() { gitCommitAfterCommitPoint = orig })
	other := append(os.Environ(),
		"GIT_AUTHOR_NAME=someone-else",
		"GIT_AUTHOR_EMAIL=other@example.com",
		"GIT_COMMITTER_NAME=someone-else",
		"GIT_COMMITTER_EMAIL=other@example.com",
	)
	gitCommitAfterCommitPoint = func() {
		gitCommitAfterCommitPoint = func() {}
		if err := os.WriteFile(filepath.Join(dir, "src", "other.txt"), []byte("other"), 0o644); err != nil {
			t.Errorf("write other file: %v", err)
			return
		}
		raceFilesGit(t, dir, other, "add", "src/other.txt")
		raceFilesGit(t, dir, other, "commit", "-m", "somebody else")
	}
	sup := &Supervisor{clock: time.Now}
	sup.processGitCommitRequest(dir, "task-mine", task, reqPath, resPath, mustJSONBytes(req), time.Now())

	res := readCommitResult(t, dir, "mine")
	if !res.OK || res.Commit == "" {
		t.Fatalf("worker commit not reported: %+v", res)
	}
	head := raceFilesGit(t, dir, nil, "rev-parse", "HEAD")
	parent := raceFilesGit(t, dir, nil, "rev-parse", "HEAD~1")
	if head == parent {
		t.Fatal("hook did not create the other commit")
	}
	if res.Commit == head {
		t.Fatalf("reported somebody else's commit %s", head)
	}
	if res.Commit != parent {
		t.Fatalf("reported %s, want the worker commit %s", res.Commit, parent)
	}
}

// No commit with the request's committer in the range is a failure with a
// reason.
func TestRaceCommitIdentityNotFoundFailsWithReason(t *testing.T) {
	raceFilesEnableGitCommit(t)
	dir := initScratchGitRepo(t)
	stateDir := t.TempDir()
	t.Setenv("G8S_STATE_DIR", stateDir)
	receiptID := issueCommitTestReceipt(t, stateDir, []string{"src/**"})
	if err := os.WriteFile(filepath.Join(dir, "src", "mine.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	req := gitCommitRequestFile{V: 1, Op: "commit", Message: "worker commit", AddPaths: []string{"src/mine.txt"}}
	reqPath := writeCommitRequest(t, dir, "identity", req)
	resPath := resultMarkerPath(reqPath)
	task := taskRequest{Permission: "workspace_write", AllowWorkerCommit: true, ReceiptID: receiptID, Provider: "codex"}

	orig := gitCommitAfterCommitPoint
	t.Cleanup(func() { gitCommitAfterCommitPoint = orig })
	other := append(os.Environ(),
		"GIT_COMMITTER_NAME=someone-else",
		"GIT_COMMITTER_EMAIL=other@example.com",
	)
	gitCommitAfterCommitPoint = func() {
		gitCommitAfterCommitPoint = func() {}
		raceFilesGit(t, dir, other, "commit", "--amend", "--no-edit")
	}
	sup := &Supervisor{clock: time.Now}
	sup.processGitCommitRequest(dir, "task-identity", task, reqPath, resPath, mustJSONBytes(req), time.Now())

	res := readCommitResult(t, dir, "identity")
	if res.OK || !strings.Contains(res.Reason, "E_COMMIT_GIT_IDENTITY_NOT_FOUND") {
		t.Fatalf("missing identity must fail with a reason, got %+v", res)
	}
}

// A repository without a first commit keeps working.
func TestRaceCommitWorksWithoutFirstCommit(t *testing.T) {
	raceFilesEnableGitCommit(t)
	dir := t.TempDir()
	raceFilesGit(t, dir, nil, "init")
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "src", "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	stateDir := t.TempDir()
	t.Setenv("G8S_STATE_DIR", stateDir)
	receiptID := issueCommitTestReceipt(t, stateDir, []string{"src/**"})
	req := gitCommitRequestFile{V: 1, Op: "commit", Message: "first commit", AddPaths: []string{"src/a.txt"}}
	reqPath := writeCommitRequest(t, dir, "first", req)
	resPath := resultMarkerPath(reqPath)
	task := taskRequest{Permission: "workspace_write", AllowWorkerCommit: true, ReceiptID: receiptID, Provider: "codex"}
	sup := &Supervisor{clock: time.Now}
	sup.processGitCommitRequest(dir, "task-first", task, reqPath, resPath, mustJSONBytes(req), time.Now())

	res := readCommitResult(t, dir, "first")
	if !res.OK || res.Commit == "" {
		t.Fatalf("first commit failed: %+v", res)
	}
	if head := raceFilesGit(t, dir, nil, "rev-parse", "HEAD"); res.Commit != head {
		t.Fatalf("reported %s, want %s", res.Commit, head)
	}
}

// The result file is published whole: a replacement is a new file, never
// the old one rewritten in place, with no temporary leftovers.
func TestRaceCommitResultPublishedWholly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "r.result.json")
	writeCommitResult(path, gitCommitResultFile{OK: false, Reason: "E_ONE"})
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	os.SameFile(before, before) // Windows reads the file id on first use, so read it before the change
	writeCommitResult(path, gitCommitResultFile{OK: true, Commit: "abc123"})
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Fatalf("result file %s was rewritten in place; a reader can see half of it", path)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var res gitCommitResultFile
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("result is not whole JSON: %v (%q)", err, raw)
	}
	if !res.OK || res.Commit != "abc123" {
		t.Fatalf("unexpected result: %+v", res)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*.tmp*"))
	if len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// The failed worktree marker is published whole: a replacement is a new
// file, never the old one rewritten in place, with no temporary leftovers.
func TestRaceFailedWorktreeMarkerPublished(t *testing.T) {
	dir := initGitRepoForDiffFirewall(t)
	if err := os.WriteFile(filepath.Join(dir, "uncommitted.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	taskDir := t.TempDir()
	marker := filepath.Join(taskDir, failedWorktreeMarker)
	if err := os.WriteFile(marker, []byte("old-marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(marker)
	if err != nil {
		t.Fatal(err)
	}
	os.SameFile(before, before) // Windows reads the file id on first use, so read it before the change
	released := false
	releaseFailedWorktree(taskDir, dir, func(keep bool) { released = keep })
	if !released {
		t.Fatal("dirty worktree must be released with keep=true")
	}
	after, err := os.Stat(marker)
	if err != nil {
		t.Fatal(err)
	}
	if os.SameFile(before, after) {
		t.Fatalf("marker %s was rewritten in place; a reader can see half of it", marker)
	}
	raw, err := os.ReadFile(marker)
	if err != nil || string(raw) != dir {
		t.Fatalf("marker = %q, %v; want %s", raw, err, dir)
	}
	left, _ := filepath.Glob(filepath.Join(taskDir, "*.tmp*"))
	if len(left) != 0 {
		t.Fatalf("temporary files left: %v", left)
	}
}

// Cleanup after a removed folder drops the marker and warns about the
// possibly left over branch; an existing folder git cannot inspect stays an
// error.
func TestRaceCleanupFailedWorktreeMissingFolderRemovesMarker(t *testing.T) {
	taskDir := t.TempDir()
	gone := filepath.Join(t.TempDir(), "removed-worktree")
	marker := filepath.Join(taskDir, failedWorktreeMarker)
	if err := os.WriteFile(marker, []byte(gone), 0o600); err != nil {
		t.Fatal(err)
	}
	var cleanupErr error
	out := raceFilesCaptureStderr(t, func() { cleanupErr = cleanupFailedWorktree(taskDir) })
	if cleanupErr != nil {
		t.Fatalf("cleanup of a vanished worktree failed: %v", cleanupErr)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("marker survived: %v", err)
	}
	if !strings.Contains(out, "branch") || !strings.Contains(out, "left over") {
		t.Fatalf("stderr does not warn about the left over branch: %q", out)
	}

	existingDir := t.TempDir()
	existingTaskDir := t.TempDir()
	existingMarker := filepath.Join(existingTaskDir, failedWorktreeMarker)
	if err := os.WriteFile(existingMarker, []byte(existingDir), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanupFailedWorktree(existingTaskDir); err == nil {
		t.Fatal("an existing folder git cannot inspect must stay an error")
	}
}

// A process-exit failure carries the last 500 characters of the provider's
// error output, with secrets removed, and adds nothing when nothing printed.
func TestRaceProviderExitReasonCarriesErrorTail(t *testing.T) {
	const line = "Error: Variant unavailable for opencode-go/deepseek-v4.1-flash: medium"
	wr := applyProviderStderrRefusal(readWorkerResult(nil, "", 1), line+"\n")
	if wr.OK || !strings.Contains(wr.Reason, line) {
		t.Fatalf("stderr error output missing from reason: %+v", wr)
	}

	secret := strings.Repeat("a", 600) + " postgresql://admin:hunter2" + "@localhost/prod"
	wr = applyProviderStderrRefusal(readWorkerResult(nil, "", 1), secret)
	if strings.Contains(wr.Reason, "hunter2") {
		t.Fatalf("secret leaked into reason: %q", wr.Reason)
	}
	const prefix = "E_WORKER_PROCESS_EXIT: worker process exited with code 1: "
	if tail := strings.TrimPrefix(wr.Reason, prefix); len(tail) > maxFailureOutputTail {
		t.Fatalf("error tail is %d bytes, want <= %d", len(tail), maxFailureOutputTail)
	}

	empty := readWorkerResult(nil, "", 1)
	if empty.Reason != "E_WORKER_PROCESS_EXIT: worker process exited with code 1" {
		t.Fatalf("empty output changed the reason: %q", empty.Reason)
	}
}
