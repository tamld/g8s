// Package receipt implements zero-trust write receipts for delegated
// workspace mutations.
//
// A Brain-tier orchestrator issues single-use, TTL-bounded, path-scoped
// receipts that Worker-tier tasks must present before performing any write.
// Receipt state lives in a Zero-CGO SQLite database (modernc.org/sqlite) in
// WAL mode, supporting coordinated access from independent processes.
//
// All time-dependent behavior accepts an injectable clock function so tests
// can drive expiry deterministically without sleeping.
package receipt

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/tamld/g8s/internal/pathutil"
	"github.com/tamld/g8s/internal/signing"

	_ "modernc.org/sqlite" // Pure-Go SQLite driver; Zero-CGO constitution axiom.
)

// Receipt bounds enforced by IssueReceipt.
const (
	minTTL = time.Second
	maxTTL = 3600 * time.Second
)

// SQLite PRAGMA synchronous modes for the receipt handles (issue #984 C-2).
const (
	// synchronousModeNormal defers WAL fsyncs to checkpoint time: fast per
	// commit, but the last commits before an OS crash / power loss can roll
	// back. Correct for the issue hot path — a lost issue commit fails
	// closed (the receipt never validates), so no replay window opens.
	synchronousModeNormal = 1
	// synchronousModeFull fsyncs the WAL on every commit. Required for
	// consume paths: a rolled-back acknowledged consume (or revoke) turns an
	// already-used / revoked receipt back into a replayable one.
	synchronousModeFull = 2
)

// SchemaVersion defines the current SQLite database schema generation for write receipts.
// Version 1: original write receipts schema.
// Version 2: additive supervisor metadata columns (approach_idx, attempt_idx, rca_confidence, adr_path).
// Version 3: additive Concern B columns for provenance-and-replay context
//
//	(canonical_envelope, rule_graph_snapshot, provenance_lineage).
//
// Version 4: persisted mesh claim projection (ADR-0038).
// Version 5: Ed25519 monotone ceiling sig_tag (issue #919).
const SchemaVersion = 5

// Sentinel errors returned wrapped by typed errors below.
var (
	// ErrEmptyPaths is returned when AllowedPaths is missing entirely.
	ErrEmptyPaths = errors.New("allowed_paths must not be empty")
	// ErrTTLBounds is returned when the requested TTL is outside [1s, 3600s].
	ErrTTLBounds = errors.New("ttl_seconds must be between 1 and 3600")
	// ErrEnvelopeRequired is returned when a Brain-tier caller omits
	// CanonicalEnvelope on IssueReceipt.
	ErrEnvelopeRequired = errors.New("canonical envelope required for Brain-tier issuance")
	// ErrEnvelopeSchemaURI is returned when CanonicalEnvelope.SchemaURI does
	// not satisfy the required g8s:// prefix.
	ErrEnvelopeSchemaURI = errors.New("canonical envelope schema_uri must start with g8s://")
	// ErrEnvelopeFieldOrder is returned when CanonicalEnvelope.FieldOrder is empty.
	ErrEnvelopeFieldOrder = errors.New("canonical envelope field_order must not be empty")
	// ErrRuleGraphRequired is returned when a Brain-tier caller omits
	// RuleGraphSnapshot on IssueReceipt.
	ErrRuleGraphRequired = errors.New("rule graph snapshot required for Brain-tier issuance")
)

// envelopeSchemaPrefix is the required prefix for CanonicalEnvelope.SchemaURI.
const envelopeSchemaPrefix = "g8s://"

// NotFoundError reports that a receipt ID has no matching row.
type NotFoundError struct{ ReceiptID string }

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("write receipt not found: %s", e.ReceiptID)
}

// AlreadyConsumedError reports that a receipt was validated once and can
// never validate again (single-use guarantee).
type AlreadyConsumedError struct{ ReceiptID, ConsumerTaskID string }

func (e *AlreadyConsumedError) Error() string {
	if e.ConsumerTaskID != "" {
		return fmt.Sprintf("write receipt already consumed: %s (by task %s)", e.ReceiptID, e.ConsumerTaskID)
	}
	return fmt.Sprintf("write receipt already consumed: %s", e.ReceiptID)
}

// ExpiredError reports that a receipt's TTL elapsed before consumption.
type ExpiredError struct {
	ReceiptID string
	Elapsed   time.Duration
}

func (e *ExpiredError) Error() string {
	return fmt.Sprintf("write receipt expired: %s (expired %.0fs ago)", e.ReceiptID, e.Elapsed.Seconds())
}

// SupervisorMeta holds supervisor-tier provenance and decision linkage
// for a write receipt.
type SupervisorMeta struct {
	ApproachIdx   int     `json:"approach_idx"`
	AttemptIdx    int     `json:"attempt_idx"`
	RCAConfidence float64 `json:"rca_confidence"`
	ADRPath       string  `json:"adr_path"`
}

// CanonicalEnvelope pins the wire format used by the receipt issuer so that
// downstream parsers can decode receipts regardless of tool version drift.
type CanonicalEnvelope struct {
	SchemaURI      string   `json:"schema_uri"`
	FieldOrder     []string `json:"field_order"`
	RequiredFields []string `json:"required_fields"`
}

// RuleGraphSnapshot pins the rule registry state at issue time so that
// receipts remain replayable after the registry evolves.
type RuleGraphSnapshot struct {
	RulesetVersion string `json:"ruleset_version"`
	PipelineDigest string `json:"pipeline_digest"`
	ADRRef         string `json:"adr_ref,omitempty"`
}

// ProvenanceLineage records actor chain, trace ID, tool version, and source
// commit at issue time for forensic audit. Auto-populated by IssueReceipt.
type ProvenanceLineage struct {
	IssuedBy     string   `json:"issued_by"`
	ToolVersion  string   `json:"tool_version"`
	TraceID      string   `json:"trace_id"`
	ActorChain   []string `json:"actor_chain"`
	SourceCommit string   `json:"source_commit"`
}

// WriteReceipt is the durable proof-of-authorization for one bounded write.
type WriteReceipt struct {
	ClaimBinding      *ClaimBinding      `json:"claim_binding,omitempty"`
	ReceiptID         string             `json:"receipt_id"`
	Issuer            string             `json:"issuer"`
	AllowedPaths      []string           `json:"allowed_paths"`
	ExpiresAt         time.Time          `json:"expires_at"`
	Consumed          bool               `json:"consumed"`
	ConsumerTaskID    *string            `json:"consumer_task_id,omitempty"`
	CreatedAt         time.Time          `json:"created_at"`
	SupervisorMeta    *SupervisorMeta    `json:"supervisor_meta,omitempty"`
	CanonicalEnvelope *CanonicalEnvelope `json:"canonical_envelope,omitempty"`
	RuleGraphSnapshot *RuleGraphSnapshot `json:"rule_graph_snapshot,omitempty"`
	ProvenanceLineage *ProvenanceLineage `json:"provenance_lineage,omitempty"`
	Signature         string             `json:"signature,omitempty"`
	// SignatureValid reports whether the stored sig_tag verified against the
	// stored row contents during list hydration (B-11, #986). Nil on paths
	// that do not perform row verification (issue/consume responses); false
	// means the row is tampered or unsigned and must not be trusted.
	SignatureValid *bool `json:"signature_valid,omitempty"`
}

// IssueOption configures optional receipt issuance attributes.
type IssueOption func(*issueOptions)

type issueOptions struct {
	claimBinding      *ClaimBinding
	supervisorMeta    *SupervisorMeta
	canonicalEnvelope *CanonicalEnvelope
	ruleGraph         *RuleGraphSnapshot
	requireConcernB   bool
	toolVersion       string
	sourceCommit      string
	traceID           string
}

// requireConcernBDefault is the strictness default for IssueReceipt: callers
// MUST provide CanonicalEnvelope and RuleGraphSnapshot. Use
// withConcernBDisabled to opt out (in-package legacy migration scaffolding
// and tests only; the option is unexported by design).
const requireConcernBDefault = true

// WithSupervisorMeta attaches supervisor-tier provenance metadata to the issued receipt.
func WithSupervisorMeta(meta *SupervisorMeta) IssueOption {
	return func(o *issueOptions) {
		o.supervisorMeta = meta
	}
}

// WithCanonicalEnvelope attaches the canonical wire-format envelope to the
// issued receipt. Validates SchemaURI prefix and FieldOrder non-emptiness;
// returns an error from IssueReceipt on validation failure.
func WithCanonicalEnvelope(env *CanonicalEnvelope) IssueOption {
	return func(o *issueOptions) {
		o.canonicalEnvelope = env
	}
}

// WithRuleGraph attaches the rule-registry snapshot to the issued receipt.
func WithRuleGraph(rs *RuleGraphSnapshot) IssueOption {
	return func(o *issueOptions) {
		o.ruleGraph = rs
	}
}

// withConcernBDisabled opts out of the Concern B (provenance-and-replay)
// enforcement. Unexported: callers outside this package cannot bypass the
// default-on invariant. Used only by legacy migration scaffolding and
// in-package tests that exercise non-Brain-tier receipt issuance.
func withConcernBDisabled() IssueOption {
	return func(o *issueOptions) {
		o.requireConcernB = false
	}
}

// WithProvenanceContext provides runtime-derived provenance fields. Empty
// values are accepted (system can fill later) but supplying them keeps
// provenance self-contained for tests and non-default builds.
func WithProvenanceContext(toolVersion, sourceCommit, traceID string) IssueOption {
	return func(o *issueOptions) {
		o.toolVersion = toolVersion
		o.sourceCommit = sourceCommit
		o.traceID = traceID
	}
}

// ReceiptManager is the durable API surface of the receipt engine.
type ReceiptManager interface {
	IssueReceipt(issuer string, allowedPaths []string, ttl time.Duration, opts ...IssueOption) (*WriteReceipt, error)
	ValidateAndConsume(receiptID string, consumerTaskID string) (*WriteReceipt, error)
	RevokeReceipt(receiptID string) (bool, error)
	ListActiveReceipts() ([]*WriteReceipt, error)
	ListReceipts(taskID string, since time.Time, verdict string) ([]*WriteReceipt, error)
	VerifyReceipt(receiptID string) (*WriteReceipt, error)
	PurgeExpired(maxAge time.Duration, maxRows int) (int64, error)
}

// Manager is the SQLite-backed ReceiptManager implementation.
type Manager struct {
	db *sql.DB
	// consumeDB is the dedicated durability handle for consume paths (issue
	// #984 C-2): ValidateAndConsume and RevokeReceipt destroy single-use
	// authorization state, and an acknowledged consume/revoke that rolls
	// back on OS crash / power loss makes an already-used or revoked receipt
	// replayable. Its DSN pins synchronous(FULL) so every consume-path
	// commit fsyncs. Consume and revoke are rare, so the per-commit fsync
	// cost is acceptable there; the issue hot path (bulk dispatch
	// throughput) stays on the NORMAL pool. For in-memory databases a second
	// handle would be a separate empty database, so the handle aliases db.
	consumeDB *sql.DB
	mu        sync.Mutex
	clock     func() time.Time
	stateDir  string
	pubKey    ed25519.PublicKey
}

const schema = `
CREATE TABLE IF NOT EXISTS write_receipts (
	receipt_id         TEXT PRIMARY KEY,
	issuer             TEXT NOT NULL,
	allowed_paths_json TEXT NOT NULL,
	expires_at         REAL NOT NULL,
	consumed           INTEGER NOT NULL DEFAULT 0,
	consumer_task_id   TEXT,
	created_at         REAL NOT NULL,
	approach_idx       INTEGER,
	attempt_idx        INTEGER,
	rca_confidence     REAL,
	adr_path           TEXT,
	envelope_schema_uri           TEXT,
	envelope_field_order_json     TEXT,
	envelope_required_fields_json TEXT,
	ruleset_version               TEXT,
	pipeline_digest               TEXT,
	adr_ref                       TEXT,
	issued_by                     TEXT,
	tool_version                  TEXT,
	trace_id                      TEXT,
	actor_chain_json              TEXT,
	source_commit                 TEXT,
	claim_binding_json            TEXT,
	sig_tag                       TEXT
);`

// NewReceiptManager opens (or creates) the receipt database at dbPath and
// applies the WAL-mode schema and migrations. A nil clock defaults to time.Now;
// supply a custom clock for deterministic expiry testing. The database file is
// restricted to owner-only permissions (0600).
func NewReceiptManager(dbPath string, clock func() time.Time) (*Manager, error) {
	if clock == nil {
		clock = time.Now
	}
	if err := pathutil.PrepareSQLiteFile(dbPath); err != nil {
		return nil, fmt.Errorf("prepare receipt database %q: %w", dbPath, err)
	}
	stateDir := ""
	if !signing.IsInMemorySQLitePath(dbPath) {
		stateDir = filepath.Dir(signing.CleanSQLiteFilePath(dbPath))
	}
	pubKey, err := signing.LoadF0Verifier(stateDir)
	if err != nil {
		return nil, fmt.Errorf("load F0 verifier for %q: %w", dbPath, err)
	}
	// Issue hot path stays on synchronous(NORMAL): per-commit fsyncs here
	// blew the 1000-issue dispatch budget on windows-latest (~52ms each),
	// and a lost issue commit fails closed (the receipt never validates).
	// Consume-path durability is carried by the dedicated consumeDB handle
	// below, whose DSN pins synchronous(FULL) (issue #984 C-2).
	dsn := pathutil.SQLiteURI(dbPath, "_txlock=immediate&_pragma=busy_timeout(30000)&_pragma=synchronous(NORMAL)")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open receipt database %q: %w", dbPath, err)
	}
	// #380: cap the connection pool for SQLite WAL.
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(3)
	db.SetConnMaxLifetime(5 * time.Minute)
	m := &Manager{db: db, clock: clock, stateDir: stateDir, pubKey: pubKey}
	if err := m.initialize(); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize receipt schema in %q: %w", dbPath, err)
	}
	// Dedicated durability handle for consume paths (issue #984 C-2). Opened
	// after the schema gate so it never participates in migrations; two
	// handles on one WAL file are safe (busy_timeout is set on both DSNs).
	if signing.IsInMemorySQLitePath(dbPath) {
		// A second handle on an in-memory database would be a separate empty
		// database; alias the main pool (power-loss durability is moot for a
		// RAM-backed DB anyway).
		m.consumeDB = db
	} else {
		consumeDSN := pathutil.SQLiteURI(dbPath, "_txlock=immediate&_pragma=busy_timeout(30000)&_pragma=synchronous(FULL)")
		consumeDB, cerr := sql.Open("sqlite", consumeDSN)
		if cerr != nil {
			db.Close()
			return nil, fmt.Errorf("open receipt consume handle %q: %w", dbPath, cerr)
		}
		// Consume/revoke calls are serialized by m.mu, so a single pooled
		// connection suffices and keeps every consume transaction on a
		// connection whose DSN pragma is verified below.
		consumeDB.SetMaxOpenConns(1)
		consumeDB.SetMaxIdleConns(1)
		if verr := verifyConsumeSyncPragma(consumeDB); verr != nil {
			consumeDB.Close()
			db.Close()
			return nil, fmt.Errorf("verify consume handle durability in %q: %w", dbPath, verr)
		}
		m.consumeDB = consumeDB
	}
	if err := pathutil.HardenSQLiteFiles(dbPath); err != nil {
		db.Close()
		return nil, fmt.Errorf("harden receipt database %q: %w", dbPath, err)
	}
	return m, nil
}

// verifyConsumeSyncPragma fails construction when the consume handle's DSN
// pragma did not land: a silently-NORMAL consume commit would reintroduce the
// #984 C-2 replay window (acknowledged consume lost on power loss) that this
// handle exists to close.
func verifyConsumeSyncPragma(db *sql.DB) error {
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("pin consume handle connection: %w", err)
	}
	defer func() {
		if cErr := conn.Close(); cErr != nil {
			fmt.Fprintf(os.Stderr, "warning: close consume pragma check connection: %v\n", cErr)
		}
	}()
	var mode int
	if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&mode); err != nil {
		return fmt.Errorf("read PRAGMA synchronous: %w", err)
	}
	if mode != synchronousModeFull {
		return fmt.Errorf("consume handle PRAGMA synchronous = %d, want %d (FULL)", mode, synchronousModeFull)
	}
	return nil
}

// Close releases both database handles, consume handle first so no consume
// transaction outlives the main pool shutdown.
func (m *Manager) Close() error {
	if m.consumeDB != nil && m.consumeDB != m.db {
		if err := m.consumeDB.Close(); err != nil {
			return errors.Join(err, m.db.Close())
		}
	}
	return m.db.Close()
}

func isReceiptSQLiteBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy")
}

func withReceiptBusyRetry(op func() error) error {
	const maxAttempts = 20
	backoff := 5 * time.Millisecond
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		err = op()
		if err == nil || !isReceiptSQLiteBusy(err) {
			return err
		}
		if attempt < maxAttempts-1 {
			time.Sleep(backoff)
			if backoff < 100*time.Millisecond {
				backoff *= 2
				if backoff > 100*time.Millisecond {
					backoff = 100 * time.Millisecond
				}
			}
		}
	}
	return err
}

// initialize runs the schema gate inside one EXCLUSIVE transaction on a single
// pinned connection: accept user_version 0 (fresh), 1 (legacy), or current;
// migrate schema by adding missing columns; reject unsupported versions.
func (m *Manager) initialize() error {
	conn, err := m.db.Conn(context.Background())
	if err != nil {
		return fmt.Errorf("pin initialization connection: %w", err)
	}
	defer conn.Close()

	// Configure WAL mode explicitly on file-backed DBs outside the DSN so busy
	// retry covers multi-process cold opens without breaking ":memory:" tests.
	if m.stateDir != "" {
		var journalMode string
		if err := conn.QueryRowContext(context.Background(), "PRAGMA journal_mode").Scan(&journalMode); err != nil || !strings.EqualFold(strings.TrimSpace(journalMode), "wal") {
			err = withReceiptBusyRetry(func() error {
				var mode string
				if qerr := conn.QueryRowContext(context.Background(), "PRAGMA journal_mode=WAL").Scan(&mode); qerr != nil {
					return qerr
				}
				if !strings.EqualFold(strings.TrimSpace(mode), "wal") {
					return fmt.Errorf("set journal_mode=WAL: got %q", mode)
				}
				return nil
			})
			if err != nil {
				return fmt.Errorf("enable WAL journal mode: %w", err)
			}
		}
	}

	// Fast-path: if database already matches current schema version, skip exclusive lock.
	var version int
	if err := withReceiptBusyRetry(func() error {
		return conn.QueryRowContext(context.Background(), "PRAGMA user_version").Scan(&version)
	}); err == nil && version == SchemaVersion {
		return nil
	}

	if err := withReceiptBusyRetry(func() error {
		_, execErr := conn.ExecContext(context.Background(), "BEGIN EXCLUSIVE")
		return execErr
	}); err != nil {
		return fmt.Errorf("begin exclusive schema transaction: %w", err)
	}

	var priorVersion int
	if err := conn.QueryRowContext(context.Background(), "PRAGMA user_version").Scan(&priorVersion); err != nil {
		rollbackInit(conn)
		return fmt.Errorf("read schema version before migration: %w", err)
	}
	if priorVersion == SchemaVersion {
		rollbackInit(conn)
		return nil
	}

	if err := checkSchemaVersion(conn); err != nil {
		rollbackInit(conn)
		return err
	}
	if _, err := conn.ExecContext(context.Background(), schema); err != nil {
		rollbackInit(conn)
		return fmt.Errorf("apply base schema: %w", err)
	}
	if err := migrateSupervisorSchema(conn); err != nil {
		rollbackInit(conn)
		return err
	}
	if err := migrateConcernBSchema(conn); err != nil {
		rollbackInit(conn)
		return err
	}
	if err := migrateSignatureSchema(conn, m.stateDir, priorVersion); err != nil {
		rollbackInit(conn)
		return err
	}
	if _, err := conn.ExecContext(context.Background(), fmt.Sprintf("PRAGMA user_version = %d", SchemaVersion)); err != nil {
		rollbackInit(conn)
		return fmt.Errorf("record schema version: %w", err)
	}
	if _, err := conn.ExecContext(context.Background(), "COMMIT"); err != nil {
		return fmt.Errorf("commit schema transaction: %w", err)
	}
	return nil
}

func checkSchemaVersion(conn *sql.Conn) error {
	var version int
	if err := conn.QueryRowContext(context.Background(), "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version < 0 || version > SchemaVersion {
		return fmt.Errorf("unsupported receipt schema version %d; expected %d", version, SchemaVersion)
	}
	return nil
}

func rollbackInit(conn *sql.Conn) {
	_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
}

// migrateSupervisorSchema is the idempotent migration for supervisor metadata columns.
// It inspects write_receipts columns via PRAGMA table_info and adds any missing
// column with ALTER TABLE ADD COLUMN.
func migrateSupervisorSchema(conn *sql.Conn) error {
	expected := map[string]string{
		"approach_idx":   "INTEGER",
		"attempt_idx":    "INTEGER",
		"rca_confidence": "REAL",
		"adr_path":       "TEXT",
	}
	present := map[string]struct{}{}
	rows, err := conn.QueryContext(context.Background(), "PRAGMA table_info(write_receipts)")
	if err != nil {
		return fmt.Errorf("inspect write_receipts columns: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return fmt.Errorf("scan write_receipts column info: %w", err)
		}
		present[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate write_receipts column info: %w", err)
	}

	for col, colType := range expected {
		if _, ok := present[col]; ok {
			continue
		}
		if _, err := conn.ExecContext(context.Background(),
			fmt.Sprintf("ALTER TABLE write_receipts ADD COLUMN %s %s", col, colType)); err != nil {
			return fmt.Errorf("migrate write_receipts.%s: %w", col, err)
		}
	}
	return nil
}

// migrateConcernBSchema is the idempotent migration for Concern B
// (provenance-and-replay context) columns. All columns are nullable so
// legacy v0.8.0 receipts remain readable.
func migrateConcernBSchema(conn *sql.Conn) error {
	expected := map[string]string{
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
	}
	present := map[string]struct{}{}
	rows, err := conn.QueryContext(context.Background(), "PRAGMA table_info(write_receipts)")
	if err != nil {
		return fmt.Errorf("inspect write_receipts columns for Concern B: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return fmt.Errorf("scan write_receipts column info for Concern B: %w", err)
		}
		present[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate write_receipts column info for Concern B: %w", err)
	}
	for col, colType := range expected {
		if _, ok := present[col]; ok {
			continue
		}
		if _, err := conn.ExecContext(context.Background(),
			fmt.Sprintf("ALTER TABLE write_receipts ADD COLUMN %s %s", col, colType)); err != nil {
			return fmt.Errorf("migrate write_receipts.%s: %w", col, err)
		}
	}
	return nil
}

func migrateSignatureSchema(conn *sql.Conn, stateDir string, priorVersion int) error {
	present := map[string]struct{}{}
	rows, err := conn.QueryContext(context.Background(), "PRAGMA table_info(write_receipts)")
	if err != nil {
		return fmt.Errorf("inspect write_receipts for sig_tag: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return err
		}
		present[name] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, ok := present["sig_tag"]; !ok {
		if _, err := conn.ExecContext(context.Background(),
			`ALTER TABLE write_receipts ADD COLUMN sig_tag TEXT`); err != nil {
			return fmt.Errorf("migrate write_receipts.sig_tag: %w", err)
		}
	}
	if priorVersion >= 1 && priorVersion < 5 {
		priv, _, err := signing.EnsureOrLoadF0Signer(stateDir)
		if err != nil {
			return err
		}
		dataRows, err := conn.QueryContext(context.Background(),
			`SELECT receipt_id, issuer, allowed_paths_json, expires_at, created_at, COALESCE(claim_binding_json,''), COALESCE(sig_tag,'')
			 FROM write_receipts WHERE sig_tag IS NULL OR sig_tag = ''`)
		if err != nil {
			return err
		}
		defer dataRows.Close()
		for dataRows.Next() {
			var receiptID, issuer, pathsJSON, claimJSON, existingSig string
			var expiresAt, createdAt float64
			if err := dataRows.Scan(&receiptID, &issuer, &pathsJSON, &expiresAt, &createdAt, &claimJSON, &existingSig); err != nil {
				return err
			}
			if existingSig != "" {
				continue
			}
			tag := FormatMonotoneReceiptSig(priv, receiptID, issuer, pathsJSON, expiresAt, createdAt, claimJSON)
			if _, err := conn.ExecContext(context.Background(),
				`UPDATE write_receipts SET sig_tag = ? WHERE receipt_id = ?`, tag, receiptID); err != nil {
				return err
			}
		}
		return dataRows.Err()
	}
	return nil
}

// FormatMonotoneReceiptSig signs a write receipt row with an expires-at monotone ceiling.
func FormatMonotoneReceiptSig(priv ed25519.PrivateKey, receiptID, issuer, pathsJSON string, issuedExpiresUnix, createdUnix float64, claimBindingJSON string) string {
	bits := math.Float64bits(issuedExpiresUnix)
	hexCeiling := fmt.Sprintf("%016x", bits)
	domainSig := signing.SignDomain(priv, "g8s.write_receipt.v1",
		receiptID, issuer, pathsJSON, hexCeiling,
		fmt.Sprintf("%016x", math.Float64bits(createdUnix)), claimBindingJSON)
	return fmt.Sprintf("rc1:%s:%s", hexCeiling, domainSig)
}

// VerifyMonotoneReceiptSig verifies a monotone receipt signature tag.
func VerifyMonotoneReceiptSig(pub ed25519.PublicKey, sigTag, receiptID, issuer, pathsJSON string, dbExpiresUnix, createdUnix float64, claimBindingJSON string) error {
	if !strings.HasPrefix(sigTag, "rc1:") {
		return signing.ErrInvalidSignature
	}
	rest := strings.TrimPrefix(sigTag, "rc1:")
	colon := strings.Index(rest, ":")
	if colon < 0 {
		return signing.ErrInvalidSignature
	}
	hexCeiling := rest[:colon]
	domainSig := rest[colon+1:]
	bits, err := strconvParseHexU64(hexCeiling)
	if err != nil {
		return signing.ErrInvalidSignature
	}
	issuedExpires := math.Float64frombits(bits)
	if dbExpiresUnix > issuedExpires+1e-6 {
		return signing.ErrInvalidSignature
	}
	return signing.VerifyDomain(pub, domainSig, "g8s.write_receipt.v1",
		receiptID, issuer, pathsJSON, hexCeiling,
		fmt.Sprintf("%016x", math.Float64bits(createdUnix)), claimBindingJSON)
}

func strconvParseHexU64(s string) (uint64, error) {
	if len(s) != 16 {
		return 0, fmt.Errorf("bad hex ceiling")
	}
	var bits uint64
	for i := 0; i < 16; i++ {
		c := s[i]
		var nibble uint64
		switch {
		case c >= '0' && c <= '9':
			nibble = uint64(c - '0')
		case c >= 'a' && c <= 'f':
			nibble = uint64(c-'a') + 10
		case c >= 'A' && c <= 'F':
			nibble = uint64(c-'A') + 10
		default:
			return 0, fmt.Errorf("bad hex")
		}
		bits = (bits << 4) | nibble
	}
	return bits, nil
}

func (m *Manager) checkReceiptSignature(receiptID, issuer, pathsJSON string, expiresAt, createdAt float64, sigTag string, claimBindingJSON sql.NullString) error {
	if strings.TrimSpace(sigTag) == "" {
		return signing.ErrInvalidSignature
	}
	claimJSON := ""
	if claimBindingJSON.Valid {
		claimJSON = claimBindingJSON.String
	}
	return VerifyMonotoneReceiptSig(m.pubKey, sigTag, receiptID, issuer, pathsJSON, expiresAt, createdAt, claimJSON)
}

// applyListSignatureCheck verifies the stored sig_tag against the row
// contents during list hydration (B-11, #986). Rows that fail verification
// stay visible for audit with signature_valid=false rather than being
// dropped or silently exposed as valid.
func (m *Manager) applyListSignatureCheck(r *WriteReceipt, receiptID, issuer, pathsJSON string, expiresAt, createdAt float64, sigTag string, claimBindingJSON sql.NullString) {
	if err := m.checkReceiptSignature(receiptID, issuer, pathsJSON, expiresAt, createdAt, sigTag, claimBindingJSON); err != nil {
		invalid := false
		r.SignatureValid = &invalid
		fmt.Fprintf(os.Stderr, "[warn] receipt: signature verification failed for %q during list hydration: %v\n", receiptID, err)
		return
	}
	valid := true
	r.SignatureValid = &valid
}

// IssueReceipt mints a single-use receipt scoped to allowedPaths with the
// given TTL. Optional supervisor metadata can be attached via WithSupervisorMeta.
// The caller identity is recorded verbatim; the engine performs no internal
// authentication (trust boundary is filesystem permissions and upstream harness gating).
func (m *Manager) IssueReceipt(issuer string, allowedPaths []string, ttl time.Duration, opts ...IssueOption) (*WriteReceipt, error) {
	if signingWorkerTierForbidden() {
		return nil, signing.ErrF0KeyAccessDenied
	}
	if len(allowedPaths) == 0 {
		return nil, ErrEmptyPaths
	}
	if ttl < minTTL || ttl > maxTTL {
		return nil, ErrTTLBounds
	}
	pathsJSON, err := json.Marshal(allowedPaths)
	if err != nil {
		return nil, fmt.Errorf("serialize allowed_paths: %w", err)
	}

	var options issueOptions
	options.requireConcernB = requireConcernBDefault
	for _, opt := range opts {
		if opt != nil {
			opt(&options)
		}
	}

	if options.requireConcernB {
		if options.canonicalEnvelope == nil {
			return nil, ErrEnvelopeRequired
		}
		if err := validateCanonicalEnvelope(options.canonicalEnvelope); err != nil {
			return nil, err
		}
		if options.ruleGraph == nil {
			return nil, ErrRuleGraphRequired
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.clock()
	if b := options.claimBinding; b != nil {
		if err := b.Validate(now); err != nil {
			return nil, err
		}
		if err := b.ValidatePaths(allowedPaths); err != nil {
			return nil, err
		}
		if remaining := b.ExpiresAt.Sub(now); ttl > remaining {
			ttl = remaining
		}
	}
	id := uuid.NewString()
	r := &WriteReceipt{
		ReceiptID:    id,
		Issuer:       issuer,
		AllowedPaths: append([]string(nil), allowedPaths...),
		ExpiresAt:    now.Add(ttl),
		CreatedAt:    now,
	}

	r.ClaimBinding = options.claimBinding
	var (
		approachIdx   sql.NullInt64
		attemptIdx    sql.NullInt64
		rcaConfidence sql.NullFloat64
		adrPath       sql.NullString
	)
	if meta := options.supervisorMeta; meta != nil {
		approachIdx = sql.NullInt64{Int64: int64(meta.ApproachIdx), Valid: true}
		attemptIdx = sql.NullInt64{Int64: int64(meta.AttemptIdx), Valid: true}
		rcaConfidence = sql.NullFloat64{Float64: meta.RCAConfidence, Valid: true}
		adrPath = sql.NullString{String: meta.ADRPath, Valid: true}
		r.SupervisorMeta = &SupervisorMeta{
			ApproachIdx:   meta.ApproachIdx,
			AttemptIdx:    meta.AttemptIdx,
			RCAConfidence: meta.RCAConfidence,
			ADRPath:       meta.ADRPath,
		}
	}

	var (
		envelopeSchemaURI    sql.NullString
		envelopeFieldOrder   sql.NullString
		envelopeRequiredFlds sql.NullString
		rulesetVersion       sql.NullString
		pipelineDigest       sql.NullString
		adrRefVal            sql.NullString
		issuedBy             sql.NullString
		toolVersion          sql.NullString
		traceID              sql.NullString
		actorChainJSON       sql.NullString
		sourceCommit         sql.NullString
		claimBindingJSON     sql.NullString
	)
	if r.ClaimBinding != nil {
		data, err := json.Marshal(r.ClaimBinding)
		if err != nil {
			return nil, err
		}
		claimBindingJSON = sql.NullString{String: string(data), Valid: true}
	}
	if env := options.canonicalEnvelope; env != nil {
		envelopeSchemaURI = sql.NullString{String: env.SchemaURI, Valid: true}
		if fo, ferr := json.Marshal(env.FieldOrder); ferr == nil {
			envelopeFieldOrder = sql.NullString{String: string(fo), Valid: true}
		}
		if rf, ferr := json.Marshal(env.RequiredFields); ferr == nil {
			envelopeRequiredFlds = sql.NullString{String: string(rf), Valid: true}
		}
		r.CanonicalEnvelope = &CanonicalEnvelope{
			SchemaURI:      env.SchemaURI,
			FieldOrder:     append([]string(nil), env.FieldOrder...),
			RequiredFields: append([]string(nil), env.RequiredFields...),
		}
	}
	if rs := options.ruleGraph; rs != nil {
		rulesetVersion = sql.NullString{String: rs.RulesetVersion, Valid: true}
		pipelineDigest = sql.NullString{String: rs.PipelineDigest, Valid: true}
		adrRefVal = sql.NullString{String: rs.ADRRef, Valid: rs.ADRRef != ""}
		r.RuleGraphSnapshot = &RuleGraphSnapshot{
			RulesetVersion: rs.RulesetVersion,
			PipelineDigest: rs.PipelineDigest,
			ADRRef:         rs.ADRRef,
		}
	}

	provenance := &ProvenanceLineage{
		IssuedBy:     issuer,
		ToolVersion:  options.toolVersion,
		TraceID:      options.traceID,
		SourceCommit: options.sourceCommit,
		ActorChain:   []string{issuer},
	}
	issuedBy = sql.NullString{String: issuer, Valid: true}
	if options.toolVersion != "" {
		toolVersion = sql.NullString{String: options.toolVersion, Valid: true}
	}
	if options.traceID != "" {
		traceID = sql.NullString{String: options.traceID, Valid: true}
	}
	if options.sourceCommit != "" {
		sourceCommit = sql.NullString{String: options.sourceCommit, Valid: true}
	}
	if ac, aerr := json.Marshal(provenance.ActorChain); aerr == nil {
		actorChainJSON = sql.NullString{String: string(ac), Valid: true}
	}
	r.ProvenanceLineage = provenance

	priv, _, err := signing.EnsureOrLoadF0Signer(m.stateDir)
	if err != nil {
		return nil, err
	}
	expiresUnix := timeToUnix(r.ExpiresAt)
	createdUnix := timeToUnix(r.CreatedAt)
	claimStr := ""
	if claimBindingJSON.Valid {
		claimStr = claimBindingJSON.String
	}
	sigTag := FormatMonotoneReceiptSig(priv, r.ReceiptID, r.Issuer, string(pathsJSON), expiresUnix, createdUnix, claimStr)
	r.Signature = sigTag

	if err := withReceiptBusyRetry(func() error {
		_, execErr := m.db.Exec(
			`INSERT INTO write_receipts
			(receipt_id, issuer, allowed_paths_json, expires_at, consumed, consumer_task_id, created_at,
			 approach_idx, attempt_idx, rca_confidence, adr_path,
			 envelope_schema_uri, envelope_field_order_json, envelope_required_fields_json,
			 ruleset_version, pipeline_digest, adr_ref,
			 issued_by, tool_version, trace_id, actor_chain_json, source_commit, claim_binding_json, sig_tag)
		 VALUES (?, ?, ?, ?, 0, NULL, ?, ?, ?, ?, ?,
		 ?, ?, ?,
		 ?, ?, ?,
		 ?, ?, ?, ?, ?, ?, ?)`,
			r.ReceiptID, r.Issuer, string(pathsJSON), expiresUnix, createdUnix,
			approachIdx, attemptIdx, rcaConfidence, adrPath,
			envelopeSchemaURI, envelopeFieldOrder, envelopeRequiredFlds,
			rulesetVersion, pipelineDigest, adrRefVal,
			issuedBy, toolVersion, traceID, actorChainJSON, sourceCommit, claimBindingJSON, sigTag,
		)
		return execErr
	}); err != nil {
		return nil, fmt.Errorf("insert receipt %q: %w", r.ReceiptID, err)
	}
	return r, nil
}

func signingWorkerTierForbidden() bool {
	tier := strings.ToUpper(strings.TrimSpace(os.Getenv("G8S_TIER")))
	return tier == "F1" || tier == "F2"
}

// validateCanonicalEnvelope enforces mandatory invariants when a Brain-tier
// caller attaches the envelope. SchemaURI must start with g8s://, FieldOrder
// must be non-empty.
func validateCanonicalEnvelope(env *CanonicalEnvelope) error {
	if env == nil {
		return ErrEnvelopeRequired
	}
	if !strings.HasPrefix(env.SchemaURI, envelopeSchemaPrefix) {
		return ErrEnvelopeSchemaURI
	}
	if len(env.FieldOrder) == 0 {
		return ErrEnvelopeFieldOrder
	}
	return nil
}

// ValidateAndConsume atomically validates receiptID and marks it consumed.
// Exactly one caller ever succeeds for a given receipt; every subsequent
// call fails with AlreadyConsumedError even across independent processes.
//
// The transaction runs on the dedicated consumeDB handle whose DSN pins
// synchronous(FULL): the consume commit is the exact write whose loss would
// make an already-used receipt replayable (issue #984 C-2), so it is fsynced
// before the acknowledgment returns to the caller.
func (m *Manager) ValidateAndConsume(receiptID string, consumerTaskID string) (*WriteReceipt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var tx *sql.Tx
	if err := withReceiptBusyRetry(func() error {
		var beginErr error
		tx, beginErr = m.consumeDB.Begin()
		return beginErr
	}); err != nil {
		return nil, fmt.Errorf("begin consume transaction: %w", err)
	}
	defer tx.Rollback()

	row := tx.QueryRow(
		`SELECT `+receiptSelectColumns+`
		 FROM write_receipts WHERE receipt_id = ?`, receiptID,
	)
	var (
		issuer                 string
		pathsJSON              string
		expiresAt              float64
		consumed               int
		storedTask             sql.NullString
		createdAt              float64
		approachIdx            sql.NullInt64
		attemptIdx             sql.NullInt64
		rcaConfidence          sql.NullFloat64
		adrPath                sql.NullString
		envelopeSchemaURI      sql.NullString
		envelopeFieldOrderJSON sql.NullString
		envelopeRequiredJSON   sql.NullString
		rulesetVersion         sql.NullString
		pipelineDigest         sql.NullString
		adrRefVal              sql.NullString
		issuedBy               sql.NullString
		toolVersion            sql.NullString
		traceID                sql.NullString
		actorChainJSON         sql.NullString
		sourceCommit           sql.NullString
		claimBindingJSON       sql.NullString
		sigTag                 string
	)
	scanErr := row.Scan(&issuer, &pathsJSON, &expiresAt, &consumed, &storedTask, &createdAt,
		&approachIdx, &attemptIdx, &rcaConfidence, &adrPath,
		&envelopeSchemaURI, &envelopeFieldOrderJSON, &envelopeRequiredJSON,
		&rulesetVersion, &pipelineDigest, &adrRefVal,
		&issuedBy, &toolVersion, &traceID, &actorChainJSON, &sourceCommit, &claimBindingJSON,
		&sigTag,
	)
	switch {
	case errors.Is(scanErr, sql.ErrNoRows):
		return nil, &NotFoundError{ReceiptID: receiptID}
	case scanErr != nil:
		return nil, fmt.Errorf("load receipt %q: %w", receiptID, scanErr)
	}
	if err := m.checkReceiptSignature(receiptID, issuer, pathsJSON, expiresAt, createdAt, sigTag, claimBindingJSON); err != nil {
		return nil, err
	}
	if consumed == 1 {
		return nil, &AlreadyConsumedError{ReceiptID: receiptID, ConsumerTaskID: storedTask.String}
	}

	now := m.clock()
	expiry := unixToTime(expiresAt)
	// Expiry semantics (pinned by the 20261002 red-team wave, #510 F5):
	// a receipt is valid THROUGH its expiry instant — inclusive-until.
	// now.After(expiry) fails only STRICTLY after; consuming at exactly
	// expires_at succeeds. Callers needing a strict deadline must issue
	// with a margin subtracted from the TTL.
	if now.After(expiry) {
		return nil, &ExpiredError{ReceiptID: receiptID, Elapsed: now.Sub(expiry)}
	}

	// Decode JSON + envelope fields BEFORE consuming so corrupted payloads
	// return an error without burning the receipt (B3 adversarial blocker).
	r, err := scanIntoReceipt(receiptID, pathsJSON, expiresAt, consumed, storedTask, createdAt,
		approachIdx, attemptIdx, rcaConfidence, adrPath,
		envelopeSchemaURI, envelopeFieldOrderJSON, envelopeRequiredJSON,
		rulesetVersion, pipelineDigest, adrRefVal,
		issuedBy, toolVersion, traceID, actorChainJSON, sourceCommit, claimBindingJSON,
	)
	if err != nil {
		return nil, err
	}

	if r.ClaimBinding != nil {
		if err := r.ClaimBinding.Validate(now); err != nil {
			return nil, err
		}
	}
	res, err := tx.Exec(
		`UPDATE write_receipts SET consumed = 1, consumer_task_id = ?
		 WHERE receipt_id = ? AND consumed = 0`,
		consumerTaskID, receiptID,
	)
	if err != nil {
		return nil, fmt.Errorf("consume receipt %q: %w", receiptID, err)
	}
	if affected, err := res.RowsAffected(); err == nil && affected != 1 {
		return nil, &AlreadyConsumedError{ReceiptID: receiptID}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit consume of %q: %w", receiptID, err)
	}

	r.Issuer = issuer
	r.Signature = sigTag
	r.Consumed = true
	taskID := consumerTaskID
	r.ConsumerTaskID = &taskID
	if r.ProvenanceLineage != nil && consumerTaskID != "" {
		r.ProvenanceLineage.ActorChain = append(r.ProvenanceLineage.ActorChain, consumerTaskID)
	}
	return r, nil
}

// RevokeReceipt deletes an unconsumed receipt, returning true when a live
// receipt was revoked. Missing or already-consumed receipts report false.
//
// The DELETE runs on the dedicated consumeDB handle (synchronous(FULL)): an
// acknowledged revoke that rolls back on crash / power loss would leave a
// receipt the authority considered dead still live and consumable — the same
// ack-loss replay hazard as ValidateAndConsume (issue #984 C-2).
func (m *Manager) RevokeReceipt(receiptID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	res, err := m.consumeDB.Exec(`DELETE FROM write_receipts WHERE receipt_id = ? AND consumed = 0`, receiptID)
	if err != nil {
		return false, fmt.Errorf("revoke receipt %q: %w", receiptID, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("count revoked rows for %q: %w", receiptID, err)
	}
	return affected == 1, nil
}

// ListActiveReceipts returns all unconsumed, unexpired receipts ordered by
// creation time. Listing never mutates receipt state.
func (m *Manager) ListActiveReceipts() ([]*WriteReceipt, error) {
	rows, err := m.db.Query(
		`SELECT receipt_id, `+receiptSelectColumns+`
		 FROM write_receipts
		 WHERE consumed = 0 AND expires_at > ?
		 ORDER BY created_at ASC, receipt_id ASC`,
		timeToUnix(m.clock()),
	)
	if err != nil {
		return nil, fmt.Errorf("list active receipts: %w", err)
	}
	defer rows.Close()

	var out []*WriteReceipt
	for rows.Next() {
		var (
			receiptID              string
			issuer                 string
			pathsJSON              string
			expiresAt              float64
			consumed               int
			storedTask             sql.NullString
			createdAt              float64
			approachIdx            sql.NullInt64
			attemptIdx             sql.NullInt64
			rcaConfidence          sql.NullFloat64
			adrPath                sql.NullString
			envelopeSchemaURI      sql.NullString
			envelopeFieldOrderJSON sql.NullString
			envelopeRequiredJSON   sql.NullString
			rulesetVersion         sql.NullString
			pipelineDigest         sql.NullString
			adrRefVal              sql.NullString
			issuedBy               sql.NullString
			toolVersion            sql.NullString
			traceID                sql.NullString
			actorChainJSON         sql.NullString
			sourceCommit           sql.NullString
			claimBindingJSON       sql.NullString
			sigTag                 string
		)
		if err := rows.Scan(&receiptID, &issuer, &pathsJSON, &expiresAt, &consumed, &storedTask, &createdAt,
			&approachIdx, &attemptIdx, &rcaConfidence, &adrPath,
			&envelopeSchemaURI, &envelopeFieldOrderJSON, &envelopeRequiredJSON,
			&rulesetVersion, &pipelineDigest, &adrRefVal,
			&issuedBy, &toolVersion, &traceID, &actorChainJSON, &sourceCommit, &claimBindingJSON,
			&sigTag,
		); err != nil {
			return nil, fmt.Errorf("scan active receipt: %w", err)
		}
		r, err := scanIntoReceipt(receiptID, pathsJSON, expiresAt, consumed, storedTask, createdAt,
			approachIdx, attemptIdx, rcaConfidence, adrPath,
			envelopeSchemaURI, envelopeFieldOrderJSON, envelopeRequiredJSON,
			rulesetVersion, pipelineDigest, adrRefVal,
			issuedBy, toolVersion, traceID, actorChainJSON, sourceCommit, claimBindingJSON,
		)
		if err != nil {
			return nil, err
		}
		r.Issuer = issuer
		r.Signature = sigTag
		m.applyListSignatureCheck(r, receiptID, issuer, pathsJSON, expiresAt, createdAt, sigTag, claimBindingJSON)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active receipts: %w", err)
	}
	return out, nil
}

// ListReceipts returns receipts filtered by task ID, time range, and verdict.
// If taskID is empty, no task filtering is applied.
// If since is zero, no time filtering is applied.
// If verdict is empty, no verdict filtering is applied.
// This never mutates receipt state.
func (m *Manager) ListReceipts(taskID string, since time.Time, verdict string) ([]*WriteReceipt, error) {
	query := `SELECT receipt_id, ` + receiptSelectColumns + `
		FROM write_receipts
		WHERE 1=1`
	args := []any{}

	if taskID != "" {
		query += ` AND consumer_task_id = ?`
		args = append(args, taskID)
	}
	if !since.IsZero() {
		query += ` AND created_at > ?`
		args = append(args, timeToUnix(since))
	}
	if verdict != "" {
		query += ` AND (CASE WHEN consumed = 1 THEN 'consumed' ELSE 'active' END) = ?`
		args = append(args, verdict)
	}
	query += ` ORDER BY created_at ASC, receipt_id ASC`

	rows, err := m.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("list receipts: %w", err)
	}
	defer rows.Close()

	var out []*WriteReceipt
	for rows.Next() {
		var (
			receiptID              string
			issuer                 string
			pathsJSON              string
			expiresAt              float64
			consumed               int
			storedTask             sql.NullString
			createdAt              float64
			approachIdx            sql.NullInt64
			attemptIdx             sql.NullInt64
			rcaConfidence          sql.NullFloat64
			adrPath                sql.NullString
			envelopeSchemaURI      sql.NullString
			envelopeFieldOrderJSON sql.NullString
			envelopeRequiredJSON   sql.NullString
			rulesetVersion         sql.NullString
			pipelineDigest         sql.NullString
			adrRefVal              sql.NullString
			issuedBy               sql.NullString
			toolVersion            sql.NullString
			traceID                sql.NullString
			actorChainJSON         sql.NullString
			sourceCommit           sql.NullString
			claimBindingJSON       sql.NullString
			sigTag                 string
		)
		if err := rows.Scan(&receiptID, &issuer, &pathsJSON, &expiresAt, &consumed, &storedTask, &createdAt,
			&approachIdx, &attemptIdx, &rcaConfidence, &adrPath,
			&envelopeSchemaURI, &envelopeFieldOrderJSON, &envelopeRequiredJSON,
			&rulesetVersion, &pipelineDigest, &adrRefVal,
			&issuedBy, &toolVersion, &traceID, &actorChainJSON, &sourceCommit, &claimBindingJSON,
			&sigTag,
		); err != nil {
			return nil, fmt.Errorf("scan receipt: %w", err)
		}
		r, err := scanIntoReceipt(receiptID, pathsJSON, expiresAt, consumed, storedTask, createdAt,
			approachIdx, attemptIdx, rcaConfidence, adrPath,
			envelopeSchemaURI, envelopeFieldOrderJSON, envelopeRequiredJSON,
			rulesetVersion, pipelineDigest, adrRefVal,
			issuedBy, toolVersion, traceID, actorChainJSON, sourceCommit, claimBindingJSON,
		)
		if err != nil {
			return nil, err
		}
		r.Issuer = issuer
		r.Signature = sigTag
		m.applyListSignatureCheck(r, receiptID, issuer, pathsJSON, expiresAt, createdAt, sigTag, claimBindingJSON)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate receipts: %w", err)
	}
	return out, nil
}

// VerifyReceipt retrieves and verifies the validity of a write receipt
// without consuming it. NULL supervisor metadata columns are tolerated
// and treated as absent (SupervisorMeta is nil).
func (m *Manager) VerifyReceipt(receiptID string) (*WriteReceipt, error) {
	return m.verifyReceipt(receiptID, "")
}

// DeliveryReceipt permits overnight harvest only by the original consumer.
// A claim's separate lease must still be live.
func (m *Manager) DeliveryReceipt(receiptID, taskID string) (*WriteReceipt, error) {
	return m.verifyReceipt(receiptID, taskID)
}

func (m *Manager) verifyReceipt(receiptID, deliveryTask string) (*WriteReceipt, error) {
	if receiptID == "" {
		return nil, &NotFoundError{ReceiptID: receiptID}
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	row := m.db.QueryRow(
		`SELECT `+receiptSelectColumns+`
		 FROM write_receipts WHERE receipt_id = ?`, receiptID,
	)
	var (
		issuer                 string
		pathsJSON              string
		expiresAt              float64
		consumed               int
		storedTask             sql.NullString
		createdAt              float64
		approachIdx            sql.NullInt64
		attemptIdx             sql.NullInt64
		rcaConfidence          sql.NullFloat64
		adrPath                sql.NullString
		envelopeSchemaURI      sql.NullString
		envelopeFieldOrderJSON sql.NullString
		envelopeRequiredJSON   sql.NullString
		rulesetVersion         sql.NullString
		pipelineDigest         sql.NullString
		adrRefVal              sql.NullString
		issuedBy               sql.NullString
		toolVersion            sql.NullString
		traceID                sql.NullString
		actorChainJSON         sql.NullString
		sourceCommit           sql.NullString
		claimBindingJSON       sql.NullString
		sigTag                 string
	)
	scanErr := row.Scan(&issuer, &pathsJSON, &expiresAt, &consumed, &storedTask, &createdAt,
		&approachIdx, &attemptIdx, &rcaConfidence, &adrPath,
		&envelopeSchemaURI, &envelopeFieldOrderJSON, &envelopeRequiredJSON,
		&rulesetVersion, &pipelineDigest, &adrRefVal,
		&issuedBy, &toolVersion, &traceID, &actorChainJSON, &sourceCommit, &claimBindingJSON,
		&sigTag,
	)
	switch {
	case errors.Is(scanErr, sql.ErrNoRows):
		return nil, &NotFoundError{ReceiptID: receiptID}
	case scanErr != nil:
		return nil, fmt.Errorf("load receipt %q: %w", receiptID, scanErr)
	}
	if err := m.checkReceiptSignature(receiptID, issuer, pathsJSON, expiresAt, createdAt, sigTag, claimBindingJSON); err != nil {
		return nil, err
	}

	now := m.clock()
	expiry := unixToTime(expiresAt)
	owner := consumed == 1 && deliveryTask != "" && storedTask.Valid && storedTask.String == deliveryTask
	if deliveryTask != "" && consumed != 0 && !owner {
		return nil, &AlreadyConsumedError{ReceiptID: receiptID}
	}
	if now.After(expiry) && !owner {
		return nil, &ExpiredError{ReceiptID: receiptID, Elapsed: now.Sub(expiry)}
	}

	r, err := scanIntoReceipt(receiptID, pathsJSON, expiresAt, consumed, storedTask, createdAt,
		approachIdx, attemptIdx, rcaConfidence, adrPath,
		envelopeSchemaURI, envelopeFieldOrderJSON, envelopeRequiredJSON,
		rulesetVersion, pipelineDigest, adrRefVal,
		issuedBy, toolVersion, traceID, actorChainJSON, sourceCommit, claimBindingJSON,
	)
	if err != nil {
		return nil, err
	}
	r.Issuer = issuer
	r.Signature = sigTag
	if r.ClaimBinding != nil {
		if err := r.ClaimBinding.Validate(m.clock()); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// timeToUnix encodes a timestamp as fractional Unix seconds, preserving
// sub-second precision for REAL column storage.
func timeToUnix(t time.Time) float64 {
	return float64(t.Unix()) + float64(t.Nanosecond())/1e9
}

// unixToTime decodes fractional Unix seconds back into a UTC timestamp.
func unixToTime(u float64) time.Time {
	secs := int64(u)
	nanos := int64((u - float64(secs)) * 1e9)
	return time.Unix(secs, nanos).UTC()
}

// receiptSelectColumns is the canonical column list for every read path that
// materializes a WriteReceipt from a row. Keep INSERT in IssueReceipt in sync.
const receiptSelectColumns = `issuer, allowed_paths_json, expires_at, consumed, consumer_task_id, created_at,
		approach_idx, attempt_idx, rca_confidence, adr_path,
		envelope_schema_uri, envelope_field_order_json, envelope_required_fields_json,
		ruleset_version, pipeline_digest, adr_ref,
		issued_by, tool_version, trace_id, actor_chain_json, source_commit, claim_binding_json,
		COALESCE(sig_tag, '')`

// scanIntoReceipt hydrates a WriteReceipt from the already-scanned column
// values. Caller is responsible for executing the SELECT and passing the
// scanned scalars; this function performs JSON unmarshal + derived struct
// population only.
func scanIntoReceipt(
	receiptID string,
	pathsJSON string,
	expiresAt float64,
	consumed int,
	storedTask sql.NullString,
	createdAt float64,
	approachIdx sql.NullInt64,
	attemptIdx sql.NullInt64,
	rcaConfidence sql.NullFloat64,
	adrPath sql.NullString,
	envelopeSchemaURI sql.NullString,
	envelopeFieldOrderJSON sql.NullString,
	envelopeRequiredFieldsJSON sql.NullString,
	rulesetVersion sql.NullString,
	pipelineDigest sql.NullString,
	adrRefVal sql.NullString,
	issuedBy sql.NullString,
	toolVersion sql.NullString,
	traceID sql.NullString,
	actorChainJSON sql.NullString,
	sourceCommit sql.NullString,
	claimBindings ...sql.NullString,
) (*WriteReceipt, error) {
	var claimBindingJSON sql.NullString
	if len(claimBindings) > 0 {
		claimBindingJSON = claimBindings[0]
	}
	var binding *ClaimBinding
	if claimBindingJSON.Valid {
		binding = new(ClaimBinding)
		if err := json.Unmarshal([]byte(claimBindingJSON.String), binding); err != nil {
			return nil, fmt.Errorf("%w: corrupt receipt claim binding", ErrClaimFenceStale)
		}
	}
	var paths []string
	if err := json.Unmarshal([]byte(pathsJSON), &paths); err != nil {
		return nil, fmt.Errorf("deserialize allowed_paths of %q: %w", receiptID, err)
	}

	r := &WriteReceipt{
		ReceiptID:    receiptID,
		ClaimBinding: binding,
		AllowedPaths: paths,
		ExpiresAt:    unixToTime(expiresAt),
		Consumed:     consumed == 1,
		CreatedAt:    unixToTime(createdAt),
	}

	if approachIdx.Valid || attemptIdx.Valid || rcaConfidence.Valid || adrPath.Valid {
		r.SupervisorMeta = &SupervisorMeta{
			ApproachIdx:   int(approachIdx.Int64),
			AttemptIdx:    int(attemptIdx.Int64),
			RCAConfidence: rcaConfidence.Float64,
			ADRPath:       adrPath.String,
		}
	}

	hasNonEmpty := func(s sql.NullString) bool { return s.Valid && s.String != "" }
	if hasNonEmpty(envelopeSchemaURI) || hasNonEmpty(envelopeFieldOrderJSON) || hasNonEmpty(envelopeRequiredFieldsJSON) {
		env := &CanonicalEnvelope{SchemaURI: envelopeSchemaURI.String}
		if hasNonEmpty(envelopeFieldOrderJSON) {
			_ = json.Unmarshal([]byte(envelopeFieldOrderJSON.String), &env.FieldOrder)
		}
		if hasNonEmpty(envelopeRequiredFieldsJSON) {
			_ = json.Unmarshal([]byte(envelopeRequiredFieldsJSON.String), &env.RequiredFields)
		}
		r.CanonicalEnvelope = env
	}
	if hasNonEmpty(rulesetVersion) || hasNonEmpty(pipelineDigest) || hasNonEmpty(adrRefVal) {
		r.RuleGraphSnapshot = &RuleGraphSnapshot{
			RulesetVersion: rulesetVersion.String,
			PipelineDigest: pipelineDigest.String,
			ADRRef:         adrRefVal.String,
		}
	}
	if hasNonEmpty(issuedBy) || hasNonEmpty(toolVersion) || hasNonEmpty(traceID) || hasNonEmpty(actorChainJSON) || hasNonEmpty(sourceCommit) {
		prov := &ProvenanceLineage{
			IssuedBy:     issuedBy.String,
			ToolVersion:  toolVersion.String,
			TraceID:      traceID.String,
			SourceCommit: sourceCommit.String,
		}
		if hasNonEmpty(actorChainJSON) {
			_ = json.Unmarshal([]byte(actorChainJSON.String), &prov.ActorChain)
		}
		r.ProvenanceLineage = prov
	}

	if storedTask.Valid {
		tid := storedTask.String
		r.ConsumerTaskID = &tid
	}
	return r, nil
}

// PurgeExpired deletes receipts whose (a) TTL has elapsed AND (b) age exceeds
// maxAge, OR which are consumed, bounded by maxRows per call to avoid long DB
// locks under load. Returns the count of rows deleted.
//
// It deliberately runs on the NORMAL-sync main pool: it only removes rows
// that are already consumed or expired, so a lost purge commit is harmless
// (the next sweep retries), and fsync-per-batch would tax the janitor path
// for no durability gain (issue #984 C-2 scoping).
func (m *Manager) PurgeExpired(maxAge time.Duration, maxRows int) (int64, error) {
	if maxRows <= 0 {
		return 0, fmt.Errorf("maxRows must be > 0, got %d", maxRows)
	}
	if maxAge < 0 {
		return 0, fmt.Errorf("maxAge must be >= 0, got %s", maxAge)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.clock()
	cutoff := timeToUnix(now.Add(-maxAge))
	nowUnix := timeToUnix(now)

	res, err := m.db.Exec(
		`DELETE FROM write_receipts
		 WHERE receipt_id IN (
			 SELECT receipt_id FROM write_receipts
			 WHERE (consumed = 1 OR expires_at < ?)
			   AND created_at < ?
			 LIMIT ?
		 )`,
		nowUnix, cutoff, maxRows,
	)
	if err != nil {
		return 0, fmt.Errorf("purge expired receipts: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("count purged rows: %w", err)
	}
	return affected, nil
}

// CountPurgeable reports how many receipts PurgeExpired(maxAge, ...) would
// delete right now, using the same predicate. Dry-run support for the
// cleanup sweep (C-9, #986); deliberately NOT part of the ReceiptManager
// interface.
func (m *Manager) CountPurgeable(maxAge time.Duration) (int64, error) {
	if maxAge < 0 {
		return 0, fmt.Errorf("maxAge must be >= 0, got %s", maxAge)
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.clock()
	cutoff := timeToUnix(now.Add(-maxAge))
	nowUnix := timeToUnix(now)

	var n int64
	err := m.db.QueryRow(
		`SELECT COUNT(1) FROM write_receipts
		 WHERE (consumed = 1 OR expires_at < ?)
		   AND created_at < ?`,
		nowUnix, cutoff,
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("count purgeable receipts: %w", err)
	}
	return n, nil
}
