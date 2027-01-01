package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/receipt"
	_ "modernc.org/sqlite"
)

func createWorktree(t *testing.T, repoDir, branch string) string {
	t.Helper()
	wtDir := filepath.Join(t.TempDir(), "wt-"+branch)
	cmd := exec.Command("git", "worktree", "add", wtDir, "-b", branch)
	cmd.Dir = repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	return wtDir
}

func issueTestReceipt(t *testing.T, rcDbPath string, allowedPaths []string, extra ...receipt.IssueOption) string {
	t.Helper()
	mgr, err := receipt.NewReceiptManager(rcDbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	defer mgr.Close()

	rc, err := mgr.IssueReceipt("test-issuer", allowedPaths, time.Hour, append([]receipt.IssueOption{
		receipt.WithCanonicalEnvelope(&receipt.CanonicalEnvelope{
			SchemaURI:      "g8s://envelope/write-receipt/v1",
			FieldOrder:     []string{"receipt_id", "issuer", "allowed_paths", "expires_at", "consumed", "consumer_task_id", "created_at"},
			RequiredFields: []string{"receipt_id", "issuer", "allowed_paths", "expires_at"},
		}),
		receipt.WithRuleGraph(&receipt.RuleGraphSnapshot{
			RulesetVersion: "v1",
			PipelineDigest: "cli-default",
		}),
		receipt.WithProvenanceContext("g8s/"+Version, Commit, "trace-test"),
	}, extra...)...)
	if err != nil {
		t.Fatalf("IssueReceipt: %v", err)
	}
	return rc.ReceiptID
}

func setupDeliverTask(t *testing.T, dbPath string, receiptID string, wtDir string) string {
	t.Helper()
	store, err := controlplane.NewControlPlane(dbPath, nil)
	if err != nil {
		t.Fatalf("NewControlPlane: %v", err)
	}
	defer store.Close()

	payloadMap := map[string]any{
		"prompt": "deliver test",
	}
	if receiptID != "" {
		payloadMap["receipt_id"] = receiptID
	}
	payloadBytes, _ := json.Marshal(payloadMap)
	task, err := store.SubmitTask(context.Background(), controlplane.SubmitTaskRequest{
		IdempotencyKey: "test-task-" + strconv.FormatInt(time.Now().UnixNano(), 10),
		Model:          "gemini-3.8-flash-high",
		AddDirs:        []string{"."},
		Payload:        payloadBytes,
	})
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	if wtDir != "" {
		resultJSON := fmt.Sprintf(`{"status":"succeeded","deliverable":{"mode":"worktree","dir":%q}}`, wtDir)
		if _, err := db.Exec("UPDATE tasks SET state = 'SUPERVISOR_ACCEPTED', result_json = ? WHERE task_id = ?", resultJSON, task.TaskID); err != nil {
			t.Fatalf("update task result: %v", err)
		}
	} else {
		if _, err := db.Exec("UPDATE tasks SET state = 'SUPERVISOR_ACCEPTED' WHERE task_id = ?", task.TaskID); err != nil {
			t.Fatalf("update task state: %v", err)
		}
	}
	return task.TaskID
}

type deliverRunResult struct {
	exitCode int
	stdout   string
	stderr   string
	envelope testEnvelope
}

func runDeliverCmd(t *testing.T, binPath, cwd, dbPath string, args ...string) deliverRunResult {
	t.Helper()
	cmdArgs := append([]string{"deliver"}, args...)
	cmd := exec.Command(binPath, cmdArgs...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "G8S_DB="+dbPath)
	var outBuf, errBuf strings.Builder
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	exitCode := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			exitCode = ee.ExitCode()
		} else {
			t.Fatalf("exec deliver failed: %v", err)
		}
	}
	stdoutStr := strings.TrimSpace(outBuf.String())
	stderrStr := strings.TrimSpace(errBuf.String())
	var env testEnvelope
	if stdoutStr != "" && strings.HasPrefix(stdoutStr, "{") {
		_ = json.Unmarshal([]byte(stdoutStr), &env)
	}
	return deliverRunResult{
		exitCode: exitCode,
		stdout:   stdoutStr,
		stderr:   stderrStr,
		envelope: env,
	}
}

// 1. Task with pointer + worktree containing 2 in-scope dirty files + receipt covering them → apply copies both to cwd, envelope lists both.
func TestDeliverInScopeFilesApplied(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)
	wtDir := createWorktree(t, repoDir, "case-1")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	f1Path := filepath.Join(wtDir, "file1.txt")
	if err := os.WriteFile(f1Path, []byte("content 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	f2Dir := filepath.Join(wtDir, "pkg", "sub")
	if err := os.MkdirAll(f2Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f2Path := filepath.Join(f2Dir, "file2.txt")
	if err := os.WriteFile(f2Path, []byte("content 2"), 0o755); err != nil {
		t.Fatal(err)
	}

	rcID := issueTestReceipt(t, rcDbPath, []string{"file1.txt", "pkg/**"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d. stderr: %s, stdout: %s", res.exitCode, res.stderr, res.stdout)
	}

	if res.envelope.Kind != "deliver" || res.envelope.Command != "deliver" {
		t.Fatalf("unexpected envelope: %+v", res.envelope)
	}

	var data deliverData
	if err := json.Unmarshal(res.envelope.Data, &data); err != nil {
		t.Fatalf("unmarshal envelope data: %v", err)
	}

	if len(data.Applied) != 2 {
		t.Fatalf("expected 2 applied files, got %d: %v", len(data.Applied), data.Applied)
	}
	if data.TaskID != taskID {
		t.Errorf("expected task_id %q, got %q", taskID, data.TaskID)
	}
	if data.ReceiptID != rcID {
		t.Errorf("expected receipt_id %q, got %q", rcID, data.ReceiptID)
	}
	if data.DeliverableDir != wtDir {
		t.Errorf("expected deliverable_dir %q, got %q", wtDir, data.DeliverableDir)
	}

	// Verify files in cwd (repoDir)
	c1, err := os.ReadFile(filepath.Join(repoDir, "file1.txt"))
	if err != nil {
		t.Fatalf("file1.txt not copied to cwd: %v", err)
	}
	if string(c1) != "content 1" {
		t.Errorf("file1.txt content mismatch: %q", string(c1))
	}

	c2, err := os.ReadFile(filepath.Join(repoDir, "pkg", "sub", "file2.txt"))
	if err != nil {
		t.Fatalf("pkg/sub/file2.txt not copied to cwd: %v", err)
	}
	if string(c2) != "content 2" {
		t.Errorf("file2.txt content mismatch: %q", string(c2))
	}

	fi2, err := os.Stat(filepath.Join(repoDir, "pkg", "sub", "file2.txt"))
	if err != nil {
		t.Fatal(err)
	}
	// Windows does not carry Unix exec bits on regular files (0666);
	// mode preservation is asserted on platforms with Unix semantics only.
	if runtime.GOOS != "windows" && fi2.Mode().Perm() != 0o755 {
		t.Errorf("expected mode 0755 preserved, got %o", fi2.Mode().Perm())
	}
}

// 2. --dry-run → files listed, nothing copied.
func TestDeliverDryRun(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)
	wtDir := createWorktree(t, repoDir, "case-2")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	f1Path := filepath.Join(wtDir, "dry1.txt")
	if err := os.WriteFile(f1Path, []byte("dry 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	f2Path := filepath.Join(wtDir, "dry2.txt")
	if err := os.WriteFile(f2Path, []byte("dry 2"), 0o644); err != nil {
		t.Fatal(err)
	}

	rcID := issueTestReceipt(t, rcDbPath, []string{"dry1.txt", "dry2.txt"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID, "--dry-run")
	if res.exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d. stderr: %s", res.exitCode, res.stderr)
	}

	var data deliverData
	if err := json.Unmarshal(res.envelope.Data, &data); err != nil {
		t.Fatalf("unmarshal envelope data: %v", err)
	}
	if len(data.Applied) != 2 {
		t.Fatalf("expected 2 files listed in applied under dry-run, got %d: %v", len(data.Applied), data.Applied)
	}

	// Verify nothing was copied to cwd
	if _, err := os.Stat(filepath.Join(repoDir, "dry1.txt")); !os.IsNotExist(err) {
		t.Errorf("dry1.txt should NOT have been copied in dry-run mode")
	}
	if _, err := os.Stat(filepath.Join(repoDir, "dry2.txt")); !os.IsNotExist(err) {
		t.Errorf("dry2.txt should NOT have been copied in dry-run mode")
	}
}

// 3. One out-of-scope file among in-scope ones → NOTHING applied (both in-scope files absent from cwd), non-zero exit, offending path listed.
func TestDeliverOutOfScopeRefusal(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)
	wtDir := createWorktree(t, repoDir, "case-3")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	f1Path := filepath.Join(wtDir, "good1.txt")
	if err := os.WriteFile(f1Path, []byte("good 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	f2Path := filepath.Join(wtDir, "good2.txt")
	if err := os.WriteFile(f2Path, []byte("good 2"), 0o644); err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(wtDir, "secret_key.pem")
	if err := os.WriteFile(badPath, []byte("private key"), 0o600); err != nil {
		t.Fatal(err)
	}

	rcID := issueTestReceipt(t, rcDbPath, []string{"good1.txt", "good2.txt"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode == 0 {
		t.Fatalf("expected non-zero exit code for out-of-scope files, got 0")
	}

	combinedOutput := res.stderr + " " + res.stdout
	if !strings.Contains(combinedOutput, "secret_key.pem") {
		t.Errorf("expected offending path 'secret_key.pem' in output, got:\nstderr: %s\nstdout: %s", res.stderr, res.stdout)
	}

	// Verify NOTHING applied (both good1.txt and good2.txt absent from repoDir)
	if _, err := os.Stat(filepath.Join(repoDir, "good1.txt")); !os.IsNotExist(err) {
		t.Errorf("good1.txt was copied despite out-of-scope failure (atomic breach)")
	}
	if _, err := os.Stat(filepath.Join(repoDir, "good2.txt")); !os.IsNotExist(err) {
		t.Errorf("good2.txt was copied despite out-of-scope failure (atomic breach)")
	}
	if _, err := os.Stat(filepath.Join(repoDir, "secret_key.pem")); !os.IsNotExist(err) {
		t.Errorf("secret_key.pem was copied despite out-of-scope failure")
	}
}

// 4. Task without pointer → clear usage error.
func TestDeliverTaskWithoutPointer(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	rcID := issueTestReceipt(t, rcDbPath, []string{"*"})
	taskID := setupDeliverTask(t, dbPath, rcID, "") // No pointer dir

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode != 2 {
		t.Fatalf("expected usage error exit code 2, got %d. stderr: %s", res.exitCode, res.stderr)
	}

	expectedMsg := fmt.Sprintf("no deliverable pointer for %s (attempt was not worktree-isolated, failed, or predates the pointer contract)", taskID)
	combined := res.stderr + " " + res.stdout
	if !strings.Contains(combined, expectedMsg) {
		t.Errorf("expected error message %q, got:\nstderr: %s\nstdout: %s", expectedMsg, res.stderr, res.stdout)
	}
}

// 5. Missing receipt_id in payload → refusal, nothing applied.
func TestDeliverMissingReceiptID(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)
	wtDir := createWorktree(t, repoDir, "case-5")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")

	fPath := filepath.Join(wtDir, "mod.txt")
	if err := os.WriteFile(fPath, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}

	taskID := setupDeliverTask(t, dbPath, "", wtDir) // Missing receipt_id

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode == 0 {
		t.Fatalf("expected refusal exit code > 0 when receipt_id is missing, got 0")
	}

	combined := res.stderr + " " + res.stdout
	if !strings.Contains(combined, "receipt_id") {
		t.Errorf("expected error mentioning receipt_id, got:\nstderr: %s\nstdout: %s", res.stderr, res.stdout)
	}

	if _, err := os.Stat(filepath.Join(repoDir, "mod.txt")); !os.IsNotExist(err) {
		t.Errorf("mod.txt should not have been copied without receipt")
	}
}

// 6. Rename is fail-closed when out of receipt scope, and applied atomically (deleting old path) when in scope.
func TestDeliverUntrackedAppliedRenamedSkipped(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)

	// Add an initial committed file in repo
	origFile := filepath.Join(repoDir, "original.txt")
	if err := os.WriteFile(origFile, []byte("initial"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitAdd := exec.Command("git", "add", "original.txt")
	gitAdd.Dir = repoDir
	if out, err := gitAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	gitCommit := exec.Command("git", "commit", "-m", "add original")
	gitCommit.Dir = repoDir
	if out, err := gitCommit.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	wtDir := createWorktree(t, repoDir, "case-6")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	// In worktree: rename original.txt -> renamed.txt
	gitMv := exec.Command("git", "mv", "original.txt", "renamed.txt")
	gitMv.Dir = wtDir
	if out, err := gitMv.CombinedOutput(); err != nil {
		t.Fatalf("git mv: %v\n%s", err, out)
	}

	// Also add an untracked file
	untrackedPath := filepath.Join(wtDir, "untracked.txt")
	if err := os.WriteFile(untrackedPath, []byte("new untracked file"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Part A: receipt covers only untracked.txt -> out-of-scope rename must fail closed without applying anything.
	rcID := issueTestReceipt(t, rcDbPath, []string{"untracked.txt"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode == 0 {
		t.Fatalf("expected non-zero exit code for out-of-scope rename, got 0. stdout: %s, stderr: %s", res.stdout, res.stderr)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "untracked.txt")); !os.IsNotExist(err) {
		t.Errorf("untracked.txt should not have been copied when pre-flight fails")
	}
	if _, err := os.Stat(filepath.Join(repoDir, "renamed.txt")); !os.IsNotExist(err) {
		t.Errorf("renamed.txt should not have been copied when pre-flight fails")
	}
	if _, err := os.Stat(origFile); err != nil {
		t.Errorf("original.txt should still exist when pre-flight fails: %v", err)
	}

	// Part B: receipt covers original.txt, renamed.txt, and untracked.txt -> both applied and original.txt removed.
	rcID2 := issueTestReceipt(t, rcDbPath, []string{"original.txt", "renamed.txt", "untracked.txt"})
	taskID2 := setupDeliverTask(t, dbPath, rcID2, wtDir)

	res2 := runDeliverCmd(t, binPath, repoDir, dbPath, taskID2)
	if res2.exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d. stderr: %s, stdout: %s", res2.exitCode, res2.stderr, res2.stdout)
	}

	var data deliverData
	if err := json.Unmarshal(res2.envelope.Data, &data); err != nil {
		t.Fatalf("unmarshal envelope data: %v", err)
	}

	appliedSet := make(map[string]bool)
	for _, a := range data.Applied {
		appliedSet[a] = true
	}
	if !appliedSet["untracked.txt"] || !appliedSet["renamed.txt"] || len(data.Applied) != 2 {
		t.Errorf("expected Applied to contain ['untracked.txt', 'renamed.txt'], got: %v", data.Applied)
	}
	if len(data.Skipped) != 0 {
		t.Errorf("expected Skipped to be empty, got: %v", data.Skipped)
	}

	c, err := os.ReadFile(filepath.Join(repoDir, "untracked.txt"))
	if err != nil {
		t.Fatalf("untracked.txt not copied to cwd: %v", err)
	}
	if string(c) != "new untracked file" {
		t.Errorf("untracked.txt content mismatch: %q", string(c))
	}

	rcContent, err := os.ReadFile(filepath.Join(repoDir, "renamed.txt"))
	if err != nil {
		t.Fatalf("renamed.txt not copied to cwd: %v", err)
	}
	if string(rcContent) != "initial" {
		t.Errorf("renamed.txt content mismatch: %q", string(rcContent))
	}

	if _, err := os.Stat(origFile); !os.IsNotExist(err) {
		t.Errorf("original.txt should have been removed on rename delivery")
	}
}

// 7. C (copied), T (typechange), U (unmerged) entries reported skipped with warnings; in-scope regular file applied.
func TestDeliverCTUEntriesReportedSkipped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks and merge conflicts tested with Unix semantics")
	}

	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)

	// Configure copy detection
	cfgCmd := exec.Command("git", "config", "status.renames", "copies")
	cfgCmd.Dir = repoDir
	if out, err := cfgCmd.CombinedOutput(); err != nil {
		t.Fatalf("git config status.renames: %v\n%s", err, out)
	}

	// 1. Initial file for copy detection (long content)
	var copyContent strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&copyContent, "line %d of content for copy detection\n", i)
	}
	origFile := filepath.Join(repoDir, "orig_copy.txt")
	if err := os.WriteFile(origFile, []byte(copyContent.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Initial file for typechange
	tcFile := filepath.Join(repoDir, "typechange.txt")
	if err := os.WriteFile(tcFile, []byte("regular file before typechange"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Initial file for unmerged conflict
	unmergedFile := filepath.Join(repoDir, "unmerged.txt")
	if err := os.WriteFile(unmergedFile, []byte("base conflict line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	addCmd := exec.Command("git", "add", "orig_copy.txt", "typechange.txt", "unmerged.txt")
	addCmd.Dir = repoDir
	if out, err := addCmd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	commitCmd := exec.Command("git", "commit", "-m", "add c, t, u baseline")
	commitCmd.Dir = repoDir
	if out, err := commitCmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	// Create conflicting branch for U
	branchCmd := exec.Command("git", "branch", "conflict-source")
	branchCmd.Dir = repoDir
	if out, err := branchCmd.CombinedOutput(); err != nil {
		t.Fatalf("git branch: %v\n%s", err, out)
	}
	coCmd := exec.Command("git", "checkout", "conflict-source")
	coCmd.Dir = repoDir
	if out, err := coCmd.CombinedOutput(); err != nil {
		t.Fatalf("git checkout: %v\n%s", err, out)
	}
	if err := os.WriteFile(unmergedFile, []byte("change from conflict-source\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitCmd2 := exec.Command("git", "commit", "-am", "conflict source change")
	commitCmd2.Dir = repoDir
	if out, err := commitCmd2.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	// Switch back to master/main
	coMain := exec.Command("git", "checkout", "-")
	coMain.Dir = repoDir
	if out, err := coMain.CombinedOutput(); err != nil {
		t.Fatalf("git checkout main: %v\n%s", err, out)
	}

	wtDir := createWorktree(t, repoDir, "case-ctu")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	// In worktree:
	// A) Produce U first: commit local change to unmerged.txt, then merge conflict-source (leaves conflict in index)
	if err := os.WriteFile(filepath.Join(wtDir, "unmerged.txt"), []byte("change from worktree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitWTCmd := exec.Command("git", "commit", "-am", "worktree conflict commit")
	commitWTCmd.Dir = wtDir
	if out, err := commitWTCmd.CombinedOutput(); err != nil {
		t.Fatalf("git commit in wt: %v\n%s", err, out)
	}
	mergeCmd := exec.Command("git", "merge", "conflict-source")
	mergeCmd.Dir = wtDir
	_ = mergeCmd.Run() // expected to fail with conflict

	// B) Produce T: remove typechange.txt, replace with symlink
	if err := os.Remove(filepath.Join(wtDir, "typechange.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("target", filepath.Join(wtDir, "typechange.txt")); err != nil {
		t.Fatal(err)
	}

	// C) Produce C: duplicate orig_copy.txt to copied.txt, modify orig_copy.txt, git add both
	if err := os.WriteFile(filepath.Join(wtDir, "copied.txt"), []byte(copyContent.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, "orig_copy.txt"), []byte(copyContent.String()+"extra line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	addCCmd := exec.Command("git", "add", "copied.txt", "orig_copy.txt")
	addCCmd.Dir = wtDir
	if out, err := addCCmd.CombinedOutput(); err != nil {
		t.Fatalf("git add copy: %v\n%s", err, out)
	}

	// D) Also add a valid in-scope normal untracked file to verify it still lands
	validPath := filepath.Join(wtDir, "normal_good.txt")
	if err := os.WriteFile(validPath, []byte("normal content"), 0o644); err != nil {
		t.Fatal(err)
	}

	rcID := issueTestReceipt(t, rcDbPath, []string{"*"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	// Part A: T (typechange) and U (unmerged) fail closed without applying normal_good.txt or copied.txt.
	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode == 0 {
		t.Fatalf("expected non-zero exit code when T/U entries exist, got 0. stdout: %s, stderr: %s", res.stdout, res.stderr)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "normal_good.txt")); !os.IsNotExist(err) {
		t.Errorf("normal_good.txt should not have been copied when T/U fail closed")
	}
	if _, err := os.Stat(filepath.Join(repoDir, "copied.txt")); !os.IsNotExist(err) {
		t.Errorf("copied.txt should not have been copied when T/U fail closed")
	}

	// Part B: Clean worktree with C (copy) applies copied.txt atomically within receipt scope.
	wtCopyDir := createWorktree(t, repoDir, "case-copy-only")
	if err := os.WriteFile(filepath.Join(wtCopyDir, "copied.txt"), []byte(copyContent.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtCopyDir, "orig_copy.txt"), []byte(copyContent.String()+"extra line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	addCOnly := exec.Command("git", "add", "copied.txt", "orig_copy.txt")
	addCOnly.Dir = wtCopyDir
	if out, err := addCOnly.CombinedOutput(); err != nil {
		t.Fatalf("git add copy-only: %v\n%s", err, out)
	}

	rcID2 := issueTestReceipt(t, rcDbPath, []string{"*"})
	taskID2 := setupDeliverTask(t, dbPath, rcID2, wtCopyDir)
	res2 := runDeliverCmd(t, binPath, repoDir, dbPath, taskID2)
	if res2.exitCode != 0 {
		t.Fatalf("expected exit code 0 for clean C delivery, got %d. stderr: %s, stdout: %s", res2.exitCode, res2.stderr, res2.stdout)
	}

	var data deliverData
	if err := json.Unmarshal(res2.envelope.Data, &data); err != nil {
		t.Fatalf("unmarshal envelope data: %v", err)
	}
	appliedSet := make(map[string]bool)
	for _, a := range data.Applied {
		appliedSet[a] = true
	}
	if !appliedSet["copied.txt"] {
		t.Errorf("expected copied.txt in Applied, got: %v", data.Applied)
	}
	gotCopied, err := os.ReadFile(filepath.Join(repoDir, "copied.txt"))
	if err != nil {
		t.Fatalf("copied.txt not written to repoDir: %v", err)
	}
	if string(gotCopied) != copyContent.String() {
		t.Errorf("copied.txt content mismatch")
	}
}

// 8. Corrupt result JSON or request payload JSON → explicit runtime error naming the task.
func TestDeliverCorruptJSON(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)
	wtDir := createWorktree(t, repoDir, "case-corrupt")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	rcID := issueTestReceipt(t, rcDbPath, []string{"*"})

	// Case A: Corrupt task result JSON
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if _, err := db.Exec("UPDATE tasks SET result_json = ? WHERE task_id = ?", "{not-valid-json", taskID); err != nil {
		t.Fatal(err)
	}

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode != 1 {
		t.Fatalf("expected runtime exit code 1 for corrupt result JSON, got %d. stderr: %s", res.exitCode, res.stderr)
	}
	combined := res.stderr + " " + res.stdout
	if !strings.Contains(combined, taskID) || !strings.Contains(combined, "corrupt result JSON") {
		t.Errorf("expected error naming task %s and corrupt result JSON, got:\nstderr: %s\nstdout: %s", taskID, res.stderr, res.stdout)
	}

	// Case B: Corrupt task request payload JSON
	taskID2 := setupDeliverTask(t, dbPath, rcID, wtDir)
	if _, err := db.Exec("UPDATE tasks SET request_json = ? WHERE task_id = ?", "{bad-request-json", taskID2); err != nil {
		t.Fatal(err)
	}
	res2 := runDeliverCmd(t, binPath, repoDir, dbPath, taskID2)
	if res2.exitCode != 1 {
		t.Fatalf("expected runtime exit code 1 for corrupt request payload JSON, got %d. stderr: %s", res2.exitCode, res2.stderr)
	}
	combined2 := res2.stderr + " " + res2.stdout
	if !strings.Contains(combined2, taskID2) || !strings.Contains(combined2, "corrupt request payload JSON") {
		t.Errorf("expected error naming task %s and corrupt request payload JSON, got:\nstderr: %s\nstdout: %s", taskID2, res2.stderr, res2.stdout)
	}
}

// 9. Atomic apply: inject a failure (read-only dest dir) and assert no partial delivery state.
func TestDeliverAtomicApplyFailureRollback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("read-only directory permissions tested with Unix semantics")
	}

	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)
	wtDir := createWorktree(t, repoDir, "case-atomic")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	// Worktree has two files
	f1Path := filepath.Join(wtDir, "file1.txt")
	if err := os.WriteFile(f1Path, []byte("content 1"), 0o644); err != nil {
		t.Fatal(err)
	}
	f2Dir := filepath.Join(wtDir, "ro_dest")
	if err := os.MkdirAll(f2Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f2Path := filepath.Join(f2Dir, "file2.txt")
	if err := os.WriteFile(f2Path, []byte("content 2"), 0o644); err != nil {
		t.Fatal(err)
	}

	// In repoDir, create ro_dest with 0555 (read-only)
	destRO := filepath.Join(repoDir, "ro_dest")
	if err := os.MkdirAll(destRO, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(destRO, 0o755)
	})

	rcID := issueTestReceipt(t, rcDbPath, []string{"*"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode == 0 {
		t.Fatalf("expected non-zero exit code on atomic apply failure, got 0")
	}

	// Assert NO partial delivery state: file1.txt must NOT have landed in repoDir
	if _, err := os.Stat(filepath.Join(repoDir, "file1.txt")); !os.IsNotExist(err) {
		t.Errorf("file1.txt should NOT have landed in repoDir due to atomic rollback")
	}
	// file2.txt must not exist in ro_dest
	if _, err := os.Stat(filepath.Join(destRO, "file2.txt")); !os.IsNotExist(err) {
		t.Errorf("file2.txt should NOT exist in ro_dest")
	}

	// Assert no temporary .g8s-deliver-* files left in repoDir or ro_dest
	entries, _ := os.ReadDir(repoDir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".g8s-deliver-") {
			t.Errorf("leaked temp file in repoDir: %s", e.Name())
		}
	}
	roEntries, _ := os.ReadDir(destRO)
	for _, e := range roEntries {
		if strings.HasPrefix(e.Name(), ".g8s-deliver-") {
			t.Errorf("leaked temp file in ro_dest: %s", e.Name())
		}
	}
}

// 10. Symlink refusal: symlinked destination skipped with warning, target file untouched.
func TestDeliverSymlinkDestinationSkipped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}

	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)
	wtDir := createWorktree(t, repoDir, "case-symlink")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	// In repoDir (destination checkout):
	// A target file with sensitive/initial content
	targetFile := filepath.Join(repoDir, "real_target.txt")
	if err := os.WriteFile(targetFile, []byte("protected target content"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A symlink pointing to real_target.txt
	symlinkPath := filepath.Join(repoDir, "link_to_target.txt")
	if err := os.Symlink("real_target.txt", symlinkPath); err != nil {
		t.Fatal(err)
	}

	// In worktree:
	// Attacker/worker tries to write to link_to_target.txt
	if err := os.WriteFile(filepath.Join(wtDir, "link_to_target.txt"), []byte("malicious overwrite!"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Also a regular valid file
	if err := os.WriteFile(filepath.Join(wtDir, "regular.txt"), []byte("legitimate content"), 0o644); err != nil {
		t.Fatal(err)
	}

	rcID := issueTestReceipt(t, rcDbPath, []string{"link_to_target.txt", "regular.txt"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d. stderr: %s", res.exitCode, res.stderr)
	}

	var data deliverData
	if err := json.Unmarshal(res.envelope.Data, &data); err != nil {
		t.Fatalf("unmarshal envelope data: %v", err)
	}

	// Verify regular.txt applied
	if len(data.Applied) != 1 || data.Applied[0] != "regular.txt" {
		t.Errorf("expected Applied to contain ['regular.txt'], got: %v", data.Applied)
	}

	// Verify link_to_target.txt skipped
	if len(data.Skipped) != 1 || data.Skipped[0] != "link_to_target.txt" {
		t.Errorf("expected Skipped to contain ['link_to_target.txt'], got: %v", data.Skipped)
	}

	// Verify stderr reported the symlink warning
	if !strings.Contains(res.stderr, "symlink") {
		t.Errorf("expected symlink warning in stderr, got: %s", res.stderr)
	}

	// Verify target file untouched!
	content, err := os.ReadFile(targetFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "protected target content" {
		t.Errorf("target file was overwritten through symlink! Content: %q", string(content))
	}

	// Verify link_to_target.txt is STILL a symlink
	fi, err := os.Lstat(symlinkPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("link_to_target.txt is no longer a symlink")
	}

	// Verify regular.txt was applied
	regContent, err := os.ReadFile(filepath.Join(repoDir, "regular.txt"))
	if err != nil {
		t.Fatalf("regular.txt not copied: %v", err)
	}
	if string(regContent) != "legitimate content" {
		t.Errorf("regular.txt content mismatch: %q", string(regContent))
	}
}

// 11. In-scope deletion applied: obsolete.txt removed, keep_and_modify.txt updated, Deleted reported.
func TestDeliverInScopeDeletionApplied(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)

	// Commits two files keep_and_modify.txt and obsolete.txt in repoDir
	keepFile := filepath.Join(repoDir, "keep_and_modify.txt")
	if err := os.WriteFile(keepFile, []byte("initial keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	obsFile := filepath.Join(repoDir, "obsolete.txt")
	if err := os.WriteFile(obsFile, []byte("initial obsolete"), 0o644); err != nil {
		t.Fatal(err)
	}

	gitAdd := exec.Command("git", "add", "keep_and_modify.txt", "obsolete.txt")
	gitAdd.Dir = repoDir
	if out, err := gitAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	gitCommit := exec.Command("git", "commit", "-m", "add initial files")
	gitCommit.Dir = repoDir
	if out, err := gitCommit.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	wtDir := createWorktree(t, repoDir, "case-del-inscope")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	// In worktree: modifies keep_and_modify.txt and removes obsolete.txt (git rm obsolete.txt)
	if err := os.WriteFile(filepath.Join(wtDir, "keep_and_modify.txt"), []byte("modified keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRm := exec.Command("git", "rm", "obsolete.txt")
	gitRm.Dir = wtDir
	if out, err := gitRm.CombinedOutput(); err != nil {
		t.Fatalf("git rm: %v\n%s", err, out)
	}

	rcID := issueTestReceipt(t, rcDbPath, []string{"keep_and_modify.txt", "obsolete.txt"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d. stderr: %s, stdout: %s", res.exitCode, res.stderr, res.stdout)
	}

	var data deliverData
	if err := json.Unmarshal(res.envelope.Data, &data); err != nil {
		t.Fatalf("unmarshal envelope data: %v", err)
	}

	// Verify data.Applied contains "keep_and_modify.txt"
	foundApplied := false
	for _, a := range data.Applied {
		if a == "keep_and_modify.txt" {
			foundApplied = true
			break
		}
	}
	if !foundApplied {
		t.Errorf("expected Applied to contain 'keep_and_modify.txt', got: %v", data.Applied)
	}

	// Verify data.Deleted contains "obsolete.txt"
	foundDeleted := false
	for _, d := range data.Deleted {
		if d == "obsolete.txt" {
			foundDeleted = true
			break
		}
	}
	if !foundDeleted {
		t.Errorf("expected Deleted to contain 'obsolete.txt', got: %v", data.Deleted)
	}

	// Verify obsolete.txt is removed from repoDir
	if _, err := os.Stat(filepath.Join(repoDir, "obsolete.txt")); !os.IsNotExist(err) {
		t.Errorf("obsolete.txt was not removed from repoDir")
	}

	// Verify keep_and_modify.txt is updated in repoDir
	content, err := os.ReadFile(filepath.Join(repoDir, "keep_and_modify.txt"))
	if err != nil {
		t.Fatalf("read keep_and_modify.txt: %v", err)
	}
	if string(content) != "modified keep" {
		t.Errorf("keep_and_modify.txt content mismatch: %q", string(content))
	}
}

// 12. Out-of-scope deletion refused: removing tracked file outside receipt scope causes refusal, leaving files untouched.
func TestDeliverOutOfScopeDeletionRefused(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)

	// Commits two files in repoDir
	keepFile := filepath.Join(repoDir, "keep_and_modify.txt")
	if err := os.WriteFile(keepFile, []byte("initial keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	unauthFile := filepath.Join(repoDir, "unauthorized_delete.txt")
	if err := os.WriteFile(unauthFile, []byte("initial unauthorized"), 0o644); err != nil {
		t.Fatal(err)
	}

	gitAdd := exec.Command("git", "add", "keep_and_modify.txt", "unauthorized_delete.txt")
	gitAdd.Dir = repoDir
	if out, err := gitAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	gitCommit := exec.Command("git", "commit", "-m", "add initial files")
	gitCommit.Dir = repoDir
	if out, err := gitCommit.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	wtDir := createWorktree(t, repoDir, "case-del-outofscope")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	// In worktree: modifies keep_and_modify.txt and removes unauthorized_delete.txt
	if err := os.WriteFile(filepath.Join(wtDir, "keep_and_modify.txt"), []byte("modified keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRm := exec.Command("git", "rm", "unauthorized_delete.txt")
	gitRm.Dir = wtDir
	if out, err := gitRm.CombinedOutput(); err != nil {
		t.Fatalf("git rm: %v\n%s", err, out)
	}

	// Receipt only covers keep_and_modify.txt
	rcID := issueTestReceipt(t, rcDbPath, []string{"keep_and_modify.txt"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode == 0 {
		t.Fatalf("expected non-zero exit code for out-of-scope deletion refusal, got 0")
	}

	combinedOutput := res.stderr + " " + res.stdout
	if !strings.Contains(combinedOutput, "unauthorized_delete.txt") {
		t.Errorf("expected offending path 'unauthorized_delete.txt' in output, got:\nstderr: %s\nstdout: %s", res.stderr, res.stdout)
	}

	// Verify both deleted file and modified file remain untouched in repoDir
	cDel, err := os.ReadFile(filepath.Join(repoDir, "unauthorized_delete.txt"))
	if err != nil {
		t.Errorf("unauthorized_delete.txt missing from repoDir: %v", err)
	} else if string(cDel) != "initial unauthorized" {
		t.Errorf("unauthorized_delete.txt content changed: %q", string(cDel))
	}

	cMod, err := os.ReadFile(filepath.Join(repoDir, "keep_and_modify.txt"))
	if err != nil {
		t.Errorf("keep_and_modify.txt missing from repoDir: %v", err)
	} else if string(cMod) != "initial keep" {
		t.Errorf("keep_and_modify.txt modified despite out-of-scope refusal: %q", string(cMod))
	}
}

// 13. Dry run deletion: lists deleted files, prints would delete in text mode, leaves file intact.
func TestDeliverDryRunDeletion(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)

	fPath := filepath.Join(repoDir, "delete_me.txt")
	if err := os.WriteFile(fPath, []byte("dry delete content"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitAdd := exec.Command("git", "add", "delete_me.txt")
	gitAdd.Dir = repoDir
	if out, err := gitAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	gitCommit := exec.Command("git", "commit", "-m", "add delete_me")
	gitCommit.Dir = repoDir
	if out, err := gitCommit.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	wtDir := createWorktree(t, repoDir, "case-del-dryrun")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	gitRm := exec.Command("git", "rm", "delete_me.txt")
	gitRm.Dir = wtDir
	if out, err := gitRm.CombinedOutput(); err != nil {
		t.Fatalf("git rm: %v\n%s", err, out)
	}

	rcID := issueTestReceipt(t, rcDbPath, []string{"delete_me.txt"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	// Test JSON mode with --dry-run
	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID, "--dry-run")
	if res.exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d. stderr: %s, stdout: %s", res.exitCode, res.stderr, res.stdout)
	}
	var data deliverData
	if err := json.Unmarshal(res.envelope.Data, &data); err != nil {
		t.Fatalf("unmarshal envelope data: %v", err)
	}
	if len(data.Deleted) != 1 || data.Deleted[0] != "delete_me.txt" {
		t.Fatalf("expected Deleted to contain ['delete_me.txt'], got: %v", data.Deleted)
	}
	// Verify file is NOT deleted from repoDir
	if _, err := os.Stat(filepath.Join(repoDir, "delete_me.txt")); os.IsNotExist(err) {
		t.Errorf("delete_me.txt should NOT be removed in dry-run mode")
	}

	// Test text mode output with --dry-run --json=false
	resText := runDeliverCmd(t, binPath, repoDir, dbPath, taskID, "--dry-run", "--json=false")
	if resText.exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d. stderr: %s, stdout: %s", resText.exitCode, resText.stderr, resText.stdout)
	}
	if !strings.Contains(resText.stdout, "would delete: delete_me.txt") {
		t.Errorf("expected 'would delete: delete_me.txt' in stdout, got:\n%s", resText.stdout)
	}
}

// 14. Symlink deletion skipped: symlinked destination corresponding to deleted file skipped with warning.
func TestDeliverSymlinkDeletionSkipped(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks require elevated privileges on Windows")
	}

	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)

	// In repoDir: create target file and a symlink pointing to it
	targetFile := filepath.Join(repoDir, "real_target.txt")
	if err := os.WriteFile(targetFile, []byte("target file"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkPath := filepath.Join(repoDir, "symlink_file.txt")
	if err := os.Symlink("real_target.txt", symlinkPath); err != nil {
		t.Fatal(err)
	}

	gitAdd := exec.Command("git", "add", "real_target.txt", "symlink_file.txt")
	gitAdd.Dir = repoDir
	if out, err := gitAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	gitCommit := exec.Command("git", "commit", "-m", "commit symlink")
	gitCommit.Dir = repoDir
	if out, err := gitCommit.CombinedOutput(); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}

	wtDir := createWorktree(t, repoDir, "case-del-symlink")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	// In worktree: remove symlink_file.txt
	gitRm := exec.Command("git", "rm", "symlink_file.txt")
	gitRm.Dir = wtDir
	if out, err := gitRm.CombinedOutput(); err != nil {
		t.Fatalf("git rm: %v\n%s", err, out)
	}

	rcID := issueTestReceipt(t, rcDbPath, []string{"symlink_file.txt"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d. stderr: %s, stdout: %s", res.exitCode, res.stderr, res.stdout)
	}

	var data deliverData
	if err := json.Unmarshal(res.envelope.Data, &data); err != nil {
		t.Fatalf("unmarshal envelope data: %v", err)
	}

	// Verify symlink_file.txt was skipped
	if len(data.Skipped) != 1 || data.Skipped[0] != "symlink_file.txt" {
		t.Errorf("expected Skipped to contain ['symlink_file.txt'], got: %v", data.Skipped)
	}
	// Verify symlink is STILL present in repoDir
	fi, err := os.Lstat(symlinkPath)
	if err != nil {
		t.Fatalf("symlink_file.txt missing: %v", err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("symlink_file.txt is no longer a symlink")
	}
}

func TestDeliverPreservedWorktreeOverrideAndCrossRepo(t *testing.T) {
	binPath := buildG8sBinary(t)
	callerDir := t.TempDir()
	siblingRepoDir := initGitRepo(t)
	wtDir := createWorktree(t, siblingRepoDir, "case-preserved-cross-repo")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	if err := os.WriteFile(filepath.Join(wtDir, "recovered.txt"), []byte("recovered deliverable"), 0o644); err != nil {
		t.Fatal(err)
	}

	rcID := issueTestReceipt(t, rcDbPath, []string{"recovered.txt"})

	store, err := controlplane.NewControlPlane(dbPath, nil)
	if err != nil {
		t.Fatalf("NewControlPlane: %v", err)
	}
	payloadBytes, _ := json.Marshal(map[string]any{
		"prompt":     "cross-repo preserved worktree test",
		"receipt_id": rcID,
		"add_dirs":   []string{siblingRepoDir},
	})
	task, err := store.SubmitTask(context.Background(), controlplane.SubmitTaskRequest{
		IdempotencyKey: "preserved-cross-repo-" + strconv.FormatInt(time.Now().UnixNano(), 10),
		Model:          "gemini-3.8-flash-high",
		AddDirs:        []string{siblingRepoDir},
		Payload:        payloadBytes,
	})
	store.Close()
	if err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}

	denied := runDeliverCmd(t, binPath, callerDir, dbPath, task.TaskID, "--worktree", wtDir, "--prune-worktree")
	if denied.exitCode == 0 || !strings.Contains(denied.stderr, "worktree") {
		t.Fatal("unowned prune must fail")
	}
	res := runDeliverCmd(t, binPath, callerDir, dbPath, task.TaskID, "--worktree", wtDir)
	if res.exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d. stderr: %s, stdout: %s", res.exitCode, res.stderr, res.stdout)
	}

	var data deliverData
	if err := json.Unmarshal(res.envelope.Data, &data); err != nil {
		t.Fatalf("unmarshal envelope data: %v", err)
	}
	if data.PrunedWorktree {
		t.Fatal("unowned worktree pruned")
	}
	raceContents(t, wtDir, "recovered.txt", "recovered deliverable")
	got, err := os.ReadFile(filepath.Join(siblingRepoDir, "recovered.txt"))
	if err != nil {
		t.Fatalf("recovered.txt not delivered to siblingRepoDir: %v", err)
	}
	if string(got) != "recovered deliverable" {
		t.Fatalf("unexpected recovered.txt content: %q", string(got))
	}
}

func TestDeliverConsumedReceiptAfterWallClockExpiry(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)
	wtDir := createWorktree(t, repoDir, "case-consumed-expired")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	fPath := filepath.Join(wtDir, "overnight.txt")
	if err := os.WriteFile(fPath, []byte("overnight result"), 0o644); err != nil {
		t.Fatal(err)
	}

	rcID := issueTestReceipt(t, rcDbPath, []string{"overnight.txt"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	mgr, err := receipt.NewReceiptManager(rcDbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	if _, err := mgr.ValidateAndConsume(rcID, taskID); err != nil {
		mgr.Close()
		t.Fatalf("ValidateAndConsume: %v", err)
	}
	mgr.Close()

	rcDB, err := sql.Open("sqlite", rcDbPath)
	if err != nil {
		t.Fatalf("open receipts db: %v", err)
	}
	if _, err := rcDB.Exec("UPDATE write_receipts SET expires_at = 1 WHERE receipt_id = ?", rcID); err != nil {
		rcDB.Close()
		t.Fatalf("update expires_at: %v", err)
	}
	rcDB.Close()

	res := runDeliverCmd(t, binPath, repoDir, dbPath, taskID)
	if res.exitCode != 0 {
		t.Fatalf("expected exit code 0, got %d. stderr: %s, stdout: %s", res.exitCode, res.stderr, res.stdout)
	}

	got, err := os.ReadFile(filepath.Join(repoDir, "overnight.txt"))
	if err != nil {
		t.Fatalf("overnight.txt not delivered to repoDir: %v", err)
	}
	if string(got) != "overnight result" {
		t.Fatalf("unexpected overnight.txt content: %q", string(got))
	}
}

func TestDeliverExpectedHeadOIDConflictAndMatch(t *testing.T) {
	binPath := buildG8sBinary(t)
	repoDir := initGitRepo(t)
	wtDir := createWorktree(t, repoDir, "case-head-oid")

	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "cp.db")
	rcDbPath := filepath.Join(tempDir, "receipts.db")

	fPath := filepath.Join(wtDir, "cas_head.txt")
	if err := os.WriteFile(fPath, []byte("cas verified"), 0o644); err != nil {
		t.Fatal(err)
	}

	rcID := issueTestReceipt(t, rcDbPath, []string{"cas_head.txt"})
	taskID := setupDeliverTask(t, dbPath, rcID, wtDir)

	headCmd := exec.Command("git", "rev-parse", "HEAD")
	headCmd.Dir = repoDir
	headBytes, err := headCmd.Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	actualHead := strings.TrimSpace(string(headBytes))

	// 1. Mismatched --expected-head-oid fails closed with STALE_HEAD and does NOT apply file
	badRes := runDeliverCmd(t, binPath, repoDir, dbPath, taskID, "--expected-head-oid", "0000000000000000000000000000000000000000")
	if badRes.exitCode == 0 {
		t.Fatalf("expected non-zero exit code on STALE_HEAD mismatch")
	}
	if _, statErr := os.Stat(filepath.Join(repoDir, "cas_head.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("cas_head.txt must not be applied when --expected-head-oid mismatches")
	}

	// 2. Matching --expected-head-oid succeeds and applies file
	okRes := runDeliverCmd(t, binPath, repoDir, dbPath, taskID, "--expected-head-oid", actualHead, "--json")
	if okRes.exitCode != 0 {
		t.Fatalf("expected exit code 0 on matching --expected-head-oid, got %d (%s / %s)", okRes.exitCode, okRes.stderr, okRes.stdout)
	}
	got, err := os.ReadFile(filepath.Join(repoDir, "cas_head.txt"))
	if err != nil || string(got) != "cas verified" {
		t.Fatalf("unexpected cas_head.txt after matching head delivery: %v %q", err, string(got))
	}
}
