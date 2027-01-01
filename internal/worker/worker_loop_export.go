package worker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/dispatch"
	"github.com/tamld/g8s/internal/lockfile"

	"github.com/tamld/g8s/internal/reflex"
	"github.com/tamld/g8s/internal/sandbox"
	"github.com/tamld/g8s/internal/telemetry"
)

// agyUsage carries token usage metrics reported by the agy tool wrapper.

func (s *Supervisor) reflexGate() OutputQualityGate {
	if s.qualityGate != nil {
		return s.qualityGate
	}
	s.reflexOnce.Do(func() {
		s.reflexGateIns = reflex.NewReflexGate()
	})
	return s.reflexGateIns
}

// telemetry lazily opens the closed-loop ingestion engine (#253). Opt-in via
// G8S_TELEMETRY=1 (default ledger) or G8S_TELEMETRY_DB=<path> (custom ledger).
func (s *Supervisor) telemetry() *telemetry.TelemetryEngine {
	s.telMu.Lock()
	defer s.telMu.Unlock()
	return s.telemetryLocked()
}

func (s *Supervisor) telemetryLocked() *telemetry.TelemetryEngine {
	if !s.telInited {
		s.telInited = true
		if os.Getenv("G8S_TELEMETRY") == "1" {
			cfg := telemetry.DefaultTelemetryConfig()
			if p := os.Getenv("G8S_TELEMETRY_DB"); p != "" {
				cfg.DBPath = p
			}
			// Short flush interval: worker processes are short-lived and the
			// engine flushes on Close, but a crash must not lose everything.
			cfg.FlushInterval = 2 * time.Second
			eng, err := telemetry.NewTelemetryEngine(cfg)
			if err != nil {
				fmt.Fprintf(os.Stderr, "[warn] telemetry engine disabled: %v\n", err)
			} else {
				s.telEngine = eng
			}
		}
	}
	return s.telEngine
}

// telEnter registers one in-flight run so the engine outlives every run that
// may still ingest (#394).
func (s *Supervisor) telEnter() {
	s.telMu.Lock()
	s.telRuns++
	s.telMu.Unlock()
}

// telExit drops one in-flight run; the last one out flushes and closes the
// engine and resets the lazy-init so a later run re-opens a fresh engine.
func (s *Supervisor) telExit() {
	s.telMu.Lock()
	defer s.telMu.Unlock()
	if s.telRuns > 0 {
		s.telRuns--
	}
	if s.telRuns == 0 {
		s.closeTelemetryLocked()
	}
}

// closeTelemetry flushes and releases the ingestion engine, resetting the
// lazy-init state so a subsequent run re-opens it instead of silently
// dropping events.
func (s *Supervisor) closeTelemetry() {
	s.telMu.Lock()
	defer s.telMu.Unlock()
	s.closeTelemetryLocked()
}

func (s *Supervisor) closeTelemetryLocked() {
	if s.telEngine != nil {
		if err := s.telEngine.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "[warn] telemetry flush: %v\n", err)
		}
		s.telEngine = nil
	}
	s.telInited = false
}

// ingestTrace emits one best-effort trace event; telemetry failures must
// never break task flow.
func (s *Supervisor) ingestTrace(eventType telemetry.TraceEventType, taskID string, exitCode *int, errMsg string, extra ...map[string]any) {
	eng := s.telemetry()
	if eng == nil {
		return
	}
	payload := map[string]any{}
	for _, m := range extra {
		for k, v := range m {
			payload[k] = v
		}
	}
	if errMsg != "" {
		payload["error"] = errMsg
	}
	ev := telemetry.TraceEvent{
		TaskID:    taskID,
		EventType: eventType,
		Timestamp: time.Now(),
		ExitCode:  exitCode,
		Payload:   payload,
	}
	if v, ok := payload["class"].(string); ok {
		ev.Class = v
	}
	if v, ok := payload["effort_class"].(string); ok {
		ev.EffortClass = v
	}
	if v, ok := payload["effort_requested"].(string); ok {
		ev.EffortRequested = v
	}
	if v, ok := payload["effort_applied"].(string); ok {
		ev.EffortApplied = v
	}
	if v, ok := payload["effort_mismatch"].(bool); ok {
		ev.EffortMismatch = v
	}
	if v, ok := payload["input_tokens"].(int); ok {
		ev.InputTokens = v
	}
	if v, ok := payload["output_tokens"].(int); ok {
		ev.OutputTokens = v
	}
	if v, ok := payload["duration_seconds"].(float64); ok {
		ev.DurationSeconds = v
	}
	if err := eng.IngestEvent(context.Background(), ev); err != nil {
		fmt.Fprintf(os.Stderr, "[warn] telemetry ingest: %v\n", err)
	}
}

// maybePause transitions NEEDS_INFO/BLOCKED outcomes (declared in the result
// file or fenced inside captured stdout) into paused states, releasing the lease.
func (s *Supervisor) maybePause(ctx context.Context, wr workerResult, stdoutText, taskID, workerID, token string) bool {
	candidates := []workerResult{wr}
	for _, raw := range fencedJSONPattern.FindAllStringSubmatch(stdoutText, -1) {
		var fenced workerResult
		if json.Unmarshal([]byte(raw[1]), &fenced) == nil && fenced.Status != "" {
			candidates = append(candidates, fenced)
		}
	}
	for _, candidate := range candidates {
		if candidate.Status != controlplane.StateNeedsInfo && candidate.Status != controlplane.StateBlocked {
			continue
		}
		reason := firstNonEmpty(candidate.Reason, candidate.Summary, strings.ToLower(candidate.Status))
		payload := mustResultJSON(candidate, "", "")
		if _, err := s.cp.PauseTask(taskID, workerID, token, candidate.Status, payload, reason); err != nil {
			return false
		}
		return true
	}
	return false
}

// providerRefusalPhrases are the canned refusal sentence fragments emitted
// by provider content filters (#344). Narrow by design — a task legitimately
// discussing content filtering must not false-positive, so we match the
// full refusal sentence stems, not individual words.

var pathRedactionRegex = regexp.MustCompile(`(/[a-zA-Z0-9_\-\.]+)+`)

// sanitizeExportError strips absolute paths and returns a discrete category and clean message.
func sanitizeExportError(op, target string, err error) (string, string) {
	if err == nil {
		return "", ""
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		cat := "io_error"
		switch pathErr.Op {
		case "mkdir":
			cat = "mkdir_failed"
		case "open", "write":
			cat = "write_failed"
		case "stat":
			cat = "stat_failed"
		case "read":
			cat = "read_failed"
		}
		return cat, fmt.Sprintf("%s %s: %v", pathErr.Op, target, pathErr.Err)
	}
	raw := err.Error()
	clean := pathRedactionRegex.ReplaceAllString(raw, "[path]")
	return "io_error", fmt.Sprintf("%s %s: %s", op, target, clean)
}

// Only tests pause here, between the snapshot and the files made from it.
var exportPoint = func() {}

// ExportReceiptDetailed writes the redacted task snapshot as sealed evidence into the
// attempt directory and centralized Evidence Lake, and persists the structured export outcome.
func (s *Supervisor) ExportReceiptDetailed(ctx context.Context, taskID, runDir string) controlplane.ReceiptExportStatus {
	now := float64(s.clock().UnixNano()) / 1e9
	exportStatus := controlplane.ReceiptExportStatus{
		UpdatedAt: now,
	}

	// The lock covers the snapshot and the files made from it, so an old
	// runner cannot write its snapshot over the one of a later attempt.
	var lockErr error
	if s.evidenceDir != "" && os.MkdirAll(s.evidenceDir, 0o700) == nil {
		var lock *lockfile.Lock
		if lock, lockErr = lockfile.WaitLock(filepath.Join(s.evidenceDir, "export.lock"), 10*time.Second); lockErr == nil {
			defer func() {
				if err := lock.Release(); err != nil {
					fmt.Fprintf(os.Stderr, "[warn] worker: release export lock: %v\n", err)
				}
			}()
		}
	}

	snap, err := s.cp.GetTask(ctx, taskID)
	if err != nil || snap == nil {
		exportStatus.Local = controlplane.ExportDestinationStatus{
			Status:   controlplane.ExportStatusFailed,
			Time:     now,
			Category: "task_not_found",
			Error:    "task lookup failed",
		}
		exportStatus.Central = controlplane.ExportDestinationStatus{
			Status:   controlplane.ExportStatusDisabled,
			Time:     now,
			Category: "disabled",
		}
		return exportStatus
	}

	exportPoint()
	exportStatus.ClaimFence = controlplane.TaskClaimFenceVerdict(snap)
	snapData, err := controlplane.CanonicalReceiptSnapshot(snap)
	if err != nil {
		exportStatus.Local = controlplane.ExportDestinationStatus{
			Status:   controlplane.ExportStatusFailed,
			Time:     now,
			Category: "marshal_failed",
			Error:    "canonical snapshot generation failed",
		}
		exportStatus.Central = controlplane.ExportDestinationStatus{
			Status:   controlplane.ExportStatusDisabled,
			Time:     now,
			Category: "disabled",
		}
		return exportStatus
	}

	hash := sha256.Sum256(snapData)
	digest := hex.EncodeToString(hash[:])

	// 1. Attempt local runDir export
	if runDir == "" {
		exportStatus.Local = controlplane.ExportDestinationStatus{
			Status:   controlplane.ExportStatusDisabled,
			Time:     now,
			Category: "disabled",
		}
	} else {
		receiptPath := filepath.Join(runDir, "receipt.json")
		if werr := publishFile(receiptPath, snapData); werr != nil {
			fmt.Fprintf(os.Stderr, "[warn] worker: write %s: %v\n", receiptPath, werr)
			cat, sErr := sanitizeExportError("write", "receipt.json", werr)
			exportStatus.Local = controlplane.ExportDestinationStatus{
				Status:   controlplane.ExportStatusFailed,
				Time:     now,
				Category: cat,
				Error:    sErr,
				Path:     "receipt.json",
			}
		} else {
			exportStatus.Local = controlplane.ExportDestinationStatus{
				Status: controlplane.ExportStatusSucceeded,
				Time:   now,
				Digest: digest,
				Path:   "receipt.json",
			}
		}
	}

	// 2. Attempt centralized Evidence Lake export
	if s.evidenceDir == "" {
		exportStatus.Central = controlplane.ExportDestinationStatus{
			Status:   controlplane.ExportStatusDisabled,
			Time:     now,
			Category: "disabled",
		}
	} else if lockErr != nil {
		fmt.Fprintf(os.Stderr, "[warn] worker: evidence of %s not exported, lock in %s: %v\n", taskID, s.evidenceDir, lockErr)
		cat, sErr := sanitizeExportError("lock", "export.lock", lockErr)
		exportStatus.Central = controlplane.ExportDestinationStatus{
			Status:   controlplane.ExportStatusFailed,
			Time:     now,
			Category: cat,
			Error:    sErr,
			Path:     filepath.Join(taskID, "receipt.json"),
		}
	} else {
		taskEvidenceDir := filepath.Join(s.evidenceDir, taskID)
		if merr := os.MkdirAll(taskEvidenceDir, 0o700); merr != nil {
			fmt.Fprintf(os.Stderr, "[warn] worker: mkdir %s: %v\n", taskEvidenceDir, merr)
			cat, sErr := sanitizeExportError("mkdir", "evidence_dir", merr)
			exportStatus.Central = controlplane.ExportDestinationStatus{
				Status:   controlplane.ExportStatusFailed,
				Time:     now,
				Category: cat,
				Error:    sErr,
				Path:     filepath.Join(taskID, "receipt.json"),
			}
		} else {
			evReceiptPath := filepath.Join(taskEvidenceDir, "receipt.json")
			if werr := publishFile(evReceiptPath, snapData); werr != nil {
				fmt.Fprintf(os.Stderr, "[warn] worker: write %s: %v\n", evReceiptPath, werr)
				cat, sErr := sanitizeExportError("write", "receipt.json", werr)
				exportStatus.Central = controlplane.ExportDestinationStatus{
					Status:   controlplane.ExportStatusFailed,
					Time:     now,
					Category: cat,
					Error:    sErr,
					Path:     filepath.Join(taskID, "receipt.json"),
				}
			} else {
				if snap.Attempts > 0 {
					attemptPath := filepath.Join(taskEvidenceDir, fmt.Sprintf("attempt_%d.json", snap.Attempts))
					if aerr := publishFile(attemptPath, snapData); aerr != nil {
						fmt.Fprintf(os.Stderr, "[warn] worker: write %s: %v\n", attemptPath, aerr)
					}
				}
				exportStatus.Central = controlplane.ExportDestinationStatus{
					Status: controlplane.ExportStatusSucceeded,
					Time:   now,
					Digest: digest,
					Path:   filepath.Join(taskID, "receipt.json"),
				}
			}
		}
	}

	// Success is true if local succeeded (or disabled) and central did not fail
	localOk := exportStatus.Local.Status == controlplane.ExportStatusSucceeded
	centralOk := exportStatus.Central.Status == controlplane.ExportStatusSucceeded || exportStatus.Central.Status == controlplane.ExportStatusDisabled
	exportStatus.Success = localOk && centralOk
	exportStatus.FullyEvidenced = localOk && (s.evidenceDir == "" || exportStatus.Central.Status == controlplane.ExportStatusSucceeded)

	// Persist outcome into control plane
	if rerr := s.cp.RecordReceiptExport(controlplane.WithAttempt(ctx, snap.Attempts), taskID, exportStatus); rerr != nil {
		fmt.Fprintf(os.Stderr, "[warn] worker: export status of %s not stored: %v\n", taskID, rerr)
	}

	return exportStatus
}

// ExportReceipt writes the redacted task snapshot as sealed evidence into the
// attempt directory and centralized Evidence Lake; failures are recorded in the
// task's structured receipt export status without masking execution outcomes.
func (s *Supervisor) ExportReceipt(ctx context.Context, taskID, runDir string) {
	_ = s.ExportReceiptDetailed(ctx, taskID, runDir)
}

// LoopIsolation hands each concurrent loop worker a private working directory
// (e.g. a pool worktree, #394). Acquire is called once per worker before its
// first attempt; release runs when that worker exits. An acquire error fails
// the whole loop with exit 1 — concurrency must never silently degrade into a
// shared checkout.
type LoopIsolation interface {
	Acquire(ctx context.Context, workerID string) (dir string, release func(), err error)
}

// LoopOptions parameterize RunLoop.
type LoopOptions struct {
	WorkerID     string
	LeaseSeconds int
	Provider     string
	Model        string
	Once         bool
	// Concurrency bounds the drain pool: <=1 (and any Once request) keeps
	// the serial drain byte-identical; N>1 claims and runs up to N attempts
	// simultaneously.
	Concurrency int
	// Isolation, when set, engages once per concurrent worker.
	Isolation LoopIsolation
	// OnTask observes each completed attempt. It is invoked from worker
	// goroutines — callbacks must synchronize themselves.
	OnTask func(*controlplane.Task)
	// OnError observes every RunOnce error (claim/execute/control-plane
	// failures — empty claims do not count). The drain still parks on the
	// error and its exit code is unchanged; the callback lets the caller
	// distinguish "queue drained" from "control-plane failure" (#394 PR-A2).
	// It is invoked from worker goroutines — callbacks must synchronize.
	OnError func(error)
}

// maxLoopConcurrency caps the drain pool so an internal caller passing an
// absurd Concurrency cannot fork itself before the isolation gate applies.
const maxLoopConcurrency = 64

// maxConsecutiveClaimRefusals bounds how many consecutive claim refusals one
// drain worker tolerates before it parks (redcell D-01 F1.1, #987 follow-up).
const maxConsecutiveClaimRefusals = 3

// claimRefusalParkWindow is how long a drain parks after
// maxConsecutiveClaimRefusals consecutive claim refusals. The store defers
// re-claim visibility per task (request_json $.not_before), which cannot
// bound a hostile or oversized task set that keeps rotating fresh task IDs
// at an incapable worker — the loop-level park is the actual backoff
// (redcell D-01 F1.1/F6.1).
var claimRefusalParkWindow = time.Duration(claimRefusalDeferSeconds) * time.Second

// parkAfterConsecutiveClaimRefusals is the loop-level backoff shared by the
// serial and concurrent drains (redcell D-01 F1.1): count consecutive refused
// claims per drain worker; after maxConsecutiveClaimRefusals in a row, park
// for claimRefusalParkWindow before claiming again. The counter resets on
// every park (and on any non-refusal cycle, via the caller). Parking is
// context-aware: cancellation ends the park early and the loop's own ctx/stop
// checks unwind the drain.
func parkAfterConsecutiveClaimRefusals(ctx context.Context, consecutive *int) {
	*consecutive++
	if *consecutive < maxConsecutiveClaimRefusals {
		return
	}
	*consecutive = 0
	if claimRefusalParkWindow <= 0 {
		return
	}
	timer := time.NewTimer(claimRefusalParkWindow)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

// RunLoop drains claimable tasks until none remain, the context ends, or
// once-mode completes a single attempt. It returns a process-style exit code.
func (s *Supervisor) RunLoop(ctx context.Context, opts LoopOptions) int {
	s.reapOrphans()
	n := opts.Concurrency
	if n < 1 {
		n = 1
	}
	if n > maxLoopConcurrency {
		fmt.Fprintf(os.Stderr, "[warn] concurrent loop: clamping concurrency %d to %d\n", n, maxLoopConcurrency)
		n = maxLoopConcurrency
	}
	if n == 1 || opts.Once {
		return s.runSerialLoop(ctx, opts)
	}
	return s.runConcurrentLoop(ctx, opts, n)
}

// runSerialLoop is the historical drain: claim, run, repeat until empty.
func (s *Supervisor) runSerialLoop(ctx context.Context, opts LoopOptions) int {
	var consecutiveRefusals int
	for {
		if ctx.Err() != nil {
			return ExitCodeForSignal(15)
		}
		task, err := s.RunOnce(ctx, RunOptions{
			WorkerID:     opts.WorkerID,
			LeaseSeconds: opts.LeaseSeconds,
			Provider:     opts.Provider,
			Model:        opts.Model,
		})
		if ClaimRefusalCode(err) != "" {
			// #987 fail-before-consume: the worker cannot honor the claim.
			// The task stays QUEUED with a re-claim deferral, so the drain
			// keeps going instead of tearing down on one unsuitable claim.
			if opts.OnError != nil {
				opts.OnError(err)
			}
			if opts.Once {
				return 0
			}
			// redcell D-01 F1.1: the store's $.not_before deferral is
			// per-task, so a hostile or oversized task set rotating fresh
			// task IDs keeps this drain hot-looping claim->refuse at DB
			// speed (measured: 1916 cycles/s). Park for the defer window
			// after maxConsecutiveClaimRefusals consecutive refusals.
			parkAfterConsecutiveClaimRefusals(ctx, &consecutiveRefusals)
			continue
		}
		if err != nil || task == nil {
			if err != nil && opts.OnError != nil {
				opts.OnError(err)
			}
			return 0
		}
		if opts.OnTask != nil {
			opts.OnTask(task)
		}
		if opts.Once {
			switch task.State {
			case controlplane.StateSucceeded, controlplane.StateCancelled, controlplane.StateQueued:
				return 0
			default:
				return 1
			}
		}
	}
}

// runConcurrentLoop drains through up to n simultaneous RunOnce cycles. A
// worker whose claim returns empty parks; the loop is drained only when every
// worker parks at the same moment, so retryable re-queues surfaced by a
// finishing worker are re-claimed by that worker itself. Cancellation unwinds
// in-flight attempts and reports the SIGTERM exit convention (143).
func (s *Supervisor) runConcurrentLoop(ctx context.Context, opts LoopOptions, n int) int {
	var (
		mu     sync.Mutex
		cond   = sync.NewCond(&mu)
		active int
		parked int
		stop   bool
		isoErr error
	)
	setStop := func() {
		mu.Lock()
		if !stop {
			stop = true
			cond.Broadcast()
		}
		mu.Unlock()
	}
	loopDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			setStop()
		case <-loopDone:
		}
	}()
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var dir string
			var release func()
			if opts.Isolation != nil {
				d, rel, aerr := opts.Isolation.Acquire(ctx, opts.WorkerID)
				if aerr != nil {
					mu.Lock()
					if isoErr == nil {
						isoErr = aerr
					}
					mu.Unlock()
					setStop()
					return
				}
				dir, release = d, rel
				defer release()
			}
			var consecutiveRefusals int
			for {
				mu.Lock()
				if stop {
					mu.Unlock()
					return
				}
				active++
				mu.Unlock()

				task, err := s.RunOnce(ctx, RunOptions{
					WorkerID:     opts.WorkerID,
					LeaseSeconds: opts.LeaseSeconds,
					Provider:     opts.Provider,
					Model:        opts.Model,
					Dir:          dir,
				})
				// #987 fail-before-consume: a refused claim
				// is a claim-skip, not a drain failure — the task stays
				// QUEUED with a re-claim deferral, so this worker keeps
				// draining instead of parking on one unsuitable claim.
				refused := ClaimRefusalCode(err) != ""

				mu.Lock()
				active--
				// redcell D-01 F1.1: a refused claim returns (nil, err), so
				// the historical `|| task == nil` term swallowed every
				// refusal into the park path and the claim-skip branch below
				// was unreachable — one refusal per worker parked the whole
				// drain while tasks stayed claimable. Only an empty claim
				// (err == nil) is a drain-end signal here; refusals fall
				// through to the claim-skip branch.
				if (err != nil && !refused) || (task == nil && err == nil) {
					if err != nil && opts.OnError != nil {
						opts.OnError(err)
					}
					parked++
					if parked == n && active == 0 {
						stop = true
						cond.Broadcast()
					}
					for !stop {
						cond.Wait()
					}
					mu.Unlock()
					return
				}
				if refused {
					if opts.OnError != nil {
						opts.OnError(err)
					}
					mu.Unlock()
					// redcell D-01 F1.1: per-worker refusal cap — park for
					// the defer window after maxConsecutiveClaimRefusals
					// consecutive refusals instead of hot-looping the
					// claim->refuse churn across rotating task IDs.
					parkAfterConsecutiveClaimRefusals(ctx, &consecutiveRefusals)
					continue
				}
				mu.Unlock()
				if opts.OnTask != nil {
					opts.OnTask(task)
				}
			}
		}()
	}
	wg.Wait()
	close(loopDone)
	if ctx.Err() != nil {
		return ExitCodeForSignal(15)
	}
	if isoErr != nil {
		fmt.Fprintf(os.Stderr, "[warn] concurrent loop: isolation acquire: %v\n", isoErr)
		return 1
	}
	return 0
}

// reapDecision classifies what reapOrphans may do with a recorded attempt
// pid (#980).
type reapDecision int

const (
	reapKeep        reapDecision = iota // live attempt owned by a running worker — leave untouched
	reapKill                            // identity verified — kill the recorded process group
	reapCleanupOnly                     // nothing (verifiable) to kill — remove the stale files
)

// verifyReapCandidate decides whether the process group recorded by a stale
// child.pid may be killed (#980). The invariant mirrors the Layer 2
// hasRunMarker contract (worker_sweep_collect.go): NEVER kill by pid alone.
//
//   - No parseable identity record, record/pid-file disagreement, or live
//     pid whose recorded start time cannot be re-verified → cleanup only.
//     (Legacy pre-#980 pid files, corrupt markers, and pgid/pid reuse all
//     land here — fail closed.)
//   - The recorded spawning worker still alive with a matching start time →
//     keep: this is a concurrently running worker's live attempt on the
//     shared runRoot, never ours to kill.
//   - Recorded leader dead but its process group still alive → kill: an
//     unrelated group leader would need to own pid == pgid, i.e. a live pid
//     excluded above, so every member is a fork-inherited survivor of the
//     recorded attempt (#415 crash shape).
//   - Recorded leader alive with a start time matching the record → kill:
//     the process is the recorded orphaned child itself.
func verifyReapCandidate(pid int, rec *childRunRecord) reapDecision {
	if rec == nil || rec.PID != pid {
		return reapCleanupOnly
	}
	if ownedByLiveWorker(rec) {
		return reapKeep
	}
	if !pidAlive(pid) {
		if groupAlive(pid) {
			return reapKill
		}
		return reapCleanupOnly
	}
	if rec.StartTime != 0 {
		if live, ok := processStartTime(pid); ok && live == rec.StartTime {
			return reapKill
		}
	}
	return reapCleanupOnly
}

// ownedByLiveWorker reports whether the recorded attempt still belongs to a
// live worker: the spawning pid is alive AND its current start time matches
// the recorded one (a reused pid fails the check and is treated as dead).
func ownedByLiveWorker(rec *childRunRecord) bool {
	if rec == nil || rec.PPID <= 0 || rec.PPIDStart == 0 {
		return false
	}
	if !pidAlive(rec.PPID) {
		return false
	}
	live, ok := processStartTime(rec.PPID)
	return ok && live == rec.PPIDStart
}

// reapOrphans reaps process groups recorded by stale child.pid files left by
// crashed predecessors; best-effort only, never fails the run. Every kill is
// identity-gated first (#980): files without a verifiable identity record are
// only removed, and a live attempt owned by a still-running worker is left
// untouched.
func (s *Supervisor) reapOrphans() {
	if runtime.GOOS == "windows" {
		return
	}
	taskDirs, err := os.ReadDir(s.runRoot)
	if err != nil {
		return
	}
	for _, taskDir := range taskDirs {
		if !taskDir.IsDir() {
			continue
		}
		attempts, err := os.ReadDir(filepath.Join(s.runRoot, taskDir.Name()))
		if err != nil {
			continue
		}
		for _, attempt := range attempts {
			attemptDir := filepath.Join(s.runRoot, taskDir.Name(), attempt.Name())
			pidPath := filepath.Join(attemptDir, "child.pid")
			raw, rerr := os.ReadFile(pidPath)
			if rerr != nil {
				continue
			}
			rec := readChildRunRecord(attemptDir)
			if rec == nil {
				// A pid file without an identity record may belong to a child
				// that is still being recorded: leave it alone while young.
				if fi, serr := os.Stat(pidPath); serr == nil && time.Since(fi.ModTime()) < time.Minute {
					continue
				}
			}
			pid, perr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if perr != nil || pid <= 0 {
				_ = os.Remove(pidPath)
				continue
			}
			markerPath := filepath.Join(attemptDir, childRunMarkerName)
			switch verifyReapCandidate(pid, rec) {
			case reapKeep:
				continue // live attempt of a running worker — not ours to reap
			case reapKill:
				if kerr := s.killGroupFn(pid, syscallSIGKILL); kerr == nil && s != nil {
					s.ingestTrace(telemetry.TraceEventOrphanKilled, taskDir.Name(), nil,
						fmt.Sprintf("stale child.pid reaped after identity verification (attempt=%s, instance=%s)", attempt.Name(), GetInstanceID()))
				}
				_ = os.Remove(pidPath)
				_ = os.Remove(markerPath)
			default: // reapCleanupOnly
				_ = os.Remove(pidPath)
				_ = os.Remove(markerPath)
			}
		}
	}
}

// ExitCodeForSignal maps a terminating signal number onto the shell exit-code
// convention (128+n), so SIGTERM reports 143 exactly like the baseline.
func ExitCodeForSignal(sig int) int { return 128 + sig }

func sameLease(t *controlplane.Task, workerID, token string) bool {
	return t.LeaseOwner != nil && *t.LeaseOwner == workerID &&
		t.LeaseToken != nil && *t.LeaseToken == token
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func firstOf(dirs []string) string {
	if len(dirs) == 0 {
		return ""
	}
	return dirs[0]
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func clampDuration(v, lo, hi time.Duration) time.Duration {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func stdbuf(raw []byte) []byte {
	if raw == nil {
		return []byte{}
	}
	return raw
}

func mustJSON(v any) json.RawMessage {
	data, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`{"ok":false,"status":"marshal_error","reason":"E_RESULT_MARSHAL: could not serialize worker result"}`)
	}
	return data
}

func sanitizeTrack(raw string, name string, altered *[]string) string {
	sanitized := dispatch.SanitizeOutput(raw)
	if sanitized != raw {
		*altered = append(*altered, name)
	}
	return sanitized
}

func outcomeEnvelope(ok bool, status, stdout, stderr string) map[string]any {
	var altered []string
	sanStdout := sanitizeTrack(stdout, "stdout", &altered)
	sanStderr := sanitizeTrack(stderr, "stderr", &altered)
	env := map[string]any{
		"ok":     ok,
		"status": status,
		"stdout": sanStdout,
		"stderr": sanStderr,
	}
	if !ok {
		env["reason"] = "E_WORKER_OUTCOME: " + status
	}
	if len(altered) > 0 {
		env["artifact_altered"] = true
		env["altered_fields"] = altered
	}
	return env
}

// attachSandboxDegraded records honest machine-readable degraded containment on
// an attempt envelope (#971 WP1): sandbox_degraded=true plus a readable reason
// whenever the achieved containment is below kernel_enforced while a sandbox
// was requested — Windows job_object_env_scrubbed included (recorded, never a
// false lockout). Refused attempts report the rejection through
// policy_enforcement.evaluated_policy instead and stay sandbox_degraded=false.
func attachSandboxDegraded(env map[string]any, policyReport *sandbox.PolicyEnforcementReport) {
	if env == nil || policyReport == nil || !policyReport.Effective.SandboxDegraded {
		return
	}
	env["sandbox_degraded"] = true
	if reason := strings.TrimSpace(policyReport.Effective.SandboxDegradedReason); reason != "" {
		env["sandbox_degraded_reason"] = reason
	}
}

// needsInterpreterIdentityCheck reports whether path names an interpreter
// binary whose version output is checked by dispatch.VerifyExecutableIdentity.
func needsInterpreterIdentityCheck(path string) bool {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(path)))
	base = strings.TrimSuffix(base, ".exe")
	base = strings.TrimSuffix(base, ".cmd")
	base = strings.TrimSuffix(base, ".bat")
	switch base {
	case "python3", "python", "python2", "node", "npm", "npx", "go", "golang", "ruby", "java":
		return true
	default:
		return false
	}
}

// verifyExecutableIdentity checks if the executable is what it claims to be.
// It detects fake scripts (e.g., python3 that's actually a Node script) by delegating
// to dispatch.VerifyExecutableIdentity for known interpreter basenames without
// executing arbitrary non-interpreter binaries (such as *.test) before sandboxing.
func verifyExecutableIdentity(path string) error {
	if !needsInterpreterIdentityCheck(path) {
		return nil
	}
	return dispatch.VerifyExecutableIdentity(path)
}

func mustResultJSON(wr workerResult, stdout, stderr string) json.RawMessage {
	wr = ensureFailureReason(wr)
	envelope := map[string]any{
		"ok":     wr.OK,
		"status": wr.Status,
	}
	if wr.ClaimFence != nil {
		envelope["claim_fence"] = wr.ClaimFence
	}
	if wr.Reason != "" {
		envelope["reason"] = wr.Reason
	}
	if wr.Summary != "" {
		envelope["summary"] = wr.Summary
	}
	var altered []string
	if wr.Response != "" {
		// #383: the response is worker/model-controlled content that now
		// reaches result_json and the Evidence Lake — it goes through the
		// same central sanitization as stdout, no exceptions.
		envelope["response"] = sanitizeTrack(wr.Response, "response", &altered)
	}
	if wr.TreeWrites != nil {
		envelope["shared_tree_changes"] = wr.TreeWrites
	}
	if wr.IgnoredWrites != nil {
		envelope["ignored_paths_written"] = wr.IgnoredWrites
	}
	if len(wr.ContractViolation) > 0 {
		envelope["contract_violation"] = wr.ContractViolation
	}
	if wr.Usage != nil {
		envelope["usage"] = wr.Usage
	}
	if wr.ProviderDurationSeconds > 0 {
		envelope["provider_duration_seconds"] = wr.ProviderDurationSeconds
	}
	if wr.ExitCode != nil {
		envelope["exit_code"] = *wr.ExitCode
	}
	if stdout != "" {
		envelope["stdout"] = sanitizeTrack(stdout, "stdout", &altered)
	}
	if stderr != "" {
		envelope["stderr"] = sanitizeTrack(stderr, "stderr", &altered)
	}
	if len(altered) > 0 {
		envelope["artifact_altered"] = true
		envelope["altered_fields"] = altered
	}
	return mustJSON(envelope)
}

// l3RejectBlocks reports whether a L3 Jev reject must fail the attempt
// (#411, #418): advisory by default — blocking is the operator's explicit opt-in
// via G8S_L3_JEV_BLOCK=1. With #418 L3 context enrichment wired via ContextPacket,
// enabling G8S_L3_JEV_BLOCK=1 becomes rational for campaigns requiring strict semantic review.
func l3RejectBlocks() bool {
	return os.Getenv("G8S_L3_JEV_BLOCK") == "1"
}
