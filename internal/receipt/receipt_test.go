package receipt

// Unit and integration tests for the write-receipt engine.
//
// Ported from the Python baseline reference/python/scripts/test_receipt_delegation.py
// (38 tests across 6 categories). Harness-gate integration cases (Cat4) remain in
// internal/harness/harness_test.go by design; see plans/M1-receipt-sprint-log.md
// for the full mapping ledger.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/testenv"

	"github.com/google/uuid"

	"github.com/tamld/g8s/internal/harness"
	"github.com/tamld/g8s/internal/signing"
	_ "modernc.org/sqlite" // Pure-Go SQLite driver (Zero-CGO constitution axiom).
)

func TestMain(m *testing.M) {
	testenv.Main(m)
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	return newTestManagerWithClock(t, nil)
}

func newTestManagerWithClock(t *testing.T, clock func() time.Time) *Manager {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "receipts.sqlite3")
	m, err := NewReceiptManager(dbPath, clock)
	if err != nil {
		t.Fatalf("NewReceiptManager(%q): unexpected error: %v", dbPath, err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

func mustIssue(t *testing.T, m *Manager, issuer string, paths []string, ttl time.Duration) *WriteReceipt {
	t.Helper()
	r, err := m.IssueReceipt(issuer, paths, ttl, withConcernBDisabled())
	if err != nil {
		t.Fatalf("IssueReceipt(%q, %v, %v, withConcernBDisabled()): unexpected error: %v", issuer, paths, ttl, err)
	}
	return r
}

func openRawDB(t *testing.T, dbPath string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw db %q: %v", dbPath, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

var _ ReceiptManager = (*Manager)(nil)

const (
	validIssuer   = "brain-main"
	validPatternA = "src/**/*.rs"
)

// ---------------------------------------------------------------------------
// Category 1 - Happy Path
// ---------------------------------------------------------------------------

func TestIssueAndValidateFlow(t *testing.T) {
	m := newTestManager(t)
	start := time.Now()

	r := mustIssue(t, m, validIssuer, []string{validPatternA}, 600*time.Second)
	if r.ReceiptID == "" {
		t.Fatal("expected non-empty receipt_id")
	}
	if r.Issuer != validIssuer {
		t.Errorf("Issuer = %q, want %q", r.Issuer, validIssuer)
	}
	if len(r.AllowedPaths) != 1 || r.AllowedPaths[0] != validPatternA {
		t.Errorf("AllowedPaths = %v, want [%q]", r.AllowedPaths, validPatternA)
	}
	if !r.ExpiresAt.After(r.CreatedAt) {
		t.Errorf("ExpiresAt %v should be after CreatedAt %v", r.ExpiresAt, r.CreatedAt)
	}
	if got := r.ExpiresAt.Sub(r.CreatedAt); got != 600*time.Second {
		t.Errorf("effective TTL = %v, want 600s", got)
	}
	if r.Consumed {
		t.Error("freshly issued receipt must not be consumed")
	}

	consumed, err := m.ValidateAndConsume(r.ReceiptID, "worker-1")
	if err != nil {
		t.Fatalf("ValidateAndConsume: unexpected error: %v", err)
	}
	if consumed.ReceiptID != r.ReceiptID {
		t.Errorf("consumed ReceiptID = %q, want %q", consumed.ReceiptID, r.ReceiptID)
	}
	if consumed.Issuer != validIssuer || consumed.AllowedPaths[0] != validPatternA {
		t.Errorf("consumed receipt metadata mismatch: %+v", consumed)
	}
	if !consumed.Consumed {
		t.Error("ValidateAndConsume must mark receipt as consumed")
	}
	if consumed.ConsumerTaskID == nil || *consumed.ConsumerTaskID != "worker-1" {
		t.Errorf("ConsumerTaskID = %v, want worker-1", consumed.ConsumerTaskID)
	}
	if !strings.Contains(consumed.ExpiresAt.Format(time.RFC3339Nano), "") || !consumed.ExpiresAt.After(start) {
		t.Errorf("ExpiresAt %v should be after test start %v", consumed.ExpiresAt, start)
	}
}

func TestMultipleReceiptsIndependentConsumption(t *testing.T) {
	m := newTestManager(t)

	r1 := mustIssue(t, m, validIssuer, []string{"a/**"}, time.Minute)
	r2 := mustIssue(t, m, validIssuer, []string{"b/**"}, time.Minute)
	r3 := mustIssue(t, m, validIssuer, []string{"c/**"}, time.Minute)

	got, err := m.ValidateAndConsume(r2.ReceiptID, "worker-mid")
	if err != nil {
		t.Fatalf("consuming middle receipt: %v", err)
	}
	if got.ReceiptID != r2.ReceiptID {
		t.Fatalf("got %q, want %q", got.ReceiptID, r2.ReceiptID)
	}

	active, err := m.ListActiveReceipts()
	if err != nil {
		t.Fatalf("ListActiveReceipts: %v", err)
	}
	if len(active) != 2 {
		t.Fatalf("active receipts = %d, want 2", len(active))
	}
	for _, ar := range active {
		if ar.ReceiptID == r2.ReceiptID {
			t.Error("consumed receipt must not appear in active listing")
		}
	}

	// Siblings stay usable after the neighbor was consumed.
	for _, rr := range []*WriteReceipt{r1, r3} {
		if _, err := m.ValidateAndConsume(rr.ReceiptID, "worker-late"); err != nil {
			t.Errorf("receipt %q should still be consumable: %v", rr.ReceiptID, err)
		}
	}
}

func TestGlobPatternsRoundTripVerbatim(t *testing.T) {
	m := newTestManager(t)
	patterns := []string{"**/*.rs", "**/Cargo.toml"}

	r := mustIssue(t, m, validIssuer, patterns, time.Minute)
	got, err := m.ValidateAndConsume(r.ReceiptID, "w")
	if err != nil {
		t.Fatalf("ValidateAndConsume: %v", err)
	}
	if strings.Join(got.AllowedPaths, "|") != strings.Join(patterns, "|") {
		t.Errorf("AllowedPaths = %v, want %v", got.AllowedPaths, patterns)
	}
}

func TestTTLLowerBoundOneSecondAccepted(t *testing.T) {
	m := newTestManager(t)
	r := mustIssue(t, m, validIssuer, []string{"x/**"}, 1*time.Second)
	if got := r.ExpiresAt.Sub(r.CreatedAt); got != time.Second {
		t.Errorf("effective TTL = %v, want 1s", got)
	}
}

func TestTTLUpperBound3600AndConsumerRecorded(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "probe.sqlite3")

	pm, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	defer func() { _ = pm.Close() }()

	r := mustIssue(t, pm, validIssuer, []string{"y/**"}, 3600*time.Second)
	if got := r.ExpiresAt.Sub(r.CreatedAt); got != 3600*time.Second {
		t.Errorf("effective TTL = %v, want 3600s", got)
	}

	taskID := "task-recorder"
	if _, err := pm.ValidateAndConsume(r.ReceiptID, taskID); err != nil {
		t.Fatalf("ValidateAndConsume: %v", err)
	}

	// Direct storage probe mirrors the Python baseline row-level assertion.
	raw := openRawDB(t, dbPath)
	var consumed int
	var storedTask sql.NullString
	row := raw.QueryRow(
		"SELECT consumed, consumer_task_id FROM write_receipts WHERE receipt_id = ?",
		r.ReceiptID,
	)
	if err := row.Scan(&consumed, &storedTask); err != nil {
		t.Fatalf("raw row scan: %v", err)
	}
	if consumed != 1 {
		t.Errorf("stored consumed flag = %d, want 1", consumed)
	}
	if !storedTask.Valid || storedTask.String != taskID {
		t.Errorf("stored consumer_task_id = %v, want %q", storedTask, taskID)
	}
}

// ---------------------------------------------------------------------------
// Category 2 - Security
// ---------------------------------------------------------------------------

func TestReuseOfConsumedReceiptRejected(t *testing.T) {
	m := newTestManager(t)
	r := mustIssue(t, m, validIssuer, []string{"once/**"}, time.Minute)

	if _, err := m.ValidateAndConsume(r.ReceiptID, "first"); err != nil {
		t.Fatalf("first consume: %v", err)
	}
	_, err := m.ValidateAndConsume(r.ReceiptID, "second")
	var reused *AlreadyConsumedError
	if !errors.As(err, &reused) {
		t.Fatalf("second consume error = %v, want AlreadyConsumedError", err)
	}
	if !strings.Contains(err.Error(), "already consumed") {
		t.Errorf("error text %q must mention 'already consumed'", err.Error())
	}
}

func TestExpiryDetectedViaInjectedClock(t *testing.T) {
	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	fc := newFakeClock(base)
	m := newTestManagerWithClock(t, fc.Now)

	r := mustIssue(t, m, validIssuer, []string{"clock/**"}, 60*time.Second)

	fc.Advance(61 * time.Second)
	_, err := m.ValidateAndConsume(r.ReceiptID, "late-worker")
	var expired *ExpiredError
	if !errors.As(err, &expired) {
		t.Fatalf("error = %v, want ExpiredError", err)
	}
	if !strings.Contains(err.Error(), "(expired 1s ago)") {
		t.Errorf("error text %q must contain '(expired 1s ago)'", err.Error())
	}
}

func TestExpiryDetectedWithRealSleep(t *testing.T) {
	m := newTestManager(t)
	r := mustIssue(t, m, validIssuer, []string{"sleep/**"}, 1*time.Second)

	time.Sleep(1100 * time.Millisecond)

	_, err := m.ValidateAndConsume(r.ReceiptID, "slow-worker")
	var expired *ExpiredError
	if !errors.As(err, &expired) {
		t.Fatalf("error = %v, want ExpiredError", err)
	}
}

func TestUnknownReceiptIDReturnsNotFound(t *testing.T) {
	m := newTestManager(t)
	_, err := m.ValidateAndConsume(uuid.NewString(), "worker")
	var missing *NotFoundError
	if !errors.As(err, &missing) {
		t.Fatalf("error = %v, want NotFoundError", err)
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error text %q must contain 'not found'", err.Error())
	}
}

func TestEmptyReceiptIDReturnsNotFound(t *testing.T) {
	m := newTestManager(t)
	_, err := m.ValidateAndConsume("", "worker")
	var missing *NotFoundError
	if !errors.As(err, &missing) {
		t.Fatalf("error = %v, want NotFoundError", err)
	}
}

func TestSQLInjectionViaReceiptIDBlocked(t *testing.T) {
	m := newTestManager(t)
	malicious := "'; DROP TABLE write_receipts; --"

	_, err := m.ValidateAndConsume(malicious, "attacker")
	var missing *NotFoundError
	if !errors.As(err, &missing) {
		t.Fatalf("error = %v, want NotFoundError", err)
	}

	// The table must still exist and function normally afterwards.
	survivor := mustIssue(t, m, validIssuer, []string{"post-inject/**"}, time.Minute)
	if _, err := m.ValidateAndConsume(survivor.ReceiptID, "worker"); err != nil {
		t.Errorf("table damaged by injection attempt: %v", err)
	}
}

func TestSQLInjectionIssuerRoundTripsSafely(t *testing.T) {
	m := newTestManager(t)
	hostile := "'; DROP TABLE write_receipts; --"

	r := mustIssue(t, m, hostile, []string{"safe/**"}, time.Minute)
	if r.Issuer != hostile {
		t.Errorf("issuer mutated in transit: %q", r.Issuer)
	}
	got, err := m.ValidateAndConsume(r.ReceiptID, "worker")
	if err != nil {
		t.Fatalf("ValidateAndConsume: %v", err)
	}
	if got.Issuer != hostile {
		t.Errorf("issuer corrupted on read: %q", got.Issuer)
	}
	if !got.Consumed {
		t.Error("receipt must remain consumable despite hostile issuer payload")
	}
}

func TestSQLInjectionAllowedPathsSerializedSafely(t *testing.T) {
	m := newTestManager(t)
	hostilePaths := []string{
		"'; DROP TABLE write_receipts; --",
		"../../etc/**",
		"\"quoted/**'path\"",
	}

	r := mustIssue(t, m, validIssuer, hostilePaths, time.Minute)
	got, err := m.ValidateAndConsume(r.ReceiptID, "worker")
	if err != nil {
		t.Fatalf("ValidateAndConsume: %v", err)
	}
	if strings.Join(got.AllowedPaths, "\x00") != strings.Join(hostilePaths, "\x00") {
		t.Errorf("paths corrupted through JSON serialization:\n got  %v\n want %v", got.AllowedPaths, hostilePaths)
	}

	// Canonical JSON storage must be lossless for arbitrary string content.
	blob, err := json.Marshal(hostilePaths)
	if err != nil {
		t.Fatalf("marshal sanity check: %v", err)
	}
	var back []string
	if err := json.Unmarshal(blob, &back); err != nil {
		t.Fatalf("unmarshal sanity check: %v", err)
	}
}

func TestConcurrentConsumeSingleWinner(t *testing.T) {
	m := newTestManager(t)
	r := mustIssue(t, m, validIssuer, []string{"race/**"}, time.Minute)

	const racers = 2
	release := make(chan struct{})
	errs := make(chan error, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-release
			_, err := m.ValidateAndConsume(r.ReceiptID, "racer")
			errs <- err
		}(i)
	}
	close(release)
	wg.Wait()
	close(errs)

	winners := 0
	for err := range errs {
		if err == nil {
			winners++
		} else {
			var reused *AlreadyConsumedError
			if !errors.As(err, &reused) {
				t.Errorf("loser error = %v, want AlreadyConsumedError", err)
			}
		}
	}
	if winners != 1 {
		t.Errorf("exactly one consumer must win, got %d winners", winners)
	}
}

// ---------------------------------------------------------------------------
// Category 3 - Input Validation
// ---------------------------------------------------------------------------

func TestIssueRejectsEmptyAllowedPaths(t *testing.T) {
	m := newTestManager(t)
	_, err := m.IssueReceipt(validIssuer, []string{}, time.Minute, withConcernBDisabled())
	if !errors.Is(err, ErrEmptyPaths) {
		t.Fatalf("error = %v, want ErrEmptyPaths", err)
	}
	if !strings.Contains(err.Error(), "allowed_paths must not be empty") {
		t.Errorf("error text %q mismatch", err.Error())
	}
}

func TestIssueRejectsInvalidTTLs(t *testing.T) {
	cases := []struct {
		name string
		ttl  time.Duration
	}{
		{"zero", 0},
		{"negative", -10 * time.Second},
		{"above max", 3601 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(t)
			_, err := m.IssueReceipt(validIssuer, []string{"z/**"}, tc.ttl, withConcernBDisabled())
			if !errors.Is(err, ErrTTLBounds) {
				t.Fatalf("ttl=%v error = %v, want ErrTTLBounds", tc.ttl, err)
			}
			if !strings.Contains(err.Error(), "ttl_seconds must be between 1 and 3600") {
				t.Errorf("error text %q mismatch", err.Error())
			}
		})
	}
}

func TestIssueAcceptsBoundaryTTLs(t *testing.T) {
	for _, ttl := range []time.Duration{time.Second, 3600 * time.Second} {
		func() {
			m := newTestManager(t)
			r, err := m.IssueReceipt(validIssuer, []string{"boundary/**"}, ttl, withConcernBDisabled())
			if err != nil {
				t.Fatalf("ttl=%v rejected: %v", ttl, err)
			}
			if got := r.ExpiresAt.Sub(r.CreatedAt); got != ttl {
				t.Errorf("ttl=%v effective expiry delta = %v", ttl, got)
			}
		}()
	}
}

// ---------------------------------------------------------------------------
// Category 5 - Edge Cases
// ---------------------------------------------------------------------------

func TestDeletedDatabaseRecoversOnReopen(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "vanish.sqlite3")

	m1, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}
	r := mustIssue(t, m1, validIssuer, []string{"ghost/**"}, time.Minute)
	if err := m1.Close(); err != nil {
		t.Fatalf("close before delete: %v", err)
	}

	if err := os.Remove(dbPath); err != nil {
		t.Fatalf("remove db file: %v", err)
	}

	// A fresh handle recreates the schema; the vanished receipt is gone.
	m2, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("reopen after delete: %v", err)
	}
	defer func() { _ = m2.Close() }()

	_, err = m2.ValidateAndConsume(r.ReceiptID, "worker")
	var missing *NotFoundError
	if !errors.As(err, &missing) {
		t.Fatalf("error after reopen = %v, want NotFoundError", err)
	}
}

func TestIssueThousandReceiptsStaysFast(t *testing.T) {
	m := newTestManager(t)

	start := time.Now()
	for i := 0; i < 1000; i++ {
		if _, err := m.IssueReceipt(validIssuer, []string{"bulk/**"}, time.Minute, withConcernBDisabled()); err != nil {
			t.Fatalf("issue #%d failed: %v", i, err)
		}
	}
	elapsed := time.Since(start)
	// The original 1s budget tripped on slower CI runners (windows + race
	// detector); a generous ceiling still catches pathological slowness such
	// as a missing index while keeping the test deterministic.
	if elapsed > 60*time.Second {
		t.Errorf("issuing 1000 receipts took %v, budget is <60s", elapsed)
	}

	active, err := m.ListActiveReceipts()
	if err != nil {
		t.Fatalf("ListActiveReceipts: %v", err)
	}
	if len(active) != 1000 {
		t.Errorf("active count = %d, want 1000", len(active))
	}
	t.Logf("1000 issues completed in %v", elapsed)
}

func TestUnicodeAndEmojiIssuerRoundTrip(t *testing.T) {
	m := newTestManager(t)
	exotic := "Brain \U0001F9E0 \u00dcn\u00efc\u00f6d\u00e9 \u2713"

	r := mustIssue(t, m, exotic, []string{"uni/**"}, time.Minute)
	got, err := m.ValidateAndConsume(r.ReceiptID, "worker")
	if err != nil {
		t.Fatalf("ValidateAndConsume: %v", err)
	}
	if got.Issuer != exotic {
		t.Errorf("unicode issuer corrupted:\n got  %q\n want %q", got.Issuer, exotic)
	}
}

func TestManyLongPathsPreserveOrder(t *testing.T) {
	m := newTestManager(t)
	longPath := strings.Repeat("dir/", 45) + "leaf.txt"
	want := make([]string, 100)
	for i := range want {
		want[i] = longPath
	}

	r := mustIssue(t, m, validIssuer, want, time.Minute)
	got, err := m.ValidateAndConsume(r.ReceiptID, "worker")
	if err != nil {
		t.Fatalf("ValidateAndConsume: %v", err)
	}
	if len(got.AllowedPaths) != len(want) {
		t.Fatalf("path count = %d, want %d", len(got.AllowedPaths), len(want))
	}
	for i := range want {
		if got.AllowedPaths[i] != want[i] {
			t.Fatalf("path[%d] corrupted:\n got  %q\n want %q", i, got.AllowedPaths[i], want[i])
		}
	}
}

func TestSubsecondExpiryPrecision(t *testing.T) {
	base := time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC)
	fc := newFakeClock(base)
	m := newTestManagerWithClock(t, fc.Now)

	r := mustIssue(t, m, validIssuer, []string{"micro/**"}, 10*time.Second)
	fc.Advance(10*time.Second + time.Millisecond)

	_, err := m.ValidateAndConsume(r.ReceiptID, "worker")
	var expired *ExpiredError
	if !errors.As(err, &expired) {
		t.Fatalf("subsecond overrun must expire, got error = %v", err)
	}
}

func TestTwoManagersCoordinateThroughWAL(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "shared.sqlite3")

	m1, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("manager one: %v", err)
	}
	defer func() { _ = m1.Close() }()

	m2, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("manager two: %v", err)
	}
	defer func() { _ = m2.Close() }()

	r := mustIssue(t, m1, "brain-one", []string{"wal/**"}, time.Minute)

	// Cross-instance consumption must be visible to both handles.
	if _, err := m2.ValidateAndConsume(r.ReceiptID, "brain-two-worker"); err != nil {
		t.Fatalf("cross-handle consume: %v", err)
	}
	_, err = m1.ValidateAndConsume(r.ReceiptID, "stale-view")
	var reused *AlreadyConsumedError
	if !errors.As(err, &reused) {
		t.Fatalf("manager one sees stale state, error = %v", err)
	}

	active, err := m1.ListActiveReceipts()
	if err != nil {
		t.Fatalf("ListActiveReceipts on manager one: %v", err)
	}
	if len(active) != 0 {
		t.Errorf("manager one active count = %d, want 0", len(active))
	}
}

func TestFreshDatabaseSchemaColumnTypesExact(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "schema.sqlite3")
	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	defer func() { _ = m.Close() }()

	want := map[string]string{
		"receipt_id":                    "TEXT",
		"issuer":                        "TEXT",
		"allowed_paths_json":            "TEXT",
		"expires_at":                    "REAL",
		"consumed":                      "INTEGER",
		"consumer_task_id":              "TEXT",
		"created_at":                    "REAL",
		"approach_idx":                  "INTEGER",
		"attempt_idx":                   "INTEGER",
		"rca_confidence":                "REAL",
		"adr_path":                      "TEXT",
		"envelope_schema_uri":           "TEXT",
		"envelope_field_order_json":     "TEXT",
		"envelope_required_fields_json": "TEXT",
		"ruleset_version":               "TEXT",
		"pipeline_digest":               "TEXT",
		"adr_ref":                       "TEXT",
		"issued_by":                     "TEXT",
		"tool_version":                  "TEXT",
		"trace_id":                      "TEXT",
		"actor_chain_json":              "TEXT",
		"source_commit":                 "TEXT",
		"claim_binding_json":            "TEXT",
		"sig_tag":                       "TEXT",
	}

	raw := openRawDB(t, dbPath)
	rows, err := raw.Query("PRAGMA table_info(write_receipts)")
	if err != nil {
		t.Fatalf("PRAGMA table_info: %v", err)
	}
	defer rows.Close()

	got := map[string]string{}
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatalf("scan table_info row: %v", err)
		}
		got[name] = colType
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate table_info: %v", err)
	}

	for name, colType := range want {
		actual, ok := got[name]
		if !ok {
			t.Errorf("column %q missing from schema", name)
			continue
		}
		if actual != colType {
			t.Errorf("column %q type = %q, want %q", name, actual, colType)
		}
	}
	if len(got) != len(want) {
		t.Errorf("schema has %d columns, want exactly %d (%v)", len(got), len(want), got)
	}
}

// ---------------------------------------------------------------------------
// Category 6 - Abuse / Documented Boundaries
// ---------------------------------------------------------------------------

func TestAnyCallerMayIssueReceipts(t *testing.T) {
	// Documented trust boundary: the engine performs no internal caller
	// authentication. Any process holding the database path may mint
	// receipts; containment relies on filesystem permissions (0600) and
	// upstream harness gating.
	m := newTestManager(t)
	r, err := m.IssueReceipt("worker-rogue", []string{"self-issued/**"}, time.Minute, withConcernBDisabled())
	if err != nil {
		t.Fatalf("direct worker issuance must succeed by design: %v", err)
	}
	if r.Issuer != "worker-rogue" {
		t.Errorf("issuer = %q, want worker-rogue", r.Issuer)
	}
}

func TestRevocationSemantics(t *testing.T) {
	m := newTestManager(t)
	r := mustIssue(t, m, validIssuer, []string{"revoke/**"}, time.Minute)

	ok, err := m.RevokeReceipt(r.ReceiptID)
	if err != nil || !ok {
		t.Fatalf("RevokeReceipt = (%v, %v), want (true, nil)", ok, err)
	}

	// Revoked receipts vanish: neither consume nor second revoke succeeds.
	_, err = m.ValidateAndConsume(r.ReceiptID, "worker")
	var missing *NotFoundError
	if !errors.As(err, &missing) {
		t.Errorf("consume after revoke error = %v, want NotFoundError", err)
	}
	ok, err = m.RevokeReceipt(r.ReceiptID)
	if err != nil || ok {
		t.Errorf("double revoke = (%v, %v), want (false, nil)", ok, err)
	}

	ok, err = m.RevokeReceipt("no-such-id")
	if err != nil || ok {
		t.Errorf("unknown revoke = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestListingDoesNotConsumeReceipts(t *testing.T) {
	m := newTestManager(t)
	r := mustIssue(t, m, validIssuer, []string{"peek/**"}, time.Minute)

	for i := 0; i < 3; i++ {
		active, err := m.ListActiveReceipts()
		if err != nil {
			t.Fatalf("list #%d: %v", i, err)
		}
		if len(active) != 1 {
			t.Fatalf("list #%d returned %d entries, want 1", i, len(active))
		}
	}

	if _, err := m.ValidateAndConsume(r.ReceiptID, "worker"); err != nil {
		t.Errorf("read-only listings must never consume: %v", err)
	}
}

func TestDirectDatabaseTamperIsKnownLimitation(t *testing.T) {
	// Documented limitation mirrored from the Python baseline: an attacker
	// with direct database access can flip consumed back to 0. The trust
	// boundary is filesystem ownership (0600), not the DB itself.
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "tamper.sqlite3")

	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	r := mustIssue(t, m, validIssuer, []string{"tamper/**"}, time.Minute)
	if _, err := m.ValidateAndConsume(r.ReceiptID, "first"); err != nil {
		t.Fatalf("first consume: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	raw := openRawDB(t, dbPath)
	if _, err := raw.Exec("UPDATE write_receipts SET consumed = 0 WHERE receipt_id = ?", r.ReceiptID); err != nil {
		t.Fatalf("tamper exec: %v", err)
	}

	m2, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("reopen tampered db: %v", err)
	}
	defer func() { _ = m2.Close() }()
	if _, err := m2.ValidateAndConsume(r.ReceiptID, "attacker"); err != nil {
		t.Errorf("documented limitation broken: tampered receipt should re-consume, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// T018: safety coordination hardening (port of test_safety_coordination.py)
// ---------------------------------------------------------------------------

func TestRevokeConsumedReceiptReturnsFalseAndRowPersists(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	rc, err := m.IssueReceipt("brain", []string{"src/**"}, time.Minute, withConcernBDisabled())
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if _, err := m.ValidateAndConsume(rc.ReceiptID, "worker-1"); err != nil {
		t.Fatalf("consume: %v", err)
	}
	revoked, err := m.RevokeReceipt(rc.ReceiptID)
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if revoked {
		t.Fatal("revoking a consumed receipt must report false")
	}
	var already *AlreadyConsumedError
	_, err = m.ValidateAndConsume(rc.ReceiptID, "worker-2")
	if !errors.As(err, &already) {
		t.Fatalf("consumed row must persist for audit; got %v", err)
	}
}

func TestRevokeUnknownReceiptReturnsFalse(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	revoked, err := m.RevokeReceipt("rc-missing")
	if err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if revoked {
		t.Fatal("revoking a nonexistent receipt must return false")
	}
}

func TestRevokedReceiptCannotBeRevalidated(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	rc, _ := m.IssueReceipt("brain", []string{"src/**"}, time.Minute, withConcernBDisabled())
	if ok, err := m.RevokeReceipt(rc.ReceiptID); err != nil || !ok {
		t.Fatalf("first revoke: %v %v", ok, err)
	}
	var notFound *NotFoundError
	_, err := m.ValidateAndConsume(rc.ReceiptID, "worker")
	if !errors.As(err, &notFound) {
		t.Fatalf("want NotFoundError after revoke, got %v", err)
	}
	if !strings.Contains(err.Error(), "write receipt not found") {
		t.Fatalf("error text mismatch: %v", err)
	}
	reissued, err := m.IssueReceipt("brain", []string{"src/**"}, time.Minute, withConcernBDisabled())
	if err != nil {
		t.Fatalf("reissue: %v", err)
	}
	if reissued.ReceiptID == rc.ReceiptID {
		t.Fatal("reissued receipt must carry a fresh id")
	}
}

func TestExpiryMathUsesInjectedClockExactly(t *testing.T) {
	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	m := newTestManagerWithClock(t, clock.Now)
	defer m.Close()
	rc, err := m.IssueReceipt("brain", []string{"docs/**"}, 10*time.Second, withConcernBDisabled())
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if !rc.ExpiresAt.Equal(base.Add(10 * time.Second)) {
		t.Fatalf("expires_at = %v, want %v", rc.ExpiresAt, base.Add(10*time.Second))
	}
	clock.Advance(4 * time.Second)
	active, err := m.ListActiveReceipts()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(active) != 1 {
		t.Fatalf("active = %d, want 1", len(active))
	}
	remaining := active[0].ExpiresAt.Sub(clock.Now()).Round(time.Second)
	if remaining != 6*time.Second {
		t.Fatalf("remaining = %v, want 6s", remaining)
	}
}

func TestListActiveExcludesConsumedAndExpiredAcrossHandles(t *testing.T) {
	base := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	dbPath := filepath.Join(t.TempDir(), "shared.sqlite3")
	consumer, err := NewReceiptManager(dbPath, clock.Now)
	if err != nil {
		t.Fatalf("open consumer: %v", err)
	}
	consumedRc, _ := consumer.IssueReceipt("brain", []string{"a/**"}, time.Minute, withConcernBDisabled())
	expiredRc, _ := consumer.IssueReceipt("brain", []string{"b/**"}, 5*time.Second, withConcernBDisabled())
	liveRc, _ := consumer.IssueReceipt("brain", []string{"c/**"}, time.Minute, withConcernBDisabled())
	if _, err := consumer.ValidateAndConsume(consumedRc.ReceiptID, "w"); err != nil {
		t.Fatalf("consume: %v", err)
	}
	if expiredRc.ExpiresAt.Before(base.Add(5 * time.Second)) {
		t.Fatalf("expired receipt ttl wrong: %v", expiredRc.ExpiresAt)
	}
	consumer.Close()

	clock.Advance(10 * time.Second)

	fresh, err := NewReceiptManager(dbPath, clock.Now)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer fresh.Close()
	active, err := fresh.ListActiveReceipts()
	if err != nil {
		t.Fatalf("list on fresh handle: %v", err)
	}
	if len(active) != 1 || active[0].ReceiptID != liveRc.ReceiptID {
		t.Fatalf("fresh handle must see only the live receipt; got %+v", active)
	}
}

func TestTwoManagersOnSameDatabaseValidateIndependently(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "multi.sqlite3")
	brain, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("brain handle: %v", err)
	}
	defer brain.Close()
	worker, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("worker handle: %v", err)
	}
	defer worker.Close()

	forBrain, _ := brain.IssueReceipt("brain", []string{"x/**"}, time.Minute, withConcernBDisabled())
	forWorker, _ := worker.IssueReceipt("worker-a", []string{"y/**"}, time.Minute, withConcernBDisabled())

	gotBrain, err := worker.ValidateAndConsume(forBrain.ReceiptID, "task-b")
	if err != nil || gotBrain.Issuer != "brain" {
		t.Fatalf("cross-handle validate failed: %v (%+v)", err, gotBrain)
	}
	gotWorker, err := brain.ValidateAndConsume(forWorker.ReceiptID, "task-w")
	if err != nil || gotWorker.Issuer != "worker-a" {
		t.Fatalf("reverse cross-handle validate failed: %v (%+v)", err, gotWorker)
	}
}

func TestConcurrentValidateSameReceiptExactlyOneWinner(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	rc, _ := m.IssueReceipt("brain", []string{"z/**"}, time.Minute, withConcernBDisabled())

	const racers = 2
	winner := make(chan struct{}, racers)
	var consumedErrs int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if _, err := m.ValidateAndConsume(rc.ReceiptID, fmt.Sprintf("racer-%d", i)); err == nil {
				winner <- struct{}{}
			} else {
				var already *AlreadyConsumedError
				if errors.As(err, &already) {
					atomic.AddInt32(&consumedErrs, 1)
				} else {
					t.Errorf("unexpected error: %v", err)
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(winner)
	if len(winner) != 1 || atomic.LoadInt32(&consumedErrs) != racers-1 {
		t.Fatalf("exactly-one-winner violated: winners=%d losers=%d", len(winner), consumedErrs)
	}
}

func TestBrainIssueWorkerConsumeLeavesNoActiveReceipts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "flow.sqlite3")
	brain, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("brain: %v", err)
	}
	defer brain.Close()
	worker, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("worker: %v", err)
	}
	defer worker.Close()

	rc, err := brain.IssueReceipt("brain", []string{"out/**"}, time.Minute, withConcernBDisabled())
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	if _, err := worker.ValidateAndConsume(rc.ReceiptID, "task-9"); err != nil {
		t.Fatalf("worker consume: %v", err)
	}
	active, err := brain.ListActiveReceipts()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("brain must see zero active receipts, got %d", len(active))
	}
}

func TestTenGoroutinesSingleUseReceiptOneSuccess(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	rc, _ := m.IssueReceipt("brain", []string{"s/**"}, time.Minute, withConcernBDisabled())

	const n = 10
	var successes, consumedFailures int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := m.ValidateAndConsume(rc.ReceiptID, "contender"); err == nil {
				atomic.AddInt32(&successes, 1)
				return
			} else if _, ok := err.(*AlreadyConsumedError); ok {
				atomic.AddInt32(&consumedFailures, 1)
			} else {
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if atomic.LoadInt32(&successes) != 1 || atomic.LoadInt32(&consumedFailures) != n-1 {
		t.Fatalf("single-use violated: success=%d consumed=%d", successes, consumedFailures)
	}
	active, _ := m.ListActiveReceipts()
	if len(active) != 0 {
		t.Fatalf("list must drain to zero after consumption, got %d", len(active))
	}
}

func TestExpiredReceiptInvisibleToFreshHandle(t *testing.T) {
	base := time.Date(2026, 8, 24, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	dbPath := filepath.Join(t.TempDir(), "session.sqlite3")

	prev, err := NewReceiptManager(dbPath, clock.Now)
	if err != nil {
		t.Fatalf("prev session: %v", err)
	}
	stale, _ := prev.IssueReceipt("brain", []string{"old/**"}, 30*time.Second, withConcernBDisabled())
	prev.Close()

	clock.Advance(time.Hour)

	next, err := NewReceiptManager(dbPath, clock.Now)
	if err != nil {
		t.Fatalf("next session: %v", err)
	}
	defer next.Close()
	active, err := next.ListActiveReceipts()
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(active) != 0 {
		t.Fatalf("expired receipts leaked across sessions: %+v", active)
	}
	var expired *ExpiredError
	_, err = next.ValidateAndConsume(stale.ReceiptID, "late-worker")
	if !errors.As(err, &expired) {
		t.Fatalf("want ExpiredError on late validate, got %v", err)
	}
}

func TestEndToEndIssueGatePromptDrainsActive(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	rc, err := m.IssueReceipt("brain", []string{"reports/**"}, time.Minute, withConcernBDisabled())
	if err != nil {
		t.Fatalf("issue: %v", err)
	}
	consumed, err := m.ValidateAndConsume(rc.ReceiptID, "task-e2e")
	if err != nil {
		t.Fatalf("gate consume: %v", err)
	}
	prompt, err := harness.BuildContractPromptWithReceipt(
		"write the report", "collector", "workspace_write",
		consumed.AllowedPaths,
		&harness.ReceiptRef{ReceiptID: consumed.ReceiptID, Issuer: consumed.Issuer},
	)
	if err != nil {
		t.Fatalf("gate prompt: %v", err)
	}
	if !strings.Contains(prompt, "Receipt ID: "+rc.ReceiptID) || !strings.Contains(prompt, "Issuer: brain") {
		t.Fatalf("prompt missing receipt identity:\n%s", prompt)
	}
	active, _ := m.ListActiveReceipts()
	if len(active) != 0 {
		t.Fatalf("receipt must be drained after gate use, got %d", len(active))
	}
}

func TestEndToEndRevokeThenGateRejectsWithNotFound(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	rc, _ := m.IssueReceipt("brain", []string{"reports/**"}, time.Minute, withConcernBDisabled())
	if _, err := m.RevokeReceipt(rc.ReceiptID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	_, err := m.ValidateAndConsume(rc.ReceiptID, "task-late")
	if err == nil || !strings.Contains(err.Error(), "write receipt not found") {
		t.Fatalf("revoked gate must reject with not-found, got %v", err)
	}
}

func TestEndToEndIssueThenConsumeViaGateDrainsList(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	rc, _ := m.IssueReceipt("brain", []string{"g/**"}, time.Minute, withConcernBDisabled())
	active, _ := m.ListActiveReceipts()
	if len(active) != 1 {
		t.Fatalf("pre-consume list = %d, want 1", len(active))
	}
	if _, err := m.ValidateAndConsume(rc.ReceiptID, "gate-task"); err != nil {
		t.Fatalf("gate consume: %v", err)
	}
	active, _ = m.ListActiveReceipts()
	if len(active) != 0 {
		t.Fatalf("post-consume list = %d, want 0", len(active))
	}
}

// ---------------------------------------------------------------------------
// Coverage hardening - drive error branches that the positive tests miss.
// ---------------------------------------------------------------------------

func TestListActiveReceiptsReportsTamperedJSON(t *testing.T) {
	// Corrupt allowed_paths_json to force the unmarshal error branch in
	// ListActiveReceipts. This is the only way to drive that path because
	// json.Marshal of []string cannot fail.
	dbPath := filepath.Join(t.TempDir(), "tamper.sqlite3")
	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	rc := mustIssue(t, m, validIssuer, []string{"x/**"}, time.Minute)
	if err := m.Close(); err != nil {
		t.Fatalf("close before tamper: %v", err)
	}

	raw := openRawDB(t, dbPath)
	if _, err := raw.Exec(
		"UPDATE write_receipts SET allowed_paths_json = ? WHERE receipt_id = ?",
		"{not-json", rc.ReceiptID,
	); err != nil {
		t.Fatalf("tamper exec: %v", err)
	}
	_ = raw.Close()

	m2, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("reopen tampered db: %v", err)
	}
	defer m2.Close()

	_, err = m2.ListActiveReceipts()
	if err == nil {
		t.Fatal("ListActiveReceipts must fail on corrupted allowed_paths_json")
	}
	if !strings.Contains(err.Error(), rc.ReceiptID) {
		t.Errorf("error %q must mention the failing receipt id", err.Error())
	}
}

// B-11 (#986): list surfaces must verify sig_tag during hydration and mark
// rows whose stored payload no longer matches the signature, instead of
// silently exposing tampered authorization data. Tampered rows stay visible
// for audit with signature_valid=false.
func TestListReceiptsMarksTamperedRowsSignatureInvalid(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sig-tamper.sqlite3")
	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	rc := mustIssue(t, m, validIssuer, []string{"x/**"}, time.Minute)
	if err := m.Close(); err != nil {
		t.Fatalf("close before tamper: %v", err)
	}

	// Tamper allowed_paths to a *valid* JSON payload different from the
	// signed one; the stored signature no longer covers the row contents.
	raw := openRawDB(t, dbPath)
	if _, err := raw.Exec(
		"UPDATE write_receipts SET allowed_paths_json = ? WHERE receipt_id = ?",
		`["tampered/**"]`, rc.ReceiptID,
	); err != nil {
		t.Fatalf("tamper exec: %v", err)
	}
	_ = raw.Close()

	m2, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("reopen tampered db: %v", err)
	}
	defer m2.Close()

	active, err := m2.ListActiveReceipts()
	if err != nil {
		t.Fatalf("ListActiveReceipts: %v", err)
	}
	if len(active) != 1 {
		t.Fatalf("tampered row must stay visible, got %d rows", len(active))
	}
	if active[0].SignatureValid == nil || *active[0].SignatureValid {
		t.Fatalf("tampered active receipt must be marked signature_valid=false, got %+v", active[0].SignatureValid)
	}

	listed, err := m2.ListReceipts("", time.Time{}, "")
	if err != nil {
		t.Fatalf("ListReceipts: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("tampered row must stay visible in ListReceipts, got %d rows", len(listed))
	}
	if listed[0].SignatureValid == nil || *listed[0].SignatureValid {
		t.Fatalf("tampered receipt must be marked signature_valid=false, got %+v", listed[0].SignatureValid)
	}
}

// B-11 (#986) positive control: untampered rows hydrate with signature_valid=true.
func TestListReceiptsMarksUntamperedRowsSignatureValid(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sig-valid.sqlite3")
	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	defer m.Close()
	mustIssue(t, m, validIssuer, []string{"x/**"}, time.Minute)

	active, err := m.ListActiveReceipts()
	if err != nil {
		t.Fatalf("ListActiveReceipts: %v", err)
	}
	if len(active) != 1 || active[0].SignatureValid == nil || !*active[0].SignatureValid {
		t.Fatalf("untampered receipt must be marked signature_valid=true, got %+v", active)
	}

	listed, err := m.ListReceipts("", time.Time{}, "")
	if err != nil {
		t.Fatalf("ListReceipts: %v", err)
	}
	if len(listed) != 1 || listed[0].SignatureValid == nil || !*listed[0].SignatureValid {
		t.Fatalf("untampered receipt must be marked signature_valid=true in ListReceipts, got %+v", listed)
	}
}

func TestValidateAndConsumeReportsTamperedJSON(t *testing.T) {
	// Same tamper trick drives the json.Unmarshal error branch inside
	// ValidateAndConsume. The path executes after a successful commit, so
	// the receipt ends up consumed but the caller still receives the error.
	dbPath := filepath.Join(t.TempDir(), "consume-tamper.sqlite3")
	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	rc := mustIssue(t, m, validIssuer, []string{"y/**"}, time.Minute)
	if err := m.Close(); err != nil {
		t.Fatalf("close before tamper: %v", err)
	}

	raw := openRawDB(t, dbPath)
	if _, err := raw.Exec(
		"UPDATE write_receipts SET allowed_paths_json = ? WHERE receipt_id = ?",
		"{not-json", rc.ReceiptID,
	); err != nil {
		t.Fatalf("tamper exec: %v", err)
	}
	_ = raw.Close()

	m2, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("reopen tampered db: %v", err)
	}
	defer m2.Close()

	_, err = m2.ValidateAndConsume(rc.ReceiptID, "worker")
	if !errors.Is(err, signing.ErrInvalidSignature) {
		t.Fatalf("tampered paths must fail signature verification, got %v", err)
	}

	_, err = m2.ValidateAndConsume(rc.ReceiptID, "worker")
	if !errors.Is(err, signing.ErrInvalidSignature) {
		t.Errorf("retry must still fail closed on signature, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// Concern B (T021) — Receipt evolution for supervisor & backward compatibility
// ---------------------------------------------------------------------------

func TestReceiptBackwardCompatibility(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v1_legacy.sqlite3")

	// 1. Create a legacy v1 database without SupervisorMeta columns.
	raw := openRawDB(t, dbPath)
	legacySchema := `
	CREATE TABLE write_receipts (
		receipt_id         TEXT PRIMARY KEY,
		issuer             TEXT NOT NULL,
		allowed_paths_json TEXT NOT NULL,
		expires_at         REAL NOT NULL,
		consumed           INTEGER NOT NULL DEFAULT 0,
		consumer_task_id   TEXT,
		created_at         REAL NOT NULL
	);`
	if _, err := raw.Exec(legacySchema); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	if _, err := raw.Exec("PRAGMA user_version = 1"); err != nil {
		t.Fatalf("set legacy user_version: %v", err)
	}

	// 2. Insert a v1 receipt (no supervisor metadata).
	v1ID := uuid.NewString()
	pathsJSON, _ := json.Marshal([]string{"src/**", "pkg/**"})
	now := time.Now().UTC()
	expiry := now.Add(time.Hour)
	if _, err := raw.Exec(
		`INSERT INTO write_receipts
			(receipt_id, issuer, allowed_paths_json, expires_at, consumed, consumer_task_id, created_at)
		 VALUES (?, ?, ?, ?, 0, NULL, ?)`,
		v1ID, "legacy-brain", string(pathsJSON), timeToUnix(expiry), timeToUnix(now),
	); err != nil {
		t.Fatalf("insert legacy receipt: %v", err)
	}
	_ = raw.Close()

	// 3. Open with NewReceiptManager — should auto-migrate to v2.
	m, err := NewReceiptManager(dbPath, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewReceiptManager on v1 db: %v", err)
	}
	defer m.Close()

	// 4. Verify user_version is bumped to 2.
	rawVerify := openRawDB(t, dbPath)
	var version int
	if err := rawVerify.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != SchemaVersion {
		t.Errorf("user_version = %d, want %d", version, SchemaVersion)
	}
	_ = rawVerify.Close()

	// 5. Verify receipt via VerifyReceipt: MUST succeed and have SupervisorMeta == nil.
	vr, err := m.VerifyReceipt(v1ID)
	if err != nil {
		t.Fatalf("VerifyReceipt on pre-migration receipt failed: %v", err)
	}
	if vr.ReceiptID != v1ID {
		t.Errorf("ReceiptID = %q, want %q", vr.ReceiptID, v1ID)
	}
	if vr.Issuer != "legacy-brain" {
		t.Errorf("Issuer = %q, want %q", vr.Issuer, "legacy-brain")
	}
	if len(vr.AllowedPaths) != 2 || vr.AllowedPaths[0] != "src/**" {
		t.Errorf("AllowedPaths mismatch: %v", vr.AllowedPaths)
	}
	if vr.SupervisorMeta != nil {
		t.Errorf("SupervisorMeta on v1 receipt must be nil, got: %+v", vr.SupervisorMeta)
	}
	if vr.Consumed {
		t.Error("v1 receipt must not be marked consumed")
	}

	// 6. ValidateAndConsume on legacy receipt: MUST succeed and maintain nil SupervisorMeta.
	consumed, err := m.ValidateAndConsume(v1ID, "worker-migrated")
	if err != nil {
		t.Fatalf("ValidateAndConsume on pre-migration receipt failed: %v", err)
	}
	if !consumed.Consumed || consumed.ConsumerTaskID == nil || *consumed.ConsumerTaskID != "worker-migrated" {
		t.Errorf("unexpected consumed state: %+v", consumed)
	}
	if consumed.SupervisorMeta != nil {
		t.Errorf("consumed v1 receipt SupervisorMeta must be nil, got: %+v", consumed.SupervisorMeta)
	}
}

func TestReceiptNullHandling(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "nulls.sqlite3")
	now := time.Now().UTC()
	m, err := NewReceiptManager(dbPath, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	defer m.Close()

	// Insert row with explicit NULL in all four supervisor columns.
	raw := openRawDB(t, dbPath)
	nullRcID := uuid.NewString()
	pathsJSON, _ := json.Marshal([]string{"null-test/**"})
	exp := timeToUnix(now.Add(time.Hour))
	crt := timeToUnix(now)
	sigTag := seedReceiptSigTag(t, filepath.Dir(dbPath), nullRcID, "null-issuer", string(pathsJSON), exp, crt, "")
	if _, err := raw.Exec(
		`INSERT INTO write_receipts
			(receipt_id, issuer, allowed_paths_json, expires_at, consumed, consumer_task_id, created_at,
			 approach_idx, attempt_idx, rca_confidence, adr_path, sig_tag)
		 VALUES (?, ?, ?, ?, 0, NULL, ?, NULL, NULL, NULL, NULL, ?)`,
		nullRcID, "null-issuer", string(pathsJSON), exp, crt, sigTag,
	); err != nil {
		t.Fatalf("insert explicit NULL row: %v", err)
	}
	_ = raw.Close()

	// VerifyReceipt must treat NULLs as absent (SupervisorMeta == nil).
	vr, err := m.VerifyReceipt(nullRcID)
	if err != nil {
		t.Fatalf("VerifyReceipt on explicit NULL row failed: %v", err)
	}
	if vr.SupervisorMeta != nil {
		t.Errorf("SupervisorMeta must be nil for NULL columns, got %+v", vr.SupervisorMeta)
	}

	// ListActiveReceipts must also yield SupervisorMeta == nil.
	active, err := m.ListActiveReceipts()
	if err != nil {
		t.Fatalf("ListActiveReceipts: %v", err)
	}
	if len(active) != 1 {
		t.Fatalf("active count = %d, want 1", len(active))
	}
	if active[0].SupervisorMeta != nil {
		t.Errorf("active receipt SupervisorMeta must be nil for NULL columns, got %+v", active[0].SupervisorMeta)
	}

	// ValidateAndConsume must also succeed and yield SupervisorMeta == nil.
	consumed, err := m.ValidateAndConsume(nullRcID, "w-null")
	if err != nil {
		t.Fatalf("ValidateAndConsume on explicit NULL row failed: %v", err)
	}
	if consumed.SupervisorMeta != nil {
		t.Errorf("consumed receipt SupervisorMeta must be nil for NULL columns, got %+v", consumed.SupervisorMeta)
	}
}

func TestReceiptMigrationIdempotent(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "idempotent.sqlite3")

	// 1. Initial manager creates DB and migrates to v2.
	m1, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("first open: %v", err)
	}

	// Issue a receipt with SupervisorMeta.
	meta := &SupervisorMeta{
		ApproachIdx:   0,
		AttemptIdx:    1,
		RCAConfidence: 0.75,
		ADRPath:       "docs/decisions/0002-test.md",
	}
	r1, err := m1.IssueReceipt("brain", []string{"app/**"}, time.Minute, WithSupervisorMeta(meta), withConcernBDisabled())
	if err != nil {
		t.Fatalf("issue receipt on m1: %v", err)
	}
	if err := m1.Close(); err != nil {
		t.Fatalf("close m1: %v", err)
	}

	// 2. Re-open same DB with a second manager instance — migration runs again as no-op.
	m2, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("second open: %v", err)
	}
	defer m2.Close()

	// Verify the receipt issued under m1 verifies cleanly under m2.
	vr, err := m2.VerifyReceipt(r1.ReceiptID)
	if err != nil {
		t.Fatalf("VerifyReceipt on m2: %v", err)
	}
	if vr.SupervisorMeta == nil {
		t.Fatal("SupervisorMeta must be preserved after re-open")
	}
	if vr.SupervisorMeta.ApproachIdx != 0 || vr.SupervisorMeta.AttemptIdx != 1 ||
		vr.SupervisorMeta.RCAConfidence != 0.75 || vr.SupervisorMeta.ADRPath != "docs/decisions/0002-test.md" {
		t.Errorf("SupervisorMeta mismatch on m2: %+v", vr.SupervisorMeta)
	}

	// 3. Directly invoke migrateSupervisorSchema on a raw connection to prove idempotency under forced invocation.
	raw := openRawDB(t, dbPath)
	conn, err := raw.Conn(context.Background())
	if err != nil {
		t.Fatalf("pin raw conn: %v", err)
	}
	defer conn.Close()

	for i := 0; i < 3; i++ {
		if err := migrateSupervisorSchema(conn); err != nil {
			t.Fatalf("forced migrateSupervisorSchema iteration #%d failed: %v", i, err)
		}
	}
}

func TestReceiptSupervisorMetaRoundTrip(t *testing.T) {
	m := newTestManager(t)

	meta := &SupervisorMeta{
		ApproachIdx:   2,
		AttemptIdx:    0,
		RCAConfidence: 0.92,
		ADRPath:       "docs/decisions/0002-receipt-evolution-for-supervisor.md",
	}

	// 1. Issue receipt with WithSupervisorMeta.
	r, err := m.IssueReceipt(validIssuer, []string{"src/**", "tests/**"}, time.Hour, WithSupervisorMeta(meta), withConcernBDisabled())
	if err != nil {
		t.Fatalf("IssueReceipt with SupervisorMeta: %v", err)
	}
	if r.SupervisorMeta == nil {
		t.Fatal("expected non-nil SupervisorMeta on issued receipt")
	}
	if *r.SupervisorMeta != *meta {
		t.Errorf("issued SupervisorMeta = %+v, want %+v", *r.SupervisorMeta, *meta)
	}

	// 2. Verify receipt without consuming via VerifyReceipt.
	vr, err := m.VerifyReceipt(r.ReceiptID)
	if err != nil {
		t.Fatalf("VerifyReceipt: %v", err)
	}
	if vr.SupervisorMeta == nil {
		t.Fatal("expected non-nil SupervisorMeta on verified receipt")
	}
	if *vr.SupervisorMeta != *meta {
		t.Errorf("verified SupervisorMeta = %+v, want %+v", *vr.SupervisorMeta, *meta)
	}

	// 3. ListActiveReceipts includes SupervisorMeta.
	active, err := m.ListActiveReceipts()
	if err != nil {
		t.Fatalf("ListActiveReceipts: %v", err)
	}
	if len(active) != 1 {
		t.Fatalf("active count = %d, want 1", len(active))
	}
	if active[0].SupervisorMeta == nil {
		t.Fatal("expected non-nil SupervisorMeta in active listing")
	}
	if *active[0].SupervisorMeta != *meta {
		t.Errorf("listed SupervisorMeta = %+v, want %+v", *active[0].SupervisorMeta, *meta)
	}

	// 4. ValidateAndConsume preserves SupervisorMeta.
	consumed, err := m.ValidateAndConsume(r.ReceiptID, "worker-prov")
	if err != nil {
		t.Fatalf("ValidateAndConsume: %v", err)
	}
	if consumed.SupervisorMeta == nil {
		t.Fatal("expected non-nil SupervisorMeta on consumed receipt")
	}
	if *consumed.SupervisorMeta != *meta {
		t.Errorf("consumed SupervisorMeta = %+v, want %+v", *consumed.SupervisorMeta, *meta)
	}

	// 5. VerifyReceipt on consumed receipt still preserves SupervisorMeta and reflects Consumed=true.
	vConsumed, err := m.VerifyReceipt(r.ReceiptID)
	if err != nil {
		t.Fatalf("VerifyReceipt on consumed receipt: %v", err)
	}
	if !vConsumed.Consumed {
		t.Error("VerifyReceipt must reflect consumed=true")
	}
	if vConsumed.SupervisorMeta == nil || *vConsumed.SupervisorMeta != *meta {
		t.Errorf("post-consume verified SupervisorMeta = %+v, want %+v", vConsumed.SupervisorMeta, *meta)
	}
}

func TestVerifyReceiptExpired(t *testing.T) {
	base := time.Date(2026, 8, 29, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(base)
	m := newTestManagerWithClock(t, clock.Now)

	r, err := m.IssueReceipt("brain", []string{"exp/**"}, 30*time.Second, withConcernBDisabled())
	if err != nil {
		t.Fatalf("issue receipt: %v", err)
	}

	// Before expiry -> verification OK.
	if _, err := m.VerifyReceipt(r.ReceiptID); err != nil {
		t.Fatalf("verify before expiry failed: %v", err)
	}

	// Advance clock past TTL.
	clock.Advance(31 * time.Second)

	// After expiry -> VerifyReceipt returns ExpiredError.
	_, err = m.VerifyReceipt(r.ReceiptID)
	var expErr *ExpiredError
	if !errors.As(err, &expErr) {
		t.Fatalf("expected ExpiredError, got: %v", err)
	}
	if expErr.ReceiptID != r.ReceiptID {
		t.Errorf("ExpiredError.ReceiptID = %q, want %q", expErr.ReceiptID, r.ReceiptID)
	}
}

func TestVerifyReceiptNotFound(t *testing.T) {
	m := newTestManager(t)

	// Empty ID.
	if _, err := m.VerifyReceipt(""); err == nil {
		t.Error("VerifyReceipt('') must return error")
	} else {
		var notFound *NotFoundError
		if !errors.As(err, &notFound) {
			t.Errorf("expected NotFoundError, got %v", err)
		}
	}

	// Non-existent ID.
	missingID := uuid.NewString()
	if _, err := m.VerifyReceipt(missingID); err == nil {
		t.Error("VerifyReceipt(missingID) must return error")
	} else {
		var notFound *NotFoundError
		if !errors.As(err, &notFound) {
			t.Errorf("expected NotFoundError, got %v", err)
		}
	}
}

func TestVerifyReceiptTamperedJSON(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "verify-tamper.sqlite3")
	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	rc := mustIssue(t, m, validIssuer, []string{"z/**"}, time.Minute)
	_ = m.Close()

	raw := openRawDB(t, dbPath)
	if _, err := raw.Exec(
		"UPDATE write_receipts SET allowed_paths_json = ? WHERE receipt_id = ?",
		"{corrupt-json", rc.ReceiptID,
	); err != nil {
		t.Fatalf("tamper exec: %v", err)
	}
	_ = raw.Close()

	m2, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer m2.Close()

	if _, err := m2.VerifyReceipt(rc.ReceiptID); err == nil {
		t.Fatal("VerifyReceipt must return error on corrupted JSON")
	}
}

func TestReceiptSchemaVersionRejectsUnsupported(t *testing.T) {
	cases := []struct {
		name    string
		version int
	}{
		{"future_version_99", 99},
		{"negative_version", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), tc.name+".sqlite3")
			raw := openRawDB(t, dbPath)
			if _, err := raw.Exec(fmt.Sprintf("PRAGMA user_version = %d", tc.version)); err != nil {
				t.Fatalf("set user_version: %v", err)
			}
			_ = raw.Close()

			_, err := NewReceiptManager(dbPath, nil)
			if err == nil {
				t.Fatalf("expected error for user_version %d, got nil", tc.version)
			}
			if !strings.Contains(err.Error(), "unsupported receipt schema version") {
				t.Errorf("error %q must mention 'unsupported receipt schema version'", err.Error())
			}
		})
	}
}

func TestReceiptErrorBranchesOnClosedDB(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "closed.sqlite3")
	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager: %v", err)
	}
	r := mustIssue(t, m, validIssuer, []string{"closed/**"}, time.Minute)

	// Close the underlying DB to simulate database errors.
	_ = m.Close()

	if _, err := m.IssueReceipt("brain", []string{"x/**"}, time.Minute, withConcernBDisabled()); err == nil {
		t.Error("IssueReceipt on closed DB must return error")
	}
	if _, err := m.ValidateAndConsume(r.ReceiptID, "w"); err == nil {
		t.Error("ValidateAndConsume on closed DB must return error")
	}
	if _, err := m.RevokeReceipt(r.ReceiptID); err == nil {
		t.Error("RevokeReceipt on closed DB must return error")
	}
	if _, err := m.ListActiveReceipts(); err == nil {
		t.Error("ListActiveReceipts on closed DB must return error")
	}
	if _, err := m.VerifyReceipt(r.ReceiptID); err == nil {
		t.Error("VerifyReceipt on closed DB must return error")
	}
}

func TestNewReceiptManagerInvalidPath(t *testing.T) {
	// An invalid path that cannot be initialized or permission-restricted.
	invalidPath := "/dev/null/impossible/path/db.sqlite3"
	if _, err := NewReceiptManager(invalidPath, nil); err == nil {
		t.Error("NewReceiptManager with invalid path must return error")
	}

	if m, err := NewReceiptManager(":memory:", nil); err != nil {
		t.Errorf("NewReceiptManager(':memory:') should succeed with ephemeral signer: %v", err)
	} else if err := m.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateSupervisorSchemaOnViewFails(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "view.sqlite3")
	raw := openRawDB(t, dbPath)
	if _, err := raw.Exec("CREATE VIEW write_receipts AS SELECT 1 AS receipt_id"); err != nil {
		t.Fatalf("create view: %v", err)
	}
	_ = raw.Close()

	// NewReceiptManager fails when migrateSupervisorSchema fails on a view.
	if _, err := NewReceiptManager(dbPath, nil); err == nil {
		t.Error("NewReceiptManager on view must fail schema migration")
	}
}

func TestInternalMigrationErrorBranches(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "internal_errors.sqlite3")
	raw := openRawDB(t, dbPath)
	conn, err := raw.Conn(context.Background())
	if err != nil {
		t.Fatalf("pin conn: %v", err)
	}
	// Close connection to force query errors.
	_ = conn.Close()

	if err := checkSchemaVersion(conn); err == nil {
		t.Error("checkSchemaVersion on closed conn must error")
	}
	if err := migrateSupervisorSchema(conn); err == nil {
		t.Error("migrateSupervisorSchema on closed conn must error")
	}
	rollbackInit(conn)

	// Test initialize on closed manager
	m := &Manager{db: raw, clock: time.Now}
	_ = raw.Close()
	if err := m.initialize(); err == nil {
		t.Error("initialize on closed DB must return error")
	}
}

func TestPartialSupervisorSchemaMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "partial.sqlite3")
	raw := openRawDB(t, dbPath)

	// Schema with only 2 of the 4 supervisor columns.
	partialSchema := `
	CREATE TABLE write_receipts (
		receipt_id         TEXT PRIMARY KEY,
		issuer             TEXT NOT NULL,
		allowed_paths_json TEXT NOT NULL,
		expires_at         REAL NOT NULL,
		consumed           INTEGER NOT NULL DEFAULT 0,
		consumer_task_id   TEXT,
		created_at         REAL NOT NULL,
		approach_idx       INTEGER,
		attempt_idx        INTEGER
	);`
	if _, err := raw.Exec(partialSchema); err != nil {
		t.Fatalf("create partial schema: %v", err)
	}
	_ = raw.Close()

	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("NewReceiptManager on partial schema: %v", err)
	}
	defer m.Close()

	// Verify all 4 columns are present now.
	r, err := m.IssueReceipt("brain", []string{"p/**"}, time.Minute, nil, WithSupervisorMeta(&SupervisorMeta{
		ApproachIdx:   0,
		AttemptIdx:    0,
		RCAConfidence: 0.8,
		ADRPath:       "docs/decisions/0002-test.md",
	}), withConcernBDisabled())
	if err != nil {
		t.Fatalf("IssueReceipt on migrated partial db: %v", err)
	}
	if r.SupervisorMeta.RCAConfidence != 0.8 {
		t.Errorf("RCAConfidence = %f, want 0.8", r.SupervisorMeta.RCAConfidence)
	}
}

func TestIssueWithCanonicalEnvelopeRoundTrip(t *testing.T) {
	m := newTestManager(t)
	env := &CanonicalEnvelope{
		SchemaURI:      "g8s://envelope/write-receipt/v1",
		FieldOrder:     []string{"receipt_id", "issuer", "allowed_paths"},
		RequiredFields: []string{"receipt_id"},
	}
	rs := &RuleGraphSnapshot{RulesetVersion: "v1.2.3", PipelineDigest: "deadbeef", ADRRef: "docs/adr/0001.md"}
	r, err := m.IssueReceipt("brain", []string{"src/**"}, time.Minute,
		WithCanonicalEnvelope(env),
		WithRuleGraph(rs),
		WithProvenanceContext("g8s/v0.9.0", "abc1234", "trace-xyz"),
	)
	if err != nil {
		t.Fatalf("IssueReceipt: %v", err)
	}
	if r.CanonicalEnvelope == nil || r.CanonicalEnvelope.SchemaURI != env.SchemaURI {
		t.Errorf("CanonicalEnvelope lost: %+v", r.CanonicalEnvelope)
	}
	if r.RuleGraphSnapshot == nil || r.RuleGraphSnapshot.RulesetVersion != "v1.2.3" {
		t.Errorf("RuleGraphSnapshot lost: %+v", r.RuleGraphSnapshot)
	}
	if r.ProvenanceLineage == nil || r.ProvenanceLineage.ToolVersion != "g8s/v0.9.0" {
		t.Errorf("ProvenanceLineage lost: %+v", r.ProvenanceLineage)
	}
	if r.ProvenanceLineage.SourceCommit != "abc1234" {
		t.Errorf("SourceCommit = %q, want abc1234", r.ProvenanceLineage.SourceCommit)
	}
	if r.ProvenanceLineage.TraceID != "trace-xyz" {
		t.Errorf("TraceID = %q, want trace-xyz", r.ProvenanceLineage.TraceID)
	}

	got, err := m.ValidateAndConsume(r.ReceiptID, "worker-1")
	if err != nil {
		t.Fatalf("ValidateAndConsume: %v", err)
	}
	if got.CanonicalEnvelope == nil || got.CanonicalEnvelope.SchemaURI != env.SchemaURI {
		t.Errorf("CanonicalEnvelope not persisted: %+v", got.CanonicalEnvelope)
	}
	if len(got.CanonicalEnvelope.FieldOrder) != 3 {
		t.Errorf("FieldOrder len = %d, want 3", len(got.CanonicalEnvelope.FieldOrder))
	}
	if got.RuleGraphSnapshot == nil || got.RuleGraphSnapshot.PipelineDigest != "deadbeef" {
		t.Errorf("PipelineDigest not persisted: %+v", got.RuleGraphSnapshot)
	}
	if got.ProvenanceLineage == nil {
		t.Fatal("ProvenanceLineage lost after consume")
	}
	if len(got.ProvenanceLineage.ActorChain) != 2 {
		t.Errorf("ActorChain after consume = %v, want 2 entries", got.ProvenanceLineage.ActorChain)
	}
	if got.ProvenanceLineage.ActorChain[1] != "worker-1" {
		t.Errorf("ActorChain[1] = %q, want worker-1", got.ProvenanceLineage.ActorChain[1])
	}
}

func TestConcernBDefaultEnforcesMissingEnvelope(t *testing.T) {
	m := newTestManager(t)
	rs := &RuleGraphSnapshot{RulesetVersion: "v1", PipelineDigest: "x"}
	_, err := m.IssueReceipt("brain", []string{"src/**"}, time.Minute,
		WithRuleGraph(rs),
	)
	if err != ErrEnvelopeRequired {
		t.Errorf("err = %v, want ErrEnvelopeRequired", err)
	}
}

func TestConcernBDefaultEnforcesBadSchemaURI(t *testing.T) {
	m := newTestManager(t)
	env := &CanonicalEnvelope{
		SchemaURI:  "https://evil.example.com/schema",
		FieldOrder: []string{"a"},
	}
	rs := &RuleGraphSnapshot{RulesetVersion: "v1", PipelineDigest: "x"}
	_, err := m.IssueReceipt("brain", []string{"src/**"}, time.Minute,
		WithCanonicalEnvelope(env),
		WithRuleGraph(rs),
	)
	if err != ErrEnvelopeSchemaURI {
		t.Errorf("err = %v, want ErrEnvelopeSchemaURI", err)
	}
}

func TestConcernBDefaultEnforcesEmptyFieldOrder(t *testing.T) {
	m := newTestManager(t)
	env := &CanonicalEnvelope{SchemaURI: "g8s://envelope/write-receipt/v1"}
	rs := &RuleGraphSnapshot{RulesetVersion: "v1", PipelineDigest: "x"}
	_, err := m.IssueReceipt("brain", []string{"src/**"}, time.Minute,
		WithCanonicalEnvelope(env),
		WithRuleGraph(rs),
	)
	if err != ErrEnvelopeFieldOrder {
		t.Errorf("err = %v, want ErrEnvelopeFieldOrder", err)
	}
}

func TestConcernBDefaultEnforcesMissingRuleGraph(t *testing.T) {
	m := newTestManager(t)
	env := &CanonicalEnvelope{
		SchemaURI:  "g8s://envelope/write-receipt/v1",
		FieldOrder: []string{"a"},
	}
	_, err := m.IssueReceipt("brain", []string{"src/**"}, time.Minute,
		WithCanonicalEnvelope(env),
	)
	if err != ErrRuleGraphRequired {
		t.Errorf("err = %v, want ErrRuleGraphRequired", err)
	}
}

func TestReceiptIDsAreUnique(t *testing.T) {
	m := newTestManager(t)
	seen := make(map[string]struct{})
	for i := 0; i < 100; i++ {
		r, err := m.IssueReceipt("brain", []string{"a/**"}, time.Minute, withConcernBDisabled())
		if err != nil {
			t.Fatalf("IssueReceipt[%d]: %v", i, err)
		}
		if _, dup := seen[r.ReceiptID]; dup {
			t.Fatalf("duplicate receipt id at iteration %d: %s", i, r.ReceiptID)
		}
		seen[r.ReceiptID] = struct{}{}
	}
	if len(seen) != 100 {
		t.Errorf("collected %d unique ids, want 100", len(seen))
	}
}

func TestLegacyReceiptsRemainReadableAfterMigration(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.sqlite3")
	{
		m, err := NewReceiptManager(dbPath, nil)
		if err != nil {
			t.Fatalf("open v0.8.0 manager: %v", err)
		}
		r, err := m.IssueReceipt("brain", []string{"legacy/**"}, time.Minute,
			WithSupervisorMeta(&SupervisorMeta{ApproachIdx: 1, AttemptIdx: 2, RCAConfidence: 0.5, ADRPath: "x"}),
			withConcernBDisabled(),
		)
		if err != nil {
			t.Fatalf("legacy IssueReceipt: %v", err)
		}
		if r.CanonicalEnvelope != nil || r.RuleGraphSnapshot != nil {
			t.Errorf("legacy receipt should have no Concern B brain-tier fields: %+v", r)
		}
		if r.ProvenanceLineage == nil {
			t.Errorf("ProvenanceLineage must auto-fill even on legacy-style call: %+v", r)
		}
		_ = m.Close()
	}
	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("reopen v0.9.0 manager: %v", err)
	}
	defer m.Close()
	active, err := m.ListActiveReceipts()
	if err != nil {
		t.Fatalf("ListActiveReceipts after migration: %v", err)
	}
	if len(active) != 1 {
		t.Fatalf("legacy receipt lost after migration: %d active", len(active))
	}
	if active[0].CanonicalEnvelope != nil {
		t.Errorf("migrated legacy receipt should still have nil CanonicalEnvelope")
	}
	if active[0].ProvenanceLineage == nil {
		t.Errorf("migrated legacy receipt should auto-fill ProvenanceLineage on next issue, but list may not auto-fill — accept nil here, re-check via fresh IssueReceipt")
	}
}

func TestPurgeExpiredBoundedAndConditional(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC))
	m := newTestManagerWithClock(t, clk.Now)

	mkReceipt := func(label string, ttl time.Duration) string {
		r, err := m.IssueReceipt("brain-"+label, []string{label + "/**"}, ttl, withConcernBDisabled())
		if err != nil {
			t.Fatalf("IssueReceipt %s: %v", label, err)
		}
		return r.ReceiptID
	}

	freshID := mkReceipt("fresh", time.Hour)
	consumedID := mkReceipt("consumed", time.Hour)
	if _, err := m.ValidateAndConsume(consumedID, "w"); err != nil {
		t.Fatalf("consume: %v", err)
	}
	expiredID := mkReceipt("expired", 5*time.Second)
	clk.Advance(60 * time.Second)

	purged, err := m.PurgeExpired(30*time.Second, 100)
	if err != nil {
		t.Fatalf("PurgeExpired: %v", err)
	}
	if purged < 1 {
		t.Errorf("purged = %d, want >= 1 (consumed + expired)", purged)
	}

	if _, err := m.VerifyReceipt(freshID); err != nil {
		t.Errorf("fresh receipt should survive: %v", err)
	}
	if _, err := m.VerifyReceipt(expiredID); err == nil {
		t.Errorf("expired receipt should still be unreadable (TTL check) — got nil")
	}
}

func TestPurgeExpiredRespectsMaxRows(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC))
	m := newTestManagerWithClock(t, clk.Now)
	for i := 0; i < 10; i++ {
		r, err := m.IssueReceipt("brain", []string{"x/**"}, time.Hour, withConcernBDisabled())
		if err != nil {
			t.Fatalf("IssueReceipt: %v", err)
		}
		if _, err := m.ValidateAndConsume(r.ReceiptID, "w"); err != nil {
			t.Fatalf("consume: %v", err)
		}
	}
	clk.Advance(60 * time.Second)

	purged, err := m.PurgeExpired(30*time.Second, 3)
	if err != nil {
		t.Fatalf("PurgeExpired: %v", err)
	}
	if purged != 3 {
		t.Errorf("purged = %d, want exactly 3 (bounded by maxRows)", purged)
	}

	purged2, err := m.PurgeExpired(30*time.Second, 100)
	if err != nil {
		t.Fatalf("PurgeExpired second call: %v", err)
	}
	if purged2 != 7 {
		t.Errorf("second purge = %d, want 7 remaining", purged2)
	}
}

func TestPurgeExpiredRejectsBadArgs(t *testing.T) {
	m := newTestManager(t)
	if _, err := m.PurgeExpired(time.Minute, 0); err == nil {
		t.Error("PurgeExpired(maxRows=0) must error")
	}
	if _, err := m.PurgeExpired(-time.Second, 10); err == nil {
		t.Error("PurgeExpired(negative maxAge) must error")
	}
}

func seedReceiptSigTag(t *testing.T, stateDir, receiptID, issuer, pathsJSON string, expiresAt, createdAt float64, claimJSON string) string {
	t.Helper()
	priv, _, err := signing.EnsureOrLoadF0Signer(stateDir)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	return FormatMonotoneReceiptSig(priv, receiptID, issuer, pathsJSON, expiresAt, createdAt, claimJSON)
}

func TestIssueReceiptRejectsWorkerTier(t *testing.T) {
	m := newTestManager(t)
	t.Setenv("G8S_TIER", "F1")
	_, err := m.IssueReceipt("worker", []string{"x/**"}, time.Minute, withConcernBDisabled())
	if !errors.Is(err, signing.ErrF0KeyAccessDenied) {
		t.Fatalf("got %v", err)
	}
}

func TestReceiptRejectsForgedSQLiteRow(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "forged.sqlite3")
	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	rc := mustIssue(t, m, validIssuer, []string{"z/**"}, time.Minute)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	raw := openRawDB(t, dbPath)
	if _, err := raw.Exec(`UPDATE write_receipts SET issuer = 'forged' WHERE receipt_id = ?`, rc.ReceiptID); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	m2, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	_, err = m2.VerifyReceipt(rc.ReceiptID)
	if !errors.Is(err, signing.ErrInvalidSignature) {
		t.Fatalf("got %v", err)
	}
}

func TestReceiptRejectsExtendedExpiresTamper(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "extend.sqlite3")
	now := time.Now().UTC()
	m, err := NewReceiptManager(dbPath, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	rc := mustIssue(t, m, validIssuer, []string{"t/**"}, time.Minute)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	raw := openRawDB(t, dbPath)
	if _, err := raw.Exec(`UPDATE write_receipts SET expires_at = expires_at + 3600 WHERE receipt_id = ?`, rc.ReceiptID); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	m2, err := NewReceiptManager(dbPath, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	_, err = m2.VerifyReceipt(rc.ReceiptID)
	if !errors.Is(err, signing.ErrInvalidSignature) {
		t.Fatalf("extended expires must fail monotone ceiling, got %v", err)
	}
}

func TestReceiptDatabaseFileMode0600(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix perm test")
	}
	dbPath := filepath.Join(t.TempDir(), "perms.sqlite3")
	m, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("db mode %o", fi.Mode().Perm())
	}
}

func TestNewReceiptManager_ConcurrentColdOpenAndIssue(t *testing.T) {
	stateDir := t.TempDir()
	if _, _, err := signing.EnsureOrLoadF0Signer(stateDir); err != nil {
		t.Fatalf("bootstrap F0 signer: %v", err)
	}
	dbPath := filepath.Join(stateDir, "receipts.db")

	const workers = 8
	start := make(chan struct{})
	ids := make([]string, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			mgr, err := NewReceiptManager(dbPath, nil)
			if err != nil {
				t.Errorf("worker %d NewReceiptManager: %v", i, err)
				return
			}
			defer mgr.Close()
			r, err := mgr.IssueReceipt(fmt.Sprintf("f0-coord-%d", i), []string{"pkg/**"}, 60*time.Second, withConcernBDisabled())
			if err != nil {
				t.Errorf("worker %d IssueReceipt: %v", i, err)
				return
			}
			ids[i] = r.ReceiptID
		}()
	}
	close(start)
	wg.Wait()

	seen := make(map[string]struct{}, workers)
	for i, id := range ids {
		if id == "" {
			t.Fatalf("worker %d produced empty receipt ID", i)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate receipt ID %q", id)
		}
		seen[id] = struct{}{}
	}

	checkMgr, err := NewReceiptManager(dbPath, nil)
	if err != nil {
		t.Fatalf("reopen receipt manager: %v", err)
	}
	defer checkMgr.Close()
	active, err := checkMgr.ListActiveReceipts()
	if err != nil {
		t.Fatalf("ListActiveReceipts: %v", err)
	}
	if len(active) != workers {
		t.Fatalf("active receipts = %d, want %d", len(active), workers)
	}
}
