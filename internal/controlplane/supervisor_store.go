package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// CreateSupervisorTask inserts a new supervisor_tasks row.
func (s *Store) CreateSupervisorTask(ctx context.Context, st SupervisorTaskRow) error {
	if strings.TrimSpace(st.ID) == "" {
		return errors.New("controlplane: supervisor task id is required")
	}
	if strings.TrimSpace(st.State) == "" {
		return errors.New("controlplane: supervisor task state is required")
	}
	createdAt := st.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.clock()
	}
	updatedAt := st.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO supervisor_tasks(
			id, state, envelope_json, approach_idx, attempt_idx,
			parent_task_id, created_at, updated_at, session_id
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		st.ID, st.State, st.EnvelopeJSON, st.ApproachIdx, st.AttemptIdx,
		st.ParentTaskID, floatUnix(createdAt), floatUnix(updatedAt),
		st.SessionID,
	)
	if err != nil {
		return fmt.Errorf("controlplane: create supervisor task: %w", err)
	}
	return nil
}

// GetSupervisorTask returns the row, or ErrUnknownSupervisorTask if no such id.
func (s *Store) GetSupervisorTask(ctx context.Context, id string) (SupervisorTaskRow, error) {
	if strings.TrimSpace(id) == "" {
		return SupervisorTaskRow{}, errors.New("controlplane: supervisor task id is required")
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT id, state, envelope_json, approach_idx, attempt_idx,
		        parent_task_id, session_id, created_at, updated_at
		 FROM supervisor_tasks WHERE id = ?`, id,
	)
	return scanSupervisorTaskRow(row)
}

// GetSupervisorTaskInSession returns the row only if it belongs to the given session.
func (s *Store) GetSupervisorTaskInSession(ctx context.Context, id, sessionID string) (SupervisorTaskRow, error) {
	if strings.TrimSpace(id) == "" {
		return SupervisorTaskRow{}, errors.New("controlplane: supervisor task id is required")
	}
	if strings.TrimSpace(sessionID) == "" {
		return SupervisorTaskRow{}, errors.New("controlplane: session_id is required")
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT id, state, envelope_json, approach_idx, attempt_idx,
		        parent_task_id, session_id, created_at, updated_at
		 FROM supervisor_tasks WHERE id = ? AND session_id = ?`, id, sessionID,
	)
	return scanSupervisorTaskRow(row)
}

// UpdateSupervisorTask overwrites the mutable columns (state, envelope_json,
// approach_idx, attempt_idx, updated_at). updated_at is reset to the clock.
// Returns ErrUnknownSupervisorTask if no such id, and ErrStaleSupervisorTask
// if the row changed after st was read.
func (s *Store) UpdateSupervisorTask(ctx context.Context, st SupervisorTaskRow) error {
	if strings.TrimSpace(st.ID) == "" {
		return errors.New("controlplane: supervisor task id is required")
	}
	query := `UPDATE supervisor_tasks
		 SET state = ?, envelope_json = ?, approach_idx = ?, attempt_idx = ?,
		     updated_at = ?
		 WHERE id = ?`
	args := []any{
		st.State, st.EnvelopeJSON, st.ApproachIdx, st.AttemptIdx,
		max(floatUnix(s.clock()), st.readAt+1e-5), st.ID, // always later than the copy that was read
	}
	if st.readAt != 0 {
		query += " AND updated_at = ?"
		args = append(args, st.readAt)
	}
	if st.SessionID != nil && *st.SessionID != "" {
		query += " AND session_id = ?"
		args = append(args, *st.SessionID)
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("controlplane: update supervisor task: %w", err)
	}
	if affected, _ := res.RowsAffected(); affected != 1 {
		if now, err := s.GetSupervisorTask(ctx, st.ID); err == nil && st.readAt != 0 && now.readAt != st.readAt {
			return fmt.Errorf("%w: %s is %s now (approach %d, attempt %d), read it again", ErrStaleSupervisorTask, st.ID, now.State, now.ApproachIdx, now.AttemptIdx)
		}
		return fmt.Errorf("%w: %s", ErrUnknownSupervisorTask, st.ID)
	}
	return nil
}

// ListSupervisorTasks returns every supervisor task ordered chronologically
// by created_at. Limit is unbounded; the caller paginates if needed.
func (s *Store) ListSupervisorTasks(ctx context.Context) ([]SupervisorTaskRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, state, envelope_json, approach_idx, attempt_idx,
		        parent_task_id, session_id, created_at, updated_at
		 FROM supervisor_tasks ORDER BY created_at ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("controlplane: list supervisor tasks: %w", err)
	}
	defer rows.Close()

	var out []SupervisorTaskRow
	for rows.Next() {
		row, err := scanSupervisorTaskRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("controlplane: iterate supervisor tasks: %w", err)
	}
	return out, nil
}

// ListSupervisorTasksInSession returns supervisor tasks for a specific session.
func (s *Store) ListSupervisorTasksInSession(ctx context.Context, sessionID string) ([]SupervisorTaskRow, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, errors.New("controlplane: session_id is required")
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, state, envelope_json, approach_idx, attempt_idx,
		        parent_task_id, session_id, created_at, updated_at
		 FROM supervisor_tasks WHERE session_id = ? ORDER BY created_at ASC`,
		sessionID,
	)
	if err != nil {
		return nil, fmt.Errorf("controlplane: list supervisor tasks in session: %w", err)
	}
	defer rows.Close()

	var out []SupervisorTaskRow
	for rows.Next() {
		row, err := scanSupervisorTaskRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("controlplane: iterate supervisor tasks: %w", err)
	}
	return out, nil
}

// AppendDecision writes one immutable audit row. ID is auto-generated if
// empty (so callers don't need to mint UUIDs for every decision event).
func (s *Store) AppendDecision(ctx context.Context, dec SupervisorDecisionRow) error {
	if strings.TrimSpace(dec.TaskID) == "" {
		return errors.New("controlplane: decision task_id is required")
	}
	if strings.TrimSpace(dec.Kind) == "" {
		return errors.New("controlplane: decision kind is required")
	}
	id := dec.ID
	if id == "" {
		id = newDecisionID()
	}
	createdAt := dec.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.clock()
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO supervisor_decisions(id, task_id, kind, payload_json, created_at)
		 VALUES (?, ?, ?, ?, ?)`,
		id, dec.TaskID, dec.Kind, dec.PayloadJSON, floatUnix(createdAt),
	); err != nil {
		return fmt.Errorf("controlplane: append supervisor decision: %w", err)
	}
	return nil
}

// SaveMetrics writes (or overwrites) the post-run telemetry row. A run does
// not know about false escalations, so its zero leaves the operator's report.
func (s *Store) SaveMetrics(ctx context.Context, supervisorTaskID string, m MetricsRow) error {
	if strings.TrimSpace(supervisorTaskID) == "" {
		return errors.New("controlplane: metrics supervisor_task_id is required")
	}
	firstAttempt := 0
	if m.FirstAttemptSuccess {
		firstAttempt = 1
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO supervisor_metrics(
			supervisor_task_id, envelope_score, first_attempt_success,
			attempts_to_success, approaches_to_success, rca_confidence_avg,
			cycle_duration_seconds, escalation_count, false_escalation_rate
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(supervisor_task_id) DO UPDATE SET
			envelope_score = excluded.envelope_score,
			first_attempt_success = excluded.first_attempt_success,
			attempts_to_success = excluded.attempts_to_success,
			approaches_to_success = excluded.approaches_to_success,
			rca_confidence_avg = excluded.rca_confidence_avg,
			cycle_duration_seconds = excluded.cycle_duration_seconds,
			escalation_count = excluded.escalation_count,
			false_escalation_rate = CASE excluded.false_escalation_rate
				WHEN 0 THEN false_escalation_rate ELSE excluded.false_escalation_rate END`,
		supervisorTaskID, m.EnvelopeScore, firstAttempt,
		m.AttemptsToSuccess, m.ApproachesToSuccess, m.RCAConfidenceAvg,
		m.CycleDurationSeconds, m.EscalationCount, m.FalseEscalationRate,
	); err != nil {
		return fmt.Errorf("controlplane: save supervisor metrics: %w", err)
	}
	return nil
}

// UpdateFalseEscalationRate updates the false_escalation_rate for a supervisor task.
// Called when a human operator indicates an escalation was false (the task
// should have succeeded without escalation). The rate is computed as
// (number of false escalations) / (total escalations).
//
// The read (current rate), recompute, and write run inside a single
// BEGIN IMMEDIATE transaction (A-10, #986): the Store DSN opens every
// sql.Tx with _txlock=immediate, so concurrent false-escalation reports
// serialize instead of read-modify-writing from the same stale rate and
// losing increments.
func (s *Store) UpdateFalseEscalationRate(ctx context.Context, supervisorTaskID string, isFalseEscalation bool) error {
	if strings.TrimSpace(supervisorTaskID) == "" {
		return errors.New("controlplane: metrics supervisor_task_id is required")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("controlplane: begin update false escalation rate: %w", err)
	}
	defer tx.Rollback()

	var escalationCount int
	var currentRate float64
	err = tx.QueryRowContext(ctx,
		`SELECT escalation_count, false_escalation_rate FROM supervisor_metrics WHERE supervisor_task_id = ?`,
		supervisorTaskID,
	).Scan(&escalationCount, &currentRate)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrUnknownSupervisorTask, supervisorTaskID)
	}
	if err != nil {
		return fmt.Errorf("controlplane: get supervisor metrics: %w", err)
	}

	falseEscalationCount := currentRate * float64(escalationCount)
	if isFalseEscalation {
		falseEscalationCount++
	}

	var newRate float64
	if escalationCount > 0 {
		newRate = falseEscalationCount / float64(escalationCount)
	}

	if _, uerr := tx.ExecContext(ctx,
		`UPDATE supervisor_metrics SET false_escalation_rate = ? WHERE supervisor_task_id = ?`,
		newRate, supervisorTaskID,
	); uerr != nil {
		return fmt.Errorf("controlplane: update false escalation rate: %w", uerr)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("controlplane: commit update false escalation rate: %w", err)
	}

	return nil
}

// GetMetrics returns the persisted bundle, or ErrUnknownSupervisorTask.
func (s *Store) GetMetrics(ctx context.Context, supervisorTaskID string) (MetricsRow, error) {
	if strings.TrimSpace(supervisorTaskID) == "" {
		return MetricsRow{}, errors.New("controlplane: metrics supervisor_task_id is required")
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT supervisor_task_id, envelope_score, first_attempt_success,
		        attempts_to_success, approaches_to_success, rca_confidence_avg,
		        cycle_duration_seconds, escalation_count, false_escalation_rate
		 FROM supervisor_metrics WHERE supervisor_task_id = ?`, supervisorTaskID,
	)
	var (
		m            MetricsRow
		firstAttempt int
	)
	err := row.Scan(
		&m.SupervisorTaskID, &m.EnvelopeScore, &firstAttempt,
		&m.AttemptsToSuccess, &m.ApproachesToSuccess, &m.RCAConfidenceAvg,
		&m.CycleDurationSeconds, &m.EscalationCount, &m.FalseEscalationRate,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return MetricsRow{}, fmt.Errorf("%w: %s", ErrUnknownSupervisorTask, supervisorTaskID)
	}
	if err != nil {
		return MetricsRow{}, fmt.Errorf("controlplane: get supervisor metrics: %w", err)
	}
	m.FirstAttemptSuccess = firstAttempt != 0
	return m, nil
}

// scanSupervisorTaskRow decodes one supervisor_tasks row using the same
// floatUnix convention as the rest of the package.
func scanSupervisorTaskRow(scanner interface{ Scan(...any) error }) (SupervisorTaskRow, error) {
	var (
		st        SupervisorTaskRow
		parent    sql.NullString
		sessionID sql.NullString
		createdAt float64
		updatedAt float64
	)
	err := scanner.Scan(
		&st.ID, &st.State, &st.EnvelopeJSON, &st.ApproachIdx, &st.AttemptIdx,
		&parent, &sessionID, &createdAt, &updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return SupervisorTaskRow{}, fmt.Errorf("%w: not found", ErrUnknownSupervisorTask)
	}
	if err != nil {
		return SupervisorTaskRow{}, fmt.Errorf("controlplane: scan supervisor task: %w", err)
	}
	if parent.Valid {
		v := parent.String
		st.ParentTaskID = &v
	}
	if sessionID.Valid {
		v := sessionID.String
		st.SessionID = &v
	}
	st.CreatedAt = unixFloat(createdAt)
	st.UpdatedAt = unixFloat(updatedAt)
	st.readAt = updatedAt
	return st, nil
}

// floatUnix renders a time.Time as fractional unix seconds so the value
// round-trips through REAL columns exactly like the v3 schema's created_at
// / updated_at fields.
func floatUnix(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

// unixFloat inverts floatUnix. Times are reconstructed at second resolution
// because the supervisor layer only needs ordering, not sub-second fidelity
// at the row boundary; Clock() callers still get nanosecond precision for
// metrics.
func unixFloat(f float64) time.Time {
	sec := int64(f)
	nsec := int64((f - float64(sec)) * 1e9)
	return time.Unix(sec, nsec)
}

// ListSupervisorDecisions returns every decision row for taskID ordered by created_at ASC.
func (s *Store) ListSupervisorDecisions(ctx context.Context, taskID string) ([]SupervisorDecisionRow, error) {
	if strings.TrimSpace(taskID) == "" {
		return nil, errors.New("controlplane: task_id is required")
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, task_id, kind, payload_json, created_at
		 FROM supervisor_decisions WHERE task_id = ? ORDER BY created_at ASC`, taskID,
	)
	if err != nil {
		return nil, fmt.Errorf("controlplane: list supervisor decisions: %w", err)
	}
	defer rows.Close()

	var out []SupervisorDecisionRow
	for rows.Next() {
		var (
			dec       SupervisorDecisionRow
			createdAt float64
		)
		if err := rows.Scan(&dec.ID, &dec.TaskID, &dec.Kind, &dec.PayloadJSON, &createdAt); err != nil {
			return nil, fmt.Errorf("controlplane: scan supervisor decision: %w", err)
		}
		dec.CreatedAt = unixFloat(createdAt)
		out = append(out, dec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("controlplane: iterate supervisor decisions: %w", err)
	}
	return out, nil
}

// GetSupervisorTaskWorker resolves the worker name associated with a supervisor task ID,
// inspecting the tasks table (by task_id, parent_task_id, or orchestrator_id),
// supervisor_decisions payload JSON, or supervisor_tasks envelope JSON.
func (s *Store) GetSupervisorTaskWorker(ctx context.Context, supervisorTaskID string) (string, error) {
	if strings.TrimSpace(supervisorTaskID) == "" {
		return "", errors.New("controlplane: supervisor_task_id is required")
	}

	// 1. Check tasks table
	var workerName sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT worker_name FROM tasks
		 WHERE (task_id = ? OR parent_task_id = ? OR orchestrator_id = ? OR task_id LIKE ? || '%')
		   AND worker_name IS NOT NULL AND worker_name != ''
		 LIMIT 1`,
		supervisorTaskID, supervisorTaskID, supervisorTaskID, supervisorTaskID,
	).Scan(&workerName)
	if err == nil && workerName.Valid && workerName.String != "" {
		return workerName.String, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("controlplane: query worker name from tasks: %w", err)
	}

	// 2. Check supervisor_decisions payload JSON
	decRows, err := s.db.QueryContext(ctx,
		`SELECT payload_json FROM supervisor_decisions WHERE task_id = ? ORDER BY created_at ASC`,
		supervisorTaskID,
	)
	if err == nil {
		defer decRows.Close()
		for decRows.Next() {
			var payload string
			if scanErr := decRows.Scan(&payload); scanErr == nil && payload != "" {
				if wn := extractWorkerNameFromJSON(payload); wn != "" {
					return wn, nil
				}
			}
		}
	}

	// 3. Check supervisor_tasks envelope JSON
	var envJSON string
	err = s.db.QueryRowContext(ctx,
		`SELECT envelope_json FROM supervisor_tasks WHERE id = ?`, supervisorTaskID,
	).Scan(&envJSON)
	if err == nil && envJSON != "" {
		if wn := extractWorkerNameFromJSON(envJSON); wn != "" {
			return wn, nil
		}
	}

	return "", nil
}

func extractWorkerNameFromJSON(jsonStr string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(jsonStr), &m); err != nil {
		return ""
	}
	if v, ok := m["worker_name"].(string); ok && v != "" {
		return v
	}
	if v, ok := m["WorkerName"].(string); ok && v != "" {
		return v
	}
	if v, ok := m["worker"].(string); ok && v != "" {
		return v
	}
	if r, ok := m["receipt"].(map[string]any); ok {
		if v, ok := r["worker_name"].(string); ok && v != "" {
			return v
		}
		if v, ok := r["WorkerName"].(string); ok && v != "" {
			return v
		}
	}
	if req, ok := m["request"].(map[string]any); ok {
		if v, ok := req["worker_name"].(string); ok && v != "" {
			return v
		}
		if v, ok := req["WorkerName"].(string); ok && v != "" {
			return v
		}
		if v, ok := req["worker"].(string); ok && v != "" {
			return v
		}
	}
	return ""
}
