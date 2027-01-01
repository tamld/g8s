package mesh

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestClaimHeartbeatRenewal(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	claimTestSetupNode(t, s, "n", "i")
	now := time.Unix(1700000000, 0)
	s.now = func() time.Time { return now }
	_, err = claimTestExec(s, "claim", map[string]any{"node_id": "n", "incarnation": "i", "task_id": "t", "resource": "r", "paths": []string{"src/a.go"}, "context_revision": 0, "lease_seconds": 10})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.ActiveClaim(context.Background(), "t", "n", "i")
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(5 * time.Second)
	for _, field := range []string{"task_id", "resource", "paths"} {
		changed := *c
		switch field {
		case "task_id":
			changed.TaskID = "missing"
		case "resource":
			changed.Resource = "other"
		case "paths":
			changed.Paths = []string{"other"}
		}
		if _, err := s.RenewClaim(context.Background(), changed); !errors.Is(err, ErrClaimFenceStale) {
			t.Fatalf("heartbeat changed %s: %v", field, err)
		}
	}
	next, err := s.RenewClaim(context.Background(), *c)
	if err != nil {
		t.Fatal(err)
	}
	if next.ExpiresAt != now.Unix()+heartbeatLeaseSeconds {
		t.Fatalf("lease %d", next.ExpiresAt)
	}
	again, err := s.RenewClaim(context.Background(), *c)
	if err != nil || again.ExpiresAt != next.ExpiresAt {
		t.Fatalf("idempotent renewal: %v %v", again, err)
	}
	if _, err := s.db.Exec("UPDATE meta SET revision = 1 WHERE id = 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActiveClaim(context.Background(), "t", "n", "i"); !errors.Is(err, ErrClaimFenceStale) {
		t.Fatalf("revision stale: %v", err)
	}
	if _, err := s.RenewClaim(context.Background(), *c); !errors.Is(err, ErrClaimFenceStale) {
		t.Fatalf("renew stale: %v", err)
	}
}

// The callback runs only under the claim that was verified, with its deadline.
func TestWithActiveClaimChecksTheClaimFirst(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	claimTestSetupNode(t, s, "n", "i")
	now := time.Unix(1700000000, 0)
	s.now = func() time.Time { return now }
	if _, err = claimTestExec(s, "claim", map[string]any{"node_id": "n", "incarnation": "i", "task_id": "t", "resource": "r", "paths": []string{"src/a.go"}, "context_revision": 0, "lease_seconds": 10}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	c, err := s.ActiveClaim(ctx, "t", "n", "i")
	if err != nil {
		t.Fatal(err)
	}
	var until int64
	publish := func(u int64) error { until = u; return nil }
	if err := s.WithActiveClaim(ctx, *c, publish); err != nil || until != c.ExpiresAt {
		t.Fatalf("deadline %d, %v; want %d", until, err, c.ExpiresAt)
	}
	failed := errors.New("not written")
	if err := s.WithActiveClaim(ctx, *c, func(int64) error { return failed }); !errors.Is(err, failed) {
		t.Fatalf("error of the callback lost: %v", err)
	}
	until = 0
	other := *c
	other.Paths = []string{"src/b.go"}
	if err := s.WithActiveClaim(ctx, other, publish); !errors.Is(err, ErrClaimFenceStale) {
		t.Fatalf("other paths: %v", err)
	}
	now = now.Add(11 * time.Second)
	if err := s.WithActiveClaim(ctx, *c, publish); !errors.Is(err, ErrClaimFenceStale) {
		t.Fatalf("after the lease: %v", err)
	}
	if until != 0 {
		t.Fatal("the callback ran without a live claim")
	}
}
