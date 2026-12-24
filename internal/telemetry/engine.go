// Package telemetry — ingests execution trace events, distills failure patterns, and provides preflight context injection.
package telemetry

import (
	"context"
	cryptorand "crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/pathutil"
	_ "modernc.org/sqlite"
)

var (
	ErrEventNotFound   = errors.New("telemetry event not found")
	ErrPatternNotFound = errors.New("negative pattern not found")
)

// TelemetryEngine implements TelemetryIngestor, NegativeKnowledgeDistiller, and PreflightInjectionService
type TelemetryEngine struct {
	db        *sql.DB
	config    *TelemetryConfig
	clock     func() time.Time
	mu        sync.RWMutex
	eventChan chan TraceEvent
	stopChan  chan struct{}
	wg        sync.WaitGroup
	seq       atomic.Uint64

	// persistFn performs the durable write of one batch; defaults to
	// persistBatch. Injectable so tests can force persistence failures.
	persistFn func(ctx context.Context, events []TraceEvent) error
	// persistFailures counts flush attempts whose persist failed; the batch
	// is retained for retry (issue #984 C-3).
	persistFailures atomic.Uint64
	// outboxSpilled counts events spilled to the JSONL outbox file to bound
	// in-memory retention during a persistence outage.
	outboxSpilled atomic.Uint64
	// finalFlushErr is the last-chance flush error observed on shutdown; it
	// is written by the batch processor before wg.Done and surfaced by Close.
	finalFlushErr error
}

// outboxSuffix names the JSONL spill file kept next to the telemetry DB.
const outboxSuffix = ".outbox.jsonl"

// EngineMetrics is a point-in-time snapshot of engine durability counters.
type EngineMetrics struct {
	// PersistFailures is the number of batch flush attempts that failed to
	// persist; failed batches are retained for a later retry.
	PersistFailures uint64
	// OutboxSpilledEvents is the number of events written to the JSONL
	// outbox file to bound in-memory retention during an outage.
	OutboxSpilledEvents uint64
}

// Metrics returns the current durability counters.
func (e *TelemetryEngine) Metrics() EngineMetrics {
	return EngineMetrics{
		PersistFailures:     e.persistFailures.Load(),
		OutboxSpilledEvents: e.outboxSpilled.Load(),
	}
}

// setPersistFn swaps the batch persistence function (persistBatch by default).
// Guarded by the engine mutex so injection is race-free against the batch
// processor goroutine.
func (e *TelemetryEngine) setPersistFn(fn func(ctx context.Context, events []TraceEvent) error) {
	if fn == nil {
		fn = e.persistBatch
	}
	e.mu.Lock()
	e.persistFn = fn
	e.mu.Unlock()
}

// callPersist invokes the active persistence function without holding the
// engine mutex (the default implementation re-enters the clock lock).
func (e *TelemetryEngine) callPersist(ctx context.Context, events []TraceEvent) error {
	e.mu.RLock()
	fn := e.persistFn
	e.mu.RUnlock()
	if fn == nil {
		fn = e.persistBatch
	}
	return fn(ctx, events)
}

func NewTelemetryEngine(config *TelemetryConfig) (*TelemetryEngine, error) {
	if config == nil {
		config = DefaultTelemetryConfig()
	}

	if err := config.Validate(); err != nil {
		return nil, err
	}

	if err := pathutil.PrepareSQLiteFile(config.DBPath); err != nil {
		return nil, fmt.Errorf("prepare telemetry db: %w", err)
	}
	dsn := pathutil.SQLiteURI(config.DBPath, "_txlock=immediate&_pragma=busy_timeout(30000)&_pragma=foreign_keys(ON)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open telemetry db: %w", err)
	}
	db.SetMaxOpenConns(1)

	engine := &TelemetryEngine{
		db:        db,
		config:    config,
		clock:     time.Now,
		eventChan: make(chan TraceEvent, config.BatchSize),
		stopChan:  make(chan struct{}),
	}

	if err := engine.initSchema(); err != nil {
		db.Close()
		return nil, fmt.Errorf("init telemetry schema: %w", err)
	}
	if err := pathutil.HardenSQLiteFiles(config.DBPath); err != nil {
		db.Close()
		return nil, fmt.Errorf("harden telemetry db: %w", err)
	}

	engine.wg.Add(1)
	go engine.batchProcessor()

	return engine, nil
}

func (c *TelemetryConfig) Validate() error {
	if c.BatchSize <= 0 {
		return errors.New("batch size must be positive")
	}
	if c.FlushInterval <= 0 {
		return errors.New("flush interval must be positive")
	}
	if c.RetentionPeriod <= 0 {
		return errors.New("retention period must be positive")
	}
	if c.DistillationThreshold <= 0 {
		return errors.New("distillation threshold must be positive")
	}
	return nil
}

func (e *TelemetryEngine) initSchema() error {
	schema := `
	CREATE TABLE IF NOT EXISTS telemetry_events (
		id TEXT PRIMARY KEY,
		task_id TEXT NOT NULL,
		supervisor_task_id TEXT,
		event_type TEXT NOT NULL,
		timestamp INTEGER NOT NULL,
		payload TEXT NOT NULL,
		exit_code INTEGER,
		error TEXT,
		duration INTEGER,
		tags TEXT
	);

	CREATE INDEX IF NOT EXISTS idx_events_task_id ON telemetry_events(task_id);
	CREATE INDEX IF NOT EXISTS idx_events_supervisor_task_id ON telemetry_events(supervisor_task_id);
	CREATE INDEX IF NOT EXISTS idx_events_type ON telemetry_events(event_type);
	CREATE INDEX IF NOT EXISTS idx_events_timestamp ON telemetry_events(timestamp);
	CREATE INDEX IF NOT EXISTS idx_events_exit_code ON telemetry_events(exit_code);

	CREATE TABLE IF NOT EXISTS negative_patterns (
		id TEXT PRIMARY KEY,
		pattern_type TEXT NOT NULL,
		title TEXT NOT NULL,
		description TEXT NOT NULL,
		root_cause TEXT NOT NULL,
		remediation TEXT NOT NULL,
		occurrence_count INTEGER NOT NULL DEFAULT 1,
		first_seen INTEGER NOT NULL,
		last_seen INTEGER NOT NULL,
		affected_packages TEXT NOT NULL,
		example_contexts TEXT NOT NULL,
		confidence_score REAL NOT NULL DEFAULT 0.0,
		status TEXT NOT NULL DEFAULT 'DRAFT'
	);

	CREATE INDEX IF NOT EXISTS idx_patterns_type ON negative_patterns(pattern_type);
	CREATE INDEX IF NOT EXISTS idx_patterns_status ON negative_patterns(status);
	CREATE INDEX IF NOT EXISTS idx_patterns_packages ON negative_patterns(affected_packages);
	CREATE INDEX IF NOT EXISTS idx_patterns_confidence ON negative_patterns(confidence_score);
	CREATE INDEX IF NOT EXISTS idx_patterns_last_seen ON negative_patterns(last_seen);

	CREATE TABLE IF NOT EXISTS rule_weights (
		rule_id TEXT PRIMARY KEY,
		package_name TEXT NOT NULL DEFAULT '',
		weight REAL NOT NULL DEFAULT 0.70,
		thermal_state TEXT NOT NULL DEFAULT 'hot',
		tp_count INTEGER NOT NULL DEFAULT 0,
		fp_count INTEGER NOT NULL DEFAULT 0,
		hitl_tp INTEGER NOT NULL DEFAULT 0,
		hitl_fp INTEGER NOT NULL DEFAULT 0,
		hitl_veto INTEGER NOT NULL DEFAULT 0,
		dormant_triggers INTEGER NOT NULL DEFAULT 0,
		dormant_escapes INTEGER NOT NULL DEFAULT 0,
		updated_at INTEGER NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_rule_weights_pkg ON rule_weights(package_name, thermal_state, weight DESC);

	CREATE TABLE IF NOT EXISTS override_receipts (
		id TEXT PRIMARY KEY,
		task_id TEXT NOT NULL,
		rule_id TEXT NOT NULL,
		actor TEXT NOT NULL,
		reason TEXT NOT NULL,
		auto_outcome TEXT NOT NULL DEFAULT 'pending',
		hitl_verdict TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_override_task ON override_receipts(task_id);
	CREATE INDEX IF NOT EXISTS idx_override_rule ON override_receipts(rule_id);

	CREATE TABLE IF NOT EXISTS hitl_feedback (
		id TEXT PRIMARY KEY,
		rule_id TEXT NOT NULL,
		task_id TEXT NOT NULL DEFAULT '',
		package_name TEXT NOT NULL DEFAULT '',
		verdict TEXT NOT NULL,
		actor TEXT NOT NULL,
		note TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	);

	CREATE INDEX IF NOT EXISTS idx_hitl_rule ON hitl_feedback(rule_id);

	CREATE TABLE IF NOT EXISTS k_yield_samples (
		id TEXT PRIMARY KEY,
		task_id TEXT NOT NULL,
		package_name TEXT NOT NULL,
		active_k INTEGER NOT NULL,
		first_pass_ok INTEGER NOT NULL,
		created_at INTEGER NOT NULL
	);
	`
	_, err := e.db.Exec(schema)
	return err
}

func (e *TelemetryEngine) SetClock(clock func() time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if clock != nil {
		e.clock = clock
	}
}

func (e *TelemetryEngine) getClock() time.Time {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.clock()
}

func (e *TelemetryEngine) Close() error {
	close(e.stopChan)
	e.wg.Wait()
	dbErr := e.db.Close()
	// finalFlushErr is written by the batch processor goroutine strictly
	// before wg.Done; wg.Wait re-establishes the happens-before edge, so the
	// plain read below is race-free. A non-nil error means the final flush
	// could not persist the drain and the remainder was spilled to the JSONL
	// outbox for a future run to replay (issue #984 C-3).
	return errors.Join(e.finalFlushErr, dbErr)
}

func (e *TelemetryEngine) IngestEvent(ctx context.Context, event TraceEvent) error {
	if event.ID == "" {
		seq := e.seq.Add(1)
		event.ID = fmt.Sprintf("evt-%d-%06d-%s", e.getClock().UnixNano(), seq%1000000, randomString(8))
	}
	if event.Timestamp.IsZero() {
		event.Timestamp = e.getClock()
	}
	select {
	case e.eventChan <- event:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (e *TelemetryEngine) IngestEvents(ctx context.Context, events []TraceEvent) error {
	for _, event := range events {
		if err := e.IngestEvent(ctx, event); err != nil {
			return err
		}
	}
	return nil
}

// Durability constants for the batch flush path (issue #984 C-3).
const (
	// maxRetainedBatchFactor bounds in-memory retention of an un-persisted
	// batch at 2×BatchSize; the oldest overflow spills to the JSONL outbox.
	maxRetainedBatchFactor = 2
	// maxPersistBackoff caps the exponential retry backoff after failures.
	maxPersistBackoff = 30 * time.Second
	// maxOutboxEvents bounds the JSONL outbox file; when a spill would push
	// past the cap, the oldest buffered events are dropped (telemetry is
	// observational: bounded retention beats unbounded growth).
	maxOutboxEvents = 10000
)

func (e *TelemetryEngine) batchProcessor() {
	defer e.wg.Done()
	ticker := time.NewTicker(e.config.FlushInterval)
	defer ticker.Stop()

	batch := make([]TraceEvent, 0, e.config.BatchSize)

	var (
		backoffUntil        time.Time
		consecutiveFailures int
	)

	// flush attempts to durably persist the outbox (oldest, replayed first)
	// plus the in-memory batch. On persist failure the batch is RETAINED —
	// callers drop flush errors (`_ = flush()`), so clearing here would
	// silently lose acknowledged events (issue #984 C-3). Retries are gated
	// by an exponential backoff; in-memory retention is bounded at
	// maxRetainedBatchFactor×BatchSize with the oldest overflow spilled to a
	// JSONL outbox file next to the DB, replayed on the next successful
	// persist (idempotent upsert makes re-replays harmless).
	flush := func(now time.Time, force bool) error {
		hasBatch := len(batch) > 0
		if !hasBatch {
			if _, statErr := os.Stat(e.outboxPath()); os.IsNotExist(statErr) {
				return nil // nothing in memory and nothing spilled
			}
		}
		if !force && now.Before(backoffUntil) {
			return nil // still inside the retry backoff window; retain
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Replay the durable outbox ahead of the in-memory batch (oldest
		// first). The file is only removed after a successful persist; a
		// re-read while it still exists is safe (same IDs, upsert).
		outbox, readErr := e.readOutbox()
		toPersist := batch
		if readErr == nil && len(outbox) > 0 {
			combined := make([]TraceEvent, 0, len(outbox)+len(batch))
			combined = append(combined, outbox...)
			combined = append(combined, batch...)
			toPersist = combined
		}

		if err := e.callPersist(ctx, toPersist); err != nil {
			e.persistFailures.Add(1)
			consecutiveFailures++
			backoffUntil = now.Add(flushBackoff(e.config.FlushInterval, consecutiveFailures))
			// Bound in-memory retention: spill the oldest overflow.
			if over := len(batch) - e.config.BatchSize*maxRetainedBatchFactor; over > 0 {
				spilled := make([]TraceEvent, over)
				copy(spilled, batch[:over])
				if spillErr := e.spillToOutbox(spilled); spillErr == nil {
					e.outboxSpilled.Add(uint64(over))
					batch = append(batch[:0], batch[over:]...)
				}
				// On spill failure keep everything in memory: losing the
				// memory bound is preferable to losing events.
			}
			return err
		}

		// Success: outbox + batch are durably persisted; safe to clear both.
		if readErr == nil && len(outbox) > 0 {
			// If removal fails, the file replays again next flush; the
			// idempotent upsert tolerates the duplicate write.
			_ = e.clearOutbox()
		}
		batch = batch[:0]
		consecutiveFailures = 0
		backoffUntil = time.Time{}
		return nil
	}

	for {
		select {
		case event := <-e.eventChan:
			batch = append(batch, event)
			if len(batch) >= e.config.BatchSize {
				// Best-effort flush; failures surface via engine metrics
				// rather than killing the ingest loop.
				_ = flush(e.getClock(), false)
			}
		case <-ticker.C:
			now := e.getClock()
			_ = flush(now, false)
			// Retention sweep (issue #984 C-4): RetentionPeriod is validated
			// at construction; without this periodic DELETE the tables grow
			// unboundedly. Indexed timestamp columns keep the sweep cheap,
			// and a failed sweep only means rows survive until the next tick.
			_ = e.enforceRetention(now)
		case <-e.stopChan:
			// Drain buffered events before the final flush: a bare flush()
			// here races the event channel and silently loses everything
			// still buffered (the #342 Windows batch-loss symptom). Forced
			// flushes bypass the backoff gate — this is the last chance.
			for {
				select {
				case event := <-e.eventChan:
					batch = append(batch, event)
					if len(batch) >= e.config.BatchSize {
						_ = flush(e.getClock(), true)
					}
				default:
					if err := flush(e.getClock(), true); err != nil {
						// Last-chance durability: spill whatever remains to
						// the outbox so a future run replays it, and surface
						// the failure through Close instead of dropping it.
						if len(batch) > 0 {
							if spillErr := e.spillToOutbox(batch); spillErr == nil {
								e.outboxSpilled.Add(uint64(len(batch)))
								batch = batch[:0]
							}
						}
						e.finalFlushErr = fmt.Errorf("final telemetry flush failed: %w", err)
					}
					return
				}
			}
		}
	}
}

// flushBackoff doubles from the flush interval with each consecutive persist
// failure, capped at maxPersistBackoff, so a down store is retried with
// decreasing pressure instead of hammering every tick.
func flushBackoff(base time.Duration, consecutiveFailures int) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	d := base
	for i := 1; i < consecutiveFailures; i++ {
		d *= 2
		if d >= maxPersistBackoff {
			return maxPersistBackoff
		}
	}
	if d > maxPersistBackoff {
		d = maxPersistBackoff
	}
	return d
}

// outboxPath returns the JSONL spill file path next to the telemetry DB, or
// "" for an in-memory DB where nothing durable can be spilled.
func (e *TelemetryEngine) outboxPath() string {
	p := e.config.DBPath
	if p == "" || strings.Contains(p, ":memory:") {
		return ""
	}
	return p + outboxSuffix
}

// spillToOutbox appends events as JSON lines to the durable outbox file,
// bounded by maxOutboxEvents: when the file would grow past the cap, the
// oldest buffered events are dropped first.
func (e *TelemetryEngine) spillToOutbox(events []TraceEvent) error {
	if len(events) == 0 {
		return nil
	}
	path := e.outboxPath()
	if path == "" {
		return fmt.Errorf("no outbox path for in-memory telemetry db")
	}
	// Tolerate an unreadable existing file: the new spill still lands, and
	// dropped history is the documented bound under sustained outage.
	existing, _ := e.readOutbox()
	keepFrom := len(existing) + len(events) - maxOutboxEvents
	if keepFrom < 0 {
		keepFrom = 0
	}
	var sb strings.Builder
	for _, ev := range existing[keepFrom:] {
		data, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		sb.Write(data)
		sb.WriteByte('\n')
	}
	for _, ev := range events {
		data, err := json.Marshal(ev)
		if err != nil {
			continue
		}
		sb.Write(data)
		sb.WriteByte('\n')
	}
	return os.WriteFile(path, []byte(sb.String()), 0o600)
}

// readOutbox loads events previously spilled to the JSONL outbox. A missing
// file yields (nil, nil); malformed lines (e.g. a torn final line after a
// crash mid-append) are skipped rather than failing the whole replay.
func (e *TelemetryEngine) readOutbox() ([]TraceEvent, error) {
	path := e.outboxPath()
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var events []TraceEvent
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var ev TraceEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		events = append(events, ev)
	}
	return events, nil
}

// clearOutbox removes the outbox file after its contents were durably
// persisted. Replays are idempotent (ON CONFLICT upsert), so a file that
// survives a failed removal is re-replayed harmlessly.
func (e *TelemetryEngine) clearOutbox() error {
	path := e.outboxPath()
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// enforceRetention deletes rows older than now-RetentionPeriod (issue #984
// C-4): telemetry_events by event timestamp, negative_patterns by last_seen,
// and hitl_feedback / k_yield_samples by created_at (all stored as UnixNano).
// Distilled negative patterns are knowledge, but the schema carries last_seen
// precisely so stale knowledge ages out; a recurring failure re-upserts its
// pattern with a fresh occurrence on the next distillation pass.
func (e *TelemetryEngine) enforceRetention(now time.Time) error {
	cutoff := now.Add(-e.config.RetentionPeriod).UnixNano()
	for _, stmt := range []string{
		`DELETE FROM telemetry_events WHERE timestamp < ?`,
		`DELETE FROM negative_patterns WHERE last_seen < ?`,
		`DELETE FROM hitl_feedback WHERE created_at < ?`,
		`DELETE FROM k_yield_samples WHERE created_at < ?`,
	} {
		if _, err := e.db.Exec(stmt, cutoff); err != nil {
			return fmt.Errorf("retention sweep: %w", err)
		}
	}
	return nil
}

func (e *TelemetryEngine) persistBatch(ctx context.Context, events []TraceEvent) error {
	tx, err := e.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO telemetry_events (
			id, task_id, supervisor_task_id, event_type, timestamp,
			payload, exit_code, error, duration, tags
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			task_id=excluded.task_id,
			supervisor_task_id=excluded.supervisor_task_id,
			event_type=excluded.event_type,
			timestamp=excluded.timestamp,
			payload=excluded.payload,
			exit_code=excluded.exit_code,
			error=excluded.error,
			duration=excluded.duration,
			tags=excluded.tags
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, event := range events {
		payload, _ := json.Marshal(event.Payload)
		tags := strings.Join(event.Tags, ",")
		var exitCode *int
		if event.ExitCode != nil {
			exitCode = event.ExitCode
		}
		_, err := stmt.ExecContext(ctx,
			event.ID,
			event.TaskID,
			event.SupervisorTaskID,
			string(event.EventType),
			event.Timestamp.UnixNano(),
			string(payload),
			exitCode,
			event.Error,
			event.Duration.Nanoseconds(),
			tags,
		)
		if err != nil {
			return err
		}
	}

	if e.config.EnableDistillation {
		// Best-effort distillation; a failure must not abort the ingest tx.
		_ = e.distillFromBatch(ctx, tx, events)
	}

	return tx.Commit()
}

func (e *TelemetryEngine) distillFromBatch(ctx context.Context, tx *sql.Tx, events []TraceEvent) error {
	failureEvents := filterFailureEvents(events)
	if len(failureEvents) == 0 {
		return nil
	}

	for _, event := range failureEvents {
		pattern, err := e.extractPattern(ctx, tx, event)
		if err != nil {
			continue
		}
		if pattern != nil {
			if err := e.upsertPattern(ctx, tx, *pattern); err != nil {
				continue
			}
		}
	}
	return nil
}

func filterFailureEvents(events []TraceEvent) []TraceEvent {
	var failures []TraceEvent
	for _, e := range events {
		if e.EventType == TraceEventTaskFailed ||
			e.EventType == TraceEventWorkerFailed ||
			e.EventType == TraceEventReceiptRejected ||
			e.EventType == TraceEventPolicyViolation ||
			e.EventType == TraceEventBlockedCommand ||
			e.EventType == TraceEventAnomalyDetected ||
			e.Error != "" ||
			(e.ExitCode != nil && *e.ExitCode != 0) {
			failures = append(failures, e)
		}
	}
	return failures
}

func (e *TelemetryEngine) extractPattern(ctx context.Context, tx *sql.Tx, event TraceEvent) (*NegativePattern, error) {
	failureMode := classifyFailureMode(event)
	if failureMode == FailureModeUnknown {
		return nil, nil
	}

	patternID := generatePatternID(failureMode, event)

	existing, err := e.getPatternInTx(ctx, tx, patternID)
	if err == nil {
		existing.OccurrenceCount++
		existing.LastSeen = e.getClock()
		if existing.ConfidenceScore < 0.95 {
			newScore := existing.ConfidenceScore + 0.05
			if newScore > 0.95 {
				newScore = 0.95
			}
			existing.ConfidenceScore = newScore
		}
		if len(existing.ExampleContexts) < 5 {
			existing.ExampleContexts = append(existing.ExampleContexts, summarizeEvent(event))
		}
		return &existing, nil
	}

	if !errors.Is(err, ErrPatternNotFound) {
		return nil, err
	}

	packages := extractPackages(event)
	pattern := &NegativePattern{
		ID:               patternID,
		PatternType:      failureMode,
		Title:            generatePatternTitle(failureMode, event),
		Description:      generatePatternDescription(failureMode, event),
		RootCause:        inferRootCause(failureMode, event),
		Remediation:      suggestRemediation(failureMode, event),
		OccurrenceCount:  1,
		FirstSeen:        e.getClock(),
		LastSeen:         e.getClock(),
		AffectedPackages: packages,
		ExampleContexts:  []string{summarizeEvent(event)},
		ConfidenceScore:  0.3,
		Status:           PatternStatusDraft,
	}
	return pattern, nil
}

func classifyFailureMode(event TraceEvent) FailureMode {
	if event.ExitCode != nil {
		switch *event.ExitCode {
		case 1:
			return FailureModeCrash
		case 2:
			return FailureModeTimeout
		case 3:
			return FailureModeReadOnlyViolation
		case 4:
			return FailureModeBlockedCommand
		}
	}
	switch event.EventType {
	case TraceEventReceiptRejected:
		return FailureModeReceiptRejected
	case TraceEventPolicyViolation:
		return FailureModePolicyViolation
	case TraceEventBlockedCommand:
		return FailureModeBlockedCommand
	case TraceEventAnomalyDetected:
		if strings.Contains(strings.ToLower(event.Error), "ambiguous") {
			return FailureModeAmbiguousPrompt
		}
	}
	return FailureModeUnknown
}

func generatePatternID(mode FailureMode, event TraceEvent) string {
	key := fmt.Sprintf("%s-%s", mode, hashString(summarizeEvent(event))[:12])
	return fmt.Sprintf("neg-%s", key)
}

func hashString(s string) string {
	h := make([]byte, 16)
	for i, c := range s {
		h[i%16] ^= byte(c)
	}
	return fmt.Sprintf("%x", h)
}

func generatePatternTitle(mode FailureMode, event TraceEvent) string {
	taskIDShort := event.TaskID
	if len(taskIDShort) > 8 {
		taskIDShort = taskIDShort[:8]
	}
	switch mode {
	case FailureModeCrash:
		return fmt.Sprintf("Worker crash in task %s", taskIDShort)
	case FailureModeTimeout:
		return fmt.Sprintf("Task timeout: %s", taskIDShort)
	case FailureModeReadOnlyViolation:
		return fmt.Sprintf("Read-only violation in %s", extractPath(event))
	case FailureModeBlockedCommand:
		return fmt.Sprintf("Blocked command attempt: %s", extractCommand(event))
	case FailureModePolicyViolation:
		return fmt.Sprintf("Policy violation: %s", event.Error[:min(50, len(event.Error))])
	case FailureModeReceiptRejected:
		return fmt.Sprintf("Receipt rejected: %s", event.Error[:min(50, len(event.Error))])
	case FailureModeAmbiguousPrompt:
		return fmt.Sprintf("Ambiguous prompt pattern: %s", extractPromptSummary(event))
	default:
		return fmt.Sprintf("Unknown failure: %s", taskIDShort)
	}
}

func generatePatternDescription(mode FailureMode, event TraceEvent) string {
	return fmt.Sprintf("Failure mode %s detected during task %s. Context: %s", mode, event.TaskID, summarizeEvent(event))
}

func inferRootCause(mode FailureMode, event TraceEvent) string {
	switch mode {
	case FailureModeCrash:
		return "Unhandled error or panic in worker execution"
	case FailureModeTimeout:
		return "Task exceeded configured timeout threshold"
	case FailureModeReadOnlyViolation:
		return "Worker attempted write operation with read-only permissions"
	case FailureModeBlockedCommand:
		return "Harness blocked dangerous command (rm -rf, shutdown, etc.)"
	case FailureModePolicyViolation:
		return fmt.Sprintf("Policy violation: %s", event.Error)
	case FailureModeReceiptRejected:
		return "Receipt validation failed (missing, expired, wrong scope)"
	case FailureModeAmbiguousPrompt:
		return "Prompt lacks sufficient context for deterministic execution"
	default:
		return "Root cause unknown, requires manual investigation"
	}
}

func suggestRemediation(mode FailureMode, event TraceEvent) string {
	switch mode {
	case FailureModeCrash:
		return "Add error handling, check worker logs, validate input"
	case FailureModeTimeout:
		return "Increase timeout, optimize worker logic, add progress checkpoints"
	case FailureModeReadOnlyViolation:
		return "Ensure worker has correct permission receipt, use read-only role"
	case FailureModeBlockedCommand:
		return "Review task prompt for dangerous commands, use safer alternatives"
	case FailureModePolicyViolation:
		return "Align task with policy constraints, use permitted operations"
	case FailureModeReceiptRejected:
		return "Validate receipt before submission, check scope and permissions"
	case FailureModeAmbiguousPrompt:
		return "Add explicit instructions, specify target files, define success criteria"
	default:
		return "Investigate manually, add specific handling for this pattern"
	}
}

func extractPackages(event TraceEvent) []string {
	var packages []string
	if pkg, ok := event.Payload["package"].(string); ok {
		packages = append(packages, pkg)
	}
	if path, ok := event.Payload["file_path"].(string); ok {
		packages = append(packages, path)
	}
	return packages
}

func extractPath(event TraceEvent) string {
	if path, ok := event.Payload["file_path"].(string); ok {
		return path
	}
	return "unknown"
}

func extractCommand(event TraceEvent) string {
	if cmd, ok := event.Payload["command"].(string); ok {
		return cmd
	}
	if cmd, ok := event.Payload["blocked_command"].(string); ok {
		return cmd
	}
	return "unknown"
}

func extractPromptSummary(event TraceEvent) string {
	if prompt, ok := event.Payload["prompt"].(string); ok {
		if len(prompt) > 60 {
			return prompt[:60] + "..."
		}
		return prompt
	}
	return "unknown"
}

func summarizeEvent(event TraceEvent) string {
	parts := []string{
		fmt.Sprintf("task=%s", event.TaskID),
		fmt.Sprintf("type=%s", event.EventType),
	}
	if event.Error != "" {
		parts = append(parts, fmt.Sprintf("error=%s", event.Error[:min(30, len(event.Error))]))
	}
	if event.ExitCode != nil {
		parts = append(parts, fmt.Sprintf("exit=%d", *event.ExitCode))
	}
	return strings.Join(parts, ", ")
}

func (e *TelemetryEngine) getPatternInTx(ctx context.Context, tx *sql.Tx, id string) (NegativePattern, error) {
	const query = `
		SELECT id, pattern_type, title, description, root_cause, remediation,
		       occurrence_count, first_seen, last_seen, affected_packages,
		       example_contexts, confidence_score, status
		FROM negative_patterns WHERE id = ?
	`
	var row *sql.Row
	if tx != nil {
		row = tx.QueryRowContext(ctx, query, id)
	} else {
		row = e.db.QueryRowContext(ctx, query, id)
	}

	var p NegativePattern
	var firstSeen, lastSeen int64
	var packages, contexts string

	err := row.Scan(
		&p.ID, &p.PatternType, &p.Title, &p.Description, &p.RootCause, &p.Remediation,
		&p.OccurrenceCount, &firstSeen, &lastSeen, &packages, &contexts,
		&p.ConfidenceScore, &p.Status,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return NegativePattern{}, ErrPatternNotFound
		}
		return NegativePattern{}, err
	}

	p.FirstSeen = time.Unix(0, firstSeen)
	p.LastSeen = time.Unix(0, lastSeen)
	// Legacy columns may hold pre-validation JSON; malformed payloads
	// degrade to empty package/context lists instead of failing the scan.
	_ = json.Unmarshal([]byte(packages), &p.AffectedPackages)
	_ = json.Unmarshal([]byte(contexts), &p.ExampleContexts)
	return p, nil
}

func (e *TelemetryEngine) upsertPattern(ctx context.Context, tx *sql.Tx, pattern NegativePattern) error {
	packages, _ := json.Marshal(pattern.AffectedPackages)
	contexts, _ := json.Marshal(pattern.ExampleContexts)

	const query = `
		INSERT INTO negative_patterns (
			id, pattern_type, title, description, root_cause, remediation,
			occurrence_count, first_seen, last_seen, affected_packages,
			example_contexts, confidence_score, status
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			pattern_type=excluded.pattern_type,
			title=excluded.title,
			description=excluded.description,
			root_cause=excluded.root_cause,
			remediation=excluded.remediation,
			occurrence_count=excluded.occurrence_count,
			last_seen=excluded.last_seen,
			affected_packages=excluded.affected_packages,
			example_contexts=excluded.example_contexts,
			confidence_score=excluded.confidence_score,
			status=excluded.status
	`
	args := []any{
		pattern.ID, pattern.PatternType, pattern.Title, pattern.Description,
		pattern.RootCause, pattern.Remediation, pattern.OccurrenceCount,
		pattern.FirstSeen.UnixNano(), pattern.LastSeen.UnixNano(),
		string(packages), string(contexts), pattern.ConfidenceScore, pattern.Status,
	}
	var err error
	if tx != nil {
		_, err = tx.ExecContext(ctx, query, args...)
	} else {
		_, err = e.db.ExecContext(ctx, query, args...)
	}
	return err
}

func (e *TelemetryEngine) QueryEvents(ctx context.Context, filter TraceFilter) ([]TraceEvent, error) {
	var conditions []string
	var args []any

	if filter.ID != nil {
		conditions = append(conditions, "id = ?")
		args = append(args, *filter.ID)
	}
	if filter.TaskID != nil {
		conditions = append(conditions, "task_id = ?")
		args = append(args, *filter.TaskID)
	}
	if filter.SupervisorTaskID != nil {
		conditions = append(conditions, "supervisor_task_id = ?")
		args = append(args, *filter.SupervisorTaskID)
	}
	if len(filter.EventTypes) > 0 {
		placeholders := make([]string, len(filter.EventTypes))
		for i := range filter.EventTypes {
			placeholders[i] = "?"
			args = append(args, string(filter.EventTypes[i]))
		}
		conditions = append(conditions, "event_type IN ("+strings.Join(placeholders, ",")+")")
	}
	if filter.Since != nil {
		conditions = append(conditions, "timestamp >= ?")
		args = append(args, filter.Since.UnixNano())
	}
	if filter.Until != nil {
		conditions = append(conditions, "timestamp <= ?")
		args = append(args, filter.Until.UnixNano())
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	query := fmt.Sprintf(`
		SELECT id, task_id, supervisor_task_id, event_type, timestamp,
		       payload, exit_code, error, duration, tags
		FROM telemetry_events %s
		ORDER BY timestamp DESC LIMIT ? OFFSET ?
	`, whereClause)
	args = append(args, limit, filter.Offset)

	rows, err := e.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []TraceEvent
	for rows.Next() {
		var e TraceEvent
		var ts, dur int64
		var payload, tags, supTaskID sql.NullString
		var exitCode sql.NullInt64
		var errStr sql.NullString

		err := rows.Scan(&e.ID, &e.TaskID, &supTaskID, &e.EventType, &ts,
			&payload, &exitCode, &errStr, &dur, &tags)
		if err != nil {
			continue
		}

		e.Timestamp = time.Unix(0, ts)
		e.Duration = time.Duration(dur)
		if supTaskID.Valid {
			e.SupervisorTaskID = &supTaskID.String
		}
		if exitCode.Valid {
			val := int(exitCode.Int64)
			e.ExitCode = &val
		}
		if errStr.Valid {
			e.Error = errStr.String
		}
		if tags.Valid && tags.String != "" {
			e.Tags = strings.Split(tags.String, ",")
		}
		// Legacy payload column may hold malformed JSON; degrade to nil map.
		_ = json.Unmarshal([]byte(payload.String), &e.Payload)

		events = append(events, e)
	}
	return events, rows.Err()
}

func (e *TelemetryEngine) GetEvent(ctx context.Context, id string) (*TraceEvent, error) {
	events, err := e.QueryEvents(ctx, TraceFilter{ID: &id, Limit: 1})
	if err != nil {
		return nil, err
	}
	if len(events) == 0 {
		return nil, ErrEventNotFound
	}
	return &events[0], nil
}

// EventsByTask returns all telemetry events recorded for a given task ID,
// ordered chronologically by timestamp ascending.
func (e *TelemetryEngine) EventsByTask(ctx context.Context, taskID string) ([]TraceEvent, error) {
	query := `
		SELECT id, task_id, supervisor_task_id, event_type, timestamp,
		       payload, exit_code, error, duration, tags
		FROM telemetry_events
		WHERE task_id = ?
		ORDER BY timestamp ASC
	`
	rows, err := e.db.QueryContext(ctx, query, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []TraceEvent
	for rows.Next() {
		var ev TraceEvent
		var ts, dur int64
		var payload, tags, supTaskID sql.NullString
		var exitCode sql.NullInt64
		var errStr sql.NullString

		err := rows.Scan(&ev.ID, &ev.TaskID, &supTaskID, &ev.EventType, &ts,
			&payload, &exitCode, &errStr, &dur, &tags)
		if err != nil {
			return nil, err
		}

		ev.Timestamp = time.Unix(0, ts)
		ev.Duration = time.Duration(dur)
		if supTaskID.Valid {
			ev.SupervisorTaskID = &supTaskID.String
		}
		if exitCode.Valid {
			val := int(exitCode.Int64)
			ev.ExitCode = &val
		}
		if errStr.Valid {
			ev.Error = errStr.String
		}
		if tags.Valid && tags.String != "" {
			ev.Tags = strings.Split(tags.String, ",")
		}
		if payload.Valid && payload.String != "" {
			_ = json.Unmarshal([]byte(payload.String), &ev.Payload)
		}

		events = append(events, ev)
	}
	return events, rows.Err()
}

func (e *TelemetryEngine) DistillFailure(ctx context.Context, event TraceEvent) (*NegativePattern, error) {
	return e.extractPattern(ctx, nil, event)
}

// QueryTopPatterns returns the most frequent distilled negative patterns
// (#253): ordered by occurrence count then confidence, capped at limit.
// Brief issuance surfaces these as pre-flight context so workers inherit the
// failure knowledge before dispatch.
func (e *TelemetryEngine) QueryTopPatterns(ctx context.Context, limit int) ([]NegativePattern, error) {
	if limit <= 0 {
		limit = 3
	}
	rows, err := e.db.QueryContext(ctx, `
		SELECT id, pattern_type, title, description, root_cause, remediation,
		       occurrence_count, first_seen, last_seen, affected_packages,
		       example_contexts, confidence_score, status
		FROM negative_patterns
		WHERE status IN ('VALIDATED', 'APPLIED') AND confidence_score >= 0.5
		ORDER BY occurrence_count DESC, confidence_score DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("query top patterns: %w", err)
	}
	defer rows.Close()

	var patterns []NegativePattern
	for rows.Next() {
		var p NegativePattern
		var firstSeen, lastSeen int64
		var packages, contexts string
		if err := rows.Scan(
			&p.ID, &p.PatternType, &p.Title, &p.Description, &p.RootCause, &p.Remediation,
			&p.OccurrenceCount, &firstSeen, &lastSeen, &packages, &contexts,
			&p.ConfidenceScore, &p.Status,
		); err != nil {
			return nil, err
		}
		p.FirstSeen = time.Unix(0, firstSeen)
		p.LastSeen = time.Unix(0, lastSeen)
		_ = json.Unmarshal([]byte(packages), &p.AffectedPackages)
		_ = json.Unmarshal([]byte(contexts), &p.ExampleContexts)
		patterns = append(patterns, p)
	}
	return patterns, rows.Err()
}

func (e *TelemetryEngine) DistillBatch(ctx context.Context, events []TraceEvent) ([]NegativePattern, error) {
	var patterns []NegativePattern
	for _, event := range events {
		p, err := e.DistillFailure(ctx, event)
		if err == nil && p != nil {
			patterns = append(patterns, *p)
		}
	}
	return patterns, nil
}

func (e *TelemetryEngine) GetPatterns(ctx context.Context, filter PatternFilter) ([]NegativePattern, error) {
	var conditions []string
	var args []any

	if len(filter.PatternTypes) > 0 {
		placeholders := make([]string, len(filter.PatternTypes))
		for i := range filter.PatternTypes {
			placeholders[i] = "?"
			args = append(args, string(filter.PatternTypes[i]))
		}
		conditions = append(conditions, "pattern_type IN ("+strings.Join(placeholders, ",")+")")
	}
	if len(filter.Statuses) > 0 {
		placeholders := make([]string, len(filter.Statuses))
		for i := range filter.Statuses {
			placeholders[i] = "?"
			args = append(args, string(filter.Statuses[i]))
		}
		conditions = append(conditions, "status IN ("+strings.Join(placeholders, ",")+")")
	}
	if filter.MinConfidence > 0 {
		conditions = append(conditions, "confidence_score >= ?")
		args = append(args, filter.MinConfidence)
	}
	if filter.Since != nil {
		conditions = append(conditions, "last_seen >= ?")
		args = append(args, filter.Since.UnixNano())
	}

	whereClause := ""
	if len(conditions) > 0 {
		whereClause = "WHERE " + strings.Join(conditions, " AND ")
	}

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	query := fmt.Sprintf(`
		SELECT id, pattern_type, title, description, root_cause, remediation,
		       occurrence_count, first_seen, last_seen, affected_packages,
		       example_contexts, confidence_score, status
		FROM negative_patterns %s
		ORDER BY confidence_score DESC, last_seen DESC LIMIT ? OFFSET ?
	`, whereClause)
	args = append(args, limit, filter.Offset)

	rows, err := e.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var patterns []NegativePattern
	for rows.Next() {
		var p NegativePattern
		var firstSeen, lastSeen int64
		var packages, contexts string

		err := rows.Scan(
			&p.ID, &p.PatternType, &p.Title, &p.Description, &p.RootCause, &p.Remediation,
			&p.OccurrenceCount, &firstSeen, &lastSeen, &packages, &contexts,
			&p.ConfidenceScore, &p.Status,
		)
		if err != nil {
			continue
		}

		p.FirstSeen = time.Unix(0, firstSeen)
		p.LastSeen = time.Unix(0, lastSeen)
		_ = json.Unmarshal([]byte(packages), &p.AffectedPackages)
		_ = json.Unmarshal([]byte(contexts), &p.ExampleContexts)
		patterns = append(patterns, p)
	}
	return patterns, rows.Err()
}

func (e *TelemetryEngine) UpdatePattern(ctx context.Context, pattern NegativePattern) error {
	_, err := e.db.ExecContext(ctx, `
		UPDATE negative_patterns SET
			title=?, description=?, root_cause=?, remediation=?,
			occurrence_count=?, last_seen=?, affected_packages=?,
			example_contexts=?, confidence_score=?, status=?
		WHERE id=?
	`,
		pattern.Title, pattern.Description, pattern.RootCause, pattern.Remediation,
		pattern.OccurrenceCount, pattern.LastSeen.UnixNano(),
		jsonMarshal(pattern.AffectedPackages), jsonMarshal(pattern.ExampleContexts),
		pattern.ConfidenceScore, pattern.Status, pattern.ID,
	)
	return err
}

func (e *TelemetryEngine) GetRelevantPatterns(ctx context.Context, role string, path string, prompt string) ([]NegativePattern, error) {
	filters := PatternFilter{
		Statuses:      []PatternStatus{PatternStatusValidated, PatternStatusApplied},
		MinConfidence: 0.5,
		Limit:         10,
	}

	patterns, err := e.GetPatterns(ctx, filters)
	if err != nil {
		return nil, err
	}

	// Filter by relevance to role, path, and prompt
	relevant := make([]NegativePattern, 0)
	lowerRole := strings.ToLower(role)
	lowerPromptPart := strings.ToLower(prompt[:min(20, len(prompt))])
	for _, p := range patterns {
		score := relevanceScore(p, path, lowerRole, lowerPromptPart)
		if score > 0.3 {
			relevant = append(relevant, p)
		}
	}
	return relevant, nil
}

func relevanceScore(pattern NegativePattern, path, lowerRole, lowerPromptPart string) float64 {
	score := 0.0
	pkgStr := strings.Join(pattern.AffectedPackages, " ")
	if strings.Contains(pkgStr, path) {
		score += 0.4
	}

	lowerPatternType := strings.ToLower(string(pattern.PatternType))
	if strings.Contains(lowerPatternType, lowerRole) {
		score += 0.2
	}

	for _, ctx := range pattern.ExampleContexts {
		if strings.Contains(strings.ToLower(ctx), lowerPromptPart) {
			score += 0.3
			break
		}
	}
	return score
}

// preflightBudgetCap is the hard injection budget (ADR-0023 G6): every
// preflight injection is a read with a ≤4096-char ceiling, ranked truncation.
const preflightBudgetCap = 4096

// RenderPreflightContext renders the preflight injection for the given
// patterns — a pure, deterministic read. It NEVER calls the Jev sensor (C8:
// the read path is Jev-free by construction) and hard-caps the output at
// 4096 chars (G6): patterns are ranked by confidence × occurrences and
// truncated; the render never fails, only shrinks.
func RenderPreflightContext(patterns []NegativePattern) string {
	if len(patterns) == 0 {
		return ""
	}
	var eligible []NegativePattern
	for _, p := range patterns {
		if p.ConfidenceScore < 0.5 {
			continue
		}
		if p.Status != "" && p.Status != PatternStatusValidated && p.Status != PatternStatusApplied {
			continue
		}
		eligible = append(eligible, p)
	}
	if len(eligible) == 0 {
		return ""
	}
	ranked := make([]NegativePattern, len(eligible))
	copy(ranked, eligible)
	sort.SliceStable(ranked, func(i, j int) bool {
		return ranked[i].ConfidenceScore*float64(ranked[i].OccurrenceCount) >
			ranked[j].ConfidenceScore*float64(ranked[j].OccurrenceCount)
	})

	var sb strings.Builder
	sb.WriteString("\n\n## Relevant Failure Patterns (Pre-flight Injection)\n\n")
	for _, p := range ranked {
		if sb.Len() >= preflightBudgetCap {
			break
		}
		var section strings.Builder
		fmt.Fprintf(&section, "### %s\n", p.Title)
		fmt.Fprintf(&section, "- **Type**: %s\n", p.PatternType)
		fmt.Fprintf(&section, "- **Root Cause**: %s\n", p.RootCause)
		fmt.Fprintf(&section, "- **Remediation**: %s\n", p.Remediation)
		fmt.Fprintf(&section, "- **Confidence**: %.0f%% (%d occurrences)\n\n", p.ConfidenceScore*100, p.OccurrenceCount)
		if sb.Len()+section.Len() > preflightBudgetCap {
			// #395 review: prefer dropping a whole section over cutting it
			// mid-line; the final clamp below is the only partial render and
			// it is rune-safe.
			break
		}
		sb.WriteString(section.String())
	}
	out := sb.String()
	if len(out) > preflightBudgetCap {
		// Rune-safe clamp: never emit invalid UTF-8 mid-rune.
		cut := out[:preflightBudgetCap]
		for !utf8.ValidString(cut) {
			cut = cut[:len(cut)-1]
		}
		out = cut
	}
	return out
}

func (e *TelemetryEngine) InjectPreflightContext(ctx context.Context, brief *controlplane.BriefRow, patterns []NegativePattern) (string, error) {
	if len(patterns) == 0 {
		return "", nil
	}
	return RenderPreflightContext(patterns), nil
}

func randomString(n int) string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	var buf [32]byte
	var b []byte
	if n <= len(buf) {
		b = buf[:n]
	} else {
		b = make([]byte, n)
	}
	if _, err := cryptorand.Read(b); err != nil {
		h := uint64(time.Now().UnixNano()) ^ (uint64(os.Getpid()) << 32)
		for i := range b {
			h = h*6364136223846793005 + 1442695040888963407
			b[i] = byte(h >> 32)
		}
	}
	for i := range b {
		b[i] = letters[int(b[i])%len(letters)]
	}
	return string(b)
}

func jsonMarshal(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
