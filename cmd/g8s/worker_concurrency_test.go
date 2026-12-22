package main

// #394 PR-B: `g8s worker --concurrency N` — bounded concurrent drain behind
// the session-isolation hard gate. RED-first against the ratified design:
// default N=1 stays byte-identical; N>1 without worktree isolation is a
// usage error, never a warning.

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/orchestrator"
	"github.com/tamld/g8s/internal/pathutil"
)

// workerConcurrencyEnv builds the binary plus a mock-provider environment
// (mirroring TestSubmitAndWorkerE2E) and returns the binary path, a command
// runner bound to one shared control-plane DB, and that DB path.
func workerConcurrencyEnv(t *testing.T) (string, func(dir string, args ...string) *exec.Cmd, string) {
	t.Helper()
	binPath := buildG8sBinary(t)
	tempDir := t.TempDir()
	configDir := filepath.Join(tempDir, "config")
	dbPath := filepath.Join(tempDir, "cp.db")
	_ = os.MkdirAll(configDir, 0o700)

	providersPath := filepath.Join(configDir, "providers.json")
	mockArgs := `["sh", "-c", "echo '{\"status\":\"succeeded\"}'"]`
	if runtime.GOOS == "windows" {
		mockCmd := filepath.Join(tempDir, "mock_success.cmd")
		if err := os.WriteFile(mockCmd, []byte("@echo off\r\necho {\"status\":\"succeeded\"}\r\n"), 0o755); err != nil {
			t.Fatalf("write mock success: %v", err)
		}
		mockArgs = "[" + strconv.Quote(filepath.ToSlash(mockCmd)) + "]"
	}
	providerJSON := `{
  "version": "1.0",
  "providers": [
    {
      "name": "mock-success",
      "class": "platform_dispatch",
      "enforcement": "in-process",
      "models": [{"id": "gemini-3.8-flash-high"}],
      "args": ` + mockArgs + `
    }
  ]
}`
	if err := os.WriteFile(providersPath, []byte(providerJSON), 0o600); err != nil {
		t.Fatalf("write mock providers: %v", err)
	}
	env := append(os.Environ(),
		"G8S_DB="+dbPath,
		"G8S_PROVIDERS="+providersPath,
	)
	run := func(dir string, args ...string) *exec.Cmd {
		cmd := exec.Command(binPath, args...)
		cmd.Env = env
		cmd.Dir = dir
		return cmd
	}
	return binPath, run, dbPath
}

// envelopeMessage extracts the error envelope message, undoing Go's HTML
// escaping of `>` so assertions can match the ratified wording.
func envelopeMessage(t *testing.T, out []byte) string {
	t.Helper()
	return strings.ReplaceAll(string(out), `\u003e`, ">")
}

func submitTasks(t *testing.T, binPath string, run func(dir string, args ...string) *exec.Cmd, idemPrefix string, n int) []string {
	t.Helper()
	var ids []string
	for i := 0; i < n; i++ {
		submit := run("", "submit", "--idempotency-key", idemPrefix+"-"+strconv.Itoa(i),
			"--prompt", "scan repo", "--model", "gemini-3.8-flash-high", "--json")
		out, err := submit.CombinedOutput()
		if err != nil {
			t.Fatalf("submit %d failed: %v\n%s", i, err, out)
		}
		compact := strings.Map(func(r rune) rune {
			if r == ' ' || r == '\n' || r == '\t' || r == '\r' {
				return -1
			}
			return r
		}, string(out))
		if idx := strings.Index(compact, `"task_id":"`); idx >= 0 {
			rest := compact[idx+len(`"task_id":"`):]
			if end := strings.Index(rest, `"`); end >= 0 {
				ids = append(ids, rest[:end])
			}
		}
	}
	if len(ids) != n {
		t.Fatalf("expected %d submitted tasks, got %d", n, len(ids))
	}
	return ids
}

// N>1 in a directory that cannot provide worktree isolation must be a hard
// usage error — exit 2, ratified wording, and no session row may exist.
func TestWorkerConcurrencyRequiresWorktreeIsolation(t *testing.T) {
	_, run, dbPath := workerConcurrencyEnv(t)
	plainDir := t.TempDir() // not a git repo

	cmd := run(plainDir, "worker", "--once=false", "--concurrency", "2", "--json")
	out, err := cmd.CombinedOutput()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		}
	}
	if exitCode != 2 {
		t.Fatalf("expected usage exit code 2, got %d (%s)", exitCode, out)
	}
	if !strings.Contains(envelopeMessage(t, out), "concurrency>1 requires worktree isolation") {
		t.Fatalf("expected ratified hard-gate message, got: %s", out)
	}
	var rows int
	db, derr := sql.Open("sqlite", pathutil.SQLiteURI(dbPath, "mode=ro"))
	if derr != nil {
		t.Fatalf("open control plane: %v", derr)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&rows); err != nil {
		t.Fatalf("query sessions: %v", err)
	}
	if rows != 0 {
		t.Fatalf("no session row may exist when the gate rejects, got %d", rows)
	}
}

// --concurrency N>1 is meaningless in --once mode: hard usage error instead
// of silently ignoring the flag.
func TestWorkerConcurrencyOnceIsUsageError(t *testing.T) {
	_, run, _ := workerConcurrencyEnv(t)
	repoDir := initGitRepo(t)

	cmd := run(repoDir, "worker", "--once", "--concurrency", "2", "--json")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected usage error for --once with --concurrency, got success: %s", out)
	}
	if !strings.Contains(envelopeMessage(t, out), "--once=false") {
		t.Fatalf("expected remediation hint pointing at --once=false, got: %s", out)
	}
}

// --concurrency < 1 is rejected at the CLI instead of silently meaning 1.
func TestWorkerConcurrencyBelowOneIsUsageError(t *testing.T) {
	_, run, _ := workerConcurrencyEnv(t)
	repoDir := initGitRepo(t)

	cmd := run(repoDir, "worker", "--once=false", "--concurrency", "0", "--json")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected usage error for --concurrency 0, got success: %s", out)
	}
	if !strings.Contains(envelopeMessage(t, out), "--concurrency must be >= 1") {
		t.Fatalf("expected >= 1 validation message, got: %s", out)
	}
}

// The happy path: a git checkout, 3 queued tasks, 2 concurrent workers —
// everything drains, the session is registered and finished, and every task
// reaches a completed state.
func TestWorkerConcurrentDrainE2E(t *testing.T) {
	binPath, run, dbPath := workerConcurrencyEnv(t)
	repoDir := initGitRepo(t)
	taskIDs := submitTasks(t, binPath, run, "conc-e2e", 3)

	cmd := run(repoDir, "worker", "--once=false", "--concurrency", "2", "--json")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("concurrent drain failed: %v\n%s", err, out)
	}
	stdout := string(out)
	if !strings.Contains(stdout, `"worker_status"`) || !strings.Contains(stdout, `"drained"`) {
		t.Fatalf("expected drained status envelope, got: %s", stdout)
	}
	for _, id := range taskIDs {
		if !strings.Contains(stdout, id) {
			t.Fatalf("drain output missing task %s:\n%s", id, stdout)
		}
		gout, gerr := run("", "get", id, "--json").CombinedOutput()
		if gerr != nil || !strings.Contains(string(gout), "WORKER_COMPLETED") {
			t.Fatalf("task %s not completed: err=%v\n%s", id, gerr, gout)
		}
	}

	// Session provenance (#393): one drain row + one row per attempt, all
	// finished dead; attempt rows carry their private worktree path so the
	// #401 reaper can sweep a SIGKILLed drain (crash-recovery contract).
	db, derr := sql.Open("sqlite", pathutil.SQLiteURI(dbPath, "mode=ro"))
	if derr != nil {
		t.Fatalf("open control plane: %v", derr)
	}
	defer db.Close()
	var sessions int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE status = 'dead' AND mode = 'worktree'`).Scan(&sessions); err != nil {
		t.Fatalf("query sessions: %v", err)
	}
	if sessions != 3 { // 1 drain + 2 attempts (concurrency 2, 3 tasks)
		t.Fatalf("expected 3 finished session rows (drain + 2 attempts), got %d", sessions)
	}
	var unpathed int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE status = 'dead' AND mode = 'worktree' AND (worktree_path IS NULL OR worktree_path = '') AND id LIKE 'worker-%'`).Scan(&unpathed); err != nil {
		t.Fatalf("query attempt rows: %v", err)
	}
	if unpathed != 0 {
		t.Fatalf("attempt rows must carry their worktree path for the reaper, got %d without", unpathed)
	}
}

// Default N=1 keeps today's serial drain behavior (same envelopes, same
// exit contract).
func TestWorkerDefaultDrainUnchanged(t *testing.T) {
	binPath, run, _ := workerConcurrencyEnv(t)
	repoDir := initGitRepo(t)
	ids := submitTasks(t, binPath, run, "serial-drain", 1)

	cmd := run(repoDir, "worker", "--once=false", "--json")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("serial drain failed: %v\n%s", err, out)
	}
	stdout := string(out)
	if !strings.Contains(stdout, "worker_task") || !strings.Contains(stdout, ids[0]) {
		t.Fatalf("expected worker_task envelope for %s, got: %s", ids[0], stdout)
	}
	if !strings.Contains(stdout, `"drained"`) {
		t.Fatalf("expected drained envelope, got: %s", stdout)
	}
}

// After the concurrent drain, pool worktrees are released (no leftover
// checkout dirs or branches). Windows is skipped for the filesystem
// assertion due to handle-sharing lag documented in #400/#401.
func TestWorkerConcurrentDrainReleasesWorktrees(t *testing.T) {
	binPath, run, _ := workerConcurrencyEnv(t)
	repoDir := initGitRepo(t)
	submitTasks(t, binPath, run, "wt-release", 2)

	cmd := run(repoDir, "worker", "--once=false", "--concurrency", "2", "--json")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("concurrent drain failed: %v\n%s", err, out)
	}

	if runtime.GOOS == "windows" {
		t.Skip("worktree removal assertion skipped on windows (handle-sharing lag, #400)")
	}
	out, err := exec.Command("git", "-C", repoDir, "worktree", "list").CombinedOutput()
	if err != nil {
		t.Fatalf("git worktree list: %v (%s)", err, out)
	}
	// Only the main working tree should remain.
	if n := strings.Count(string(out), "\n"); n > 1 {
		t.Fatalf("expected only the main worktree to remain, got:\n%s", out)
	}

	// All sess/worker-* branches must also be deleted (#617 Criterion 1)
	branches, berr := exec.Command("git", "-C", repoDir, "branch", "--list", "sess/worker-*").CombinedOutput()
	if berr != nil {
		t.Fatalf("git branch list: %v (%s)", berr, branches)
	}
	if strings.TrimSpace(string(branches)) != "" {
		t.Fatalf("expected no sess/worker-* branches to remain, got:\n%s", branches)
	}
}

// TestPoolIsolationCleanup verifies that poolIsolation.Cleanup marks all live attempt
// rows dead, cleans up all session pool worktrees, and deletes all sess/worker-* branches
// upon worker pool exit (#617 Criterion 1).
func TestPoolIsolationCleanup(t *testing.T) {
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	store, err := controlplane.NewControlPlane(dbPath, nil)
	if err != nil {
		t.Fatalf("open control plane: %v", err)
	}
	defer store.Close()

	repoDir := initGitRepo(t)
	pool, err := orchestrator.NewPool(orchestrator.PoolOptions{
		Repo:   repoDir,
		Root:   filepath.Join(tempDir, "worktrees"),
		Prefix: "sess",
	})
	if err != nil {
		t.Fatalf("new pool: %v", err)
	}

	var outMu sync.Mutex
	var warnings []string
	iso := &poolIsolation{
		pool:  pool,
		store: store,
		outMu: &outMu,
		warn: func(msg string) {
			outMu.Lock()
			warnings = append(warnings, msg)
			outMu.Unlock()
		},
	}

	ctx := context.Background()
	wtPath1, _, err := iso.Acquire(ctx, "w1")
	if err != nil {
		t.Fatalf("acquire w1: %v", err)
	}
	wtPath2, _, err := iso.Acquire(ctx, "w2")
	if err != nil {
		t.Fatalf("acquire w2: %v", err)
	}

	// Verify worktrees and branches exist
	if _, err := os.Stat(wtPath1); os.IsNotExist(err) {
		t.Fatalf("expected wtPath1 to exist: %s", wtPath1)
	}
	if _, err := os.Stat(wtPath2); os.IsNotExist(err) {
		t.Fatalf("expected wtPath2 to exist: %s", wtPath2)
	}
	out, err := exec.Command("git", "-C", repoDir, "branch", "--list", "sess/worker-*").CombinedOutput()
	if err != nil {
		t.Fatalf("git branch list: %v (%s)", err, out)
	}
	if strings.Count(strings.TrimSpace(string(out)), "\n")+1 < 2 {
		t.Fatalf("expected at least 2 sess/worker-* branches before cleanup, got:\n%s", out)
	}

	// Verify session rows are registered as active
	iso.mu.Lock()
	activeRows := len(iso.rows)
	iso.mu.Unlock()
	if activeRows != 2 {
		t.Fatalf("expected 2 active attempt rows, got %d", activeRows)
	}

	// Execute Cleanup (e.g. on exit)
	iso.Cleanup(ctx)

	// 1. Worktrees removed from disk
	if _, err := os.Stat(wtPath1); !os.IsNotExist(err) {
		t.Fatalf("expected wtPath1 to be removed, but still exists: %s", wtPath1)
	}
	if _, err := os.Stat(wtPath2); !os.IsNotExist(err) {
		t.Fatalf("expected wtPath2 to be removed, but still exists: %s", wtPath2)
	}

	// 2. All sess/worker-* branches deleted
	out, err = exec.Command("git", "-C", repoDir, "branch", "--list", "sess/worker-*").CombinedOutput()
	if err != nil {
		t.Fatalf("git branch list after cleanup: %v (%s)", err, out)
	}
	if strings.TrimSpace(string(out)) != "" {
		t.Fatalf("expected all sess/worker-* branches deleted, got:\n%s", out)
	}

	// 3. All attempt session rows marked dead
	var liveSessions int
	db, derr := sql.Open("sqlite", pathutil.SQLiteURI(dbPath, "mode=ro"))
	if derr != nil {
		t.Fatalf("open db: %v", derr)
	}
	defer db.Close()
	if err := db.QueryRow(`SELECT COUNT(*) FROM sessions WHERE status != 'dead'`).Scan(&liveSessions); err != nil {
		t.Fatalf("query live sessions: %v", err)
	}
	if liveSessions != 0 {
		t.Fatalf("expected 0 live sessions, got %d", liveSessions)
	}

	// 4. Calling Cleanup again is idempotent
	iso.Cleanup(ctx)
}
