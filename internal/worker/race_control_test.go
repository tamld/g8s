package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/controlplane"
)

// The old runner has its snapshot, the new one finishes and exports, then the old one writes.
func TestRaceOldExportAfterNewer(t *testing.T) {
	env := newWorkerEnv(t, nil)
	ctx := context.Background()
	task := submitTask(t, env, "export", 3, nil)
	step := func(result string, retry bool) {
		got, err := env.store.ClaimTask(ctx, "w", 30)
		if err != nil || got == nil {
			t.Fatalf("claim %v %v", got, err)
		}
		if !env.store.StartTaskContext(ctx, got.TaskID, "w", *got.LeaseToken) {
			t.Fatal("start")
		}
		if _, err := env.store.FinishAttempt(got.TaskID, "w", *got.LeaseToken, controlplane.FinishAttemptParams{Result: json.RawMessage(result), Retryable: retry, Success: !retry}); err != nil {
			t.Fatal(err)
		}
	}
	step(`{"ok":false,"n":1}`, true)
	if err := env.store.RequeueResult(ctx, task.TaskID, "sup", "again"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exportPoint = func() {} })
	done := make(chan controlplane.ReceiptExportStatus, 1)
	var first controlplane.ReceiptExportStatus
	exportPoint = func() {
		exportPoint = func() {}
		go func() {
			defer close(done) // a t.Fatal in step must not leave the test waiting
			step(`{"ok":true,"n":2}`, false)
			done <- env.sup.ExportReceiptDetailed(ctx, task.TaskID, "")
		}()
		select {
		case first = <-done:
		case <-time.After(700 * time.Millisecond):
		}
	}
	env.sup.ExportReceiptDetailed(ctx, task.TaskID, "")
	if st, ok := <-done; ok {
		first = st
	}
	if first.Central.Status != controlplane.ExportStatusSucceeded {
		t.Errorf("the newer export did not wait for the older one: %+v", first.Central)
	}
	raw, err := os.ReadFile(filepath.Join(env.sup.evidenceDir, task.TaskID, "receipt.json"))
	var got struct {
		Attempts int `json:"attempts"`
	}
	if err != nil || json.Unmarshal(raw, &got) != nil || got.Attempts != 2 {
		t.Errorf("the evidence of attempt 2 was overwritten: attempts=%d %v", got.Attempts, err)
	}
	if left, _ := filepath.Glob(filepath.Join(env.sup.evidenceDir, task.TaskID, "*.tmp*")); len(left) != 0 {
		t.Errorf("temporary files left: %v", left)
	}
}

// thief gives the task to another lease just before the verdict is stored.
type thief struct {
	*controlplane.Store
	steal func()
	got   error
}

func (c *thief) ValidateResult(ctx context.Context, id string, v controlplane.ResultValidation) error {
	c.steal()
	c.got = c.Store.ValidateResult(ctx, id, v)
	return c.got
}

// The whole run carries its lease down to the store.
func TestRaceRunCarriesItsLease(t *testing.T) {
	env := newWorkerEnv(t, nil)
	task := submitTask(t, env, "lease", 1, nil)
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(env.runDir), "cp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	c := &thief{Store: env.store, steal: func() {
		if _, err := db.Exec("UPDATE tasks SET lease_token=? WHERE task_id=?", "other", task.TaskID); err != nil {
			t.Error(err)
		}
	}}
	env.sup.cp = c
	if _, err := env.sup.RunOnce(context.Background(), RunOptions{WorkerID: "w", LeaseSeconds: 30}); err == nil {
		t.Error("a runner without its lease finished the task")
	}
	if !errors.Is(c.got, controlplane.ErrLeaseLost) {
		t.Errorf("the verdict of the old runner was stored: %v", c.got)
	}
}

// A reader that has the old file open for a moment does not cost the new one.
func TestRacePublishWaitsForAReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.json")
	if err := publishFile(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(60*time.Millisecond, func() { f.Close() })
	if err := publishFile(path, []byte("new")); err != nil {
		t.Errorf("the new content is lost: %v", err)
	}
	if got, _ := os.ReadFile(path); string(got) != "new" {
		t.Errorf("%q", got)
	}
}
