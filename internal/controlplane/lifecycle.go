package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tamld/g8s/internal/harness"
	"github.com/tamld/g8s/internal/receipt"
	"github.com/tamld/g8s/internal/signing"
)

// ErrUnknownTask reports operations addressing a task id that does not exist.
// Spec-first deviation from the Python baseline, which returns None silently;
// the DELTA-03 Go contract surfaces typed errors instead.
var ErrUnknownTask = errors.New("unknown task")

// ErrReceiptAlreadyConsumed reports a delegated-write receipt that has been
// consumed by a different task — a replay/suspicion signal for the caller.
var ErrReceiptAlreadyConsumed = errors.New("write receipt already consumed")

// ErrReceiptUnknownOrExpired reports a delegated-write receipt that does not
// exist or whose TTL has lapsed at consume time.
var ErrReceiptUnknownOrExpired = errors.New("write receipt unknown or expired")

// ErrTaskAlreadyDelivered is returned when a duplicate deliver attempt loses
// the atomic SQLite WAL primary-key fence for a task (#942).
var ErrTaskAlreadyDelivered = errors.New("E_TASK_ALREADY_DELIVERED")

const taskDeliveriesEnsureDDL = `
CREATE TABLE IF NOT EXISTS task_deliveries (
	task_id      TEXT PRIMARY KEY,
	actor        TEXT NOT NULL,
	head_oid     TEXT,
	delivered_at REAL NOT NULL
)`

// writeReceiptsEnsureDDL mirrors the write_receipts table from
// internal/receipt/receipt.go `schema` so a worker-only control plane can
// consume delegated-write receipts without booting a receipt.Manager.
// Keep in sync with that schema (see #346 for the user_version conflict
// that prevents reusing the receipt initializer here).
const writeReceiptsEnsureDDL = `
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
	sig_tag                       TEXT,
	session_id                    TEXT
)`

// ConsumeWriteReceipt atomically marks a delegated-write receipt as consumed
// by the given task (#346).
//
// The receipt CLI issues receipts into receipts.db (a sibling of g8s.db),
// while the worker's control plane opens g8s.db — the split-brain paths made
// every worker-side consume miss. This implementation therefore consumes in
// the receipts.db store first (the canonical receipt ledger), then falls back
// to legacy rows that live in g8s.db from earlier path conventions.
//
// Exactly one caller ever succeeds; a re-consume by the same task is
// idempotent, a different task trips ErrReceiptAlreadyConsumed, and an
// unknown/expired receipt trips ErrReceiptUnknownOrExpired.
func (s *Store) ConsumeWriteReceipt(ctx context.Context, receiptID, consumerTaskID string) error {
	// 1. Canonical ledger: receipts.db (fresh file owned by the receipt
	// schema — no user_version conflict with control-plane migrations).
	mgr, merr := s.receiptsManager()
	if merr == nil {
		_, cerr := mgr.ValidateAndConsume(receiptID, consumerTaskID)
		switch {
		case cerr == nil:
			return nil
		case isReceiptConsumedErr(cerr):
			var used *receipt.AlreadyConsumedError
			if errors.As(cerr, &used) && used.ConsumerTaskID == consumerTaskID {
				return nil // an earlier attempt of this task died before it stored its result
			}
			return fmt.Errorf("%w (receipts ledger): %w", ErrReceiptAlreadyConsumed, cerr)
		case !isReceiptUnknownErr(cerr):
			return fmt.Errorf("consume write receipt: %w", cerr)
		}
		// unknown in receipts ledger → try the legacy g8s.db rows below
	}

	// 2. Legacy fallback: rows written into g8s.db by older path
	// conventions. Ensure the table exists (worker-only processes never
	// created it), then consume conditionally.
	if _, err := s.db.ExecContext(ctx, writeReceiptsEnsureDDL); err != nil {
		return fmt.Errorf("ensure write_receipts schema: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE write_receipts ADD COLUMN claim_binding_json TEXT`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("ensure claim_binding_json: %w", err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE write_receipts ADD COLUMN sig_tag TEXT`); err != nil {
		if !strings.Contains(err.Error(), "duplicate column") {
			return fmt.Errorf("ensure sig_tag: %w", err)
		}
	}
	var (
		issuer, pathsJSON, sigTag, claimJSON string
		expiresAt, createdAt                 float64
		rowConsumed                          int
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT issuer, allowed_paths_json, expires_at, created_at, COALESCE(sig_tag,''), COALESCE(claim_binding_json,''), consumed
		   FROM write_receipts WHERE receipt_id = ?`, receiptID).
		Scan(&issuer, &pathsJSON, &expiresAt, &createdAt, &sigTag, &claimJSON, &rowConsumed)
	if err == sql.ErrNoRows {
		return ErrReceiptUnknownOrExpired
	}
	if err != nil {
		return fmt.Errorf("load legacy receipt: %w", err)
	}
	stateDir := ""
	if !signing.IsInMemorySQLitePath(s.dbPath) {
		stateDir = filepath.Dir(signing.CleanSQLiteFilePath(s.dbPath))
	}
	pubKey, err := signing.LoadF0Verifier(stateDir)
	if err != nil {
		return fmt.Errorf("load F0 verifier: %w", err)
	}
	if err := receipt.VerifyMonotoneReceiptSig(pubKey, sigTag, receiptID, issuer, pathsJSON, expiresAt, createdAt, claimJSON); err != nil {
		return err
	}
	now := float64(s.clock().UnixNano()) / 1e9
	res, err := s.db.ExecContext(ctx,
		`UPDATE write_receipts
		 SET consumed = 1, consumer_task_id = ?
		 WHERE receipt_id = ? AND consumed = 0 AND expires_at > ?`,
		consumerTaskID, receiptID, now)
	if err != nil {
		return fmt.Errorf("consume write receipt: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return nil
	}
	// No rows matched: distinguish already-consumed (by whom?) from
	// unknown/expired so callers can react precisely.
	var consumed int
	var storedTask sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT consumed, consumer_task_id FROM write_receipts WHERE receipt_id = ?`,
		receiptID).Scan(&consumed, &storedTask)
	if err != nil {
		return ErrReceiptUnknownOrExpired
	}
	if consumed == 1 && storedTask.Valid && storedTask.String == consumerTaskID {
		return nil // idempotent re-consume by the owning task
	}
	if consumed == 1 {
		return fmt.Errorf("%w (held by task %s)", ErrReceiptAlreadyConsumed, storedTask.String)
	}
	return ErrReceiptUnknownOrExpired
}

// isReceiptConsumedErr reports whether err is the receipt package's
// AlreadyConsumedError.
func isReceiptConsumedErr(err error) bool {
	var target *receipt.AlreadyConsumedError
	return errors.As(err, &target)
}

// isReceiptUnknownErr reports whether err means the receipt does not exist
// (as opposed to being expired or otherwise rejected).
func isReceiptUnknownErr(err error) bool {
	var target *receipt.NotFoundError
	return errors.As(err, &target)
}

// FinishAttemptParams carries the worker verdict for FinishAttempt.
type FinishAttemptParams struct {
	Result    json.RawMessage
	Success   bool
	Retryable bool
	Err       string
}

// TaskEvent is one row of the append-only task_events audit stream.
type TaskEvent struct {
	EventID   int64           `json:"event_id"`
	TaskID    string          `json:"task_id"`
	Timestamp float64         `json:"timestamp"`
	EventType string          `json:"event_type"`
	Actor     string          `json:"actor"`
	Details   json.RawMessage `json:"details,omitempty"`
}

// ReceiptSchemaVersion mirrors RECEIPT_SCHEMA_VERSION in the baseline.
const ReceiptSchemaVersion = "agy.receipt.v1"

// ValidateSubmitRequest enforces the v0.1 submission safety envelope before
// any hashing or persistence: prompt presence, required model, explicit scope
// roots, and the disabled escape hatches (no_sandbox, custom agy binary,
// workspace_write unless opted in via --allow-workspace-write on submit/worker
// or AGY_MCP_ALLOW_WORKSPACE_WRITE=1). Scope-root
// denial and blocked-prompt checks are delegated to the shared harness.
func ValidateSubmitRequest(req SubmitTaskRequest) error {
	var payload struct {
		Prompt string `json:"prompt"`
	}
	if len(req.Payload) == 0 || json.Unmarshal(req.Payload, &payload) != nil {
		return errors.New("request must be an object")
	}
	if strings.TrimSpace(payload.Prompt) == "" {
		return errors.New("request.prompt is required")
	}

	role := req.Role
	if role == "" {
		role = "collector"
	}
	permission := req.Permission
	if permission == "" {
		permission = "read_only"
	}

	if strings.TrimSpace(req.Model) == "" {
		return errors.New("request.model is required")
	}
	if len(req.AddDirs) == 0 {
		return errors.New("request.add_dirs requires at least one explicit scope root")
	}
	// #348 second-line defense: the CLI is not the only submit surface
	// (MCP/HTTP) — reject traversal segments and empty scope dirs here,
	// independent of any client-side jail.
	for _, dir := range req.AddDirs {
		if strings.TrimSpace(dir) == "" {
			return errors.New("request.add_dirs contains an empty scope root")
		}
		if dir == ".." || strings.HasPrefix(dir, ".."+string(os.PathSeparator)) || strings.HasPrefix(dir, "../") {
			return errors.New("request.add_dirs must not escape the workspace via .. traversal")
		}
	}
	if req.NoSandbox {
		return errors.New("no_sandbox is disabled in control-plane v0.1")
	}
	if req.AgyBin != nil {
		return errors.New("custom agy_bin is disabled in control-plane v0.1")
	}
	if strings.EqualFold(strings.TrimSpace(permission), "workspace_write") && os.Getenv("AGY_MCP_ALLOW_WORKSPACE_WRITE") != "1" {
		// #334: the delegated-write path is opt-in; the rejection must name
		// the escape hatch so supervisors do not have to read source to
		// discover it. Receipts remain mandatory for workspace_write
		// regardless of this flag (harness gate).
		return errors.New("workspace_write is disabled by default; pass --allow-workspace-write to g8s submit/worker (or set AGY_MCP_ALLOW_WORKSPACE_WRITE=1 in the worker environment) to enable delegated writes (a single-use, path-scoped write receipt is still mandatory)")
	}

	// The harness re-validates with the receipt ID carried in the payload
	// (#334): submit.go embeds receipt_id into the payload JSON, so the
	// control-plane re-check must pass it through — an empty receipt here
	// would double-reject every delegated-write submission.
	var receiptEnvelope struct {
		ReceiptID string `json:"receipt_id"`
	}
	_ = json.Unmarshal(req.Payload, &receiptEnvelope)

	return harness.ValidateRequest(payload.Prompt, role, permission, req.AddDirs, req.SkipPermissions, receiptEnvelope.ReceiptID)
}

// redactPayload removes the raw prompt from a request JSON document and
// records its SHA-256 fingerprint plus the redaction flag (containment
// axiom: finished tasks never retain plaintext prompts at rest).
func redactPayload(requestJSON *string) error {
	if requestJSON == nil || *requestJSON == "" {
		return nil
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(*requestJSON), &doc); err != nil {
		return err
	}
	prompt, ok := doc["prompt"]
	if !ok {
		return nil
	}
	delete(doc, "prompt")
	hash, err := contentHash(prompt)
	if err != nil {
		return err
	}
	doc["prompt_hash"] = hash
	doc["prompt_redacted"] = true
	canonical, err := canonicalJSON(doc)
	if err != nil {
		return err
	}
	*requestJSON = canonical
	return nil
}

func eventsTx(tx *sql.Tx, taskID string) ([]map[string]any, error) {
	rows, err := tx.Query(
		`SELECT event_id, task_id, timestamp, event_type, actor, details_json
		 FROM task_events WHERE task_id = ? ORDER BY event_id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	events := []map[string]any{}
	for rows.Next() {
		var (
			eventID     int64
			taskIDCol   string
			timestamp   float64
			eventType   string
			actor       string
			detailsJSON sql.NullString
		)
		if err := rows.Scan(&eventID, &taskIDCol, &timestamp, &eventType, &actor, &detailsJSON); err != nil {
			return nil, err
		}
		details := any(map[string]any{})
		if detailsJSON.Valid && detailsJSON.String != "" {
			if err := json.Unmarshal([]byte(detailsJSON.String), &details); err != nil {
				return nil, err
			}
		}
		events = append(events, map[string]any{
			"event_id":   eventID,
			"task_id":    taskIDCol,
			"timestamp":  timestamp,
			"event_type": eventType,
			"actor":      actor,
			"details":    details,
		})
	}
	return events, rows.Err()
}

// buildReceiptTx assembles the unsigned receipt payload for a task inside an
// open transaction and returns it with the self-referential receipt_hash
// applied. Hash values are computed over canonically sorted key sets; they
// are reproducible within this implementation but intentionally not compared
// against Python baseline hash literals.
func buildReceiptTx(tx *sql.Tx, task *Task) (map[string]any, string, error) {
	events, err := eventsTx(tx, task.TaskID)
	if err != nil {
		return nil, "", err
	}
	eventsCanonical, err := canonicalJSON(events)
	if err != nil {
		return nil, "", err
	}
	eventsHash, err := contentHash(json.RawMessage(eventsCanonical))
	if err != nil {
		return nil, "", err
	}

	payload := map[string]any{
		"schema_version": ReceiptSchemaVersion,
		"task_id":        task.TaskID,
		"state":          task.State,
		"request_hash":   task.RequestHash,
		"events_hash":    eventsHash,
		"attempts":       task.Attempts,
		"created_at":     task.CreatedAt,
		"signed":         false,
	}
	if task.ParentTaskID != nil {
		payload["parent_task_id"] = *task.ParentTaskID
	} else {
		payload["parent_task_id"] = nil
	}
	if task.ResultHash != nil {
		payload["result_hash"] = *task.ResultHash
	} else {
		payload["result_hash"] = nil
	}
	if task.CompletedAt != nil {
		payload["completed_at"] = *task.CompletedAt
	} else {
		payload["completed_at"] = nil
	}

	unsignedCanonical, err := canonicalJSON(payload)
	if err != nil {
		return nil, "", err
	}
	receiptHash, err := contentHash(json.RawMessage(unsignedCanonical))
	if err != nil {
		return nil, "", err
	}
	payload["receipt_hash"] = receiptHash
	return payload, receiptHash, nil
}

// BuildReceipt exposes receipt construction for read-only inspection.
func (s *Store) BuildReceipt(_ context.Context, taskID string) (map[string]any, error) {
	task, err := s.GetTask(context.Background(), taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknownTask, taskID)
	}
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	payload, _, err := buildReceiptTx(tx, task)
	if err != nil {
		return nil, err
	}
	return payload, tx.Commit()
}

const finishStaleLeaseMsg = "lease ownership lost; refusing stale completion"

func checkLeaseOwnership(task *Task, workerID, leaseToken string) error {
	if task.State != StateRunning ||
		task.LeaseOwner == nil || *task.LeaseOwner != workerID ||
		task.LeaseToken == nil || *task.LeaseToken != leaseToken {
		return errors.New(finishStaleLeaseMsg)
	}
	return nil
}

// FinishAttempt applies the worker verdict for a RUNNING lease with strict
// ownership enforcement. The row always moves to WORKER_COMPLETED (supervisor
// gate): cooperative cancellation is not terminal here — if cancel_requested
// was set while RUNNING, the worker finishes with ok=false, result status
// "cancelled", and cancel_requested stays true until an explicit
// CancelTask seals terminal CANCELLED on the non-running task (#771).
// The state machine past WORKER_COMPLETED is owned elsewhere, by design:
// AcceptResult seals SUPERVISOR_ACCEPTED (and its rejection path seals the
// rejected verdicts), while lease-expiry branches (CANCELLED / FAILED on
// exhausted budget / QUEUED for another retry) live in the claims reconcile
// path. Non-retryable outcomes redact prompt and seal receipt_hash;
// retryable outcomes keep the prompt for another attempt.
func (s *Store) FinishAttempt(taskID, workerID, leaseToken string, params FinishAttemptParams) (*Task, error) {
	resultCanonical, err := canonicalJSON(params.Result)
	if err != nil {
		return nil, err
	}
	resultHash, err := contentHash(params.Result)
	if err != nil {
		return nil, err
	}

	var prevState, nextState string
	nextState = StateWorkerCompleted

	err = withBusyRetry(func() error {
		tx, err := s.db.BeginTx(context.Background(), nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		row := tx.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, taskID)
		task, err := scanTask(row)
		if err != nil {
			return err
		}
		if task == nil {
			return fmt.Errorf("%w: %s", ErrUnknownTask, taskID)
		}
		if err := checkLeaseOwnership(task, workerID, leaseToken); err != nil {
			return err
		}
		prevState = task.State

		now := float64(s.clock().UnixNano()) / 1e9

		res, err := tx.Exec(
			`UPDATE tasks SET state = ?, result_json = ?, result_hash = ?, updated_at = ?,
		 completed_at = ?, last_error = ?, lease_owner = NULL, lease_token = NULL,
		 lease_expires_at = NULL, receipt_hash = NULL,
		 supervisor_feedback = NULL
		 WHERE task_id = ? AND lease_owner = ? AND lease_token = ? AND state = 'RUNNING'`,
			nextState, resultCanonical, resultHash, now,
			now, params.Err,
			taskID, workerID, leaseToken)
		if err != nil {
			return err
		}
		if affected, err := res.RowsAffected(); err != nil || affected != 1 {
			return errors.New(finishStaleLeaseMsg)
		}

		isRetryable := params.Retryable && !params.Success
		requestJSON := marshalStoredRequest(task.Request)

		fresh := *task
		fresh.State = nextState
		fresh.ResultHash = &resultHash
		fresh.CompletedAt = &now

		if isRetryable {
			if until := quotaRetryTime(params.Result); until > now {
				if _, err := tx.Exec(`UPDATE tasks SET request_json=json_set(request_json, '$.not_before', ?) WHERE task_id=?`, until, taskID); err != nil {
					return err
				}
			}
			if err := insertTaskEvent(tx, taskID, "attempt_finished", workerID, map[string]any{
				"next_state":  nextState,
				"success":     params.Success,
				"retryable":   params.Retryable,
				"result_hash": resultHash,
			}, now); err != nil {
				return err
			}
		} else {
			if err := redactPayload(&requestJSON); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE tasks SET request_json = ? WHERE task_id = ?`, requestJSON, taskID); err != nil {
				return err
			}

			if err := insertTaskEvent(tx, taskID, "attempt_finished", workerID, map[string]any{
				"next_state":  nextState,
				"success":     params.Success,
				"retryable":   params.Retryable,
				"result_hash": resultHash,
			}, now); err != nil {
				return err
			}

			fresh.Request = json.RawMessage(requestJSON)
			payload, receiptHash, err := buildReceiptTx(tx, &fresh)
			if err != nil {
				return err
			}
			_ = payload
			if _, err := tx.Exec(`UPDATE tasks SET receipt_hash = ? WHERE task_id = ?`, receiptHash, taskID); err != nil {
				return err
			}
		}

		return tx.Commit()
	})
	if err != nil {
		return nil, err
	}
	s.appendTaskSignal(taskID, prevState, nextState, s.clock())
	var updated *Task
	err = withBusyRetry(func() error {
		var getErr error
		updated, getErr = s.GetTask(context.Background(), taskID)
		return getErr
	})
	return updated, err
}

// marshalStoredRequest re-canonicalizes stored request bytes so redaction can
// operate on a mutable string copy.
func marshalStoredRequest(raw json.RawMessage) string {
	return string(raw)
}

// CompleteTask is the spec-level success completion convenience for the Brain
// tier: it adopts the current lease holder and delegates to FinishAttempt
// (governance axiom 1 - the Brain owns terminal state transitions).
func (s *Store) CompleteTask(ctx context.Context, taskID string, result TaskResult) error {
	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return fmt.Errorf("%w: %s", ErrUnknownTask, taskID)
	}
	_, err = s.FinishAttempt(taskID, deref(task.LeaseOwner), deref(task.LeaseToken), FinishAttemptParams{
		Result:  result.Result,
		Success: true,
	})
	return err
}

// FailTask records a non-retryable failure with the observed exit code.
func (s *Store) FailTask(ctx context.Context, taskID, reason string, exitCode int) error {
	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return fmt.Errorf("%w: %s", ErrUnknownTask, taskID)
	}
	_, err = s.FinishAttempt(taskID, deref(task.LeaseOwner), deref(task.LeaseToken), FinishAttemptParams{
		Result:  json.RawMessage(`{}`),
		Err:     fmt.Sprintf("%s (exit code %d)", reason, exitCode),
		Success: false,
	})
	return err
}

// CancelTask requests cancellation. QUEUED (and every other non-final,
// non-running state) transitions terminally to CANCELLED; RUNNING tasks stay
// running with cancel_requested set so workers observe ExecutionSignal and
// stop cooperatively.
func (s *Store) CancelTask(ctx context.Context, taskID, reason string) error {
	// A-12 (#986): wrapped in withBusyRetry like AcceptResult — CancelTask
	// runs a multi-statement transaction that must survive transient
	// SQLITE_BUSY from concurrent coordinators instead of surfacing
	// "database is locked".
	return withBusyRetry(func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		row := tx.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, taskID)
		task, err := scanTask(row)
		if err != nil {
			return err
		}
		if task == nil {
			return fmt.Errorf("%w: %s", ErrUnknownTask, taskID)
		}
		switch task.State {
		case StateSucceeded, StateFailed, StateCancelled:
			return tx.Commit()
		}

		now := float64(s.clock().UnixNano()) / 1e9
		nextState := StateRunning
		if task.State != StateRunning {
			nextState = StateCancelled
		}

		requestJSON := marshalStoredRequest(task.Request)
		if nextState == StateCancelled {
			if err := redactPayload(&requestJSON); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET request_json = ? WHERE task_id = ?`, requestJSON, taskID); err != nil {
				return err
			}
		}

		if nextState == StateCancelled {
			if _, err := tx.ExecContext(ctx,
				`UPDATE tasks SET state = 'CANCELLED', cancel_requested = 1, updated_at = ?,
				 completed_at = ?, last_error = ?, lease_owner = NULL, lease_token = NULL,
				 lease_expires_at = NULL WHERE task_id = ?`,
				now, now, reason, taskID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx,
				`UPDATE tasks SET cancel_requested = 1, updated_at = ? WHERE task_id = ?`,
				now, taskID); err != nil {
				return err
			}
		}

		fresh := *task
		fresh.State = nextState
		fresh.CancelRequested = true
		if nextState == StateCancelled {
			fresh.CompletedAt = &now
		}
		if err := insertTaskEvent(tx, taskID, "cancel_requested", "brain", map[string]any{
			"reason":     reason,
			"next_state": nextState,
		}, now); err != nil {
			return err
		}

		if nextState == StateCancelled {
			_, receiptHash, err := buildReceiptTx(tx, &fresh)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET receipt_hash = ? WHERE task_id = ?`, receiptHash, taskID); err != nil {
				return err
			}
		}

		if err := tx.Commit(); err != nil {
			return err
		}
		if nextState == StateCancelled {
			s.appendTaskSignal(taskID, task.State, nextState, s.clock())
		}
		return nil
	})
}

// PauseTask moves a RUNNING lease into NEEDS_INFO, BLOCKED, or CHECKPOINTED, always redacting
// the prompt and sealing a receipt even though paused states are not final
// (baseline semantics: paused work is frozen evidence).
func (s *Store) PauseTask(taskID, workerID, leaseToken, pauseState string, result json.RawMessage, reason string) (*Task, error) {
	if pauseState != StateNeedsInfo && pauseState != StateBlocked && pauseState != StateCheckpointed {
		return nil, errors.New("pause state must be NEEDS_INFO, BLOCKED, or CHECKPOINTED")
	}

	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	row := tx.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, taskID)
	task, err := scanTask(row)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknownTask, taskID)
	}

	now := float64(s.clock().UnixNano()) / 1e9
	resultCanonical, err := canonicalJSON(result)
	if err != nil {
		return nil, err
	}
	resultHash, err := contentHash(result)
	if err != nil {
		return nil, err
	}

	res, err := tx.Exec(
		`UPDATE tasks SET state = ?, result_json = ?, result_hash = ?, updated_at = ?,
		 last_error = ?, lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL
		 WHERE task_id = ? AND state = 'RUNNING' AND lease_owner = ? AND lease_token = ?`,
		pauseState, resultCanonical, resultHash, now, reason, taskID, workerID, leaseToken)
	if err != nil {
		return nil, err
	}
	if affected, err := res.RowsAffected(); err != nil || affected != 1 {
		return nil, errors.New(finishStaleLeaseMsg)
	}

	requestJSON := marshalStoredRequest(task.Request)
	if err := redactPayload(&requestJSON); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE tasks SET request_json = ? WHERE task_id = ?`, requestJSON, taskID); err != nil {
		return nil, err
	}

	fresh := *task
	fresh.State = pauseState
	fresh.ResultHash = &resultHash
	if err := insertTaskEvent(tx, taskID, "task_paused", workerID, map[string]any{
		"state":       pauseState,
		"reason":      reason,
		"result_hash": resultHash,
	}, now); err != nil {
		return nil, err
	}

	_, receiptHash, err := buildReceiptTx(tx, &fresh)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE tasks SET receipt_hash = ? WHERE task_id = ?`, receiptHash, taskID); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if pauseState == StateNeedsInfo {
		s.appendTaskSignal(taskID, task.State, pauseState, s.clock())
	}
	return s.GetTask(context.Background(), taskID)
}

// CheckpointTask saves a checkpoint for a RUNNING task, storing source hashes,
// worktree path, and worker state for recovery. Returns the updated task.
func (s *Store) CheckpointTask(ctx context.Context, taskID, workerID, leaseToken string, checkpoint *CheckpointData) (*Task, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	row := tx.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, taskID)
	task, err := scanTask(row)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknownTask, taskID)
	}

	if task.State != StateRunning {
		return nil, fmt.Errorf("task %s in state %s cannot be checkpointed (must be RUNNING)", taskID, task.State)
	}

	now := float64(s.clock().UnixNano()) / 1e9
	checkpointJSON, err := json.Marshal(checkpoint)
	if err != nil {
		return nil, err
	}

	res, err := tx.Exec(
		`UPDATE tasks SET checkpoint_data = ?, updated_at = ? WHERE task_id = ? AND lease_owner = ? AND lease_token = ?`,
		string(checkpointJSON), now, taskID, workerID, leaseToken)
	if err != nil {
		return nil, err
	}
	// #348: a checkpoint is a lease-guarded CAS — zero affected rows means
	// the lease was lost between the read and the write and must not be
	// reported as a successful checkpoint.
	if affected, rerr := res.RowsAffected(); rerr != nil || affected != 1 {
		return nil, fmt.Errorf("%w: task %s checkpoint lease lost (worker %s)", ErrLeaseLost, taskID, workerID)
	}

	if err := insertTaskEvent(tx, taskID, "task_checkpointed", workerID, map[string]any{
		"checkpoint_number": checkpoint.CheckpointNumber,
		"timestamp":         checkpoint.Timestamp,
	}, now); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetTask(ctx, taskID)
}

// ResumeFromCheckpoint restores a task from CHECKPOINTED state back to RUNNING.
func (s *Store) ResumeFromCheckpoint(ctx context.Context, taskID, workerID, leaseToken string, newLeaseSeconds int) (*Task, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	row := tx.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, taskID)
	task, err := scanTask(row)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknownTask, taskID)
	}

	if task.State != StateCheckpointed {
		return nil, fmt.Errorf("task %s in state %s cannot be resumed from checkpoint (must be CHECKPOINTED)", taskID, task.State)
	}

	now := float64(s.clock().UnixNano()) / 1e9
	leaseExpiresAt := now + float64(newLeaseSeconds)

	res, err := tx.Exec(
		`UPDATE tasks SET state = ?, lease_owner = ?, lease_token = ?, lease_expires_at = ?, updated_at = ?
		 WHERE task_id = ? AND state = ?`,
		StateRunning, workerID, leaseToken, leaseExpiresAt, now, taskID, StateCheckpointed)
	if err != nil {
		return nil, err
	}
	// #348: resuming an already-resumed or concurrently-mutated task would
	// otherwise silently "succeed" with zero rows touched.
	if affected, rerr := res.RowsAffected(); rerr != nil || affected != 1 {
		return nil, fmt.Errorf("%w: task %s resume raced a concurrent state change", ErrLeaseLost, taskID)
	}

	if err := insertTaskEvent(tx, taskID, "checkpoint_resumed", workerID, map[string]any{
		"new_lease_seconds": newLeaseSeconds,
	}, now); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetTask(ctx, taskID)
}

// ResumeTask moves a task from NEEDS_INFO or BLOCKED back to QUEUED,
// updating its request payload with resumed inputs and recording a resumption event.
func (s *Store) ResumeTask(ctx context.Context, taskID string, resumedPayload json.RawMessage, reason string) (*Task, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	row := tx.QueryRow(`SELECT `+taskColumns+` FROM tasks WHERE task_id = ?`, taskID)
	task, err := scanTask(row)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, fmt.Errorf("%w: %s", ErrUnknownTask, taskID)
	}

	if task.State != StateNeedsInfo && task.State != StateBlocked {
		return nil, fmt.Errorf("task %s in state %s cannot be resumed (must be NEEDS_INFO or BLOCKED)", taskID, task.State)
	}

	now := float64(s.clock().UnixNano()) / 1e9

	newPayload := task.Request
	if len(resumedPayload) > 0 && string(resumedPayload) != "null" {
		newPayload = resumedPayload
	}
	reqCanonical, err := canonicalJSON(newPayload)
	if err != nil {
		return nil, err
	}
	reqHash, err := contentHash(newPayload)
	if err != nil {
		return nil, err
	}

	res, err := tx.Exec(
		`UPDATE tasks SET state = 'QUEUED', attempts = 0, request_json = ?, request_hash = ?, result_json = NULL, result_hash = NULL,
		 last_error = NULL, lease_owner = NULL, lease_token = NULL, lease_expires_at = NULL, updated_at = ?
		 WHERE task_id = ? AND (state = 'NEEDS_INFO' OR state = 'BLOCKED')`,
		reqCanonical, reqHash, now, taskID)
	if err != nil {
		return nil, err
	}
	if affected, err := res.RowsAffected(); err != nil || affected != 1 {
		return nil, errors.New("failed to resume task: concurrent state change")
	}

	if err := insertTaskEvent(tx, taskID, "task_resumed", "orchestrator", map[string]any{
		"previous_state": task.State,
		"reason":         reason,
	}, now); err != nil {
		return nil, err
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}

	return s.GetTask(ctx, taskID)
}

// BeginMaintenance acquires the singleton maintenance lock, blocking all new
// claims while held. Returns the number of active (LEASED/RUNNING) tasks at
// acquisition time.
func (s *Store) BeginMaintenance(owner string, ttlSeconds float64) (int, error) {
	if strings.TrimSpace(owner) == "" {
		return 0, errors.New("maintenance owner is required")
	}
	if ttlSeconds <= 0 {
		return 0, errors.New("maintenance ttl_seconds must be positive")
	}

	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	now := float64(s.clock().UnixNano()) / 1e9
	var currentExpires sql.NullFloat64
	var currentOwner sql.NullString
	err = tx.QueryRow(`SELECT owner, expires_at FROM control_plane_maintenance WHERE singleton = 1`).
		Scan(&currentOwner, &currentExpires)
	switch {
	case err == sql.ErrNoRows:
		// lock free
	case err != nil:
		return 0, err
	case currentExpires.Valid && currentExpires.Float64 > now:
		return 0, fmt.Errorf("control-plane maintenance is already held by %s", currentOwner.String)
	}

	if _, err := tx.Exec(`DELETE FROM control_plane_maintenance WHERE singleton = 1`); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(
		`INSERT INTO control_plane_maintenance (singleton, owner, expires_at, updated_at)
		 VALUES (1, ?, ?, ?)`, owner, now+ttlSeconds, now); err != nil {
		return 0, err
	}

	var active int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM tasks WHERE state IN ('LEASED', 'RUNNING')`).Scan(&active); err != nil {
		return 0, err
	}
	return active, tx.Commit()
}

// EndMaintenance releases the lock when the owner matches; stale holders are
// rejected and expired locks are simply absent.
func (s *Store) EndMaintenance(owner string) (bool, error) {
	res, err := s.db.Exec(`DELETE FROM control_plane_maintenance WHERE singleton = 1 AND owner = ?`, owner)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected == 1, nil
}

// Events returns the full audit trail for one task ordered by insertion.
func (s *Store) Events(_ context.Context, taskID string) ([]TaskEvent, error) {
	rows, err := s.db.Query(
		`SELECT event_id, task_id, timestamp, event_type, actor, details_json
		 FROM task_events WHERE task_id = ? ORDER BY event_id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	events := []TaskEvent{}
	for rows.Next() {
		var (
			e           TaskEvent
			detailsJSON sql.NullString
		)
		if err := rows.Scan(&e.EventID, &e.TaskID, &e.Timestamp, &e.EventType, &e.Actor, &detailsJSON); err != nil {
			return nil, err
		}
		if detailsJSON.Valid && detailsJSON.String != "" {
			e.Details = json.RawMessage(detailsJSON.String)
		}
		events = append(events, e)
	}
	return events, rows.Err()
}

// AcceptResult transitions a WORKER_COMPLETED task to SUPERVISOR_ACCEPTED using
// atomic CAS inside a busy-retried SQLite WAL transaction.
func (s *Store) AcceptResult(ctx context.Context, taskID string, supervisorID string) error {
	return s.AcceptVerifiedResult(ctx, taskID, supervisorID, -1, 0)
}

// AcceptVerifiedResult binds a verdict to the attempt and optional mesh deadline.
func (s *Store) AcceptVerifiedResult(ctx context.Context, taskID, supervisorID string, attempt int, until int64) error {
	return withBusyRetry(func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		row := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE task_id = ?`, taskID)
		var state string
		if err := row.Scan(&state); err != nil {
			return err
		}
		if state != StateWorkerCompleted {
			return fmt.Errorf("task %s is not in WORKER_COMPLETED state (current: %s)", taskID, state)
		}

		now := float64(s.clock().UnixNano()) / 1e9
		feedback := SupervisorFeedback{
			Action:       "accept",
			Reason:       "result accepted by supervisor",
			Timestamp:    now,
			SupervisorID: supervisorID,
		}
		feedbackJSON, _ := json.Marshal(feedback)

		res, err := tx.ExecContext(ctx,
			`UPDATE tasks SET state = ?, supervisor_feedback = ?, updated_at = ? WHERE task_id = ? AND state = ?
   AND (? < 0 OR attempts = ?) AND (? = 0 OR unixepoch() < ?)`,
			StateSupervisorAccepted, string(feedbackJSON), now, taskID, StateWorkerCompleted, attempt, attempt, until, until)
		if err != nil {
			return err
		}
		if affected, _ := res.RowsAffected(); affected == 0 {
			if until != 0 && s.clock().Unix() >= until {
				return receipt.ErrClaimFenceStale
			}
			return fmt.Errorf("task %s is not in WORKER_COMPLETED state (concurrent transition or stale attempt)", taskID)
		}

		if err := insertTaskEvent(tx, taskID, "result_accepted", supervisorID, map[string]any{
			"previous_state": state,
		}, now); err != nil {
			return err
		}

		return tx.Commit()
	})
}

// ClaimDelivery atomically enforces an exactly-one delivery fence for taskID
// across concurrent F0 coordinators sharing a SQLite WAL control-plane DB (#942).
func (s *Store) ClaimDelivery(ctx context.Context, taskID, actor, headOID string) error {
	return withBusyRetry(func() error { return s.PublishDelivery(ctx, taskID, actor, headOID, "", nil, nil) })
}

// PublishDelivery keeps the fence and event uncommitted until publication.
// Never automatically retry a callback with filesystem side effects.
func (s *Store) PublishDelivery(ctx context.Context, taskID, actor, headOID, publication string, expected *Task, publish func() error) error {
	if strings.TrimSpace(taskID) == "" {
		return errors.New("claim delivery: empty task_id")
	}
	if strings.TrimSpace(actor) == "" {
		actor = "f0-supervisor"
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, taskDeliveriesEnsureDDL); err != nil {
		return fmt.Errorf("ensure task_deliveries schema: %w", err)
	}

	now := float64(s.clock().UnixNano()) / 1e9
	res, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO task_deliveries (task_id, actor, head_oid, delivered_at) VALUES (?, ?, ?, ?)`,
		taskID, actor, headOID, now)
	if err != nil {
		return err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return fmt.Errorf("%w: task %s already delivered", ErrTaskAlreadyDelivered, taskID)
	}

	if err := insertTaskEvent(tx, taskID, "result_delivered", actor, map[string]any{
		"head_oid": headOID, "publication": publication,
	}, now); err != nil {
		return err
	}

	if expected != nil {
		var same bool
		if err := tx.QueryRowContext(ctx, `SELECT state=? AND attempts=? AND coalesce(result_json,'')=? FROM tasks WHERE task_id=?`, expected.State, expected.Attempts, string(expected.Result), taskID).Scan(&same); err != nil {
			return err
		}
		if !same {
			return fmt.Errorf("refused delivery of stale attempt for %s", taskID)
		}
	}
	if publish != nil {
		if err := publish(); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeliveryCommitted distinguishes a crashed publication from a committed one.
func (s *Store) DeliveryCommitted(ctx context.Context, id, publication string) (bool, error) {
	if _, err := s.db.ExecContext(ctx, taskDeliveriesEnsureDDL); err != nil {
		return false, err
	}
	var ok bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_deliveries WHERE task_id=?
   AND (?='' OR EXISTS(SELECT 1 FROM task_events WHERE task_id=? AND event_type='result_delivered'
    AND json_extract(details_json,'$.publication')=?)))`, id, publication, id, publication).Scan(&ok)
	return ok, err
}

// ReleaseDeliveryClaim rolls back a delivery fence claim when pre-rename staging
// fails before any file lands in the target workspace.
func (s *Store) ReleaseDeliveryClaim(ctx context.Context, taskID string) {
	if strings.TrimSpace(taskID) == "" {
		return
	}
	_ = withBusyRetry(func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		if _, err := tx.ExecContext(ctx, taskDeliveriesEnsureDDL); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_deliveries WHERE task_id = ?`, taskID); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// RejectResult transitions a WORKER_COMPLETED task to SUPERVISOR_REJECTED.
// A-12 (#986): wrapped in withBusyRetry like AcceptResult.
func (s *Store) RejectResult(ctx context.Context, taskID string, supervisorID string, reason string, additionalCtx string) error {
	return withBusyRetry(func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		row := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE task_id = ?`, taskID)
		var state string
		if err := row.Scan(&state); err != nil {
			return err
		}
		if state != StateWorkerCompleted {
			return fmt.Errorf("task %s is not in WORKER_COMPLETED state (current: %s)", taskID, state)
		}

		now := float64(s.clock().UnixNano()) / 1e9
		feedback := SupervisorFeedback{
			Action:        "reject",
			Reason:        reason,
			AdditionalCtx: additionalCtx,
			Timestamp:     now,
			SupervisorID:  supervisorID,
		}
		feedbackJSON, _ := json.Marshal(feedback)

		_, err = tx.ExecContext(ctx,
			`UPDATE tasks SET state = ?, supervisor_feedback = ?, updated_at = ? WHERE task_id = ?`,
			StateSupervisorRejected, string(feedbackJSON), now, taskID)
		if err != nil {
			return err
		}

		if err := insertTaskEvent(tx, taskID, "result_rejected", supervisorID, map[string]any{
			"previous_state":     state,
			"reason":             reason,
			"additional_context": additionalCtx,
		}, now); err != nil {
			return err
		}

		return tx.Commit()
	})
}

// RequestEdit transitions a WORKER_COMPLETED task to SUPERVISOR_REJECTED with edit request.
// A-12 (#986): wrapped in withBusyRetry like AcceptResult.
func (s *Store) RequestEdit(ctx context.Context, taskID string, supervisorID string, reason string, additionalCtx string) error {
	return withBusyRetry(func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		row := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE task_id = ?`, taskID)
		var state string
		if err := row.Scan(&state); err != nil {
			return err
		}
		if state != StateWorkerCompleted {
			return fmt.Errorf("task %s is not in WORKER_COMPLETED state (current: %s)", taskID, state)
		}

		now := float64(s.clock().UnixNano()) / 1e9
		feedback := SupervisorFeedback{
			Action:        "request_edit",
			Reason:        reason,
			AdditionalCtx: additionalCtx,
			Timestamp:     now,
			SupervisorID:  supervisorID,
		}
		feedbackJSON, _ := json.Marshal(feedback)

		// Transition back to NEEDS_INFO so worker can retry with new context
		_, err = tx.ExecContext(ctx,
			`UPDATE tasks SET state = ?, supervisor_feedback = ?, updated_at = ? WHERE task_id = ?`,
			StateNeedsInfo, string(feedbackJSON), now, taskID)
		if err != nil {
			return err
		}

		if err := insertTaskEvent(tx, taskID, "edit_requested", supervisorID, map[string]any{
			"previous_state":     state,
			"reason":             reason,
			"additional_context": additionalCtx,
		}, now); err != nil {
			return err
		}

		if err := tx.Commit(); err != nil {
			return err
		}
		s.appendTaskSignal(taskID, state, StateNeedsInfo, s.clock())
		return nil
	})
}

// RequeueResult transitions a WORKER_COMPLETED task back to QUEUED for retry.
// This is used for automatic retries of retryable failures (timeout, spawn failure).
// A-12 (#986): wrapped in withBusyRetry like AcceptResult.
func (s *Store) RequeueResult(ctx context.Context, taskID string, supervisorID string, reason string) error {
	return withBusyRetry(func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		row := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE task_id = ?`, taskID)
		var state string
		if err := row.Scan(&state); err != nil {
			return err
		}
		if state != StateWorkerCompleted {
			return fmt.Errorf("task %s is not in WORKER_COMPLETED state (current: %s)", taskID, state)
		}

		now := float64(s.clock().UnixNano()) / 1e9
		feedback := SupervisorFeedback{
			Action:       "requeue",
			Reason:       reason,
			Timestamp:    now,
			SupervisorID: supervisorID,
		}
		feedbackJSON, _ := json.Marshal(feedback)

		// Transition back to QUEUED for automatic retry
		_, err = tx.ExecContext(ctx,
			`UPDATE tasks SET state = ?, supervisor_feedback = ?, updated_at = ? WHERE task_id = ?`,
			StateQueued, string(feedbackJSON), now, taskID)
		if err != nil {
			return err
		}

		if err := insertTaskEvent(tx, taskID, "requeued", supervisorID, map[string]any{
			"previous_state": state,
			"reason":         reason,
		}, now); err != nil {
			return err
		}

		return tx.Commit()
	})
}

// AddErrorCall appends an error call record to the task's error history.
func (s *Store) AddErrorCall(ctx context.Context, taskID string, record ErrorCallRecord) error {
	return withBusyRetry(func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		var raw sql.NullString
		err = tx.QueryRowContext(ctx, "SELECT error_call_history FROM tasks WHERE task_id = ?", taskID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnknownTask
		}
		if err != nil {
			return err
		}

		history := []ErrorCallRecord{}
		if raw.Valid && raw.String != "" {
			if err := json.Unmarshal([]byte(raw.String), &history); err != nil {
				return err
			}
		}
		history = append(history, record)

		historyJSON, err := json.Marshal(history)
		if err != nil {
			return err
		}

		now := float64(s.clock().UnixNano()) / 1e9
		where, args := fence(ctx)
		res, err := tx.ExecContext(ctx,
			`UPDATE tasks SET error_call_history = ?, updated_at = ? WHERE task_id = ?`+where,
			append([]any{string(historyJSON), now, taskID}, args...)...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || (n == 0 && where != "") {
			_ = tx.Rollback()
			return errors.Join(err, s.refusedWrite(ctx, taskID, "the error record"))
		}
		return tx.Commit()
	})
}

// ValidateResult stores the result validation outcome.
func (s *Store) ValidateResult(ctx context.Context, taskID string, validation ResultValidation) error {
	return withBusyRetry(func() error {
		validation.ValidatedAt = float64(s.clock().UnixNano()) / 1e9
		validationJSON, err := json.Marshal(validation)
		if err != nil {
			return err
		}
		now := float64(s.clock().UnixNano()) / 1e9
		where, args := fence(ctx)
		res, err := s.db.ExecContext(ctx,
			`UPDATE tasks SET result_validation = ?, updated_at = ? WHERE task_id = ?`+where,
			append([]any{string(validationJSON), now, taskID}, args...)...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || (n == 0 && where != "") {
			return errors.Join(err, s.refusedWrite(ctx, taskID, "the result verdict"))
		}
		return nil
	})
}

// ValidateContract stores the contract validation outcome.
func (s *Store) ValidateContract(ctx context.Context, taskID string, validation ContractValidation) error {
	return withBusyRetry(func() error {
		validation.ValidatedAt = float64(s.clock().UnixNano()) / 1e9
		validationJSON, err := json.Marshal(validation)
		if err != nil {
			return err
		}
		now := float64(s.clock().UnixNano()) / 1e9
		where, args := fence(ctx)
		res, err := s.db.ExecContext(ctx,
			`UPDATE tasks SET contract_validation = ?, updated_at = ? WHERE task_id = ?`+where,
			append([]any{string(validationJSON), now, taskID}, args...)...)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || (n == 0 && where != "") {
			return errors.Join(err, s.refusedWrite(ctx, taskID, "the contract verdict"))
		}
		return nil
	})
}

// Compile-time guarantee that Store satisfies the full DELTA-03 interface
// once the lifecycle slice lands.
var _ ControlPlane = (*Store)(nil)
