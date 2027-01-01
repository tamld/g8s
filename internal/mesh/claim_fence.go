package mesh

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

var (
	ErrClaimFenceOutOfScope = errors.New("E_CLAIM_FENCE_OUT_OF_SCOPE")
	ErrClaimFenceStale      = errors.New("E_CLAIM_FENCE_STALE")
)

type claimRenewRequest struct {
	claimReleaseRequest
	LeaseSeconds int `json:"lease_seconds"`
}

func claimRenewHandler(ctx context.Context, s *Store, input json.RawMessage) (any, error) {
	var req claimRenewRequest
	if err := decode(input, &req); err != nil {
		return nil, err
	}
	if req.LeaseSeconds == 0 {
		req.LeaseSeconds = defaultLeaseSeconds
	}
	c, err := s.liveClaim(ctx, req, nil)
	if err != nil {
		return nil, err
	}
	return claimResponse{Claim: *c}, nil
}

// ActiveClaim verifies the actor, lease and global revision in one transaction.
func (s *Store) ActiveClaim(ctx context.Context, taskID, nodeID, incarnation string) (*Claim, error) {
	req := claimRenewRequest{claimReleaseRequest: claimReleaseRequest{TaskID: taskID, NodeID: nodeID, Incarnation: incarnation}}
	return s.liveClaim(ctx, req, nil)
}

// WithActiveClaim holds the ledger's immediate transaction against takeover
// through a bounded publication. The callback must enforce the deadline at
// its own write and must not call back into the mesh.
func (s *Store) WithActiveClaim(ctx context.Context, expected Claim, publish func(int64) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var c Claim
	rev, err := readClaimTx(ctx, tx, claimReleaseRequest{TaskID: expected.TaskID, NodeID: expected.NodeID, Incarnation: expected.Incarnation}, &c)
	if err == nil {
		err = checkLiveClaim(c, expected.NodeID, expected.Incarnation, &expected, rev, s.now().Unix())
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrClaimFenceStale, err)
	}
	return publish(min(c.ExpiresAt, expected.ExpiresAt))
}

// RenewClaim extends only the live claim matching the heartbeat's binding.
func (s *Store) RenewClaim(ctx context.Context, c Claim) (*Claim, error) {
	req := claimRenewRequest{
		claimReleaseRequest: claimReleaseRequest{TaskID: c.TaskID, NodeID: c.NodeID, Incarnation: c.Incarnation},
		LeaseSeconds:        heartbeatLeaseSeconds,
	}
	return s.liveClaim(ctx, req, &c)
}

// A zero lease is a read-only fence check. Never create a missing claim.
func (s *Store) liveClaim(ctx context.Context, req claimRenewRequest, expected *Claim) (*Claim, error) {
	var c Claim
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		revision, err := readClaimTx(ctx, tx, req.claimReleaseRequest, &c)
		if err != nil {
			return err
		}
		now := s.now().Unix()
		if err := checkLiveClaim(c, req.NodeID, req.Incarnation, expected, revision, now); err != nil {
			return err
		}
		return extendLeaseTx(ctx, tx, &c, now, req.LeaseSeconds)
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrClaimFenceStale, err)
	}
	return &c, nil
}

func readClaimTx(ctx context.Context, tx *sql.Tx, req claimReleaseRequest, c *Claim) (int64, error) {
	if err := actorTx(ctx, tx, req.NodeID, req.Incarnation); err != nil {
		return 0, err
	}
	var paths string
	var revision int64
	err := tx.QueryRowContext(ctx, `SELECT task_id,node_id,incarnation,resource,paths,context_revision,expires_at,state,revision
		FROM claims CROSS JOIN meta WHERE task_id=? AND meta.id=1`, req.TaskID).
		Scan(&c.TaskID, &c.NodeID, &c.Incarnation, &c.Resource, &paths, &c.ContextRevision, &c.ExpiresAt, &c.State, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errors.New("no claim for task_id")
	}
	if err != nil {
		return 0, err
	}
	return revision, json.Unmarshal([]byte(paths), &c.Paths)
}

func checkLiveClaim(c Claim, nodeID, incarnation string, expected *Claim, revision, now int64) error {
	switch {
	case c.NodeID != nodeID:
		return errors.New("node_id does not match claim owner")
	case c.Incarnation != incarnation:
		return errors.New("incarnation does not match claim owner")
	case c.State != "active":
		return fmt.Errorf("task_id claim is %s", c.State)
	case c.ExpiresAt <= now:
		return errors.New("task_id claim has expired")
	case c.ContextRevision != revision:
		return staleRevision(c.ContextRevision, revision)
	case expected != nil && expected.ContextRevision != revision:
		return staleRevision(expected.ContextRevision, revision)
	case expected != nil && expected.Resource != c.Resource:
		return errors.New("claim resource changed")
	case expected != nil && !claimPathsEqual(expected.Paths, c.Paths):
		return errors.New("claim paths changed")
	}
	return nil
}

func extendLeaseTx(ctx context.Context, tx *sql.Tx, c *Claim, now int64, seconds int) error {
	expires := now + int64(seconds)
	if expires <= c.ExpiresAt {
		return nil
	}
	c.ExpiresAt = expires
	_, err := tx.ExecContext(ctx, "UPDATE claims SET expires_at = ? WHERE task_id = ?", expires, c.TaskID)
	return err
}
