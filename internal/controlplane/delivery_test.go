package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/tamld/g8s/internal/receipt"
)

func completedTask(t *testing.T, s *Store, key string) *Task {
	t.Helper()
	ctx := context.Background()
	_ = mustSubmit(t, s, submitReq(key))
	task, _ := mustClaimStart(t, s, "worker-1")
	if err := s.CompleteTask(ctx, task.TaskID, TaskResult{Result: json.RawMessage(`{"done":1}`)}); err != nil {
		t.Fatal(err)
	}
	done, err := s.GetTask(ctx, task.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

func wantDelivered(t *testing.T, s *Store, id, publication string, want bool) {
	t.Helper()
	got, err := s.DeliveryCommitted(context.Background(), id, publication)
	if err != nil || got != want {
		t.Fatalf("delivered as %q = %v, %v; want %v", publication, got, err, want)
	}
}

// The fence and the files stand or fall together.
func TestPublishDeliveryIsUndoneWhenTheFilesFail(t *testing.T) {
	s, _ := newTestStore(t)
	task := completedTask(t, s, "publish")
	ctx, id, full := context.Background(), task.TaskID, errors.New("disk full")
	if err := s.PublishDelivery(ctx, id, "", "head", "one", task, func() error { return full }); !errors.Is(err, full) {
		t.Fatalf("error = %v, want the one of the callback", err)
	}
	wantDelivered(t, s, id, "", false)

	calls := 0
	write := func() error { calls++; return nil }
	if err := s.PublishDelivery(ctx, id, "", "head", "two", task, write); err != nil {
		t.Fatal(err)
	}
	wantDelivered(t, s, id, "two", true)
	wantDelivered(t, s, id, "one", false)
	if err := s.PublishDelivery(ctx, id, "", "head", "three", task, write); !errors.Is(err, ErrTaskAlreadyDelivered) || calls != 1 {
		t.Fatalf("second delivery: %v, files written %d times", err, calls)
	}

	s.ReleaseDeliveryClaim(ctx, " ")
	wantDelivered(t, s, id, "", true)
	s.ReleaseDeliveryClaim(ctx, id)
	wantDelivered(t, s, id, "", false)
}

func TestPublishDeliveryRefusesAnotherAttempt(t *testing.T) {
	s, _ := newTestStore(t)
	task := completedTask(t, s, "publish-stale")
	seen := *task
	seen.Attempts++
	err := s.PublishDelivery(context.Background(), task.TaskID, "", "head", "p", &seen, func() error {
		t.Error("files written for a stale attempt")
		return nil
	})
	if err == nil {
		t.Fatal("a stale attempt was delivered")
	}
	wantDelivered(t, s, task.TaskID, "", false)
	if err := s.PublishDelivery(context.Background(), " ", "", "", "", nil, nil); err == nil {
		t.Fatal("a delivery without a task was accepted")
	}
}

func TestAcceptVerifiedResultNamesAttemptAndDeadline(t *testing.T) {
	s, _ := newTestStore(t)
	task := completedTask(t, s, "verdict")
	ctx := context.Background()
	if err := s.AcceptVerifiedResult(ctx, task.TaskID, "sup", task.Attempts+1, 0); err == nil {
		t.Fatal("the verdict of another attempt was stored")
	}
	if err := s.AcceptVerifiedResult(ctx, task.TaskID, "sup", task.Attempts, 1); !errors.Is(err, receipt.ErrClaimFenceStale) {
		t.Fatalf("after the deadline: %v", err)
	}
	if err := s.AcceptVerifiedResult(ctx, task.TaskID, "sup", task.Attempts, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetTask(ctx, task.TaskID); err != nil || got.State != StateSupervisorAccepted {
		t.Fatalf("state %v, %v", got, err)
	}
}
