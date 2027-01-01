// Package worker implements the DELTA-09 task supervisor: it claims leased
// tasks from the control plane, runs each attempt inside a private run
// directory and a killable POSIX process group, enforces timeouts against an
// injectable clock, and exports sealed evidence without ever persisting raw
// worker output.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tamld/g8s/internal/config"
	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/dispatch"
	"github.com/tamld/g8s/internal/harness"
	"github.com/tamld/g8s/internal/pathutil"
	"github.com/tamld/g8s/internal/quota"
	"github.com/tamld/g8s/internal/receipt"
	"github.com/tamld/g8s/internal/reflex"
	"github.com/tamld/g8s/internal/sandbox"
	"github.com/tamld/g8s/internal/telemetry"
)

// agyUsage carries token usage metrics reported by the agy tool wrapper.

type WorkerControlPlane interface {
	ClaimTask(ctx context.Context, workerID string, leaseDurationSeconds int) (*controlplane.Task, error)
	ClaimTaskProvider(ctx context.Context, workerID string, leaseDurationSeconds int, provider string) (*controlplane.Task, error)
	ClaimTaskFiltered(ctx context.Context, workerID string, leaseDurationSeconds int, filter controlplane.ClaimFilter) (*controlplane.Task, error)
	StartTaskContext(ctx context.Context, taskID, workerID, leaseToken string) bool
	RenewHeartbeat(ctx context.Context, taskID, workerID string, extensionSeconds int) error
	FinishAttempt(taskID, workerID, leaseToken string, params controlplane.FinishAttemptParams) (*controlplane.Task, error)
	PauseTask(taskID, workerID, leaseToken, pauseState string, result json.RawMessage, reason string) (*controlplane.Task, error)
	GetTask(ctx context.Context, taskID string) (*controlplane.Task, error)
	AddErrorCall(ctx context.Context, taskID string, record controlplane.ErrorCallRecord) error
	ValidateResult(ctx context.Context, taskID string, validation controlplane.ResultValidation) error
	ValidateContract(ctx context.Context, taskID string, validation controlplane.ContractValidation) error
	// ConsumeWriteReceipt marks a delegated-write receipt consumed by the
	// task (#346): exactly one caller succeeds; replay by a different task
	// trips controlplane.ErrReceiptAlreadyConsumed.
	ConsumeWriteReceipt(ctx context.Context, receiptID, consumerTaskID string) error

	// Checkpoint/recovery for long-running tasks (issue #290)
	CheckpointTask(ctx context.Context, taskID, workerID, leaseToken string, checkpoint *controlplane.CheckpointData) (*controlplane.Task, error)
	ResumeFromCheckpoint(ctx context.Context, taskID, workerID, leaseToken string, newLeaseSeconds int) (*controlplane.Task, error)

	// Receipt export outcome persistence (issue #658)
	RecordReceiptExport(ctx context.Context, taskID string, status controlplane.ReceiptExportStatus) error

	// RefuseClaim releases a claimed task back to the queue WITHOUT burning
	// the claim's attempt budget (#987 fail-before-consume). Used when the
	// claim context cannot honor a hard task requirement — e.g. ephemeral
	// read-only worktree isolation (#880) with a worker cwd that is not a git
	// repository — so the task stays claimable by a capable worker instead of
	// being consumed and terminally failed. deferSeconds defers re-claim
	// visibility (request_json $.not_before) to keep the incapable poller
	// from hot-looping the same claim.
	RefuseClaim(ctx context.Context, taskID, workerID, leaseToken, code, reason string, deferSeconds int) error
}

// taskRequest mirrors the worker-facing payload stored on every task.
type taskRequest struct {
	Prompt      string   `json:"prompt"`
	Provider    string   `json:"provider,omitempty"`
	Model       string   `json:"model"`
	Role        string   `json:"role"`
	Permission  string   `json:"permission"`
	Timeout     string   `json:"timeout"`
	AddDirs     []string `json:"add_dirs"`
	NoSandbox   bool     `json:"no_sandbox"`
	SkipPermiss bool     `json:"skip_permissions"`
	// Effort is the submit-time level selected for the worker CLI.
	Effort string `json:"effort,omitempty"`

	EffortClass        string `json:"effort_class,omitempty"`
	EffortRequested    string `json:"effort_requested,omitempty"`
	EffortApplied      string `json:"effort_applied,omitempty"`
	EffortMismatch     bool   `json:"effort_mismatch,omitempty"`
	EffortBudgetTokens int    `json:"effort_budget_tokens,omitempty"`

	// ResultMode selects the result-envelope contract per DELTA-10 R4:
	// "" (default) wraps the child in g8s internal wrap-exec which writes
	// the envelope; "stdout" synthesizes {ok:true} from bounded stdout when
	// the child exits 0 without writing a result file.
	ResultMode string `json:"result_mode"`

	// ReceiptID carries the delegated-write receipt for workspace_write
	// tasks; consumed exactly once on a successful attempt (#346).
	ReceiptID    string                `json:"receipt_id,omitempty"`
	ClaimBinding *receipt.ClaimBinding `json:"claim_binding,omitempty"`

	// ToolPolicy configures model tool use ("" | "default" | "none") (#616/#635/#653).
	ToolPolicy            string `json:"tool_policy,omitempty"`
	ToolPolicyEvidenceLog string `json:"-"`
	workerContext         *workerContextEvidence
	treeBaseline          *treeBaseline
	quotaUsage            *quota.Usage
	family                string

	// AllowWorkerCommit opts in to harness-side git commit proxy (#822 option 3).
	AllowWorkerCommit bool `json:"allow_worker_commit,omitempty"`

	// AllowedPaths and HoldoutDir feed the unified RequestedPolicy -> EffectiveEnforcement contract (#943).
	AllowedPaths []string `json:"allowed_paths,omitempty"`
	HoldoutDir   string   `json:"holdout_dir,omitempty"`

	// AllowDegradedSandbox (#971 WP1) is the per-task operator opt-in recorded
	// by `g8s submit --allow-degraded-sandbox`: when the host lacks kernel
	// sandbox enforcement the attempt proceeds with sandbox_degraded recorded
	// in the envelope instead of being refused.
	AllowDegradedSandbox bool `json:"allow_degraded_sandbox,omitempty"`
}

// Child is one spawned worker process observed by the supervisor.
type Child interface {
	PID() int
	Done() <-chan struct{}
	WaitCode() int
	Terminate(grace time.Duration)
}

// SpawnOptions carries everything a Runner needs to launch one attempt.
type SpawnOptions struct {
	Argv       []string
	Dir        string
	Env        []string
	Stdout     io.Writer
	Stderr     io.Writer
	ResultPath string
	RunDir     string
	Timeout    time.Duration
	Sandbox    *sandbox.Config

	preparedSandbox *sandbox.PreparedLaunch
}

// Runner spawns worker processes; tests inject fakes so no real binaries run.
type Runner interface {
	Spawn(opts SpawnOptions) (Child, error)
}

const (
	defaultPollInterval  = 200 * time.Millisecond
	defaultCaptureBytes  = 3 << 20
	minHeartbeatInterval = 100 * time.Millisecond
	maxHeartbeatInterval = 5 * time.Second
	terminateGrace       = 2 * time.Second
)

// ErrWorkerCwdNotGitRepo is the typed refusal returned when a claimed task
// requires ephemeral worktree isolation (the #880 read_only platform_dispatch
// firewall) but the worker process cwd is not a git repository, so no
// isolator exists. The claim is RELEASED back to the queue without consuming
// the attempt (#987 fail-before-consume); the task stays claimable by a
// worker launched inside a git checkout. Callers must match with errors.Is.
var ErrWorkerCwdNotGitRepo = errors.New("E_WORKER_CWD_NOT_GIT_REPO: worker cwd is not a git repository")

// ClaimRefusalCode returns the code for refusals that release the claim.
func ClaimRefusalCode(err error) string {
	switch {
	case errors.Is(err, ErrWorkerCwdNotGitRepo):
		return "E_WORKER_CWD_NOT_GIT_REPO"
	case errors.Is(err, ErrOpenCodePermissionPreflight):
		return openCodePreflightCode
	default:
		return ""
	}
}

// claimRefusalDeferSeconds defers re-claim visibility (request_json
// $.not_before) of a refused task so an isolation-incapable poller (e.g. a
// launchd worker with cwd=/) cannot hot-loop the same claim. Package var so
// tests can shorten the deferral.
var claimRefusalDeferSeconds = 60

// Option customizes optional Supervisor dependencies.
type Option func(*Supervisor)

// WithClock injects the clock used for timeout and heartbeat arithmetic.
func WithClock(clock func() time.Time) Option { return func(s *Supervisor) { s.clock = clock } }

// WithRunner replaces the production process spawner.
func WithRunner(runner Runner) Option { return func(s *Supervisor) { s.runner = runner } }

// WithPollInterval sets how often lease signals are polled.
func WithPollInterval(d time.Duration) Option { return func(s *Supervisor) { s.pollInterval = d } }

// WithCaptureMaxBytes bounds captured stdout/stderr before sanitization.
func WithCaptureMaxBytes(n int) Option { return func(s *Supervisor) { s.captureMaxBytes = n } }

// WithBinaryPath pins the worker entrypoint used when building argv.
func WithBinaryPath(path string) Option { return func(s *Supervisor) { s.binaryPath = path } }

// WithEvidenceDir overrides the centralized Evidence Lake storage directory.
func WithEvidenceDir(dir string) Option { return func(s *Supervisor) { s.evidenceDir = dir } }

// WithCommandResolver installs an optional legacy resolver that maps a
// decoded task request to an operator-defined invocation template by model
// ID (DELTA-10 R6). Superseded by WithProviderCommandResolver; the two are
// mutually exclusive and the provider-aware resolver wins when both are set.
func WithCommandResolver(fn func(prompt, model, timeout string) ([]string, bool)) Option {
	return func(s *Supervisor) { s.commandResolver = fn }
}

// WithProviderCommandResolver installs a provider-aware resolver
// (DELTA-10 R6). It receives the task's provider so templates can be keyed
// by provider name; a returned error fails the attempt (no silent fallback
// to the default argv), while a nil error with empty argv falls through to
// the dispatch-contract default.
func WithProviderCommandResolver[F providerResolver | func(string, string, string, string) ([]string, error)](fn F) Option {
	return func(s *Supervisor) {
		switch resolve := any(fn).(type) {
		case providerResolver:
			s.providerResolver = resolve
		case func(string, string, string, string) ([]string, error):
			s.providerResolver = func(prompt, provider, model, timeout string, _ ...*cliInvocation) ([]string, error) {
				return resolve(prompt, provider, model, timeout)
			}
		}
	}
}

// WorktreeIsolator hands workspace_write attempts a private worktree
// directory so concurrent code-writing attempts in one worker process
// cannot clobber each other's uncommitted deliverables (#427). Implemented
// by the cmd layer over the orchestrator pool. Under #656, isolation
// fails closed for workspace_write: nil isolator or acquisition failure
// terminally fails the attempt.
type WorktreeIsolator interface {
	// AcquireWorktree returns the worktree directory for the task and a
	// release function. release(true) keeps the worktree for inspection
	// (deliverable survival — the point of #427); release(false) discards.
	AcquireWorktree(ctx context.Context, taskID string) (dir string, release func(keep bool), err error)
}

// RepoWorktreeIsolator extends WorktreeIsolator for cross-repo dispatches
// where task add_dirs point to a sibling git repository outside cwd.
type RepoWorktreeIsolator interface {
	WorktreeIsolator
	AcquireRepoWorktree(ctx context.Context, repoDir, taskID string) (dir string, release func(keep bool), err error)
}

// WithWorktreeIsolator wires the isolation seam. Only workspace_write
// attempts consult it; read_only attempts keep the shared checkout.
func WithWorktreeIsolator(iso WorktreeIsolator) Option {
	return func(s *Supervisor) { s.isolator = iso }
}

// WithStreamCallback registers a callback invoked on real-time unbuffered stdout/stderr lines.
func WithStreamCallback(fn StreamCallback) Option {
	return func(s *Supervisor) { s.streamCallback = fn }
}

// OutputQualityGate defines the interface for L3 post-run quality evaluations.
type OutputQualityGate interface {
	EmitOutputQualitySignal(ctx context.Context, req reflex.OutputQualityRequest) (reflex.ReflexSignal, error)
}

// WithQualityGate injects a custom quality gate for L3 post-run checks.
func WithQualityGate(g OutputQualityGate) Option {
	return func(s *Supervisor) { s.qualityGate = g }
}

// WithRequireKernelSandbox enforces that OS containment achieves ModeKernelEnforced
// before launching worker subprocesses (fail-closed refusal on policy_only or
// non-kernel-enforced backends).
func WithRequireKernelSandbox(require bool) Option {
	return func(s *Supervisor) { s.requireKernelSandbox = require }
}

// WithAllowDegradedSandbox permits (#971 WP1) attempts to proceed below
// kernel_enforced containment when the host lacks a kernel sandbox backend:
// the attempt envelope records sandbox_degraded=true with a machine-readable
// reason instead of refusing (the default fail-closed posture for
// workspace_write). Never silent.
func WithAllowDegradedSandbox(allow bool) Option {
	return func(s *Supervisor) { s.allowDegradedSandbox = allow }
}

// ProviderResolverOptions configures template resolution for providers and models.
type ProviderResolverOptions struct {
	ProviderTemplates     map[string][]string
	ModelTemplates        map[string][]string
	PlatformDispatchNames []string
	APICallNames          map[string]bool
}

// NewProviderCommandResolver builds a command resolver implementing DELTA-10 resolution order.
func NewProviderCommandResolver(opts ProviderResolverOptions) providerResolver {
	return func(prompt, provider, model, timeout string, invocation ...*cliInvocation) ([]string, error) {
		cli := &cliInvocation{}
		if len(invocation) != 0 && invocation[0] != nil {
			cli = invocation[0]
		}
		if provider == "" {
			if tmpl, ok := opts.ModelTemplates[model]; ok {
				return cli.expand(tmpl, prompt, model, timeout), nil
			}
			return nil, nil // miss -> fallback to default agy argv
		}

		// provider != ""
		if opts.APICallNames != nil && opts.APICallNames[provider] {
			return nil, fmt.Errorf("provider %q is an api_call provider and is not executable on the queue path", provider)
		}

		if tmpl, ok := opts.ProviderTemplates[provider]; ok {
			return cli.expand(tmpl, prompt, model, timeout), nil
		}

		if slices.Contains(opts.PlatformDispatchNames, provider) {
			return cli.resolveDefaultCLITemplate(provider, prompt, model, timeout), nil
		}

		// Not found among platform_dispatch entries
		names := make([]string, len(opts.PlatformDispatchNames))
		copy(names, opts.PlatformDispatchNames)
		sort.Strings(names)
		available := strings.Join(names, ", ")
		if available == "" {
			available = "none"
		}
		return nil, fmt.Errorf("provider %q not found among platform_dispatch entries (available: %s)", provider, available)
	}
}

// Supervisor executes claimed tasks one attempt at a time with containment,
// bounded capture, and sealed evidence export.
type Supervisor struct {
	cp              WorkerControlPlane
	runRoot         string
	clock           func() time.Time
	runner          Runner
	pollInterval    time.Duration
	captureMaxBytes int
	binaryPath      string
	evidenceDir     string
	streamCallback  StreamCallback
	providers       []config.ProviderEntry

	// commandResolver optionally overrides the dispatch-contract argv with
	// an operator-defined invocation template keyed by model ID (DELTA-10
	// R6, legacy seam).
	commandResolver func(prompt, model, timeout string) ([]string, bool)

	// providerResolver is the provider-aware resolver seam (DELTA-10 R6).
	// When set it wins over commandResolver and receives the task's
	// provider; errors fail the attempt instead of falling back silently.
	providerResolver providerResolver

	// isolator hands workspace_write attempts a private worktree directory
	// so concurrent code-writing attempts in one worker process cannot
	// clobber each other's uncommitted deliverables (#427). Nil = no
	// isolation (legacy shared-checkout behavior).
	isolator WorktreeIsolator

	// requireKernelSandbox fails closed whenever OS containment cannot reach
	// sandbox.ModeKernelEnforced (#936 / ADR-0042 TRUST-G1).
	requireKernelSandbox bool

	// allowDegradedSandbox (#971 WP1): when the host lacks kernel sandbox
	// enforcement, workspace_write attempts proceed recorded-degraded
	// (sandbox_degraded in the envelope) instead of being refused. Opt-in via
	// G8S_ALLOW_DEGRADED_SANDBOX=1, the worker --allow-degraded-sandbox flag,
	// or the task request's allow_degraded_sandbox field.
	allowDegradedSandbox bool

	// killGroup is the injectable process-group kill seam used by reapOrphans
	// and the post-run sweep; tests install a spy to assert kill decisions
	// without real signals (#980). Nil = the platform killProcessGroup.
	killGroup groupKiller

	// Closed-loop telemetry ingestion (#253): opt-in via G8S_TELEMETRY=1
	// (default ledger path) or G8S_TELEMETRY_DB=<path>. Lazily opened per
	// process; refcounted per in-flight run so concurrent runs (#394) close
	// the engine only after the last one exits, and closing resets the
	// lazy-init so later runs in the same process re-open a fresh engine
	// instead of silently dropping events.
	telMu     sync.Mutex
	telInited bool
	telEngine *telemetry.TelemetryEngine
	telRuns   int

	// L3 post-run quality gate reflex (#253/#371/#418): cached to avoid per-attempt
	// .env scanning and http.Client allocation.
	qualityGate   OutputQualityGate
	reflexOnce    sync.Once
	reflexGateIns *reflex.ReflexGate
}

// NewSupervisor builds a supervisor over the given control plane and run root.
func NewSupervisor(cp WorkerControlPlane, runRoot string, opts ...Option) *Supervisor {
	evidenceDir := os.Getenv("G8S_EVIDENCE_DIR")
	if evidenceDir == "" {
		evidenceDir = pathutil.DefaultEvidenceDir()
	}

	s := &Supervisor{
		cp:                   cp,
		runRoot:              runRoot,
		clock:                time.Now,
		runner:               processRunner{},
		pollInterval:         defaultPollInterval,
		captureMaxBytes:      defaultCaptureBytes,
		binaryPath:           "",
		providers:            config.BuiltinPlatformProviders(),
		evidenceDir:          evidenceDir,
		requireKernelSandbox: strings.TrimSpace(os.Getenv("G8S_REQUIRE_KERNEL_SANDBOX")) == "1",
		allowDegradedSandbox: strings.TrimSpace(os.Getenv("G8S_ALLOW_DEGRADED_SANDBOX")) == "1",
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// RunOptions parameterize a single claim-and-execute cycle.
type RunOptions struct {
	WorkerID     string
	LeaseSeconds int
	Provider     string
	Model        string
	// Dir optionally overrides the child process working directory — the
	// concurrent loop's per-worker worktree (#394). Empty keeps the
	// request-driven default (first AddDir, else the run root).
	Dir string
}

// workerResult is the JSON contract a worker writes to result.json.
type workerResult struct {
	ClaimFence              *controlplane.ClaimFenceVerdict `json:"claim_fence,omitempty"`
	OK                      bool                            `json:"ok"`
	Status                  string                          `json:"status"`
	Reason                  string                          `json:"reason,omitempty"`
	Summary                 string                          `json:"summary,omitempty"`
	IgnoredWrites           *pathSummary                    `json:"ignored_paths_written,omitempty"`
	TreeWrites              *pathSummary                    `json:"shared_tree_changes,omitempty"`
	Response                string                          `json:"response,omitempty"`
	ContractViolation       json.RawMessage                 `json:"contract_violation,omitempty"`
	Usage                   *agyUsage                       `json:"usage,omitempty"`
	ProviderDurationSeconds float64                         `json:"provider_duration_seconds,omitempty"`
	// ExitCode is the provider process's own exit code (not wrap-exec's).
	ExitCode *int `json:"exit_code,omitempty"`

	// inferred marks a success derived only from exit code 0: neither the
	// provider stream nor a result file claimed or described any work.
	inferred bool
}

// maxResultFileBytes caps the worker-written result file — a cheap worker-side
// DoS guard; larger files are a schema violation, not a parse target.
const maxResultFileBytes = 8 << 20

// resultFileReadPoint pauses between the size check and the read of a result
// file. Only tests set it, to grow the file while it is being read.
var resultFileReadPoint = func() {}

const (
	resultFileReadAttempts = 3
	resultFileRetryWait    = 50 * time.Millisecond
)

// readResultFile reads the worker's result file from one handle: the same
// open file feeds result parsing and schema validation, so a compromised
// worker cannot swap the file between reads. At most maxResultFileBytes+1
// bytes are read; more is oversize. A file whose size before, bytes read and
// size after differ is read again up to resultFileReadAttempts times, then
// treated as unreadable with a warning.
func readResultFile(path string) (raw []byte, oversize bool) {
	for attempt := 0; attempt < resultFileReadAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(resultFileRetryWait)
		}
		raw, oversize, stable, ok := readResultFileOnce(path)
		if !ok {
			return nil, false
		}
		if stable {
			return raw, oversize
		}
	}
	fmt.Fprintf(os.Stderr, "[warn] worker: result file %s changed length while it was read %d times; treated as unreadable\n", path, resultFileReadAttempts)
	return nil, false
}

func readResultFileOnce(path string) (raw []byte, oversize, stable, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, false, false
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return nil, false, false, false
	}
	resultFileReadPoint()
	data, err := io.ReadAll(io.LimitReader(f, maxResultFileBytes+1))
	if err != nil {
		return nil, false, false, false
	}
	after, err := f.Stat()
	if err != nil {
		return nil, false, false, false
	}
	if before.Size() != after.Size() {
		return nil, false, false, true
	}
	if len(data) > maxResultFileBytes {
		return nil, true, true, true
	}
	if int64(len(data)) != after.Size() {
		return nil, false, false, true
	}
	return data, false, true, true
}

// isWrapperEnvelopeMap reports whether the parsed result file matches the
// wrap-exec adapter's synthetic envelope shape (exactly the keys ok +
// exit_code), which the supervisor itself controls and therefore does not
// schema-validate (#383).
func isWrapperEnvelopeMap(m map[string]any) bool {
	if len(m) != 2 {
		return false
	}
	_, hasOK := m["ok"]
	_, hasExit := m["exit_code"]
	return hasOK && hasExit
}

// degenerateResponse reports whether a stream-sourced model response carries
// no deliverable content (#383): an explicit empty JSON object. An absent
// response field is NOT degenerate — legacy/synthetic streams may omit it.
func degenerateResponse(response string) bool {
	trimmed := strings.TrimSpace(response)
	if !strings.HasPrefix(trimmed, "{") {
		return false
	}
	var obj map[string]any
	return json.Unmarshal([]byte(trimmed), &obj) == nil && len(obj) == 0
}

var fencedJSONPattern = regexp.MustCompile("(?s)(?:```|`)(?:json)?\\s*(\\{.*?\\})\\s*(?:```|`)")

// RunOnce claims one task and drives a single supervised attempt to a
// terminal or paused outcome, cleaning private artifacts either way.
func (s *Supervisor) RunOnce(ctx context.Context, opts RunOptions) (*controlplane.Task, error) {
	var task *controlplane.Task
	var err error
	if opts.Provider != "" || opts.Model != "" {
		task, err = s.cp.ClaimTaskFiltered(ctx, opts.WorkerID, opts.LeaseSeconds, controlplane.ClaimFilter{
			Provider: opts.Provider,
			Model:    opts.Model,
		})
	} else {
		task, err = s.cp.ClaimTask(ctx, opts.WorkerID, opts.LeaseSeconds)
	}
	if err != nil || task == nil {
		return nil, err
	}
	token := derefString(task.LeaseToken)
	ctx = controlplane.WithLease(ctx, opts.WorkerID, token) // every later write of this run names its lease
	s.telEnter()                                            // engine outlives every in-flight run (#394)
	defer s.telExit()                                       // flush ingestion at run end (#253)

	var req taskRequest
	if uerr := json.Unmarshal(task.Request, &req); uerr != nil {
		// A-4 (#984): a claimed attempt must never drain silently — route
		// pre-start failures through StartTask + FinishAttempt with a typed
		// error result, mirroring the read-only refusal path below.
		if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
			return s.cp.GetTask(ctx, task.TaskID)
		}
		return s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
			Result: mustJSON(map[string]any{
				"ok": false, "status": "task_request_invalid",
				"code": "E_TASK_REQUEST_INVALID", "error": uerr.Error(), "reason": uerr.Error(),
			}),
			Success: false, Retryable: false, Err: uerr.Error(),
		})
	}
	s.ingestTrace(telemetry.TraceEventWorkerStarted, task.TaskID, nil, "")
	if req.Model == "" {
		req.Model = "gemini-3.8-flash-high"
	}
	if req.Role == "" {
		req.Role = dispatch.DefaultRole
	}
	if req.Permission == "" {
		req.Permission = dispatch.DefaultPermission
	}
	resolvedTaskProvider := s.resolveTaskProvider(req)
	if err := checkReadOnlyEnforcement(resolvedTaskProvider, req.Permission); err != nil {
		if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
			return s.cp.GetTask(ctx, task.TaskID)
		}
		return s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
			Result: mustJSON(map[string]any{
				"ok": false, "status": "claim_refused_read_only",
				"code": "E_READ_ONLY_UNENFORCEABLE", "error": err.Error(), "reason": err.Error(),
			}),
			Success: false, Retryable: false, Err: err.Error(),
		})
	}
	canonicalBinding, bindingErr := receiptClaimBinding(req.ReceiptID)
	if canonicalBinding != nil {
		req.ClaimBinding = canonicalBinding
	}
	if req.ClaimBinding != nil || bindingErr != nil {
		if bindingErr == nil {
			bindingErr = renewClaimFence(ctx, req.ReceiptID, false)
		}
		if err := bindingErr; err != nil {
			if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
				return s.cp.GetTask(ctx, task.TaskID)
			}
			return s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
				Result:  mustJSON(map[string]any{"ok": false, "status": "claim_refused_fence", "code": "E_CLAIM_FENCE_STALE", "error": err.Error(), "reason": err.Error()}),
				Success: false, Retryable: false, Err: err.Error(),
			})
		}
	}
	if req.Permission == "supplied_text" && req.ToolPolicy == "" {
		req.ToolPolicy = "none"
	}
	if req.ToolPolicy == "none" {
		hookDir, evidenceLogPath, cleanupHook, hErr := dispatch.SetupToolPolicyNoneWorkspace()
		if hErr != nil {
			// A-4 (#984): consume the claimed attempt instead of stranding it.
			if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
				return s.cp.GetTask(ctx, task.TaskID)
			}
			return s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
				Result: mustJSON(map[string]any{
					"ok": false, "status": "tool_policy_setup_failed",
					"code": "E_TOOL_POLICY_SETUP_FAILED", "error": hErr.Error(), "reason": hErr.Error(),
				}),
				Success: false, Retryable: false, Err: hErr.Error(),
			})
		}
		defer cleanupHook()
		req.ToolPolicyEvidenceLog = evidenceLogPath
		req.AddDirs = append(append([]string{}, req.AddDirs...), hookDir)
	}

	hydratedPrompt, hydrateErr := hydrateRoleSkills(req, resolveHydrationRepoDir(s.runRoot, opts, req))
	if hydrateErr != nil {
		if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
			return s.cp.GetTask(ctx, task.TaskID)
		}
		return s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
			Result:    mustJSON(map[string]any{"ok": false, "status": "skill_hydration_failed", "code": "E_SKILL_HYDRATION_FAILED", "reason": hydrateErr.Error(), "error": hydrateErr.Error()}),
			Success:   false,
			Retryable: false,
			Err:       hydrateErr.Error(),
		})
	}
	req.Prompt = hydratedPrompt

	// Parse per-command timeout for process execution
	var cmdTimeout time.Duration
	if req.Timeout != "" {
		if parsed, err := time.ParseDuration(req.Timeout); err == nil {
			cmdTimeout = parsed
		}
	}

	runDir := filepath.Join(s.runRoot, task.TaskID, fmt.Sprintf("attempt-%d", task.Attempts))
	if mkErr := os.MkdirAll(runDir, 0o700); mkErr != nil {
		// A-4 (#984): consume the claimed attempt instead of stranding it.
		if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
			return s.cp.GetTask(ctx, task.TaskID)
		}
		return s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
			Result: mustJSON(map[string]any{
				"ok": false, "status": "run_dir_unavailable",
				"code": "E_RUN_DIR_UNAVAILABLE", "error": mkErr.Error(), "reason": mkErr.Error(),
			}),
			Success: false, Retryable: false, Err: mkErr.Error(),
		})
	}
	promptPath := filepath.Join(runDir, "prompt.txt")
	resultPath := filepath.Join(runDir, "result.json")
	stdoutPath := filepath.Join(runDir, "worker.stdout")
	stderrPath := filepath.Join(runDir, "worker.stderr")

	if werr := os.WriteFile(promptPath, []byte(req.Prompt), 0o600); werr != nil {
		// A-4 (#984): consume the claimed attempt instead of stranding it.
		if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
			return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
		}
		return s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
			Result: mustJSON(map[string]any{
				"ok": false, "status": "prompt_write_failed",
				"code": "E_PROMPT_WRITE_FAILED", "error": werr.Error(), "reason": werr.Error(),
			}),
			Success: false, Retryable: false, Err: werr.Error(),
		})
	}
	defer os.Remove(promptPath) // prompt.txt never survives an attempt.

	outFile, oerr := os.OpenFile(stdoutPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if oerr != nil {
		// A-4 (#984): consume the claimed attempt instead of stranding it.
		if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
			return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
		}
		return s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
			Result: mustJSON(map[string]any{
				"ok": false, "status": "stdout_capture_unavailable",
				"code": "E_STDOUT_CAPTURE_FAILED", "error": oerr.Error(), "reason": oerr.Error(),
			}),
			Success: false, Retryable: false, Err: oerr.Error(),
		})
	}
	defer outFile.Close()
	errFile, eerr := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if eerr != nil {
		// A-4 (#984): consume the claimed attempt instead of stranding it;
		// the already-open stdout capture must not leak.
		outFile.Close()
		if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
			return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
		}
		return s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
			Result: mustJSON(map[string]any{
				"ok": false, "status": "stderr_capture_unavailable",
				"code": "E_STDERR_CAPTURE_FAILED", "error": eerr.Error(), "reason": eerr.Error(),
			}),
			Success: false, Retryable: false, Err: eerr.Error(),
		})
	}
	defer errFile.Close()

	var resolvedArgv []string
	cli := newCLIInvocation(resolvedTaskProvider, req)
	if s.providerResolver != nil {
		templateArgv, err := s.providerResolver(req.Prompt, req.Provider, req.Model, req.Timeout, cli)
		if err != nil {
			outFile.Close()
			errFile.Close()
			errMsg := dispatch.SanitizeOutput(err.Error())
			if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
				return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
			}
			_, _ = s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
				Result:    mustJSON(map[string]any{"ok": false, "status": "resolution_failed", "code": "E_PROVIDER_RESOLUTION", "reason": firstNonEmpty(errMsg, "E_PROVIDER_RESOLUTION: provider resolution failed"), "error": firstNonEmpty(errMsg, "provider resolution failed")}),
				Success:   false,
				Retryable: false,
				Err:       errMsg,
			})
			return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
		}
		if len(templateArgv) > 0 {
			resolvedArgv = templateArgv
		}
	} else if s.commandResolver != nil {
		if templateArgv, ok := s.commandResolver(req.Prompt, req.Model, req.Timeout); ok {
			resolvedArgv = templateArgv
		}
	}
	outStreamer := NewUnbufferedPipeStreamer(task.TaskID, task.Attempts, "stdout", s.streamCallback)
	errStreamer := NewUnbufferedPipeStreamer(task.TaskID, task.Attempts, "stderr", s.streamCallback)
	outWriter := outStreamer.PipeTee(outFile)
	errWriter := errStreamer.PipeTee(errFile)

	// #427: workspace_write attempts get per-attempt worktree isolation —
	// concurrent code-writing attempts sharing one checkout destroy each
	// other's uncommitted deliverables.
	// #656: workspace_write fails closed if isolation is unavailable.
	// Nil isolator, Acquire error, or empty dir with nil error produces a
	// structured isolation_unavailable failure, never invokes the child
	// command, and terminally releases/finishes the attempt without leaking
	// leases. read_only external CLI attempts use the same isolator (#880).
	// #610: when req.AddDirs specifies an explicit target repository
	// (cross-repo dispatch), it takes precedence over pool worktree opts.Dir.
	explicitAddDir := strings.TrimSpace(firstOf(req.AddDirs))
	var spawnDir string
	if explicitAddDir != "" && explicitAddDir != "." && (s.runRoot == "" || filepath.Clean(explicitAddDir) != filepath.Clean(s.runRoot)) {
		spawnDir = explicitAddDir
	} else {
		spawnDir = firstNonEmpty(opts.Dir, explicitAddDir, s.runRoot)
	}
	var releaseWorktree func(keep bool)
	var isolatedWorktreeDir string
	ephemeralReadOnly := needsEphemeralReadOnlyWorktree(req, resolvedTaskProvider.Name)
	var contextPack *config.WorkerContext
	if req.Permission == "read_only" || req.Permission == "supplied_text" {
		contextPack = resolvedTaskProvider.WorkerContext
		if contextPack != nil {
			// The pack needs a worktree to edit, also for providers that do not require one.
			ephemeralReadOnly = true
		}
	}
	useWorktreeIsolation := req.Permission == "workspace_write" || ephemeralReadOnly
	if useWorktreeIsolation {
		if err := cleanupFailedWorktree(filepath.Dir(runDir)); err != nil {
			// A-4 (#984): consume the claimed attempt instead of stranding it,
			// mirroring the isolation-unavailable fail-closed path below.
			outWriter.Close()
			errWriter.Close()
			outFile.Close()
			errFile.Close()
			if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
				return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
			}
			return s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
				Result: mustJSON(map[string]any{
					"ok":     false,
					"status": "worktree_cleanup_failed",
					"code":   "E_WORKTREE_CLEANUP_FAILED",
					"error":  err.Error(),
					"reason": err.Error(),
				}),
				Success:   false,
				Retryable: false,
				Err:       err.Error(),
			})
		}
		if s.isolator == nil {
			cwd, _ := os.Getwd()
			if cwd == "" {
				cwd = "."
			}
			errMsg := fmt.Sprintf("worktree isolation unavailable: worker cwd %s is not a git repository — launch the worker from a repo checkout", cwd)
			fmt.Fprintf(os.Stderr, "[warn] worker: %s for %s\n", errMsg, task.TaskID)
			// #656 terminal fail-closed path: consume the attempt with a
			// structured isolation_unavailable result so no lease leaks.
			consumeIsolationFailure := func() (*controlplane.Task, error) {
				outWriter.Close()
				errWriter.Close()
				outFile.Close()
				errFile.Close()
				if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
					return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
				}
				_, _ = s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
					Result: mustJSON(map[string]any{
						"ok":     false,
						"status": "isolation_unavailable",
						"code":   "E_ISOLATION_UNAVAILABLE",
						"error":  errMsg,
						"reason": errMsg,
					}),
					Success:   false,
					Retryable: false,
					Err:       errMsg,
				})
				return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
			}
			// #987 fail-before-consume: a read_only platform_dispatch attempt
			// must NOT be consumed by an isolation-incapable worker (e.g. a
			// launchd-spawned worker with cwd=/ winning the claim race within
			// seconds of submit). Release the claim so the task stays QUEUED
			// and claimable by a worker launched inside a git checkout; the
			// store defers re-claim visibility so this poller cannot
			// hot-loop the same refusal.
			if ephemeralReadOnly {
				if rerr := s.cp.RefuseClaim(ctx, task.TaskID, opts.WorkerID, token, "E_WORKER_CWD_NOT_GIT_REPO", errMsg, claimRefusalDeferSeconds); rerr != nil && !errors.Is(rerr, controlplane.ErrClaimNotHeld) {
					// Refusal limit reached (#1071) or unexpected release
					// failure: keep #656 lease hygiene by falling back to the
					// terminal fail-closed path.
					return consumeIsolationFailure()
				}
				return nil, fmt.Errorf("%w: %s", ErrWorkerCwdNotGitRepo, errMsg)
			}
			return consumeIsolationFailure()
		}

		var (
			wt      string
			release func(keep bool)
			err     error
		)
		if repoIso, ok := s.isolator.(RepoWorktreeIsolator); ok && spawnDir != "" {
			wt, release, err = repoIso.AcquireRepoWorktree(ctx, spawnDir, task.TaskID)
		} else {
			wt, release, err = s.isolator.AcquireWorktree(ctx, task.TaskID)
		}
		if err != nil || strings.TrimSpace(wt) == "" {
			if release != nil {
				releaseFailedWorktree(filepath.Dir(runDir), wt, release)
			}
			outWriter.Close()
			errWriter.Close()
			outFile.Close()
			errFile.Close()
			var errMsg string
			if err != nil {
				errMsg = fmt.Sprintf("worktree isolation unavailable: %v", err)
			} else {
				errMsg = "worktree isolation unavailable: isolator returned empty worktree directory"
			}
			fmt.Fprintf(os.Stderr, "[warn] worker: %s for %s\n", errMsg, task.TaskID)
			if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
				return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
			}
			_, _ = s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
				Result: mustJSON(map[string]any{
					"ok":     false,
					"status": "isolation_unavailable",
					"code":   "E_ISOLATION_UNAVAILABLE",
					"error":  errMsg,
					"reason": errMsg,
				}),
				Success:   false,
				Retryable: false,
				Err:       errMsg,
			})
			return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
		}

		origRepoDir := spawnDir
		spawnDir = wt
		releaseWorktree = release
		isolatedWorktreeDir = wt
		rewrittenDirs := make([]string, 0, len(req.AddDirs)+1)
		replaced := false
		for _, d := range req.AddDirs {
			trimmed := strings.TrimSpace(d)
			if !replaced && (trimmed == "" || trimmed == "." || (origRepoDir != "" && filepath.Clean(trimmed) == filepath.Clean(origRepoDir))) {
				rewrittenDirs = append(rewrittenDirs, wt)
				replaced = true
			} else {
				rewrittenDirs = append(rewrittenDirs, d)
			}
		}
		if !replaced {
			rewrittenDirs = append([]string{wt}, rewrittenDirs...)
		}
		req.AddDirs = rewrittenDirs
		if req.Permission == "workspace_write" {
			fmt.Fprintf(os.Stderr, "[info] worker: attempt %s isolated in worktree %s (kept for inspection)\n", task.TaskID, wt)
		} else {
			fmt.Fprintf(os.Stderr, "[info] worker: attempt %s isolated in ephemeral read_only worktree %s\n", task.TaskID, wt)
		}
	}
	keepWorktree := false
	if releaseWorktree != nil {
		defer func() {
			if !keepWorktree {
				if ephemeralReadOnly {
					releaseWorktree(false)
					return
				}
				releaseFailedWorktree(filepath.Dir(runDir), isolatedWorktreeDir, releaseWorktree)
				return
			}
			releaseWorktree(keepWorktree)
		}()
	}
	// failSetup ends the attempt before the provider starts; a retry would fail
	// the same way.
	failSetup := func(status, code string, cause error) (*controlplane.Task, error) {
		outWriter.Close()
		errWriter.Close()
		outFile.Close()
		errFile.Close()
		detail := dispatch.SanitizeOutput(cause.Error())
		if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
			return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
		}
		if _, err := s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
			Result: mustJSON(map[string]any{
				"ok": false, "status": status, "code": code, "error": detail, "reason": detail,
			}),
			Success: false, Retryable: false, Err: detail,
		}); err != nil {
			return nil, err
		}
		return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
	}
	if ephemeralReadOnly && contextPack != nil {
		evidence, err := applyWorkerContext(isolatedWorktreeDir, contextPack)
		if err != nil {
			status, code := "worker_context_setup_failed", "E_WORKER_CONTEXT_SETUP_FAILED"
			if errors.Is(err, errWorkerContextCharterMissing) {
				status, code = "worker_context_charter_missing", "E_WORKER_CONTEXT_CHARTER_MISSING"
			}
			return failSetup(status, code, err)
		}
		req.workerContext = evidence
	}

	marker := attemptMarker(task.TaskID, task.Attempts)
	startTime := s.clock()
	childEnv := []string{
		runMarkerEnv + "=" + marker,
		"G8S_TIER=F1",
		"G8S_TASK_ID=" + task.TaskID,
		"G8S_PERMISSION=" + req.Permission,
	}
	childEnv = append(childEnv, harness.ResolveCapabilityHydration(req.Role, req.Permission).EnvVars()...)
	if req.ReceiptID != "" {
		childEnv = append(childEnv, "G8S_RECEIPT_ID="+req.ReceiptID)
	}
	if spawnDir != "" {
		childEnv = append(childEnv, "G8S_SCOPE_ROOT="+spawnDir)
	}
	// The family comes from the configured program: an npm shim turns into node.
	family := sandbox.CLIFamily(resolvedTaskProvider.Name, "")
	if len(resolvedArgv) > 0 {
		family = sandbox.CLIFamily(resolvedTaskProvider.Name, resolvedArgv[0])
	}
	childArgv, err := sandbox.ResolveBatchArgv(sandbox.HardenCLIArgv(resolvedArgv, resolvedTaskProvider.Name, req.Permission))
	if err != nil {
		return failSetup("argv_unsafe_shim", "E_ARGV_UNSAFE_SHIM", err)
	}
	if len(childArgv) == 0 {
		fallback := req
		fallback.Effort = cli.effort
		childArgv = s.buildArgv(fallback, promptPath, resultPath)
		cli.passed = cli.effort != "" || cli.baked
	}
	cli.recordEffort(&req)
	providerArgv := childArgv
	exposed, err := sandbox.ExposedMCPSources(family, spawnDir)
	if err == nil && len(exposed) > 0 && !resolvedTaskProvider.AllowMCP {
		err = fmt.Errorf("provider %s would load MCP servers from %s; remove them there, or accept the exposure with \"allow_mcp\": true in its providers.json entry",
			resolvedTaskProvider.Name, strings.Join(exposed, ", "))
	}
	if err != nil {
		return failSetup("mcp_exposed", "E_MCP_EXPOSED", err)
	}
	if req.ResultMode != "stdout" {
		if self, exeErr := os.Executable(); exeErr == nil {
			wrapped := make([]string, 0, len(childArgv)+5)
			wrapped = append(wrapped, self, "internal", "wrap-exec", "--out", resultPath, "--")
			wrapped = append(wrapped, childArgv...)
			childArgv = wrapped
		}
	}
	var extraWriteDirs []string
	if strings.TrimSpace(req.ToolPolicyEvidenceLog) != "" {
		extraWriteDirs = append(extraWriteDirs, filepath.Dir(req.ToolPolicyEvidenceLog))
	}
	stateDir := s.attemptStateDir()
	var denyDirs []string
	if strings.TrimSpace(req.HoldoutDir) != "" {
		denyDirs = append(denyDirs, strings.TrimSpace(req.HoldoutDir))
	}
	req.family = family
	req.quotaUsage = new(quota.Usage)
	sbxCfg := &sandbox.Config{
		BeforeHomeRemoval:     req.quotaUsage.HomeHook(stateDir, startTime, s.clock),
		WorktreeDir:           spawnDir,
		RunDir:                runDir,
		StateDir:              stateDir,
		Permission:            req.Permission,
		Role:                  req.Role,
		ReceiptID:             req.ReceiptID,
		AllowedPaths:          append([]string(nil), req.AllowedPaths...),
		ProviderName:          family,
		AddDirs:               req.AddDirs,
		ExtraWriteDirs:        extraWriteDirs,
		DenyDirs:              denyDirs,
		NoSandbox:             req.NoSandbox,
		RequireKernelEnforced: s.requireKernelSandbox,
		AllowDegradedSandbox:  req.AllowDegradedSandbox || s.allowDegradedSandbox,
	}
	spawnOpts := SpawnOptions{
		Argv:       childArgv,
		Dir:        spawnDir,
		Env:        childEnv,
		Stdout:     outWriter,
		Stderr:     errWriter,
		ResultPath: resultPath,
		RunDir:     runDir,
		Timeout:    cmdTimeout,
		Sandbox:    sbxCfg,
	}
	var baselineIgnored map[string]IgnoredFileStamp
	if isolatedWorktreeDir != "" {
		baselineIgnored, _ = SnapshotIgnoredFiles(isolatedWorktreeDir)
	} else if isDiffFirewallReadPermission(req.Permission) {
		req.treeBaseline = newTreeBaseline(ctx, spawnDir, filepath.Dir(runDir))
	}
	openCodePreflight := needsOpenCodePreflight(family, req.Permission)
	if openCodePreflight {
		verdict, preflightErr := runOpenCodePreflight(ctx, &spawnOpts, providerArgv)
		if prep := spawnOpts.preparedSandbox; prep != nil && prep.Cleanup != nil {
			prep.Cleanup = sync.OnceFunc(prep.Cleanup)
			defer prep.Cleanup()
		}
		if evidenceErr := writeOpenCodePreflightEvidence(runDir, verdict); evidenceErr != nil {
			preflightErr = errors.Join(preflightErr, fmt.Errorf("record OpenCode preflight evidence: %w", evidenceErr))
		}
		if preflightErr != nil || verdict.Verdict == "refuse" {
			refusal := fmt.Errorf("%w: agent %q, open actions: [%s]", ErrOpenCodePermissionPreflight, verdict.Agent, strings.Join(verdict.OpenActions, ", "))
			if preflightErr != nil {
				refusal = fmt.Errorf("%w: %w", refusal, preflightErr)
			}
			outWriter.Close()
			errWriter.Close()
			outFile.Close()
			errFile.Close()
			_ = os.Remove(promptPath)
			_ = os.Remove(stdoutPath)
			_ = os.Remove(stderrPath)
			releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := s.cp.RefuseClaim(releaseCtx, task.TaskID, opts.WorkerID, token, openCodePreflightCode, dispatch.SanitizeOutput(refusal.Error()), claimRefusalDeferSeconds); err != nil && !errors.Is(err, controlplane.ErrClaimNotHeld) {
				return nil, fmt.Errorf("release refused OpenCode claim (%v): %w", refusal, err)
			}
			return nil, refusal
		}
		// The probe can outlive the lease. Check the claim before provider execution.
		if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
			outWriter.Close()
			errWriter.Close()
			outFile.Close()
			errFile.Close()
			return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
		}
	} else if !s.cp.StartTaskContext(ctx, task.TaskID, opts.WorkerID, token) {
		// Promote the task before any provider starts: a lease that ended during
		// preparation must not let two providers write into one worktree.
		outWriter.Close()
		errWriter.Close()
		outFile.Close()
		errFile.Close()
		return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
	}
	child, spawnErr := s.runner.Spawn(spawnOpts)

	if spawnErr != nil {
		outWriter.Close()
		errWriter.Close()
		outFile.Close()
		errFile.Close()
		errMsg := dispatch.SanitizeOutput(spawnErr.Error())

		// Detect permission denied or fail-closed sandbox policy rejection - not retryable
		// #988: every branch below attaches a typed E_* code and a readable
		// error detail — the measured 9router-lane defect ended ok=false with
		// policy_enforcement populated but NO error and NO code, because the
		// pre-exec transport failure reached the envelope only as an untyped
		// reason.
		retryable := true
		status := "spawn_failed"
		code := "E_PROVIDER_SPAWN_FAILED"
		resMap := map[string]any{
			"ok":     false,
			"status": status,
			"code":   code,
			"reason": firstNonEmpty(errMsg, "E_WORKER_SPAWN: worker spawn failed"),
			"error":  firstNonEmpty(errMsg, "worker spawn failed"),
		}
		req.workerContext.attach(resMap)
		var policyRej *sandbox.PolicyRejectionError
		if errors.As(spawnErr, &policyRej) {
			retryable = false
			status = "sandbox_policy_rejected"
			code = "E_PROVIDER_EXEC_FAILED"
			resMap["status"] = status
			resMap["code"] = code
			resMap["rejected_before_spawn"] = true
			resMap["policy_enforcement"] = policyRej.Report
		} else if errors.Is(spawnErr, sandbox.ErrKernelSandboxRequired) {
			retryable = false
			status = "sandbox_policy_rejected"
			code = "E_PROVIDER_EXEC_FAILED"
			resMap["status"] = status
			resMap["code"] = code
			resMap["rejected_before_spawn"] = true
		} else if strings.Contains(strings.ToLower(errMsg), "permission denied") {
			retryable = false
			status = "permission_denied"
			errMsg = fmt.Sprintf("executable permission denied: %s (intent: worker lacks execute permission on binary)", errMsg)
			resMap["status"] = status
			resMap["code"] = code
			resMap["reason"] = firstNonEmpty(errMsg, "E_WORKER_SPAWN: worker spawn failed")
			resMap["error"] = errMsg
		}

		// The task was already promoted before Spawn; do not start it again.
		_, _ = s.finishAttempt(task.TaskID, opts.WorkerID, token, controlplane.FinishAttemptParams{
			Result:    mustJSON(resMap),
			Success:   false,
			Retryable: retryable,
			Err:       errMsg,
		})
		return s.snapshot(ctx, task.TaskID, runDir, promptPath, stdoutPath, stderrPath)
	}

	// #415 PR-1 & #439: post-run orphan sweep — on every terminal branch of this
	// attempt, verify the attempt process group is gone (PR-1) and perform a
	// layer-2 marker-based walk for any setsid grandchild escapes (#439).
	defer s.sweepAttemptGroup(child, task.TaskID, marker)

	watcherCtx, stopCommitWatcher := context.WithCancel(ctx)
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		s.superviseGitCommitRequests(watcherCtx, spawnDir, task.TaskID, req, child.Done(), opts.WorkerID, token)
	}()

	reason := s.awaitOutcome(ctx, child, task.TaskID, opts.WorkerID, token, req, opts.LeaseSeconds)
	stopCommitWatcher()
	<-watcherDone
	// Close capture handles before collect reads and removes the files; on
	// Windows an open handle makes os.Remove fail with a sharing violation.
	outWriter.Close()
	errWriter.Close()
	outFile.Close()
	errFile.Close()
	finalTask, collectErr := s.collect(ctx, child, reason, task.TaskID, opts.WorkerID, token,
		runDir, promptPath, resultPath, stdoutPath, stderrPath, req.ResultMode, req.Permission, req.ReceiptID, startTime, isolatedWorktreeDir, req, baselineIgnored)
	if collectErr == nil && finalTask != nil && isAttemptResultOK(finalTask.Result) && req.Permission == "workspace_write" {
		keepWorktree = true
	}
	return finalTask, collectErr
}

// wrapperEnvelopeExitCode returns the child exit code recorded by the
// wrap-exec synthetic envelope. An envelope reporting ok=false with exit_code 0
// is treated as exit 1 so a contradictory envelope never synthesizes success.
func wrapperEnvelopeExitCode(raw []byte) (int, bool) {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil || !isWrapperEnvelopeMap(m) {
		return 0, false
	}
	exit, isNum := m["exit_code"].(float64)
	okVal, isBool := m["ok"].(bool)
	if !isNum || !isBool {
		return 0, false
	}
	code := int(exit)
	if !okVal && code == 0 {
		code = 1
	}
	return code, true
}
