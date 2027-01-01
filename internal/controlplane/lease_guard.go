package controlplane

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"time"
)

// A runner whose lease has ended may still be working when the next attempt
// starts. Its writes name the lease or the attempt, and the database refuses
// them in the same statement that would write.

type (
	leaseKey   struct{}
	attemptKey struct{}
)

type heldLease struct{ owner, token string }

// WithLease binds the writes made with ctx to one lease.
func WithLease(ctx context.Context, owner, token string) context.Context {
	return context.WithValue(ctx, leaseKey{}, heldLease{owner, token})
}

// WithAttempt binds the writes made after the lease was given back to one attempt.
func WithAttempt(ctx context.Context, attempt int) context.Context {
	return context.WithValue(context.WithValue(ctx, leaseKey{}, nil), attemptKey{}, attempt)
}

// fence is the condition on tasks for a write made with ctx. It is empty for
// the operator, who holds no lease.
func fence(ctx context.Context) (where string, args []any) {
	if l, ok := ctx.Value(leaseKey{}).(heldLease); ok {
		where, args = " AND lease_owner = ? AND lease_token = ?", []any{l.owner, l.token}
	}
	if n, ok := ctx.Value(attemptKey{}).(int); ok {
		where, args = where+" AND attempts = ?", append(args, n)
	}
	return where, args
}

// refusedWrite says why a fenced write changed nothing.
func (s *Store) refusedWrite(ctx context.Context, taskID, what string) error {
	t, err := s.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if t == nil {
		return fmt.Errorf("%w: %s", ErrUnknownTask, taskID)
	}
	return fmt.Errorf("%w: %s of task %s refused, another attempt owns it (state %s, attempt %d). See g8s get %s", ErrLeaseLost, what, taskID, t.State, t.Attempts, taskID)
}

// ErrStaleSupervisorTask reports that the row changed after the caller read it.
var ErrStaleSupervisorTask = errors.New("supervisor task changed since it was read")

func newDecisionID() string {
	return fmt.Sprintf("dec-%d-%s", time.Now().UnixNano(), rand.Text()[:10])
}
