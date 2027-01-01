package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/receipt"
)

// Two stores on one file stand for two processes.
func twoStores(t *testing.T) (a, b *Store, clock *fakeClock) {
	t.Helper()
	clock = newFakeClock()
	a, path := newTestStoreWithClock(t, clock)
	b, err := NewControlPlane(path, clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return a, b, clock
}

// staleOwner runs a task in a, lets its lease end and gives the next attempt to b.
// Both use the same worker name, as two runners with the default name do.
func staleOwner(t *testing.T, a, b *Store, clock *fakeClock) (id string, old, now context.Context) {
	t.Helper()
	ctx := context.Background()
	req := submitReq("race")
	req.MaxAttempts = 3
	task, err := a.SubmitTask(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	take := func(s *Store) context.Context {
		got, err := s.ClaimTask(ctx, "w", 30)
		if err != nil || got == nil || got.TaskID != task.TaskID {
			t.Fatalf("claim: %v %v", got, err)
		}
		if !s.StartTaskContext(ctx, got.TaskID, "w", *got.LeaseToken) {
			t.Fatal("not started")
		}
		return WithLease(ctx, "w", *got.LeaseToken)
	}
	old = take(a)
	clock.Advance(31 * time.Second)
	return task.TaskID, old, take(b)
}

func TestRaceHeartbeatOfAnOldLease(t *testing.T) {
	a, b, clock := twoStores(t)
	id, old, now := staleOwner(t, a, b, clock)
	clock.Advance(10 * time.Second)
	before, _ := b.GetTask(now, id)
	if err := a.RenewHeartbeat(old, id, "w", 600); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("the old runner renewed the lease of the new one: %v", err)
	}
	after, _ := b.GetTask(now, id)
	if *after.LeaseExpiresAt != *before.LeaseExpiresAt {
		t.Error("the lease of the new runner was changed")
	}
	if err := b.RenewHeartbeat(now, id, "w", 600); err != nil {
		t.Errorf("the owner: %v", err)
	}
}

func TestRaceVerdictOfAnOldAttempt(t *testing.T) {
	a, b, clock := twoStores(t)
	id, old, now := staleOwner(t, a, b, clock)
	if err := b.ValidateResult(now, id, ResultValidation{Valid: true}); err != nil {
		t.Fatal(err)
	}
	if err := b.ValidateContract(now, id, ContractValidation{Valid: true}); err != nil {
		t.Fatal(err)
	}
	if err := b.AddErrorCall(now, id, ErrorCallRecord{}); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"result":   a.ValidateResult(old, id, ResultValidation{Valid: false}),
		"contract": a.ValidateContract(old, id, ContractValidation{Valid: false}),
		"history":  a.AddErrorCall(old, id, ErrorCallRecord{}),
	} {
		if !errors.Is(err, ErrLeaseLost) || !strings.Contains(err.Error(), id) {
			t.Errorf("%s of the old attempt: %v", name, err)
		}
	}
	got, _ := b.GetTask(now, id)
	if got.ResultValidation == nil || !got.ResultValidation.Valid || got.ContractValidation == nil || !got.ContractValidation.Valid || len(got.ErrorCallHistory) != 1 {
		t.Errorf("the new attempt carries the verdict of the old one: %+v %+v %d", got.ResultValidation, got.ContractValidation, len(got.ErrorCallHistory))
	}
}

func TestRaceExportStatusOfAnOldAttempt(t *testing.T) {
	a, b, clock := twoStores(t)
	id, _, now := staleOwner(t, a, b, clock)
	if err := b.RecordReceiptExport(WithAttempt(now, 2), id, ReceiptExportStatus{Success: true}); err != nil {
		t.Fatal(err)
	}
	if err := a.RecordReceiptExport(WithAttempt(context.Background(), 1), id, ReceiptExportStatus{Success: false}); !errors.Is(err, ErrLeaseLost) {
		t.Errorf("attempt 1 wrote after attempt 2: %v", err)
	}
	got, _ := b.GetTask(now, id)
	if got.ReceiptExport == nil || !got.ReceiptExport.Success {
		t.Errorf("status lost: %+v", got.ReceiptExport)
	}
	if err := b.RecordReceiptExport(now, "no-such-task", ReceiptExportStatus{}); !errors.Is(err, ErrUnknownTask) {
		t.Errorf("unknown task: %v", err)
	}
}

// The runner dies after it used the receipt and before it stored the result.
func TestRaceReceiptUsedBeforeDeath(t *testing.T) {
	a, b, _ := twoStores(t)
	ctx := context.Background()
	id := issueTestReceipt(t, a)
	if err := a.ConsumeWriteReceipt(ctx, id, "task-1"); err != nil {
		t.Fatal(err)
	}
	if err := b.ConsumeWriteReceipt(ctx, id, "task-1"); err != nil {
		t.Errorf("the next attempt of the same task is refused: %v", err)
	}
	if err := b.ConsumeWriteReceipt(ctx, id, "task-2"); !errors.Is(err, ErrReceiptAlreadyConsumed) {
		t.Errorf("another task used the receipt: %v", err)
	}
}

// Many writers over the size limit, no line is lost while two files can hold them.
func TestRaceSignalRotation(t *testing.T) {
	old := maxSignalFileBytes
	maxSignalFileBytes = 6000
	t.Cleanup(func() { maxSignalFileBytes = old })
	a, path := newTestStore(t)
	stores := []*Store{a}
	for range 3 {
		s, err := NewControlPlane(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		stores = append(stores, s)
	}
	live := filepath.Join(filepath.Dir(path), "signals", "tasks.jsonl")
	var wg sync.WaitGroup
	for n, s := range stores {
		wg.Go(func() {
			for i := range 20 {
				s.appendTaskSignal(strings.Repeat("x", 30)+string(rune('a'+n))+string(rune('a'+i)), StateRunning, StateFailed, time.Now())
			}
		})
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, p := range []string{live, live + ".1"} {
		raw, _ := os.ReadFile(p)
		for line := range strings.Lines(string(raw)) {
			var e taskSignalEvent
			if err := json.Unmarshal([]byte(line), &e); err != nil {
				t.Errorf("torn line %q", line)
			}
			seen[e.TaskID] = true
		}
	}
	if len(seen) != 80 {
		t.Errorf("%d of 80 signals left", len(seen))
	}
	if _, err := os.Stat(live + ".1"); err != nil {
		t.Errorf("never rotated: %v", err)
	}
}

// A has found the file too big, B writes, then A renames. B has to wait,
// or its rotation is followed by that of A and the older file is lost.
func TestRaceTwoRotations(t *testing.T) {
	old := maxSignalFileBytes
	maxSignalFileBytes = 50
	t.Cleanup(func() { maxSignalFileBytes, signalPoint = old, func() {} })
	a, path := newTestStore(t)
	b, err := NewControlPlane(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	a.appendTaskSignal("history", StateRunning, StateFailed, time.Now())
	done, entered := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	signalPoint = func() {
		if first.Swap(true) {
			return // B itself
		}
		go func() {
			defer close(done)
			close(entered)
			b.appendTaskSignal("from-b", StateRunning, StateFailed, time.Now())
		}()
		<-entered
		select {
		case <-done:
			t.Error("B rotated between the check and the rename of A")
		case <-time.After(400 * time.Millisecond):
		}
	}
	a.appendTaskSignal("from-a", StateRunning, StateFailed, time.Now())
	<-done
	live := filepath.Join(filepath.Dir(path), "signals", "tasks.jsonl")
	if raw, _ := os.ReadFile(live); !strings.Contains(string(raw), "from-b") {
		t.Errorf("the last signal is not in the live file: %q", raw)
	}
}

// One process rotates while the other holds its handle.
func TestRaceSignalAfterForeignRotation(t *testing.T) {
	a, path := newTestStore(t)
	live := filepath.Join(filepath.Dir(path), "signals", "tasks.jsonl")
	a.appendTaskSignal("first", StateRunning, StateFailed, time.Now())
	if err := os.Rename(live, live+".1"); err != nil {
		t.Fatalf("a writer that is idle keeps the file open, so nobody can rotate it: %v", err)
	}
	a.appendTaskSignal("second", StateRunning, StateFailed, time.Now())
	if raw, _ := os.ReadFile(live); !strings.Contains(string(raw), "second") {
		t.Errorf("signal is not in the live file: %q", raw)
	}
}

func TestRaceStaleSessionRegistration(t *testing.T) {
	a, b, _ := twoStores(t)
	ctx := context.Background()
	for _, s := range []Session{{ID: "s", Mode: SessionModeInPlace}, {ID: "s", Mode: SessionModeWorktree, WorktreePath: "W"}} {
		if err := b.RegisterSession(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.RegisterSession(ctx, Session{ID: "s", Mode: SessionModeInPlace}); err == nil || !strings.Contains(err.Error(), "W") {
		t.Errorf("a live worktree session was taken back into the shared checkout: %v", err)
	}
	if got, _ := b.GetSession(ctx, "s"); got.Mode != SessionModeWorktree || got.WorktreePath != "W" {
		t.Errorf("registry lost the worktree: %+v", got)
	}
	if err := b.RegisterSession(ctx, Session{ID: "s", Mode: SessionModeWorktree, WorktreePath: "W"}); err != nil {
		t.Errorf("refresh: %v", err)
	}
	if err := b.MarkSessionDead(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	if err := a.RegisterSession(ctx, Session{ID: "s", Mode: SessionModeInPlace}); err != nil {
		t.Errorf("a dead session can start again: %v", err)
	}
}

func TestRaceSupervisorTaskUpdate(t *testing.T) {
	a, b, _ := twoStores(t) // the clock stands still: both updates fall into one tick
	ctx := context.Background()
	if err := a.CreateSupervisorTask(ctx, SupervisorTaskRow{ID: "x", State: "running"}); err != nil {
		t.Fatal(err)
	}
	mine, _ := a.GetSupervisorTask(ctx, "x")
	stale, _ := b.GetSupervisorTask(ctx, "x")
	mine.State, mine.ApproachIdx = "APPROACH_CHANGED", 2
	if err := a.UpdateSupervisorTask(ctx, mine); err != nil {
		t.Fatal(err)
	}
	stale.AttemptIdx = 3
	if err := b.UpdateSupervisorTask(ctx, stale); !errors.Is(err, ErrStaleSupervisorTask) {
		t.Errorf("old copy written over the newer row: %v", err)
	}
	got, _ := a.GetSupervisorTask(ctx, "x")
	if got.ApproachIdx != 2 {
		t.Errorf("lost: %+v", got)
	}
	got.AttemptIdx = 1
	if err := a.UpdateSupervisorTask(ctx, got); err != nil {
		t.Errorf("fresh copy: %v", err)
	}
	if err := a.UpdateSupervisorTask(ctx, SupervisorTaskRow{ID: "nobody", State: "x"}); !errors.Is(err, ErrUnknownSupervisorTask) {
		t.Errorf("unknown: %v", err)
	}
}

func TestRaceMetricsKeepTheReport(t *testing.T) {
	a, b, _ := twoStores(t)
	ctx := context.Background()
	if err := a.CreateSupervisorTask(ctx, SupervisorTaskRow{ID: "x", State: "running"}); err != nil {
		t.Fatal(err)
	}
	row := MetricsRow{EscalationCount: 1, EnvelopeScore: 0.5}
	if err := a.SaveMetrics(ctx, "x", row); err != nil {
		t.Fatal(err)
	}
	if err := b.UpdateFalseEscalationRate(ctx, "x", true); err != nil {
		t.Fatal(err)
	}
	row.EnvelopeScore = 0.9
	if err := a.SaveMetrics(ctx, "x", row); err != nil {
		t.Fatal(err)
	}
	if got, _ := a.GetMetrics(ctx, "x"); got.FalseEscalationRate != 1 || got.EnvelopeScore != 0.9 {
		t.Errorf("the report of the operator is gone: %+v", got)
	}
}

func TestRaceStartOnAnEndedLease(t *testing.T) {
	a, b, clock := twoStores(t)
	ctx := context.Background()
	req := submitReq("late")
	req.MaxAttempts = 2
	if _, err := a.SubmitTask(ctx, req); err != nil {
		t.Fatal(err)
	}
	task, _ := a.ClaimTask(ctx, "a", 30)
	clock.Advance(31 * time.Second)
	if a.StartTaskContext(ctx, task.TaskID, "a", *task.LeaseToken) {
		t.Error("started although the lease had ended")
	}
	if next, err := b.ClaimTask(ctx, "b", 30); err != nil || next == nil {
		t.Errorf("the task is not free for the next one: %v %v", next, err)
	}
}

func TestRaceDecisionIDs(t *testing.T) {
	seen := map[string]bool{}
	for range 5000 {
		id := newDecisionID()
		if seen[id] {
			t.Fatalf("same id twice in one clock tick: %s", id)
		}
		seen[id] = true
	}
}

func issueTestReceipt(t *testing.T, s *Store) string {
	t.Helper()
	for _, key := range []string{"G8S_STATE_DIR", "G8S_MESH_DIR", "HOME", "USERPROFILE"} {
		t.Setenv(key, t.TempDir())
	}
	m, err := s.receiptsManager()
	if err != nil {
		t.Fatal(err)
	}
	fields := []string{"receipt_id", "issuer", "allowed_paths", "expires_at"}
	rc, err := m.IssueReceipt("head", []string{"a.go"}, 5*time.Minute,
		receipt.WithCanonicalEnvelope(&receipt.CanonicalEnvelope{SchemaURI: "g8s://envelope/write-receipt/v1", FieldOrder: fields, RequiredFields: fields}),
		receipt.WithRuleGraph(&receipt.RuleGraphSnapshot{RulesetVersion: "v1", PipelineDigest: "fixture"}))
	if err != nil {
		t.Fatal(err)
	}
	return rc.ReceiptID
}
