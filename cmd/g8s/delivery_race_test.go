package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/mesh"
	"github.com/tamld/g8s/internal/receipt"
	"github.com/tamld/g8s/internal/verifier"
)

// The only way to pause a command is inside this test executable. The parent
// owns the pipe and can kill the child without running any Go cleanup.
func TestDeliveryChild(t *testing.T) {
	i := 0
	for i < len(os.Args) && os.Args[i] != "--" {
		i++
	}
	if i == len(os.Args) {
		return
	}
	t.Setenv("G8S_DB", os.Getenv("TEST_DB"))
	t.Setenv("G8S_STATE_DIR", filepath.Dir(os.Getenv("TEST_DB")))
	if os.Getenv("TEST_WAIT") == "" {
		verifyWait = 0
	}
	point, args := os.Args[i+1], os.Args[i+2:]
	deliveryPoint = func(at string) {
		if at != point {
			return
		}
		point = ""
		fmt.Println("PAUSED")
		if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
			os.Exit(91)
		}
	}
	if args[0] == "verify" {
		runner := verifier.WithCommandRunner(func(context.Context, string, ...string) ([]byte, []byte, int, error) {
			return []byte("ok"), nil, 0, nil
		})
		os.Exit(runVerifyWithIO(args[1:], os.Stdout, os.Stderr, "", runner))
	}
	runDeliver(args)
}

type raceJob struct{ repo, wt, db, id, rc string }

func raceWrite(t *testing.T, dir, name, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0o644); err != nil {
		t.Fatal(err)
	}
}

func raceSQL(t *testing.T, path, query string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec(query, args...); err != nil {
		t.Fatal(err)
	}
}

func raceSetup(t *testing.T, repo string, fenced bool) raceJob {
	t.Helper()
	state := t.TempDir()
	t.Setenv("G8S_STATE_DIR", state)
	t.Setenv("G8S_MESH_DIR", filepath.Join(state, "mesh"))
	if repo == "" {
		repo = initGitRepo(t)
		if err := os.Mkdir(filepath.Join(repo, ".g8s"), 0o755); err != nil {
			t.Fatal(err)
		}
		raceWrite(t, repo, ".g8s/verifier-classes.yml", `
classes:
  - name: race-check
    status: hard
    founding_catch: "#510"
    priority: 1
    paths: ["a.go"]
    checks:
      - type: go-test
        packages: ["."]
`)
		gitInRepo(t, repo, "add", ".")
		gitInRepo(t, repo, "commit", "-qm", "checks")
	}
	wt := createWorktree(t, repo, filepath.Base(state))
	db := filepath.Join(state, "cp.db")
	var extra []receipt.IssueOption
	paths := []string{"a.go", "b.go", "README.md"}
	if fenced {
		paths = paths[:1]
		ledger, err := mesh.Open(os.Getenv("G8S_MESH_DIR"))
		if err != nil {
			t.Fatal(err)
		}
		ledger.Close()
		end := time.Now().Add(time.Hour).Truncate(time.Second)
		raceSQL(t, filepath.Join(state, "mesh", "ledger.db"), `INSERT INTO nodes VALUES('node','one','[]','');
  INSERT INTO claims(task_id,node_id,incarnation,resource,paths,context_revision,expires_at,state)
  VALUES('lease','node','one','repo','["a.go"]',0,?,'active')`, end.Unix())
		extra = append(extra, receipt.WithClaimBinding(&receipt.ClaimBinding{TaskID: "lease", NodeID: "node", Incarnation: "one", Resource: "repo", Paths: paths, ExpiresAt: end}))
	}
	rc := issueTestReceipt(t, filepath.Join(state, "receipts.db"), paths, extra...)
	id := setupDeliverTask(t, db, rc, wt)
	raceWrite(t, wt, "a.go", "package a")
	return raceJob{repo, wt, db, id, rc}
}

func (j raceJob) verify(t *testing.T) []string {
	raceSQL(t, j.db, `UPDATE tasks SET state='WORKER_COMPLETED', request_json=json_set(request_json,'$.permission','workspace_write') WHERE task_id=?`, j.id)
	return []string{"verify", "--task", j.id, "--json"}
}

func (j raceJob) replaceLease(t *testing.T) {
	raceSQL(t, filepath.Join(filepath.Dir(j.db), "mesh", "ledger.db"), `UPDATE claims SET expires_at=1 WHERE task_id='lease';
 UPDATE nodes SET incarnation='two';
 INSERT INTO claims(task_id,node_id,incarnation,resource,paths,context_revision,expires_at,state)
 VALUES('replacement','node','two','repo','["a.go"]',0,?,'active')`, time.Now().Add(time.Hour).Unix())
}

func (j raceJob) child(t *testing.T, point string, args ...string) func(bool) (string, error) {
	t.Helper()
	if len(args) == 0 {
		args = []string{j.id}
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], append([]string{"-test.run=^TestDeliveryChild$", "--", point}, args...)...)
	cmd.Dir = j.repo
	state := filepath.Dir(j.db)
	cmd.Env = append(os.Environ(), "TEST_DB="+j.db, "G8S_STATE_DIR="+state, "G8S_MESH_DIR="+filepath.Join(state, "mesh"))
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var diag bytes.Buffer
	cmd.Stderr = &diag
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	reader := bufio.NewReader(out)
	if point != "" {
		line, err := reader.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "PAUSED" {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("missed %s: %v %s %s", point, err, line, diag.String())
		}
	}
	return func(kill bool) (string, error) {
		if kill {
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
		} else if point != "" {
			_, _ = in.Write([]byte{1})
		}
		in.Close()
		b, _ := io.ReadAll(reader)
		err := cmd.Wait()
		return string(b) + diag.String(), err
	}
}

func (j raceJob) ok(t *testing.T) {
	t.Helper()
	if out, err := j.child(t, "")(false); err != nil {
		t.Fatalf("delivery failed: %v %s", err, out)
	}
}

func raceRefused(t *testing.T, finish func(bool) (string, error), reason string) {
	t.Helper()
	if out, err := finish(false); err == nil || !strings.Contains(out, reason) {
		t.Fatalf("wanted refusal containing %q, got %v %s", reason, err, out)
	}
}

func raceContents(t *testing.T, dir, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil || string(got) != want {
		t.Fatalf("%s: %q, %v; want %q", name, got, err, want)
	}
}

func TestDeliveryReceiptIsConsumedOnce(t *testing.T) {
	j := raceSetup(t, "", false)
	// Distinct targets allow both commands to pass their workspace locks.
	loser := j
	loser.repo = initGitRepo(t)
	loser.id = setupDeliverTask(t, j.db, j.rc, j.wt)
	finish := loser.child(t, "receipt", loser.id, "--expected-head-oid", strings.TrimSpace(headAt(t, loser.repo)))
	j.ok(t)
	raceRefused(t, finish, "consum")
	if _, err := os.Stat(filepath.Join(loser.repo, "a.go")); !os.IsNotExist(err) {
		t.Fatal("second delivery landed")
	}
	raceRefused(t, loser.child(t, "", loser.id, "--expected-head-oid", strings.TrimSpace(headAt(t, loser.repo))), "consum")
}

func TestDeliveryReceiptRevokedMeanwhile(t *testing.T) {
	j := raceSetup(t, "", true)
	raceWrite(t, j.wt, "outside", "blocked")
	finish := j.child(t, "projection", j.verify(t)...)
	m, err := receipt.NewReceiptManager(filepath.Join(filepath.Dir(j.db), "receipts.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := m.RevokeReceipt(j.rc)
	m.Close()
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	raceRefused(t, finish, "receipt")
	j.notAccepted(t)
}

func (j raceJob) notAccepted(t *testing.T) {
	db, err := sql.Open("sqlite", j.db)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var state string
	if err = db.QueryRow("SELECT state FROM tasks WHERE task_id=?", j.id).Scan(&state); err != nil || state != "WORKER_COMPLETED" {
		t.Fatal(state, err)
	}
}

func TestDeliveryDestinationChanged(t *testing.T) {
	for _, kind := range []string{"commit", "edit", "create", "delete"} {
		t.Run(kind, func(t *testing.T) {
			j := raceSetup(t, "", false)
			if kind == "delete" {
				if err := os.Remove(filepath.Join(j.wt, "README.md")); err != nil {
					t.Fatal(err)
				}
			} else {
				raceWrite(t, j.wt, "README.md", "delivered")
			}
			finish := j.child(t, "staged", j.id, "--expected-head-oid", strings.TrimSpace(headAt(t, j.repo)))
			name := "README.md"
			if kind == "create" {
				name = "a.go"
			}
			raceWrite(t, j.repo, name, "other work")
			if kind == "commit" {
				gitInRepo(t, j.repo, "commit", "-qam", "other work")
			}
			raceRefused(t, finish, "E_CONFLICT")
			raceContents(t, j.repo, name, "other work")
		})
	}
}

func TestDeliveryTwoStateDirectoriesShareTheLock(t *testing.T) {
	j := raceSetup(t, "", false)
	b := raceSetup(t, j.repo, false)
	finish := j.child(t, "head")
	raceRefused(t, b.child(t, ""), "lock")
	if out, err := finish(false); err != nil {
		t.Fatal(out, err)
	}
}

func TestDeliveryForeignWorktreeIsNotPruned(t *testing.T) {
	j := raceSetup(t, "", false)
	b := raceSetup(t, j.repo, false)
	finish := b.child(t, "checks", b.verify(t)...)
	raceRefused(t, j.child(t, "", j.id, "--worktree", b.wt, "--prune-worktree"), "worktree")
	raceContents(t, b.wt, "a.go", "package a")
	if out, err := finish(false); err != nil {
		t.Fatal(out, err)
	}
}

func TestDeliveryAcceptanceNeedsTheLiveClaim(t *testing.T) {
	j := raceSetup(t, "", true)
	finish := j.child(t, "verdict", j.verify(t)...)
	j.replaceLease(t)
	raceRefused(t, finish, "E_CLAIM_FENCE_STALE")
	j.notAccepted(t)
}

func TestDeliveryPublicationNeedsTheLiveClaim(t *testing.T) {
	j := raceSetup(t, "", true)
	finish := j.child(t, "staged")
	j.replaceLease(t)
	raceRefused(t, finish, "E_CLAIM_FENCE_STALE")
	if _, err := os.Stat(filepath.Join(j.repo, "a.go")); !os.IsNotExist(err) {
		t.Fatal("stale delivery landed")
	}
}

func TestDeliveryNobodyReadsAHalfWrittenTree(t *testing.T) {
	j := raceSetup(t, "", false)
	raceWrite(t, j.wt, "b.go", "package b")
	finish := j.child(t, "landed")
	raceContents(t, j.repo, "a.go", "package a")
	if _, err := os.Stat(filepath.Join(j.repo, "b.go")); !os.IsNotExist(err) {
		t.Fatal("not between writes")
	}
	observer := raceSetup(t, j.repo, false)
	args := append(observer.verify(t), "--worktree", j.repo)
	raceRefused(t, observer.child(t, "", args...), "lock")
	observer.notAccepted(t)
	if out, err := finish(false); err != nil {
		t.Fatal(out, err)
	}
}

func TestDeliveryRecoversAfterACrash(t *testing.T) {
	for _, point := range []string{"claimed", "landed", "deleted"} {
		t.Run(point, func(t *testing.T) {
			j := raceSetup(t, "", false)
			raceWrite(t, j.wt, "b.go", "package b")
			if err := os.Remove(filepath.Join(j.wt, "README.md")); err != nil {
				t.Fatal(err)
			}
			_, _ = j.child(t, point)(true) // killed on purpose
			out, err := j.child(t, "")(false)
			if err != nil || !strings.Contains(out, "recovered interrupted delivery") {
				t.Fatalf("retry did not report recovery: %v %s", err, out)
			}
			raceContents(t, j.repo, "a.go", "package a")
			raceContents(t, j.repo, "b.go", "package b")
			if _, err := os.Stat(filepath.Join(j.repo, "README.md")); !os.IsNotExist(err) {
				t.Fatal("deletion lost")
			}
			raceRefused(t, j.child(t, ""), "already delivered")
		})
	}
}

func TestDeliveryHeadMoved(t *testing.T) {
	j := raceSetup(t, "", false)
	finish := j.child(t, "staged", j.id, "--expected-head-oid", strings.TrimSpace(headAt(t, j.repo)))
	gitInRepo(t, j.repo, "commit", "--allow-empty", "-qm", "unrelated")
	raceRefused(t, finish, "STALE_HEAD")
}

func TestDeliveryIdleForeignWorktreeIsNotPruned(t *testing.T) {
	j := raceSetup(t, "", false)
	b := raceSetup(t, j.repo, false)
	raceRefused(t, j.child(t, "", j.id, "--worktree", b.wt, "--prune-worktree"), "no matching accepted worktree")
	raceContents(t, b.wt, "a.go", "package a")
}

func TestDeliveryPruneWaitsForAReader(t *testing.T) {
	j := raceSetup(t, "", false)
	observer := raceSetup(t, j.repo, false)
	finish := observer.child(t, "checks", append(observer.verify(t), "--worktree", j.wt)...)
	raceRefused(t, j.child(t, "", j.id, "--prune-worktree"), "lock")
	raceContents(t, j.wt, "a.go", "package a")
	if out, err := finish(false); err != nil {
		t.Fatal(out, err)
	}
	if out, err := j.child(t, "", j.id, "--prune-worktree")(false); err != nil {
		t.Fatal(out, err)
	}
	if _, err := os.Stat(j.wt); !os.IsNotExist(err) {
		t.Fatal("owned worktree was not pruned")
	}
}

func TestDeliveryVerdictOfAnOldAttempt(t *testing.T) {
	j := raceSetup(t, "", true)
	finish := j.child(t, "verdict", j.verify(t)...)
	raceSQL(t, j.db, "UPDATE tasks SET attempts=attempts+1 WHERE task_id=?", j.id)
	raceRefused(t, finish, "stale attempt")
	j.notAccepted(t)
}

func TestDeliveryLiveClaimDelivers(t *testing.T) {
	j := raceSetup(t, "", true)
	if out, err := j.child(t, "", j.verify(t)...)(false); err != nil {
		t.Fatal(out, err)
	}
	j.ok(t)
	raceContents(t, j.repo, "a.go", "package a")
}

func TestDeliveryCommittedDeliveryIsNotUndone(t *testing.T) {
	j := raceSetup(t, "", false)
	_, _ = j.child(t, "committed")(true) // killed on purpose
	raceRefused(t, j.child(t, ""), "committed=true")
	raceContents(t, j.repo, "a.go", "package a")
}

func TestDeliveryRecoveryKeepsALaterEdit(t *testing.T) {
	j := raceSetup(t, "", false)
	_, _ = j.child(t, "landed")(true) // killed on purpose
	raceWrite(t, j.repo, "a.go", "newer")
	raceRefused(t, j.child(t, ""), "untracked destination")
	raceContents(t, j.repo, "a.go", "newer")
}

func TestDeliveryUnfinishedDeliveryIsNotRead(t *testing.T) {
	j := raceSetup(t, "", false)
	raceWrite(t, j.wt, "b.go", "package b")
	_, _ = j.child(t, "landed")(true) // killed on purpose
	observer := raceSetup(t, j.repo, false)
	raceRefused(t, observer.child(t, "", append(observer.verify(t), "--worktree", j.repo)...), "unfinished delivery")
	observer.notAccepted(t)
	j.ok(t)
}

func TestDeliveryDirtyDestination(t *testing.T) {
	j := raceSetup(t, "", false)
	raceWrite(t, j.wt, "README.md", "replacement")
	raceWrite(t, j.repo, "README.md", "uncommitted")
	raceRefused(t, j.child(t, ""), "dirty destination")
	raceContents(t, j.repo, "README.md", "uncommitted")
}

func TestDeliveryPruneKeepsALaterEdit(t *testing.T) {
	j := raceSetup(t, "", false)
	finish := j.child(t, "staged", j.id, "--prune-worktree")
	raceWrite(t, j.wt, "a.go", "saved after staging")
	if out, err := finish(false); err != nil || !strings.Contains(out, "refused prune") {
		t.Fatal(out, err)
	}
	raceContents(t, j.wt, "a.go", "saved after staging")
}

func TestDeliveryVerdictAfterTheDeadline(t *testing.T) {
	j := raceSetup(t, "", false)
	j.verify(t)
	s, err := controlplane.NewControlPlane(j.db, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	task, err := s.GetTask(t.Context(), j.id)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.AcceptVerifiedResult(t.Context(), j.id, "test", task.Attempts, 1); err == nil {
		t.Fatal("accepted after deadline")
	}
	j.notAccepted(t)
}

func TestDeliveryPublicationAfterTheDeadline(t *testing.T) {
	j := raceSetup(t, "", false)
	p := deliveryPlan{Root: j.repo, Task: j.id, DB: j.db}
	dir := t.TempDir()
	temp := filepath.Join(dir, "stage")
	if err := os.Mkdir(temp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := p.stage(temp, j.wt, strings.TrimSpace(headAt(t, j.repo)), []string{"a.go"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := p.publish(temp, filepath.Join(dir, "live"), 1); err != receipt.ErrClaimFenceStale {
		t.Fatal("published with expired lease", err)
	}
	if _, err := os.Stat(filepath.Join(j.repo, "a.go")); !os.IsNotExist(err) {
		t.Fatal("stale write")
	}
}

func TestVerifyWaitsForAnotherVerify(t *testing.T) {
	a := raceSetup(t, "", false)
	b := raceSetup(t, a.repo, false)
	first := a.child(t, "checks", append(a.verify(t), "--worktree", a.repo)...)
	t.Setenv("TEST_WAIT", "1")
	second := b.child(t, "", append(b.verify(t), "--worktree", a.repo)...)
	time.Sleep(300 * time.Millisecond)
	if out, err := first(false); err != nil {
		t.Fatal(out, err)
	}
	if out, err := second(false); err != nil {
		t.Fatal(out, err)
	}
}

func TestDeliveryNeedsOneDrive(t *testing.T) {
	stage, root := t.TempDir(), t.TempDir()
	if err := checkOneDrive(stage, root); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{stage, root} {
		if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
			t.Fatalf("probe left in %s: %v %v", dir, left, err)
		}
	}
	if err := checkOneDrive(stage, filepath.Join(root, "missing")); err == nil || !strings.Contains(err.Error(), "one drive") {
		t.Fatalf("no reason given: %v", err)
	}
}
