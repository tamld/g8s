package receipt

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func boundReceipt(t *testing.T) (a, b *Manager, id string, bind *ClaimBinding, now *time.Time) {
	t.Helper()
	at := time.Unix(1700000000, 0)
	now = &at
	path := filepath.Join(t.TempDir(), "receipts.db")
	open := func() *Manager {
		m, err := NewReceiptManager(path, func() time.Time { return *now })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = m.Close() })
		return m
	}
	a, b = open(), open()
	bind = &ClaimBinding{TaskID: "claim", NodeID: "n", Incarnation: "i", Resource: "r", Paths: []string{"a.go"}, ExpiresAt: at.Add(time.Minute)}
	rc, err := a.IssueReceipt("f0", bind.Paths, time.Minute, withConcernBDisabled(), WithClaimBinding(bind))
	if err != nil {
		t.Fatal(err)
	}
	return a, b, rc.ReceiptID, bind, now
}

func until(b *ClaimBinding, d time.Duration) *ClaimBinding {
	c := *b
	c.ExpiresAt = b.ExpiresAt.Add(d)
	return &c
}

// B has read the old binding, A renews for longer, then B writes.
func TestRaceRenewalNeverShortens(t *testing.T) {
	a, b, id, bind, _ := boundReceipt(t)
	t.Cleanup(func() { renewPoint = func() {} })
	renewPoint = func() {
		renewPoint = func() {}
		if err := a.RenewClaimBinding(id, until(bind, 2*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.RenewClaimBinding(id, until(bind, time.Minute)); !errors.Is(err, ErrClaimFenceStale) {
		t.Errorf("the shorter renewal went through: %v", err)
	}
	got, err := a.VerifyReceipt(id)
	if err != nil || !got.ExpiresAt.Equal(bind.ExpiresAt.Add(2*time.Minute)) {
		t.Errorf("the longer renewal is lost: %v %v", got, err)
	}
}

// A runner died after the ledger was renewed and before the receipt was.
// The next heartbeat brings the receipt up to the ledger. After the old
// deadline the receipt refuses, which is the safe side.
func TestRaceMissedRenewalHeals(t *testing.T) {
	_, b, id, bind, now := boundReceipt(t)
	*now = now.Add(59 * time.Second)
	if err := b.RenewClaimBinding(id, until(bind, 10*time.Minute)); err != nil {
		t.Errorf("the receipt cannot catch up with the ledger: %v", err)
	}
	*now = now.Add(20 * time.Minute)
	var expired *ExpiredError
	if err := b.RenewClaimBinding(id, until(bind, time.Hour)); !errors.As(err, &expired) && !errors.Is(err, ErrClaimFenceStale) {
		t.Errorf("an ended receipt was brought back: %v", err)
	}
}
