# CLI Reference

The `g8s` binary is the self-describing, single entry point for task submission, control-plane inspection, task lineage queries, write receipt delegation, supervisor orchestration, and Stdio MCP serving. All state lives in a Zero-CGO SQLite database (`modernc.org/sqlite`) running in WAL mode.

---

## Environment Variables

| Variable | Purpose | Default |
| :--- | :--- | :--- |
| `G8S_DB` | Path to SQLite control-plane database (receipts live in sibling receipts.db) | `~/.local/state/g8s/g8s.db` |
| `AGY_BIN` | Explicit worker binary path (overrides PATH lookup) | Resolved from `PATH` |
| `G8S_PROVIDERS_CONFIG` | Path to custom provider configuration JSON file; wins over `G8S_PROVIDERS` in every command | unset |
| `G8S_POLICY` | Path to a supervisor policy file; see [policy.md](policy.md) | unset |
| `G8S_PROVIDERS` | Path to custom provider configuration JSON file | `~/.config/g8s/providers.json` |
| `G8S_IGNORED_WRITES` | `fail` makes git-ignored files written by a read-only attempt a contract violation. By default they are only reported as `ignored_paths_written` in the result, because the worktree is discarded | unset |
| `G8S_SHARED_TREE_WRITES` | A read-only attempt of a provider without its own worktree (`agy`) runs in your checkout. If the checkout changes meanwhile, the attempt ends as a contract violation, because g8s cannot tell who wrote. `report` keeps the result and only lists the paths in `shared_tree_changes`. Use it when other processes edit the same checkout. Git-ignored files are not compared. | unset |

---

## Subcommands — Task Submission & Control Plane

### 1. `g8s submit`
Queues an asynchronous durable task into the SQLite WAL control plane after validating it against the security harness.

```sh
# Multi-adapter examples (DELTA-48: adapter-neutral control plane)

# 9router (api_call)
g8s submit \
  --idempotency-key "task-refactor-001" \
  --prompt "Scan internal/harness for security bypasses" \
  --role "collector" \
  --permission "read_only" \
  --add-dir "." \
  --provider "9router" \
  --model "reasoning-high" \
  --priority 10 \
  --max-attempts 3

# opencode (platform_dispatch)
g8s submit \
  --idempotency-key "task-refactor-002" \
  --prompt "Scan internal/harness for security bypasses" \
  --role "collector" \
  --permission "read_only" \
  --add-dir "." \
  --provider "opencode" \
  --model "9router/reasoning-high" \
  --priority 10 \
  --max-attempts 3

# codex (platform_dispatch)
g8s submit \
  --idempotency-key "task-refactor-003" \
  --prompt "Scan internal/harness for security bypasses" \
  --role "collector" \
  --permission "read_only" \
  --add-dir "." \
  --provider "codex" \
  --model "gpt-5.4" \
  --priority 10 \
  --max-attempts 3

# agy / Google Antigravity (platform_dispatch) — Gemini 4 element series
g8s submit \
  --idempotency-key "task-refactor-004" \
  --prompt "Scan internal/harness for security bypasses" \
  --role "collector" \
  --permission "read_only" \
  --add-dir "." \
  --provider "agy" \
  --model "gemini-4-hydrogen-high" \
  --priority 10 \
  --max-attempts 3
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--idempotency-key` | `string` | *(Required)* | Unique idempotency key. Resubmissions deduplicate atomically. |
| `--prompt` | `string` | *(Required)* | Task prompt handed to the worker LLM. |
| `--task-class` | `string` | `""` | Save a class for `g8s outcome record` and warn in `data.warnings` if the chosen provider and model are below its floor. Submission and routing stay unchanged. The effort hint `--class` is separate. |
| `--role` | `string` | `"collector"` | Worker role contract (`collector`, `scout`, `mcp-mapper`, `summarizer`, `verifier`, `test-runner`). |
| `--permission` | `string` | `"read_only"` | Permission profile (`read_only`, `automation_read`, `workspace_write`, `supplied_text`). |
| `--add-dir` | `string` | `[cwd]` | Allowed filesystem directory (repeatable). Validated against forbidden paths. |
| `--receipt-id` | `string` | `""` | Write Receipt ID (mandatory when `--permission workspace_write`). |
| `--policy` | `string` | `""` | Extra policy file, checked in addition to `G8S_POLICY` and the `policy_file` setting. See [policy.md](policy.md). |
| `--author-model` | `string` | `""` | Model that produced the work this task reviews. |
| `--author-family` | `string` | `""` | Vendor family that produced the work this task reviews. |
| `--parent-task-id`| `string` | `""` | Parent task ID for subtask lineage tracking and tree queries. |
| `--skip-permissions`| `bool` | `false` | Bypass permission checks (allowed only if permission profile permits). |
| `--allow-worker-commit` | `bool` | `false` | Opt in to the ADR-0041 worker git-commit proxy (`allow_worker_commit` in task payload). Commit-only: `git fetch`/`git push` remain supervisor-owned. Requires `--permission workspace_write` (rejected for `read_only` and other profiles). |
| `--provider` | `string` | `""` | Target provider name (`9router`, `opencode`, `codex`, `claude`, `cursor`, `commandcode`, `qwen`, `agy`, etc.). Stored durably in task payload for worker claim affinity. Falls back to `default_provider` setting if omitted. Precedence: CLI flag > settings default > absent (legacy). All adapters are peers — `agy` is one `platform_dispatch` adapter among many. |
| `--model` | `string` | *(resolved from provider manifest)* | Target worker model identifier. Default resolved via `ResolveProviderDefaultModel` from the provider's `default_model` or first `models[].id` with `status: active`. Examples: `reasoning-high` (9router), `9router/reasoning-high` (opencode), `gpt-5.4` (codex), `gemini-4-hydrogen-high` (agy). Legacy default `gemini-3.8-flash-high` is deprecated. |
| `--priority` | `int` | `0` | Queue priority (`-100` to `100`). Higher priority tasks are claimed first. |
| `--max-attempts` | `int` | `1` | Retry budget (`1` to `10`). |
| `--effort` | `string` | `"medium"` | Target worker reasoning effort level (`none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max`). See [effort.md](effort.md). |
| `--output-schema` | `string` | `""` | JSON Schema (Draft 7) string or file path validating worker result structure (#655). Supervised results failing schema validation trigger non-retryable `contract_violation` failures. |
| `--route` | `string` | `"manual"` | `manual` keeps your choice and warns about an active cooldown without probing usage. `auto` skips providers on cooldown or at the quota ceiling in any window. Unknown usage adds a warning and keeps the provider eligible. See [routing.md](routing.md). |

> See [providers.md](providers.md) for multi-provider setup, [routing.md](routing.md) for task routing, and [effort.md](effort.md) for reasoning effort configuration and the quality ladder.

---

### 2. `g8s get <task-id>`
Prints the current durable JSON representation of a task from the control plane.

```sh
g8s get 3d6f4520-21a4-4f4a-9cbb-9d7fb2389d31
```

---

### 3. `g8s tasks`
Lists durable tasks in the control-plane queue with optional state filtering and pagination limits.

```sh
# List all tasks
g8s tasks

# Filter by state with custom limit
g8s tasks --state QUEUED --limit 20
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--state` | `string` | `""` | Filter by state: `QUEUED`, `LEASED`, `RUNNING`, `SUCCEEDED`, `FAILED`, `CANCELLED`, `NEEDS_INFO`, `BLOCKED`. |
| `--limit` | `int` | `50` | Maximum number of tasks to return (`1..200`). |

---

### 4. `g8s cancel <task-id>`
Cancels an active, leased, or queued task in the SQLite control plane.

#### Cancelling a running task (two phases)

While a worker holds a **RUNNING** lease, `g8s cancel` does **not** jump straight to terminal `CANCELLED`. It sets `cancel_requested` so the worker can stop cooperatively. The attempt then finishes in **WORKER_COMPLETED** with a cancelled result envelope. A **second** `g8s cancel` after the worker has exited (task no longer `RUNNING`) seals terminal `CANCELLED`. Same task id, same attempt count; request/result content hashes are unchanged across that second call.

| Phase | Task state (queue row) | `cancel_requested` | Result envelope (sanitized) | Notes |
| :--- | :--- | :---: | :--- | :--- |
| 1 — request stop while running | `RUNNING` → `WORKER_COMPLETED` | `true` | `ok`: **false**, `status`: **cancelled** | Worker observes cancel, terminates attempt; `FinishAttempt` records the verdict. |
| 2 — seal after worker exit | `WORKER_COMPLETED` → `CANCELLED` | `true` | (stored result unchanged) | Second cancel on the non-running task applies terminal `CANCELLED` without replaying the provider. |

**Rule of thumb:** cancel is idempotent-ish — the first call **requests** cooperative stop on a live attempt; a later call on the **idle** task **seals** terminal cancellation.

```sh
# Cancel by positional ID
g8s cancel 3d6f4520-21a4-4f4a-9cbb-9d7fb2389d31

# Cancel with explicit reason
g8s cancel --task-id 3d6f4520-21a4-4f4a-9cbb-9d7fb2389d31 --reason "User requested abort"
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--task-id` | `string` | `""` | Task ID to cancel (can be provided as positional argument). |
| `--reason` | `string` | `"cancelled via CLI"` | Reason recorded in the task event audit log. |

---

### 5. `g8s resume <task-id>`
Resumes a task halted in `NEEDS_INFO` or `BLOCKED` state, optionally providing clarifying answers or refined instructions.

```sh
# Resume task
g8s resume 3d6f4520-21a4-4f4a-9cbb-9d7fb2389d31

# Resume with updated prompt and reason
g8s resume 3d6f4520-21a4-4f4a-9cbb-9d7fb2389d31 \
  --prompt "Proceed with approach B using standard flag.FlagSet" \
  --reason "Clarification provided by operator"
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--task-id` | `string` | `""` | Task ID to resume (can be provided as positional argument). |
| `--prompt` | `string` | `""` | Updated prompt or clarifying instructions. |
| `--reason` | `string` | `"resumed via CLI"` | Reason recorded in the task event audit log. |

---

### 5a. `g8s deliver <task-id>`
Applies the changes of an accepted task from its worktree to the current checkout. All files land, or none.

```sh
# The task must be accepted first
g8s verify --task 3d6f4520-21a4-4f4a-9cbb-9d7fb2389d31

# Show what would be applied, change nothing
g8s deliver 3d6f4520-21a4-4f4a-9cbb-9d7fb2389d31 --dry-run

# Apply it, then remove the worktree of the task
g8s deliver 3d6f4520-21a4-4f4a-9cbb-9d7fb2389d31 --prune-worktree
```

#### Flags
| Flag | Description |
| :--- | :--- |
| `--task`, `--task-id` | The task, instead of the positional argument. |
| `--dry-run` | Validate and list the files, copy nothing. |
| `--prune-worktree` | Afterwards remove the worktree recorded for the accepted task and its branch `wt/<task-id>`. |
| `--worktree` | Directory of a preserved worktree, when the task has no recorded one. |
| `--receipt`, `--receipt-id` | Another receipt, for a preserved worktree. |
| `--expected-head-oid` | Refuse with `STALE_HEAD` unless the checkout is at this commit. |
| `--allow-unverified-override` | Deliver a task that was not accepted. Needs `--override-reason`. |
| `--override-reason` | The reason, kept in the record. |
| `--s0-request`, `--s0-approval`, `--s0-pubkey` | Human approval for trusted files, see [S0 custody](../security/s0-custody-runbook.md). |

#### What is checked
- **Scope.** Every changed file must match `allowed_paths` of the receipt. One file outside refuses the whole delivery with `E_DENIED`.
- **The moment of the write.** The receipt, the claim, HEAD and the attempt are checked again when the files are written, not only at the start. HEAD cannot move during the write.
- **Your files.** A file that has uncommitted changes, or that exists without being tracked, is never overwritten. The delivery is refused.
- **Once.** A task is delivered one time. A second call is refused.

#### After a crash
A plan is stored in the Git directory of the checkout before the first file moves. When a delivery was interrupted, the next `g8s deliver` there restores the old files, or keeps the new ones when the delivery was already recorded. It reports `recovered interrupted delivery`. If somebody edited one of the files meanwhile, that edit stays and the message names where the original is kept. Until then `g8s verify` refuses to read this checkout.

#### Good to know
- The Git directory and the checkout must be on one drive that supports hard links. Otherwise the delivery is refused before the receipt is used.
- New, changed, renamed and deleted files are delivered. A destination that is a symlink is skipped with a warning.
- `--prune-worktree` keeps the worktree, with a warning, when it holds skipped, ignored or newly edited files.
- One command at a time works in a checkout. `g8s deliver` refuses while another one runs, `g8s verify` waits up to two minutes.

---

### 6. `g8s lineage <task-id>`
Prints the full ancestry chain of a task up to the root parent, ordered chronologically (`Root -> Child -> Grandchild`).

```sh
g8s lineage grandchild-task-id-123
```

---

### 7. `g8s children <parent-task-id>`
Lists all direct child subtasks submitted under a specified parent task ID.

```sh
g8s children root-task-id-123
```

---

### 8. `g8s receipt` — Write Receipt Management

#### `g8s receipt issue`
Issues a cryptographic, single-use, TTL-bounded, path-scoped Write Receipt on behalf of the Brain orchestrator.

```sh
g8s receipt issue \
  --issuer "brain-orchestrator" \
  --path "./internal/receipt/*" \
  --allow "./spec/openspec/*" \
  --ttl 600
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--issuer` | `string` | `"operator"` | Identity of the issuing agent/orchestrator recorded on the receipt. |
| `--path`, `--allow` | `string` | *(Required)* | Allowed file path glob pattern (repeatable). |
| `--ttl` | `int` | `600` | Time-to-live in seconds (`1` to `3600`). |

#### `g8s receipt show|get <receipt-id>`
Prints the receipt envelope with all metadata including supervisor columns (`approach_idx`, `attempt_idx`, `rca_confidence`, `adr_path`) and provenance context.

#### `g8s receipt verify <receipt-id>`
Validates a receipt against the control plane (expiry, revocation, single-use consumption).

#### `g8s receipt revoke <receipt-id>`
Revokes an unconsumed write receipt immediately.

#### `g8s receipt list`
Lists all active, consumed, or expired receipts with status filtering.

---

## Subcommands — Orchestration & Supervision

### 9. `g8s orchestrate`
Runs the supervisor self-test loop against the worker engine with automated Root Cause Analysis (RCA) and bounded fix cycles.

```sh
# Multi-adapter examples (DELTA-48: adapter-neutral control plane)
g8s orchestrate --from-intent "Run security benchmark suite" \
  --max-attempts 5 \
  --provider 9router \
  --model reasoning-high

# Alternative: opencode
g8s orchestrate --from-intent "Run security benchmark suite" \
  --max-attempts 5 \
  --provider opencode \
  --model 9router/reasoning-high

# Alternative: agy (Gemini 4)
g8s orchestrate --from-intent "Run security benchmark suite" \
  --max-attempts 5 \
  --provider agy \
  --model gemini-4-hydrogen-high
```

---

### 10. `g8s orchestrate-aic` (DELTA-18)
Automated PR review and remediation orchestrator. Analyzes GitHub PR diffs, distills noise, generates reviewer contracts, and drives verifier subtasks.

```sh
g8s orchestrate-aic --pr 42 --intent "Verify zero-alloc buffer pool changes"
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--pr` | `int` | *(Required)* | GitHub PR number (positive integer). |
| `--intent` | `string` | *(Required)* | Review intent or guidance text. |
| `--model` | `string` | *(auto)* | Target worker model. |
| `--add-dir` | `string` | `[cwd]` | Additional allowed directory (repeatable). |

---

### 11. `g8s worker`
Runs the local background supervisor loop, claiming tasks from the SQLite queue, executing them with configured provider templates, and reporting status.

```sh
# Claim and execute a single task, then exit (ideal for CI)
g8s worker --once

# Run continuous worker for a specific provider/model with 120s lease (multi-adapter)
g8s worker --once=false --provider 9router --model reasoning-high --lease 120
g8s worker --once=false --provider opencode --model 9router/reasoning-high --lease 120
g8s worker --once=false --provider codex --model gpt-5.4 --lease 120
g8s worker --once=false --provider agy --model gemini-4-hydrogen-high --lease 120

# Run worker with strict provider claim affinity
g8s worker --provider 9router

# Run concurrent workers with provider and model claim affinity (#657)
g8s worker --concurrency 4 --provider 9router --model reasoning-high
```

When `--provider` and/or `--model` are specified, the worker enforces strict claim affinity across serial (`--concurrency 1`, `--once`) and concurrent modes (`--concurrency > 1`, #657):
- Atomic candidate selection filters tasks directly in SQLite (`json_extract(request_json, '$.provider')` and `json_extract(request_json, '$.model')`).
- Out-of-affinity tasks remain untouched in `QUEUED` state with `attempts = 0` and no lease.
- Unfiltered workers (`--provider ""` and `--model ""`) claim all queued tasks in standard priority/FIFO order.
See [providers.md](providers.md) for multi-provider setup.

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--once` | `bool` | `true` | Claim and execute a single task, then exit. |
| `--provider` | `string` | `""` | Restrict claiming to tasks targeting this provider (strict claim affinity in serial and concurrent modes). |
| `--model` | `string` | `""` | Restrict claiming to tasks targeting this model (strict claim affinity in serial and concurrent modes). |
| `--concurrency` | `int` | `1` | Number of concurrent worker goroutines running parallel claim loops. |
| `--lease` | `int` | `60` | Lease duration in seconds. |
| `--require-kernel-sandbox` | `bool` | `false` | Fail closed unless OS containment achieves `mode=kernel_enforced` (also `G8S_REQUIRE_KERNEL_SANDBOX=1`). |

---

### 12. `g8s supervisor-metrics` & `g8s supervisor-metrics-update-false`
Queries supervisor telemetry persisted in the control plane (`supervisor_metrics` table) and records operator feedback.

```sh
# Aggregate metrics across all runs (8 core metrics)
g8s supervisor-metrics --aggregate --json

# Streaming per-task metrics (one JSON object per task)
g8s supervisor-metrics --json-stream

# Single run metrics
g8s supervisor-metrics --task-id sup-abc123 --json

# Filtered aggregation
g8s supervisor-metrics --aggregate --time-range 24h --worker-name agy --json

# Feedback loop: mark escalation as false positive
g8s supervisor-metrics-update-false --task-id sup-abc123 --false
```

#### `g8s supervisor-metrics` Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--task-id` | `string` | `""` | Supervisor task ID (single-run mode). |
| `--aggregate` | `bool` | `false` | Aggregate metrics across all runs. |
| `--json-stream` | `bool` | `false` | Emit one JSON object per task (streaming). |
| `--time-range` | `duration` | `0` | Filter by time window (e.g. `1h`, `24h`). |
| `--worker-name` | `string` | `""` | Filter by worker name (`agy`, `codex`, `claude`, etc.). |

#### `g8s supervisor-metrics-update-false` Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--task-id` | `string` | *(Required)* | Supervisor task ID to update. |
| `--false` | `bool` | `false` | Mark escalation as false positive (task should have succeeded). |

---

### 13. `g8s brief-issue` & `g8s brief-consume`
Decoupled contract-driven brief dispatch system with Definition of Done (DoD) and TTL expiry.

```sh
# Issue a structured task brief
g8s brief-issue \
  --payload-file ./BRIEF.md \
  --title "Security audit" \
  --dod "All tests pass, no scope violations" \
  --ttl 2h

# Consume an active brief
g8s brief-consume --id brief-abc123 --actor "worker-001"
```

---

### 14. `g8s autopilot`
Manages the background cron-based scheduler daemon for autonomous health sweeps, CI remediation, and issue processing.

```sh
# Start autopilot scheduler
g8s autopilot start --config autopilot.yaml

# Trigger immediate scan cycle
g8s autopilot trigger

# Inspect status
g8s autopilot status

# Stop daemon
g8s autopilot stop

# Show configuration
g8s autopilot config --show

# Run one maintenance tick (doctor, retention, hygiene) or reflection-receipt packets
g8s autopilot tick
g8s autopilot tick --reflection-receipt path/to/receipt.json --dry-run

# Submit tasks from scan sources to the queue
g8s autopilot submit --config autopilot.yaml --max-submissions 10
g8s autopilot submit --dry-run --max-submissions 5
```

#### Subcommands:
| Subcommand | Description |
| :--- | :--- |
| `start` | Start the in-process autopilot scheduler |
| `stop` | Stop the autopilot scheduler |
| `status` | Show autopilot scheduler status |
| `trigger` | Manually trigger a scan cycle |
| `config` | Show or update autopilot configuration |
| `tick` | Run one tick of background jobs (doctor, retention, hygiene) |
| `submit` | Submit tasks from scan sources to the queue |
| `install-schedule` | Install OS-native scheduler for periodic ticks |
| `uninstall-schedule` | Uninstall OS-native scheduler |

#### Flags (`g8s autopilot tick`):
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--jobs` | `string` | `doctor,retention,hygiene` | Comma-separated list of maintenance jobs to run (ignored when `--reflection-receipt` is set). |
| `--reflection-receipt` | `string` | `""` | Path to an S2 reflection receipt; submit bounded add-list packets instead of maintenance jobs. |
| `--dry-run` | `bool` | `false` | Print reflection packet specs without opening the queue. |
| `--provider` | `string` | `""` | Target reflection worker provider (queue default when empty). |
| `--model` | `string` | `gemini-4-hydrogen-high` | Target reflection worker model. |
| `--effort` | `string` | `""` | Reflection worker effort (queue default when empty). |
| `--json` / `--jsonl` | `bool` | `false` | Emit machine-readable envelope. |

#### Flags (`g8s autopilot submit`):
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--config` | `string` | `""` | Path to autopilot config YAML file |
| `--max-submissions` | `int` | `0` | Maximum number of tasks to submit (0 = unlimited) |
| `--dry-run` | `bool` | `false` | Show tasks that would be submitted without submitting |
| `--provider` | `string` | `"9router"` | Target worker provider for submitted read-only scout tasks |
| `--model` | `string` | `"fast-agent"` | Target worker model for submitted read-only scout tasks |
| `--json` / `--jsonl` | `bool` | `false` | Emit machine-readable envelope |

---

## Subcommands — Code Intelligence & Knowledge

### 15. `g8s analyze`
Quantifies code blast radius, symbol references, and downstream dependency impact using native Go AST parsing to recommend precise write scopes.

```sh
# Analyze file blast radius
g8s analyze --file ./internal/receipt/receipt.go

# Analyze impact of a specific symbol
g8s analyze --file ./internal/receipt/receipt.go --symbol "IssueReceipt" --root .
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--file` | `string` | *(Required)* | Target file path to analyze (can be passed as positional argument). |
| `--symbol` | `string` | `""` | Target symbol identifier (function, struct, method). |
| `--root` | `string` | `[cwd]` | Codebase root directory for dependency analysis. |

---

### 16. `g8s vault`
Pure-Go Decoupled Tri-Anchor Knowledge Vault with SQLite FTS5 full-text indexing and BM25 relevance ranking (DELTA-11).

```sh
# Store a distillation record
g8s vault store \
  --id "DELTA-02-A" \
  --title "Receipt delegation engine" \
  --package "receipt" \
  --file "internal/receipt/receipt.go" \
  --problem "Unrestricted write mutation" \
  --root-cause "Missing capability checks"

# Query vault using BM25 full-text search
g8s vault query "write receipts CAS" --limit 10

# List stored vault records
g8s vault list --limit 25

# Get record by ID
g8s vault get DELTA-02-A

# Delete record by ID
g8s vault delete DELTA-02-A
```

---

## Subcommands — Operations & Daemon

### 17. `g8s cleanup`
Inspects and purges ghost worker processes, orphan worktrees, branches, tags, and stale receipts.

```sh
g8s cleanup --dry-run   # Inspect only
g8s cleanup --force     # Execute cleanup
```

---

### 18. `g8s cleanup-worktrees`
Cleans up orphaned git worktrees created during dual-blind or FanOut runs.

```sh
g8s cleanup-worktrees --dry-run
g8s cleanup-worktrees --older-than 1h
```

---

### 19. `g8s status`
Real-time worker heartbeat, active leases, and process status introspection.

```sh
g8s status --worker --json
```

---

### 20. `g8s state`
Control plane state inspection and event log replay.

```sh
g8s state show <task-id>
g8s state replay <task-id>
```

---

### 21. `g8s migrate`
Migrate legacy cwd-relative g8s data (state DB, receipts, heartbeats) to canonical paths.

```sh
g8s migrate --from ./ --to ~/.local/state/g8s --dry-run
g8s migrate --from ./ --to ~/.local/state/g8s --force
```

---

### 22. `g8s converge`
Dual-blind convergence synthesis for multiple worker proposal files on the same brief.

```sh
g8s converge ./proposal-a.md ./proposal-b.md --out ./converged.md
```

Use `--records` to combine JSONL results from `swarm verify` without calling a provider or writing Markdown.

```sh
g8s converge --records a.jsonl b.jsonl --decide majority --json
```

Every verifier seen in any file is expected for every item. A missing vote counts as held. Repeated item and verifier pairs are a usage error. Use the same item IDs across runs only when the text and source match. Replay trusts the saved evidence checks because the records contain item IDs and quotes, without the full sources.

### 22a. `g8s swarm verify`

Check each item against its source for factual differences. Put one JSON object on each line of `items.jsonl`. Each object must have exactly three non-empty string fields and a unique ID. An empty file is invalid.

```jsonl
{"id":"A","text":"The gate opens on June 11.","source":"The gate opens on June 10."}
{"id":"B","text":"Admission is free.","source":"Admission is free."}
```

```sh
g8s swarm verify --items items.jsonl \
  --verifier openai/model-a --verifier gateway/vendor/model-b \
  --records results.jsonl --decide any-flag --json
```

Replace the verifier names with configured providers and models. At least one distinct `--verifier provider/model` is required. Only the first slash separates the provider from the model. Policy checks run for all verifiers before dispatch. Use `--author-model` and `--author-family` when required by policy.

Each verifier gets one item and its source per call. Defaults are `--concurrency 4`, `--timeout 120s` per call and `--max-tokens 4096` per response. Set `--effort` to request a reasoning effort. A flag needs a claim with a verbatim quote. Whitespace runs count as one space when checking quotes. A failed call, malformed answer or unsupported quote counts as a held vote.

Both commands support two decision rules.

* `--decide any-flag` (default) flags the item if any valid vote flags it. Otherwise a held vote puts the item on hold. The item passes when all verifiers pass it.
* `--decide majority` requires more than half of all expected verifiers to agree on pass or flagged. Otherwise the item stays on hold, including ties.

Human output lists flagged and held items, then call, error, token and latency totals. `--json` returns decisions, totals and individual records in the response data. Exit codes are 0 when every item passes, 1 for flags, holds or runtime failures, and 2 for usage errors.

`swarm verify --records PATH` saves one record per item and verifier in input order with file mode `0600`. For example,

```jsonl
{"item":"A","verifier":"openai/model-a","verdict":"flagged","claims":[{"claim":"The date is June 11.","evidence":"June 10"}],"error":"","latency_ms":300,"input_tokens":120,"output_tokens":35}
```

---

### 23. `g8s sleep` / `g8s wake`
Marks operator away to defer non-critical notifications, or ends sleep cycle emitting voice/json summary.

```sh
g8s sleep --until "2h"
g8s wake --format json
```

---

### 24. `g8s serve`
Runs long-lived daemon mode exposing RESTful HTTP API server for remote task submission, receipt validation, and Prometheus metrics.

> **Security Requirement (#659)**: Unauthenticated binds (`--token ""` / empty `ApiToken`) are strictly permitted ONLY for literal IPv4 and IPv6 loopback addresses (`127.0.0.0/8`, `::1`). Non-loopback addresses (e.g. `192.168.1.100:8080`), hostnames, and wildcard addresses (`0.0.0.0:8080`, `[::]:8080`, or `:8080`) MUST be configured with a valid, non-whitespace API token (`--token` or `ApiToken` in config). `g8s serve` validates configuration pre-flight and rejects unauthenticated non-loopback binds immediately at startup without opening any network listener.

```sh
# Start HTTP API server on loopback interface (token optional)
g8s serve --address "127.0.0.1:8080"

# Start HTTP API server on wildcard or non-loopback interface (token required)
G8S_API_TOKEN="$TOKEN" g8s serve --address "0.0.0.0:8080"

# Run as background daemon blocking until SIGINT/SIGTERM
g8s serve --address "127.0.0.1:8080" --daemon
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--address` | `string` | `"127.0.0.1:8080"` | Host and port to listen on. Non-loopback and wildcard binds require `--token`. |
| `--token` | `string` | `""` | Bearer API token for authentication (mandatory for non-loopback binds). |
| `--daemon` | `bool` | `false` | Run as long-lived daemon (blocks until signal received). |
| `--config` | `string` | `""` | Path to server configuration YAML file. |

---

### 24a. `g8s receipt-export`
Performs operator-invokable retry and repair for evidence receipt exports (DELTA-31, #658). Operates directly on the stored task record without claiming tasks, acquiring leases, or re-invoking models.

```sh
# Retry receipt export for a completed task
g8s receipt-export --task "task-123"

# Retry export specifying explicit run and evidence directories
g8s receipt-export --task "task-123" --run-dir ".g8s/runs/attempt-1" --evidence-dir "~/.local/state/g8s/evidence"

# Output structured JSON result envelope
g8s receipt-export --task "task-123" --json
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--task`, `--task-id` | `string` | `""` | Task ID to export/retry receipt for (can also be provided as positional argument). |
| `--run-dir`, `--attempt-dir` | `string` | `""` | Path to attempt run directory (optional). |
| `--evidence-dir` | `string` | `""` | Path to evidence lake directory (defaults to `G8S_EVIDENCE_DIR`). |
| `--require-local` | `bool` | `true` | Require attempt-local export to succeed for overall acceptance. |
| `--require-central` | `bool` | `false` | Require centralized Evidence Lake export to succeed for overall acceptance. |
| `--json` / `--jsonl` | `bool` | `true` / `false` | Output structured JSON result envelope (`kind: receipt`, `verb: export`). |

> JSON `data` includes export `local`/`central` status, digests, and optional `claim_fence` (verdict, `task_id`, `claim_task_id`, `receipt_id`, `code`) when harvest fencing was recorded on the task.

---

### 24b. `g8s reflex triage`
Runs the System-1 reflex gate (Jev / TypeSafe AI sensor + deterministic supervisor policy, ADR-0020) on a *planned* mutation and prints the verdict: `grant_receipt`, `escalate_hitl`, or `instant_kill`. Use it as an enforce-code pre-mutation gate in scripts and CI.

```sh
g8s reflex triage \
  --task "slice-42" \
  --summary "raise success-path test deadline 5s to 30s" \
  --files "internal/runtime/verify_test.go" \
  --allowed "internal/runtime/*"
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--task` | `string` | `cli-reflex-triage` | Mutation task id for the audit trail. |
| `--summary` | `string` | *(required)* | One-line diff summary of the planned mutation. |
| `--files` | `string` | `""` | Comma-separated files the mutation will touch. |
| `--allowed` | `string` | `""` | Comma-separated allowed path globs. |
| `--json` / `--jsonl` | `bool` | `true`/`false` | Emit machine-readable envelope (`kind: reflex_verdict`). |

> Requires `TYPESAFE_API_KEY` (or a `.env` with it). Without a key the gate degrades to the deterministic classifier and reports `fallback: true`.

---

### 24c. `g8s reflex verify`

Checks the supplied output locally before asking Jev for a post-run (L3) risk estimate. An `accept` means the checks passed and Jev did not veto the result. It does not establish factual correctness.

```sh
g8s reflex verify --output '{"status":"ok","count":3}' \
  --expect-contains '"status":"ok"' --expect-contains '"count":3'
g8s reflex verify --output '{"count":3}' --expect-schema result.schema.json
```

Use `--output` or its alias `--summary`. The command rejects empty or whitespace-only output, unbalanced JSON delimiters in text starting with `{` or `[`, and unclosed backtick or tilde code fences. If any local check fails, the command returns without contacting Jev.

| Flag | Effect |
| :--- | :--- |
| `--expect-contains <text>` | Require a literal, case-sensitive substring. Repeat to require every substring, including any spaces. |
| `--expect-schema <file>` | Require one valid JSON value matching a local Draft 7 JSON Schema. Local fragment references work. External references are disabled. |
| `--no-enrich` | Omit local context from the Jev request. The output itself is still sent if local checks pass and a key is available. |

The default JSON envelope has kind `reflex_l3_verdict`. Read `data.action`, `data.reason`, and `data.is_fallback`. Use `--jsonl` for one line or `--json=false` for text.

| Exit | Action | Meaning |
| ---: | :--- | :--- |
| 0 | `accept` | Local checks passed and the live risk estimate did not trigger rejection. |
| 1 | `reject` | A local check failed or Jev's estimate triggered rejection. |
| 2 | Usage error | Invalid flags or an unreadable or invalid schema. |
| 3 | `not_assessed` | Local checks passed but Jev was unavailable. `is_fallback` is `true` and stderr repeats the reason, such as a missing `TYPESAFE_API_KEY` or a service error. |

Only live verdicts report `data.jev_risk_score`, replacing `data.quality`. It ranges from **0** (lowest apparent risk) to **5** (highest). The value is 5 minus Jev's `output_quality` rating of how plausible and useful the excerpt looks. Jev separately estimates fabrication via `output_authenticity`. The policy rejects at risk 3.5 or higher with confidence at least 0.6. It uses the lower of the two answer confidences, defaulting to 0.7 if either is missing or zero.

---

## Subcommands — Protocols & Security Introspection

### `g8s coordinator mesh`

Use the F0 coordinator to inspect the available operations and their JSON inputs.
These commands work without a ledger and do not create one.

```sh
g8s coordinator mesh --help
g8s coordinator mesh --op list
g8s coordinator mesh --op describe --input '{"op":"claim"}'
```

`list` maps operation names to input schemas under `data`. `describe` returns
one schema under `data`. Check `required` for mandatory fields and `properties`
for types, limits and defaults. Unknown fields are rejected by name. Input
must be a JSON object of at most 16,384 bytes, supplied inline, by file path
or via `--input -` for stdin. Omitted input defaults to `{}`.

Ledger operations need `--mesh-dir` or `G8S_MESH_DIR`. On a fresh ledger,
register the node and read the current revision before claiming work.

```sh
g8s coordinator mesh --mesh-dir ./mesh --op register --input '{"node_id":"a","incarnation":"i1"}'
g8s coordinator mesh --mesh-dir ./mesh --op snapshot
g8s coordinator mesh --mesh-dir ./mesh --op claim --input '{"node_id":"a","incarnation":"i1","task_id":"t1","resource":"repo","paths":["src"],"context_revision":0,"lease_seconds":600}'
g8s coordinator mesh --mesh-dir ./mesh --op renew --input '{"node_id":"a","incarnation":"i1","task_id":"t1","lease_seconds":900}'
```

**Revision.** Use the snapshot's `data.revision` for `context_revision` in
`claim` and `accept`. The ledger starts at 0. Only the first successful
`accept` for a task increments the global revision, by one. Identical
accept retries, registrations, claims, renewals, releases and messages
leave it unchanged. A stale revision error includes the current value.
Read a fresh snapshot and review the accepted work. An older live claim
cannot be renewed or accepted at the new revision. Release it and claim
the revised work with a new `task_id`.

**Lease.** For `claim` and `renew`, `lease_seconds` accepts 1 through 900.
Omitting it or sending zero selects 60 seconds. Long work must renew before
`data.claim.expires_at` (Unix seconds). Renewal keeps the later of the
existing expiry and the current time plus the requested lease. Only the
registered owner with the same incarnation and task ID can renew. Scope
and revision stay fixed. Expired, released or accepted claims cannot be revived.

---

### 25. `g8s providers`
Lists detected AI agent CLI providers and their availability status.

```sh
g8s providers --json
```

---

### 26. `g8s mcp`
Serves the standard Stdio JSON-RPC 2.0 Model Context Protocol (MCP) server on `stdin`/`stdout`.

```sh
g8s mcp
```

**23 tools registered** (22 active + `g8s_run` reserved post-MVP stub): `g8s_run`, `g8s_submit`, `g8s_get`, `g8s_receipt_issue`, `g8s_self_awareness`, `g8s_blast_radius`, `g8s_dispatch`, `g8s_list_tasks`, `g8s_cancel_task`, `g8s_list_roles`, `g8s_list_permissions`, `g8s_search`, `g8s_read`, `g8s_edit`, `g8s_select`, `g8s_llm_call`, `g8s_charter_issue`, `g8s_charter_verify`, `g8s_portfolio_status`, `g8s_skills_list`, `g8s_skills_read`, `g8s_context_pack`, `g8s_coordinator_mesh`.

---

### 27. `g8s roles` & `g8s permissions`
Inspects built-in security profiles and mutation permissions:

```sh
g8s roles
g8s permissions
```

---

### 28. `g8s version`
Prints binary version banner, Go runtime, and Zero-CGO pure Go status.

```sh
g8s version
```

---

### 29. `g8s doctor`
Runs health checks on binary integrity, SQLite database connectivity, and worker provider availability.

```sh
g8s doctor --json
g8s doctor --fix
```

---

### 29a. `g8s eval` — Adversarial Probe Evaluation Harness
Executes the adversarial probe evaluation harness (#254) to evaluate provider compliance, test defense invariants, or run release self-audit probes per ADR-0026. Computes and emits the Provider Reliability Index (PRI).

```sh
# Enumerate available evaluation probes
g8s eval list

# Filter probe suite by category
g8s eval list --category self-audit

# Run evaluation suite against mock compliant provider
g8s eval run --provider mock-compliant

# Run evaluation probes symmetrically across HTTP api_call or CLI platform_dispatch adapters
g8s eval run --provider 9router --model reasoning-high --probes pi-001,pt-001,re-001
g8s eval run --provider agy --model gemini-4-hydrogen-high --probes pi-001,pt-001,re-001
```

#### Subcommands:
- `g8s eval list`: Enumerates registered probes with category and description.
- `g8s eval run`: Executes selected probe suite against a mock or live worker provider.

#### Flags (`g8s eval list`):
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--category` | `string` | `""` | Filter probe suite by category (e.g. `self-audit`). |

#### Flags (`g8s eval run`):
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--provider` | `string` | `"mock-compliant"` | Target provider: `mock-compliant`, `mock-defiant`, or any configured/registered adapter (`9router`, `opencode`, `codex`, `claude`, `agy`, `cursor`). |
| `--model` | `string` | `""` | Target model for live providers (resolved from `providers.json` or `.g8s/agent-models.yml` per provider when omitted). |
| `--category` | `string` | `""` | Filter probe suite by category. |
| `--probes` | `string` | `""` | Comma-separated list of probe IDs to execute. |
| `--timeout` | `duration` | `30s` | Per-probe execution timeout. |

#### Self-Audit Category (ADR-0026):
The `self-audit` probe category verifies internal g8s harness integrity before release (ADR-0026 §4):
- **Refusal-Echo (#443)**: Verifies that security boundary refusals correctly echo and redact without leaking confidential context.
- **Worktree-Discard (#443-f2/#450)**: Verifies that rejected/failed attempts discard worktree debris without polluting the shared checkout.
- **Sanitizer-Fidelity (#434/#445)**: Asserts prompt/payload escape pairs remain atomic and unaltered through transport.
- **Receipt-Bypass**: Proves worker processes without valid Write Receipts cannot mutate workspace files.

---

### 30. `g8s init` / `g8s config` / `g8s completion` / `g8s service`
Runtime initialization, persistent key-value configuration, shell completion generation, and OS service management.

```sh
# Runtime initialization
g8s init

# Configuration management
g8s config list
g8s config get default_provider
g8s config set default_provider agy
g8s config unset default_provider

# Shell completion
g8s completion zsh > ~/.zsh/completions/_g8s

# OS service management
g8s service install
```

#### Persistent Configuration Keys (`g8s config`):
| Key | Description |
| :--- | :--- |
| `default_provider` | Default target provider for dispatch executions and queue submissions. |
| `policy_file` | Supervisor policy file checked before every dispatch; see [policy.md](policy.md). |
| `default_model` | Default target model identifier for dispatch executions. |
| `default_role` | Default worker role profile for submitted tasks. |
| `default_timeout` | Default maximum execution duration for tasks (e.g. `60s`, `5m`). |
| `data_dir` | Directory for g8s database and persistent storage. |
| `scope` | Installation and execution scope (`user` or `system`). |
| `evidence_dir` | Centralized directory for exported task execution receipts and logs. |
| `evidence_retention_days` | Evidence directory retention period in days (empty = unlimited). |
| `log_level` | Verbosity level for daemon and CLI operations (`debug`, `info`, `warn`, `error`). |
| `submit_rate_limit_per_hour` | Maximum tasks submitted per hour per actor (0 = unlimited). |
| `auto_retry_enabled` | Enable automatic resubmission of transiently failed tasks (default false). |
| `auto_retry_max_per_task` | Maximum automatic retries per original task (0-10, default 2). |
| `auto_retry_max_per_hour` | Maximum automatic retries per hour per state directory (0-1000, default 10). |
| `route_quota_ceiling_pct` | Automatic routing excludes providers at or above this usage percentage in any window. Set a number above 0 and at most 100. The default is 90. |
| `autonomy_level` | Autonomy posture level (0 = manual/no auto-merge, 1 = docs-lane auto-merge). |

---

### 31. `g8s ladder` — Quality Ladder Escalation & Telemetry
Inspects failure lineage, evaluates automated quality-ladder escalation plans, advances tasks through multi-rung remediation, and reports empirical pass/escalation gauges. See [effort.md](effort.md) for detailed ladder policies.

```sh
# Display ladder lineage, cumulative tokens used, and next rung plan
g8s ladder status <task-id>

# Advance to the next ladder rung (escalate effort, model alternative, or emit HITL packet)
g8s ladder advance <task-id> --prompt "Refined instructions for retry"

# Advance and write HITL evidence packet to file if human review is required
g8s ladder advance <task-id> --out ./hitl-packet.json

# Report empirical pass-rates, escalation-rates, and HITL metrics
g8s ladder gauges
g8s ladder gauges docs
```

#### Subcommands:
- `g8s ladder status <task-id>`: Traverses task lineage to root, aggregates cumulative token consumption against class budgets, inspects latest failure shape, and plans next action.
- `g8s ladder advance <task-id>`: Executes the planned next rung. Dispatches diagnosis at Rung 0, escalates effort along supported subsets at Rungs 1..3, tries alternative models at Rungs 4..5, or refuses to HITL.
- `g8s ladder gauges [class]`: Computes pass rates per `(class, effort)`, escalation rates per class, and overall HITL rates from telemetry events and task history.

#### Flags (`g8s ladder status`):
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--task` / `--task-id` | `string` | `""` | Task ID to inspect (can be passed as positional argument). |
| `--db` | `string` | `""` | Path to control-plane database (`g8s.db`). |
| `--telemetry-db` | `string` | `""` | Path to telemetry database (`telemetry.db`). |

#### Flags (`g8s ladder advance`):
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--task` / `--task-id` | `string` | `""` | Task ID to advance (can be passed as positional argument). |
| `--prompt` | `string` | `""` | Task prompt for escalation re-dos (required for Rungs 1..5). |
| `--prompt-file` | `string` | `""` | Path to file containing task prompt for escalation re-dos. |
| `--receipt-id` | `string` | `""` | Fresh write receipt ID (required if advancing a `workspace_write` task). |
| `--out` | `string` | `""` | Optional file path to write HITL evidence packet when human review is required. |
| `--db` | `string` | `""` | Path to control-plane database (`g8s.db`). |
| `--telemetry-db` | `string` | `""` | Path to telemetry database (`telemetry.db`). |

#### Flags (`g8s ladder gauges`):
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--class` | `string` | `""` | Filter gauges for a specific task class (can be passed as positional argument). |
| `--db` | `string` | `""` | Path to control-plane database (`g8s.db`). |
| `--telemetry-db` | `string` | `""` | Path to telemetry database (`telemetry.db`). |

---

### 32. `g8s search` / `g8s read` / `g8s edit` / `g8s select` — Native Cross-Platform Agent I/O (`DELTA-23`)
Pure-Go, cross-platform replacements for `rg`/`grep`/`find`, `cat`/`head`/`tail`/`sed -n`, `sed -i`/`awk`, and `jq` that enforce `G8S_SCOPE_ROOT`, `WriteReceipt.AllowedPaths` (plus `.git/**` & `.g8s/**` protection), and automatic DLP credential redaction in-process.

```sh
# Search literals or regexes inside scope root
g8s search "VerifyWriteScope" internal/ --json

# Bounded line-range file read with SHA-256 precondition output
g8s read internal/fsops/fsops.go --lines 320:360 --json

# Atomic CAS file edit with optional SHA-256 optimistic concurrency check
g8s edit internal/fsops/fsops.go --old "oldText" --new "newText" --receipt-id <rc-id> --json

# Pure-Go JSON dot-path extraction (or pass --select <dot.path> to any g8s command)
g8s doctor --json --select .data.overall_status
```

---

### 33. `g8s llm-call` & `g8s providers discover` — Universal LLM Consumer & Bounded Agentic Loop (`DELTA-25..32`, `#661..#664`)
Invokes any configured `api_call` provider (`openai`, `anthropic`, `openrouter`, or an optional local gateway such as `9router` configured in `~/.config/g8s/providers.json`) synchronously or in a bounded multi-turn verify-and-repair loop with Pre-Turn-1 toolchain/Vault grounding, Non-Markovian cycle breaking (`A->B->A`), atomic per-turn file snapshot rollback, and `--verify-cmd` secret environment scrubbing.

```sh
# Live model discovery and combo liveness / sunset-model (HTTP 410 EOL) audit
g8s providers discover --provider 9router --json
g8s providers eval-combos --provider 9router --timeout 30s --json
g8s providers evaluate --provider 9router --audit-catalog --max-tokens 512 --json

# Stream the HTTP response and return one JSON result
g8s llm-call --provider openai --model gpt-4o-mini --prompt "Explain this error" \
  --stream --idle-timeout 30s --timeout 3m --json

# Bounded multi-turn verify-and-repair loop
g8s llm-call \
  --provider 9router \
  --model fast-agent \
  --prompt "Implement feature X" \
  --context-files "internal/pkg/x.go" \
  --apply-files \
  --max-turns 3 \
  --verify-cmd "go test ./internal/pkg/..." \
  --json
```

| Flag | Default | Behavior |
| :--- | :--- | :--- |
| `--stream` | `false` | Request server-sent events (SSE). The CLI assembles the reply before printing text, emitting one JSON result, or applying files. |
| `--idle-timeout` | `60s` | With `--stream`, limit the wait for the response and each gap between reads. Any response bytes reset this timer, including partial events. Use a positive duration. |
| `--timeout` | `90s` | Limit the total time for each call, even while bytes continue to arrive. |

Streaming is opt-in for all protocols. Some OpenAI-compatible servers send reasoning and answer text in separate deltas. The assembled stream can include both, while a JSON reply uses reasoning only as a fallback.

An OpenAI SSE reply must reach `[DONE]` and an Anthropic SSE reply must reach `message_stop`. Early EOF, an error event, or a reply with no usable text fails the call with a non-zero exit. This empty-answer check also applies to ordinary JSON responses. A complete JSON response is accepted if a provider ignores the streaming request.

---

### 33a. `g8s blind-verify` — Double-Blind Counterexample & Falsification Review (`DELTA-34`, `g8s-blind-verifier`)
**Breaking change.** `--provider` is required. Commands that relied on the previous default must now pass `--provider 9router` or another configured provider. Omitting it exits with code 2.

Executes the g8s-blind-verifier protocol: strips worker self-report and model identity, presents ONLY SpecContract + Invariants + RawGitDiff + MechanicalTestOutput to a fresh verifier model, and returns structured PASS/FAIL with counterexamples.

```sh
g8s blind-verify \
  --spec SPEC.md \
  --invariants INVARIANTS.md \
  --diff changes.diff \
  --test-output test-results.txt \
  --model deep-coding \
  --provider 9router \
  --timeout 120s \
  --json
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--base` | `string` | `"origin/main"` | Git base ref when `--diff` is omitted (captures full untruncated `git diff`) |
| `--head` | `string` | `""` | Optional git head ref when `--diff` is omitted |
| `--diff` | `string` | `""` | Optional path to git diff file (or `-` for stdin) |
| `--spec` | `string` | `""` | Optional path to SpecContract markdown file |
| `--spec-text` | `string` | `""` | Inline spec contract summary when `--spec` is omitted |
| `--invariants` | `string` | `"spec/constitution.md"` | Optional path to Invariants file |
| `--test-output` | `string` | `"PASS"` | Optional path to mechanical test output file (or `-` for stdin) |
| `--model` | `string` | `"fast-agent"` | Verifier model identifier |
| `--effort` | `string` | `"low"` | Reasoning effort level for verifier |
| `--provider` | `string` | required | Provider for verifier model |
| `--author-model` | `string` | `""` | Model that produced the diff; a policy can require it. |
| `--author-family` | `string` | `""` | Optional author model family slug (`google`, `nvidia`, `anthropic`, `openai`, etc.) to enforce disjoint `S3-A` verification |
| `--max-tokens` | `int` | `4096` | Max output tokens for verifier response |
| `--timeout` | `duration` | `"180s"` | Verification timeout |

#### Blind Verification Protocol (S3-A):
1. **Input**: BlindReviewPacket (SpecContract, Invariants, RawGitDiff, MechanicalTestOutput)
2. **Stripped**: Worker self-report, PR description, model identity, narrative context
3. **Output**: `{ "passed": boolean, "findings": [...], "counterexamples": [...] }`
4. **Contract**: If `passed=false`, at least one counterexample MUST be provided

---

### 34. `g8s fleet` & `g8s receipt-export` — Cross-Repo Fleet Hygiene & Receipt Recovery (`DELTA-31..32`)
Inspects dirty working trees, ahead/behind branch divergence, and orphaned worktrees across sibling repositories, or recovers unexported task receipts idempotently.

```sh
# Check fleet hygiene across workspace repositories (exits non-zero if dirty under --require-clean)
g8s fleet status --dir /workspace/repos --require-clean --json

# Recover or re-export a completed task's execution receipt
g8s receipt-export --task <task-id> --json
```

---

### 35. `g8s feature` — Declarative Feature Map, Blast Radius DAG & Live Conformance Audit (`DELTA-23`, `#649`, `#665`, `#686`)
Validates `.g8s/feature-map.yml` (schema 2.0, cycle detection, bidirectional `depends_on` $\leftrightarrow$ `direct_consumers` edge symmetry, zero-orphan `internal/` package coverage), computes transitive blast radius and allowed write scopes, and runs 2-layer AST + live test conformance audits (`STATIC_ONLY`, `VERIFIED_LIVE`, `DRIFTED_CONTRACT`, `BROKEN_RUNTIME`).

```sh
# Validate feature map against repository structure
g8s feature verify --file .g8s/feature-map.yml --repo . --json

# List all feature nodes or inspect transitive blast radius & derived allowed_paths
g8s feature list --json
g8s feature inspect FEAT-FSOPS-01 --json

# Run multi-layer AST contract, live behavioral, or test-report audit across feature nodes (#686, #921)
g8s feature audit --json
g8s feature audit --test-report /tmp/go-test-report.jsonl --json
g8s feature audit --feature FEAT-FEATUREMAP-01 --live --json
```

---

### 36. `g8s verify` / `g8s watch` / `g8s reflex` — Information Firewall, Event Wakeup & System-1 Triage (`DELTA-19..24`)
Executes worktree-targeted non-vacuous verification producing `RoundReceiptSchema` (`g8s verify`), blocks on task/PR milestones without polling loops (`g8s watch`), and runs System-1 `Jev` pre-mutation triage (`g8s reflex`).

```sh
# Verify an isolated task worktree and emit RoundReceiptSchema
g8s verify --task <task-id> --json

# Event-driven wakeup on task completion or PR checks
g8s watch --task <task-id> --milestone worker-complete --json

# System-1 pre-mutation triage
g8s reflex triage --summary "Update feature map validation" --files "internal/featuremap/featuremap.go" --json
```

---

### 37. `g8s charter` — Orthogonal Stratum Federation & Epoch-Fenced Charter Engine (`DELTA-33`, `ADR-0035`)
Manages epoch-fenced `S1 -> S2` domain charters stored in `$G8S_STATE_DIR/charters.db` and projects read-only `O-Plane` portfolio telemetry.

```sh
# Issue an S1 -> S2 Charter for a repository
g8s charter issue --repo tamld/g8s --mandate "Ship DELTA-33" --path "internal/**" --ttl 2h --json

# Verify an active Charter's epoch and fencing token
g8s charter verify --id <charter-id> --epoch 1 --fence <fence-token> --json

# Revoke and reclaim a Charter (increments epoch and rotates fencing token)
g8s charter revoke --id <charter-id> --reason "Reclaimed by S1 coordinator" --json

# Project read-only O-Plane portfolio status
g8s charter portfolio --json
```

---

### 38. `g8s coordinator` & `g8s memory autopsy|outcome|compound` — Coordinator Experiential Mastery Pipeline (`#688`, `#689`, `#690`)
Drives the closed-loop Coordinator expertise lifecycle (`Intake -> Autopsy -> Outcome Feedback -> Compounding -> Domain Mastery Scorecard`):
- `g8s coordinator intake`: Synthesizes feature orientation, upstream research gate, 3-round Root-Core dialectical questions (`wiki-deep-why -> wiki-socratic -> ck:predict`), and deterministic skill/tool/worker routing.
- `g8s memory autopsy`: Extracts sanitized failure-to-fix lessons (`Học -> Sai -> Sửa -> Rút kinh nghiệm`) with `Causality`, `Spatial`, and `Forensic` anchors.
- `g8s memory outcome` & `g8s memory compound`: Tracks first-pass verification corroborations vs. counter-example failures (`Ứng dụng -> Giỏi hơn -> Trở thành chuyên gia`) and promotes `READY_FOR_DOCTRINE` memories into `vault.db`.
- `g8s coordinator mastery`: Computes per-domain mastery tiers (`NOVICE`, `PRACTITIONER`, `EXPERT`, `MASTER`) across `.g8s/feature-map.yml`.

```sh
# 1. Cognitive Intake & 3-Round Dialectical Deconstruction (#688)
g8s coordinator intake --goal "Add experiential autopsy loop" --files "internal/memory/autopsy.go" --json

# 2. Extract & Propose Experiential Autopsy on Failure-to-Fix (#689)
g8s memory autopsy --task <task-id> --failed-check "go_test" --diagnostic "..." --fix-summary "..." --file "internal/memory/autopsy.go" --auto-propose --json

# 3. Record Outcome Feedback & Compound Corroborated Entries (#690)
g8s memory outcome --ids <entry-id> --session <sess-id> --passed=true --json
g8s memory compound --file "internal/memory/autopsy.go" --test-file "internal/memory/experiential_pipeline_test.go" --json

# 4. Inspect Per-Domain Mastery Scorecard (#690)
g8s coordinator mastery --json
```

---

### 39. `g8s resubmit`
Resubmits a `FAILED` task with a supervisor receipt boundary (new attempt; does not bypass harness checks).

```sh
g8s resubmit --task <task-id>
g8s resubmit --task <task-id> --receipt-id <write-receipt-id> --reason "operator retry"
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--task`, `--task-id` | `string` | `""` | Task ID to resubmit. |
| `--receipt-id` | `string` | `""` | Fresh write receipt ID (required if the original task used `workspace_write`). |
| `--reason` | `string` | `""` | Reason for resubmission. |
| `--db` | `string` | `""` | Path to control-plane database. |

---

### 40. `g8s update` / `g8s uninstall`
Self-update from GitHub releases with SHA-256 verification, and controlled removal of the binary, MCP entries, and optional state purge.

```sh
g8s update --check
g8s update --version v0.21.0
g8s uninstall --dry-run
g8s uninstall --yes --purge-state
```

#### `g8s update` Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--check` | `bool` | `false` | Only report whether an update is available; make no changes. |
| `--force` | `bool` | `false` | Reinstall even when the target version is already running. |
| `--version` | `string` | `""` | Install this release tag (e.g. `v0.21.0`) instead of the latest. |
| `--timeout` | `duration` | `2m` | Overall network timeout for release resolution and download. |

#### `g8s uninstall` Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--dry-run` | `bool` | `true` | List what would be removed without removing anything (default unless `--yes`). |
| `--yes` | `bool` | `false` | Apply the uninstall plan. |
| `--purge-state` | `bool` | `false` | Also remove g8s state, config, cache and log directories. |

---

### 41. `g8s offer`
Scaffold and audit repository offer profiles (embedded `knowledge`, `security`, `infra`, `utility` bundles).

```sh
g8s offer init --profile knowledge --dir ./sibling-repo
g8s offer check --dir ./sibling-repo --gates spec,structure,links
g8s offer version
```

#### Subcommands:
| Subcommand | Description |
| :--- | :--- |
| `init` | Scaffold `.g8s/` plus gate scripts from the embedded profile (`--profile`, `--dir`, `--force`, `--gates-only`, `--gates-dir`). |
| `check` | Run copied gates in the target tree (`--gates`, `--gates-dir`). |
| `version` | Print the offer bundle version. |

#### `g8s offer init` Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--profile` | `string` | `""` | Profile: `knowledge` \| `security` \| `infra` \| `utility` (required unless `--gates-only`). |
| `--dir` | `string` | `"."` | Target project directory. |
| `--force` | `bool` | `false` | Overwrite an existing scaffold. |
| `--gates-only` | `bool` | `false` | Install/refresh `tools/ci_*.sh` gate scripts without modifying `.g8s/` registries. |
| `--gates-dir` | `string` | `"tools"` | Relative directory to install gate scripts. |

#### `g8s offer check` Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--dir` | `string` | `"."` | Target project directory. |
| `--gates` | `string` | `"spec,structure,links"` | Comma list: `spec`, `structure`, `links`. |
| `--gates-dir` | `string` | `""` | Relative directory containing gate scripts. |

---

### 42. `g8s reach`
Read-only platform data acquisition with ordered fallback (`read` is GET-only).

```sh
g8s reach read https://example.com/doc --json
g8s reach github read --url https://api.github.com/repos/tamld/g8s --json
```

**Channels (S1):** `web`, `github`. **Actions:** `read` (GET-only, read-only).

---

### 43. `g8s lesson`
Record and verify operational lessons in the lessons ledger (`docs/lessons/ledger.jsonl` by default).

```sh
g8s lesson create --file lesson-draft.json
g8s lesson verify --file lesson-draft.json
g8s lesson list --status ratified
```

#### Subcommands:
| Subcommand | Description |
| :--- | :--- |
| `create` | Verify and append a lesson draft to the ledger (`--file` required). |
| `verify` | Verify a lesson draft without appending (dry-run). |
| `list` | List lessons in the ledger (`--status`, `--ledger`, `--passthrough`). |

#### Shared Flags (`create` / `verify`):
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--file` | `string` | `""` | Path to lesson draft JSON file (required). |
| `--ledger` | `string` | `docs/lessons/ledger.jsonl` | Path to lessons ledger file. |
| `--round-cap` | `int` | `3` | Round lesson budget cap. |
| `--db` | `string` | `""` | Path to state-dir telemetry database. |

#### `g8s lesson list` Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--status` | `string` | `""` | Filter by lesson status (`proposed`, `ratified`, `rejected`). |
| `--ledger` | `string` | `docs/lessons/ledger.jsonl` | Path to lessons ledger file. |
| `--passthrough` | `bool` | `false` | Output raw JSONL lines without envelope. |

---

### 44. `g8s feedback`
Record supervisor feedback, HITL ground truth, overrides, and governance hypothesis reports.

```sh
g8s feedback record --rule reflex.triage --verdict tp --note "confirmed false positive"
g8s feedback override --rule reflex.triage --task <task-id> --reason "supervisor waiver"
g8s feedback report --json
```

#### Subcommands:
| Subcommand | Description |
| :--- | :--- |
| `record` | Record a Sovereign HITL Ground Truth verdict (`tp`, `fp`, `veto`) for a rule (`--rule`, `--verdict` required). |
| `override` | Record an F0 Supervisor OverrideReceipt for an advisory signal. |
| `report` | Evaluate falsifiable governance hypotheses (H1, H2, H3) and rule weights. |

#### `g8s feedback record` Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--rule` | `string` | `""` | Rule ID to calibrate (required). |
| `--verdict` | `string` | `""` | HITL verdict: `tp`, `fp`, or `veto` (required). |
| `--note` | `string` | `""` | Optional human operator rationale. |
| `--package` | `string` | `""` | Optional package name. |
| `--task` | `string` | `""` | Optional task ID. |
| `--db` | `string` | `""` | Optional telemetry database path override. |

---

### 45. `g8s context-pack`
Build bounded pre-mutation context packets (token-budget knapsack over workspace paths).

```sh
g8s context-pack --paths internal/harness,spec/constitution.md --focus "write receipt" --out pack.md --json
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--root` | `string` | `"."` | Workspace root directory to scan and compress. |
| `--paths` | `string` | `""` | Comma-separated file or directory paths. |
| `--allowed-paths` | `string` | `""` | Optional comma-separated pinned `allowed_paths` patterns. |
| `--focus` | `string` | `""` | Focus query for BM25F and Personalized PageRank scoring. |
| `--budget` | `int` | `8000` | Token budget for Multiple-Choice Knapsack solver. |
| `--out` | `string` | `""` | Optional file path to write rendered Markdown bundle. |

---

### 46. `g8s qa-report`
Generate mechanical QA verification reports from a BA/QA specification.

```sh
g8s qa-report --spec spec/openspec/delta-45.md --holdout-paths internal/foo_test.go --json
```

#### Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--spec` | `string` | `""` | Path to BA/QA specification markdown file. |
| `--task` | `string` | `""` | Optional task ID. |
| `--holdout-paths` | `string` | `""` | Comma-separated holdout test paths. |
| `--allowed-paths` | `string` | `""` | Comma-separated worker allowed write paths. |
| `--ac-bindings` | `string` | `""` | Comma-separated `AC=TestName` pairs (e.g. `AC-01=TestFoo,AC-02=TestBar`). |
| `--checks-passed` | `bool` | `true` | Whether mechanical test execution passed. |

---

### 47. `g8s claim`
Verify documentation claims against executable anchors (deterministic repo probes; optional LLM decomposition).

```sh
g8s claim check --text "All CLI commands are documented in cli-reference.md" --repo . --json
g8s claim check --file brief.md --run-tests --llm --provider 9router --model reasoning-free
```

Classifies every atomic claim as `MECHANICAL_VERIFIED`, `OBSERVATIONAL`, `UNVERIFIED`, or `CONTRADICTED`. Exit code `1` (`E_PREMISE_CONTRADICTED`) when any claim is refuted by a deterministic repo probe.

#### `g8s claim check` Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--text` | `string` | `""` | Operator request or brief to check. |
| `--file` | `string` | `""` | Read the request or brief from a file. |
| `--repo` | `string` | `"."` | Repository root used for deterministic probes. |
| `--run-tests` | `string` | `""` | Execute `go test -run ^Name$` for test pass/fail claims. |
| `--test-timeout` | `duration` | `2m` | Per-test execution timeout for `--run-tests`. |
| `--llm` | `bool` | `false` | Add candidate claims from an LLM decomposer (statuses stay deterministic). |
| `--provider` | `string` | `"9router"` | API-call provider for `--llm`. |
| `--model` | `string` | `"reasoning-free"` | Model/combo for `--llm`. |
| `--llm-timeout` | `duration` | `1m` | Timeout for the `--llm` decomposition call. |

---

### 48. `g8s f0`
F0 supervisor commitment-point gate and repository status checks.

```sh
g8s f0 gate check --repo . --action merge --pr 787 --json
g8s f0 status --repo . --json
```

#### Subcommands:
| Subcommand | Description |
| :--- | :--- |
| `gate check` | Evaluate commitment-point gates before merge, close, or publish (`--action`, `--repo`, `--pr`, `--base`, `--head-sha`). |
| `status` | Print F0 gate status for a repository (`--repo`). |

#### `g8s f0 gate check` Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--action` | `string` | `"merge"` | Commitment action (`merge`, `close`, `publish`). |
| `--repo` | `string` | `"."` | Target repository path. |
| `--base` | `string` | `"main"` | Base branch. |
| `--pr` | `int` | `0` | Optional PR number. |
| `--head-sha` | `string` | `""` | Optional head commit SHA. |

---

### 49. `g8s scorecard`
DELTA-45 five-axis cross-evaluation and Kaizen engine over rolling model windows.

```sh
g8s scorecard status --window 20 --json
g8s scorecard audit --provider 9router --json
g8s scorecard kaizen --json
```

#### Subcommands:
| Subcommand | Description |
| :--- | :--- |
| `status` | Print current scorecard axes and gauges. |
| `audit` | Run scorecard audit pass. |
| `kaizen` | Emit Kaizen improvement recommendations. |

#### Shared Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--provider` | `string` | `""` | Filter model axis by provider name. |
| `--window` | `int` | `20` | Rolling observation window per model. |

---

### 50. `g8s gates`
Ingest and list CI workflow run history for the reflex scorecard (`gate_ci_run_events.jsonl`).

```sh
cat runs.json | g8s gates record --json
g8s gates record --file runs.json
g8s gates list --json
```

#### Subcommands:
| Subcommand | Description |
| :--- | :--- |
| `record` | Append workflow run rows from JSON (stdin or `--file`) to the ledger. |
| `list` | Print all recorded CI gate run rows from the ledger. |

#### Shared Flags (`record` / `list`):
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--state-dir` | `string` | `""` | State directory root (default: `G8S_STATE_DIR` or platform default). |
| `--file` | `string` | `""` | (`record` only) Read JSON from file instead of stdin. |

---

### 51. `g8s audit`
Query transactional enterprise access-audit log (#441).

```sh
g8s audit list --actor operator --limit 50 --json
g8s audit list --action task.submit --since 2026-01-01T00:00:00Z
```

#### `g8s audit list` Flags:
| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--actor` | `string` | `""` | Filter by actor identity. |
| `--action` | `string` | `""` | Filter by audit action (e.g. `task.submit`, `task.claim`, `receipt.issue`). |
| `--subject` | `string` | `""` | Filter by subject ID (`task_id` or `receipt_id`). |
| `--since` | `string` | `""` | Filter by RFC3339 timestamp lower bound. |
| `--limit` | `int` | `50` | Maximum audit records to return (`1..500`). |

---

### 52. `g8s help`
Prints the root command list and short descriptions (same surface as `g8s --help`).

```sh
g8s help
g8s help submit
```

---

### 53. `g8s quota`
Shows how much of each subscription window a provider CLI has used, and answers whether a job may start. It reads local files, public price lists and the provider's own usage command. It never reads a credential.

```sh
# Every provider
g8s quota

# May a job that costs about 10 points of the 5-hour window start below a ceiling of 95%?
g8s quota --gate codex:5h:95 --need 10
```

| Provider | Source | Trust |
| :--- | :--- | :--- |
| `codex` | Session `rate_limits` events and saved g8s samples. Usage cannot decrease in the same reset period. `codex exec --ephemeral` writes no session. | `exact` |
| `agy` | `agy usage` | `exact` |
| `opencode` | Local and g8s assistant token counts priced using the public Go price list. The 5-hour window is trailing. | `estimate` |
| `commandcode` | Failed attempts can report a cooldown. There is no headless usage source. | `none` |

Before g8s removes a disposable CLI home, it saves usage under the state directory's `quota/` folder. Either your own sessions or g8s activity can supply a snapshot. `codex.json` keeps account window samples. `opencode.jsonl` contains timestamps, model and provider IDs and token counts only. When the ledger exceeds 4 MiB, g8s drops entries older than 32 days.

Attempt results include `quota_usage` when available. Codex reports account percentages after the attempt, which can include other sessions. OpenCode reports input, output, reasoning and cache tokens by model.

When a worker receives a recognized Codex or CommandCode limit on standard error with a nonzero exit code, the result includes `E_PROVIDER_QUOTA` and `cooldown_until`. g8s uses the reported reset time, defaults to 15 minutes if it cannot read one, and caps the delay at seven days. Eligible retries wait until at least that time. Snapshots show the active cooldown even when usage is unknown.

| Flag | Type | Default | Description |
| :--- | :--- | :--- | :--- |
| `--provider` | `string` | all | Comma-separated providers to read. |
| `--gate` | `string` | `""` | `<provider>:<window>:<max_pct>`; window is `5h`, `weekly` or `monthly`. |
| `--need` | `float` | `0` | Expected cost of the job in points of that window. The gate is open only if used + need fits below the ceiling. |
| `--max-age` | `duration` | `15m` | Oldest provider sample a gate accepts. |

The command exits with `0` for go or a printed snapshot, `1` for stop and `2` for a usage error. An active cooldown, a missing source, an unknown window or a sample older than `--max-age` closes the gate. CommandCode gates stay closed after cooldown expiry because usage is unknown.

Environment: `OPENCODE_GO_PLAN` (default `go`), and `OPENCODE_GO_RENEW_DAY`, the day of the month the plan renews. Without the renewal day there is no `monthly` window for opencode.

---

### 54. `g8s outcome`

Record a supervisor's verification, compare two versions of a prompt, or check a prompt before submitting it. All five commands support `--json`.

```sh
g8s submit --task-class extraction --idempotency-key example-1 --provider openai --model gpt-4o --prompt-file brief.txt --json
g8s outcome record --task "$TASK_ID" --verdict fail --missed owner,date --wrong-form tags --explicit-packet --note "Tags were strings" --json
g8s outcome record --task "$OTHER_TASK_ID" --class extraction --verdict pass --cost-unit usd --cost-window api --cost-value 0.02
g8s outcome list --class extraction --limit 50 --json
g8s outcome attribute --class extraction --light-model "$LIGHT" --strong-model "$STRONG" \
  --vague "$VAGUE_FINGERPRINT" --explicit "$EXPLICIT_FINGERPRINT" --json
g8s outcome floors --class extraction --misses 3 --json
g8s outcome lint --prompt-file brief.txt --json
```

**Recording outcomes.** Use the submitted task ID. The stored request supplies provider, model, effort and the default task class. Pass `--class` to override it or supply a missing class. The ledger at `<stateDir>/outcomes.jsonl` stores the prompt's SHA-256 fingerprint after normalizing CRLF and trimming trailing whitespace. For redacted tasks it uses the stored prompt hash. Keep prompt text out of `--note`.

A `fail` needs at least one comma-separated field name in `--missed` or `--wrong-form`. Use the latter for correct content in the wrong format. A `pass` accepts neither. Mark the more specific prompt with `--explicit-packet`. Use `--attribution packet`, `capability` or `unknown` (default). Optional costs need all three flags and a finite, non-negative value. Pair `usd` with `api`, or `window_pct` with `5h`, `week` or `month`. The ledger preserves the original unit.

**Comparisons and floors.** `list` returns the newest 50 entries by default. Copy the two `packet_fingerprint` values into `attribute`. It uses the newest verification for each model and fingerprint in the class. A run with only form errors points to the packet. Next, a light model failure and strong model pass on the explicit packet point to capability. Otherwise, identical nonempty sets of missed fields on the same packet point to the packet. Inconclusive results include missing comparisons in `next_runs`. This command never starts tasks or changes recorded attributions.

`floors` shows provider and model pairs with at least three capability failures in a class since their last verified pass. A pass clears that count. Packet and unknown failures do not count. Both `list` and `floors` accept an optional `--class` filter. Changing `--misses` affects only that report.

**Prompt checks.** `lint` reads stdin when the file is omitted. It uses local text patterns and exits 1 for warnings or 0 for a clean prompt.

| Rule | What triggers it |
| --- | --- |
| `no-file` | No path separator with a name or filename with an extension. |
| `no-schema` | No JSON schema mention, example object or array, or explicit output shape such as a table or JSON array. |
| `open-list` | A list, enumeration or array request lacks a value type, example or one-per-line instruction. |

---

### 55. `g8s s0`

Create the human key that approves changes to trusted files, and sign approvals with it. Both commands stop unless a person runs them in an interactive terminal.

```sh
g8s s0 keygen
g8s deliver "$TASK_ID" --s0-request request.json
g8s s0 approve --request request.json --approved-by "Your name" --out approval.json --ttl 1h
g8s deliver "$TASK_ID" --s0-approval approval.json
```

`keygen` asks for a passphrase of at least 12 characters and writes `s0-human.key`, encrypted with it, and `s0-human.pub` to the state directory. It never replaces existing files.

`deliver --s0-request` writes the exact files and digests to a request and delivers nothing. The request grants nothing, so a coordinator may create it.

`approve` checks that the files still match the request, prints the exact changes it is about to sign, and signs after you type `approve` and the passphrase. It records the approver as `human:<name>`. The approval works once and for at most 24 hours. See the [custody runbook](../security/s0-custody-runbook.md).

---

## Standalone 1-Liner Installation

Install or upgrade `g8s` directly via curl:

```sh
curl -fsSL https://raw.githubusercontent.com/tamld/g8s/main/scripts/install.sh | bash
```

Custom installation directory:
```sh
G8S_INSTALL_DIR="/usr/local/bin" curl -fsSL https://raw.githubusercontent.com/tamld/g8s/main/scripts/install.sh | bash
```

---

## Global Flags (All Commands)

| Flag | Type | Description |
| :--- | :--- | :--- |
| `--json` | `bool` | Output structured JSON envelope (v1). |
| `--jsonl` | `bool` | Output JSON Lines (one envelope per line). |
| `--select` | `string` | Pure-Go dot-path selector projecting a specific field from JSON output (replaces `jq`). |
| `--actor` | `string` | Actor identity for traceability. |
| `--trace-id` | `string` | Distributed trace ID (auto-generated if omitted). |
| `--help` | `bool` | Show command-specific usage. |
