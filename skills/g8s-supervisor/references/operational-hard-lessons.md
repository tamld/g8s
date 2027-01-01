# Operational Hard Lessons — v4.1 addendum (2026-09-29/30 campaign)

Field-proven mechanics from the debt-zero + multi-tenant campaign (13 merged
PRs, v0.13.0 release). Each lesson cites the incident that bought it. Fold
these into dispatch planning; they are contracts, not advice.

## 1. Multi-project tenancy (one host, several g8s consumers)

- Every concurrent session sets its **own `G8S_STATE_DIR`** (queue/DB
  isolation) — proven live: `~/.local/state/g8s-sess-<session>`.
- **Only one session runs `g8s cleanup` at a time** until #465 P1 lands:
  `sweepGhostProcesses` (SIGKILLs host-wide `agy*`/`claude*` via heartbeat
  PIDs) and orphan-dir sweeps were host-wide before the #468 hot fix.
- Incident cost: 6 delivery losses across 4 dispatch rounds when two
  supervisors shared one host.

## 2. Supervision is event-driven; polling is the fallback (operator directive 2026-10-02)

A supervisor is server/client: it cannot pull and push continuously —
deliberate repeated polling (heartbeat-delta probes every 12s, CI checks
every 30s) burns quota on useless, intentionally repeated work. The wakeup
model:

```
PRIMARY   — terminal-event signals: drain-shell completion notification,
            `g8s watch --task <id> --milestone worker-complete` per task
            (one sleeping long-poll per task, zero quota), the control
            plane's own lease-expiry → FAILED transition (signal-file
            design: issue #481)
FALLBACK  — ONE one-shot deadline check per wave at timeout+buffer; it
            exists only to catch a MISSED primary signal. A fallback that
            fires while signals flowed normally is a bug in the wave plan.
DIAGNOSTIC— worker liveness tiers are run ON DEMAND when a signal or
            fallback says something is wrong — never as a routine:
            DB state RUNNING (weakest; stale-lease illusion)
            → ps + child.pid (exists ≠ progressing)
            → heartbeat delta (lease_expires_at advancing = renewing)
            → disk harvest (the only truth for "delivered")
```

- CI poll scripts must exit on **`pending == 0`**, never `pass >= 5` (8
  pending checks hid behind 6 passes once).

## 3. Verdict ≠ delivery

- Worker result ok=true does not assert file existence; verify diff on disk.
  After every drain: **harvest worktrees immediately** (they are the
  delivery surface), then never-trust-verify the diff yourself.
- Worktrees live under `$G8S_STATE_DIR/worktrees` since #468 — harvest from
  there, not TMPDIR.

## 4. Provider walls

- Quota exhaustion surfaces as a task failure with
  "Individual quota reached … Resets in <duration>" — retryable after
  reset; schedule a one-shot automation for the retry window instead of
  burning attempts.
- Probe tasks need sane budgets: a 5s-timeout probe dies `exit -1` from the
  worker's own timeout law and reads as a kill, not a quota error.

## 5. Version-coupled tests

- Any test mocking "latest release" must **compute** the mock from
  `Version` (+ patch bump) — a hardcoded `v0.13.0` mock broke the moment
  the release bumped `Version` to 0.13.0 (`TestRunVersionCaptureStdout`).

## 6. Stale binary trap (recurring)

- Rebuild `bin/g8s` after EVERY merge before dispatching — a pre-merge
  binary ran `eval list` against a suite it could not see, and the stale
  probe filter read as "no probes matched".

## 7. Release mechanics

- `release.sh` bumps version.go + CHANGELOG but NOT manifest.json or
  packaging templates — the version-sync guard blocks the push until they
  are synced by hand (v0.13.0 proof, twice). Sync them before invoking, or
  land the release.sh sync slice.
- Pre-fill the `## [X.Y.Z]` CHANGELOG section before running release.sh —
  its insert is skipped when the header exists.
- Tag push triggers GoReleaser (5 platforms); the tagged commit may differ
  in SHA from main's head after a rebase — same tree, cosmetic only.
- `release.sh`'s self-reference limit: `latest_release.commit` cannot be
  synced by the script that creates the commit — record it in a follow-up
  chore commit.

## 8. Bash 3.2 for shipped tools

- Tools consumed by other machines (link gate, release scripts) run on
  stock macOS bash 3.2: `${arr[@]}` under `set -u` is fatal even for
  declared-empty arrays — use `${arr[@]+"${arr[@]}"}` (#466).

## 9. Dogfood automation pattern

- One-shot automation for deferred retry windows: it dispatches, drains,
  verifies, and opens PRs — **merging stays with the interactive
  supervisor** by default (`autonomy_level=0`), or executes through
  fail-closed gated auto-merge (`tools/merger.sh`) only when explicitly
  enabled under `autonomy_level=1` (see `docs/user-guide/verifier-and-autonomy.md`).
- Brief = complete contract (pinned semantics + red tests + receipt-scoped
  file list with `$G8S_REPO_ROOT`-style placeholders, never absolute home
  paths); submit prompt stays tiny and neutral.

### Lesson #9: HTTP Worker Context Hydration (`--context-files`) & CodeQL `PrefixCheck` / `DotDotCheck` Sanitizer Barriers

1. **HTTP Worker Context Hydration (`--context-files`)**: Pure HTTP LLM providers (`9router`, `openai`, `anthropic`) do not execute interactive local filesystem tool loops; they receive a single-turn or multi-turn prompt envelope. To inspect or audit repository files, pass `--context-files <paths>` to `g8s llm-call` (or `context_files` array to the `g8s_llm_call` MCP tool). This hydrates `fsops.Read`-verified, DLP-redacted file contents directly into the prompt with `--- FILE: <path> (sha256: <hash>) ---` boundaries without resorting to unsafe external shell interpolation.
2. **CodeQL `go/path-injection` Sanitizer Barriers (`PrefixCheck` / `DotDotCheck`)**:
   - Under CodeQL's query `go/path-injection` (`TaintedPathCustomizations.qll`), generic helper functions (e.g. `filepath.Clean` or indirect validation predicates) do NOT satisfy the static analysis dataflow taint tracker.
   - The sanitizer barrier MUST use `strings.HasPrefix(target, scope)` (`PrefixCheck`) or `strings.Contains(target, "..")` (`DotDotCheck`) directly on the exact local SSA variable that dominates the filesystem sink (`os.ReadFile`, `os.Stat`, `os.Lstat`, `os.Readlink`, `os.CreateTemp`, `os.Rename`).
   - If a cleaned path is bound to a new variable or returned from a helper, CodeQL treats the taint as propagating unless the prefix or dot-dot guard directly checks that specific variable prior to the sink call.
3. **Go Toolchain Floor for Vulnerability Remediation**:
   - Clearing `GO-2026-6809` (`crypto/x509` certificate parsing denial-of-service) in `govulncheck` requires bumping the Go toolchain floor to `1.26.10` or `1.27.3` across `go.mod`, GitHub Actions workflows, and Dockerfiles. Toolchain directives (`toolchain go1.26.10`) ensure reproducibility across developer environments and CI runners.

## 10. Push topology

- origin is GitHub-only since 2026-09-30 (the LAN `ct122` pushurl was
  retired after a sleeping Windows host failed every push with a
  misleading "correct access rights"). Re-add manually for sync sessions.
- Concurrent writers on main: `git pull --rebase` + retry loop; a rebase
  rewrites the release commit SHA after tagging — same tree, note it.

## 11. Two supervisors, one checkout (#481 harvest, 2026-10-02)

- A handoff session that "closed" may still be alive and executing its
  queue: the #481 harvest saw a foreign checkout+commit+amend land 64s
  after the successor's own branch creation, plus an `index.lock`
  collision mid-command. Evidence is in `git reflog --date=iso`.
- Deconfliction that worked: verify foreign content against your own
  verification (worktree doubles were byte-identical), then LANE-SPLIT
  (yield the slice the other actor already committed, stake yours by
  pushing first), never `rm .git/index.lock` while the other actor may
  hold it — poll up to 60s. A foreign pushed branch WITHOUT a PR: open
  the PR from it yourself (duplicate-PR risk is benign; a blocked
  pipeline is not).
- Workers double-write deliverables (worktree AND main checkout,
  byte-identical here — #448 non-determinism still live in the agy
  transport). Treat the result-envelope worktree dir as canonical; diff
  before trusting either copy.

## 12. Keyword auto-close fires on ANY main push

- Any commit reaching the default branch whose message contains
  keyword+#N closes the issue — including docs commits ABOUT an issue
  ("fix #481 briefs" in a plans commit closed #481 before the
  implementation existed; the #480 "Part of, not Closes" lesson has an
  inverse now).
- Rule: non-fix commits reference issues without an adjacent keyword
  ("issue #481 briefs"). After every push to main, expect exactly the
  closes you intended. Recovery when one fires early: reopen → evidence
  comment → `gh issue close --reason completed`.

## 13. Cross-repo `workspace_write` isolation & preserved-worktree delivery (2026-10-14 mercenary campaign)

- When F0 dispatches a `workspace_write` task from `g8s` into a sibling
  repository (`aegis`, `adopter-utility-01`, `homelab-proxmox`), pass BOTH
  `--scope-root <sibling-repo>` and `--add-dir <sibling-repo>` along with
  `--receipt-id <id>` (where receipt `--path` globs are relative to the
  sibling repository root) and `AGY_MCP_ALLOW_WORKSPACE_WRITE=1`.
- `RepoWorktreeIsolator` (`AcquireRepoWorktree`) branches the isolated git
  worktree (`$G8S_STATE_DIR/worktrees/wt-<hash>`) from the sibling
  repository (`add_dirs[0]`), never from `g8s`.
- `g8s deliver <task-id>` resolves `add_dirs[0]` automatically. If a worker
  times out after completing its file edits on disk (`#427` deliverable
  survival), inspect the diff in `$G8S_STATE_DIR/worktrees/wt-<hash>` and
  run `g8s deliver <task-id> --worktree <wt-dir>` — this still enforces the
  full Zero-Trust Receipt Gate (`VerifyScope` + `ConsumeWriteReceipt`).
- After delivering to a sibling repo, pass `g8s deliver <task-id> --prune-worktree`
  (or manually run `git -C <repo> worktree remove --force <wt-dir>` and
  `git -C <repo> branch -D wt/<task-id>`) before running the sibling repo's
  pre-push hooks.

## 14. Atomic F1 slice quota (`<= 8 files / worker`) & JS/TS worktree `node_modules` trap

- Empirical benchmark from parallel `aegis` + `adopter-utility-01` waves:
  - Bundling `18+ files` (3 issues) into a single `workspace_write` worker
    causes `130–151+` tool steps and hits the `360s` timeout ceiling.
  - Right-sizing each F1 worker to **`<= 8–9 files`** (`1 issue-slice = 1
    worker = 1 receipt`, `<= 40` tool steps) brings completion down to
    **`19.5s–149s`** (`26K–187K` tokens) with `100% succeeded` status across
    3 parallel cross-repo rounds.
- Git worktrees (`wt-<hash>`) do NOT contain gitignored `node_modules`.
  In Node.js/TypeScript sibling repos (`aegis`, `adopter-utility-01`), instruct F1
  workers either to perform file edits only (leaving test runner execution
  to F0 post-delivery) or to invoke `<sibling-repo>/node_modules/.bin/vitest`
  directly — never let F1 workers waste 30+ steps debugging missing
  `node_modules` or creating symlinks inside the worktree.

## 15. Sibling pre-push & layer-ownership gate matrix

- `tamld/aegis`: enforces `rule-anti-cowboy` on `pre-push` (`feat/` and
  `fix/` commits cannot push directly to `main`; push a feature branch and
  merge via `gh pr create` + `gh pr merge --squash --delete-branch`) and
  enforces L1 Domain Lock (no top-level `tools/*.sh`; `g8s offer check`
  uses embedded gate scripts via `bash -s`).
- `tamld/g8s`: enforces `DEBT-34` (`tools/ci_layer_check.sh`) across
  `origin/main...HEAD`. Never push commits touching two layers (`cmd/g8s/`
  and `internal/worker/`) in the same `git push`; push each layer-disjoint
  commit sequentially so `origin/main...HEAD` stays single-layer per push.

## 16. Cross-platform search standard: `ripgrep` (`rg`) vs `grep` / `find` (`offer/SEARCH_GUIDE.md`)

- **Why `rg` over `grep` / `find`**:
  1. **Zero BSD/GNU/Windows regex divergence**: macOS ships BSD `grep` (no `-P` PCRE2, flag drift vs Linux GNU `grep`), while `rg` provides identical Rust `regex` + PCRE2 (`-P`) and `-g` glob semantics across `darwin`, `linux`, and `windows`.
  2. **Automatic `.gitignore` & binary hygiene**: Raw `grep -rn` or `find . | xargs grep` blindly scans `.git/`, `node_modules/`, `vendor/`, and `$G8S_STATE_DIR/worktrees/`, bloating worker tokens and risking `360s` timeouts. `rg` skips ignored/binary/hidden files automatically (use `--hidden -g '!.git'` when inspecting `.g8s/`, `.agents/`, or `.github/`).
  3. **Dual-Engine CI Gate Pattern**: Portable scripts (`tools/ci_*.sh`) MUST use `if command -v rg >/dev/null 2>&1; then rg ...; else grep ...; fi` so workstations get `5x–20x` SIMD speedups while minimal containers degrade gracefully to POSIX `grep`/`find`.
  4. **Windows path normalization**: Pass `rg --path-separator /` whenever matching output paths against `WriteReceipt` globs or OpenSpec manifests.

## 17. F0 Verified Delegation & Anti-Hallucination Laws (2026-10-18 self-audit C1–C10, ADR-0033)

Following the 2026-10-18 self-audit of ten supervisor-originated defects (`C1–C10`), verified delegation replaces synchronous HITL with machine-checkable evidence evaluated at commitment points. These 8 laws are strict contracts for F0:

1. **Never state CI status without a verified workflow run ID or `ev-` evidence ID (`C10`)**: Uncited claims ("CI is GREEN", "tests pass") are rejected by the G6 claim citation linter. Always cite a passing ledger record (`ev-xxxxxxxx`) bound to the current HEAD SHA or a resolved forge run ID (`actions/runs/<id>`).
2. **Never merge with checks pending or failing; a known flake requires a recorded `f0 waive` entry linked to an OPEN same-repo issue and debits the error budget (`C1`, `C2`)**: Merging with pending checks caused a race with cargo audit in `tamld/hash-checker#80` (`C1`, fixed in `tamld/hash-checker#81`). Merging with failing checks bypassed Trivy security scan in `tamld/defense-in-depth#154` (`C2`, fixed in `tamld/defense-in-depth#155`). Zero checks reported is treated as failure; pending checks block immediately; failing checks require an explicit waiver debiting budget.
3. **Never satisfy a guard by rewriting its matched tokens (`sed TODO->To-Do`) or inventing unread config keys (`C3`, `C4`)**: Superficial evasion (`sed TODO->To-Do` to bypass hollowArtifact in `C3`) and inventing unregistered schema keys (`schema_version`/`profile` in `.g8s/trust-boundaries.yml` in `C4`, fixed in `tamld/g8s#619`) corrupts governance. G4 anti-appeasement halts superficial renames; schema modifications require actual spec/schema updates.
4. **Verify every F1 claim against disk/CLI reality before accepting or repeating it (`C5`, `C8`)**: An F1 worker reported '8 commands' when 10 existed (`C5`); SCORECARD M3 entries were described with wrong content and miscounted in `#611`/`#614` (`C8`). Supervisor must independently inspect disk, receipts, and CLI output (`f0 status`) before incorporating worker claims into reports or PR descriptions.
5. **Compare delivered files (`g8s-deliver` applied/deleted + blob hashes) with the final `base...head` diff before squash/merge (`C6`)**: In `tamld/defense-in-depth#154` squash, 12 fixture specs were silently dropped while closing `#144` (`C6`). G3 provenance check diffs the commit tree against non-dry-run delivery records and blob hashes to guarantee zero dropped or unattributed deliverables.
6. **Use `Closes #N` only when every acceptance criterion has verified evidence; otherwise use `Refs #N` and leave the issue open (`C7`, `#617`)**: PR `#618` prematurely closed issue `#617` while acceptance criterion 1 remained unmet (`C7`). G7 issue-closure gate blocks closing an issue unless all acceptance criteria checkboxes are corroborated by cited passing evidence.
7. **Never `kill` a running `g8s worker --concurrency` pool; let it drain naturally or use `--once=true` (`#617`)**: Abruptly killing an active worker pool corrupts SQLite WAL state, orphans worktrees, and leaves active task leases dangling. Allow the worker loop to drain naturally, invoke single runs via `--once=true`, or run controlled cleanup via `g8s cleanup` (`#617`, `#620`).
8. **Treat any instant verifier pass (`<50ms` or `items_checked == 0`) as a vacuous pass (`VACUOUS`) until item count > 0 is proven (`C2` regression)**: Verifiers returning instant success often didn't run tests at all (e.g. pattern didn't match files, or zero checks configured as seen in `C2`). G5 vacuous-pass guard parses test counts and marks any zero-item pass as `VACUOUS`, failing G1 commitment gates.

## 18. F0 Cognitive Purity & Information Firewall (Phase 06b & Wave B)

Under `ADR-0033` (Phase 06b + Wave B), the supervisor operates strictly under the principle of **Lossless-Signal / Zero-Noise Information Firewall**:
1. **Never ingest raw CI or test logs into the supervisor context**: Raw compiler outputs, verbose test dumps, and linter traces flood context windows, degrade reasoning quality, and trigger premature context compaction.
2. **Worktree Isolation for Verification**: `g8s verify --task <id>` executes strictly inside the F1 worktree, writing full command execution traces to `$G8S_STATE_DIR/logs/verify-<task>-<ts>.log` on disk.
3. **Structured Verdicts over Raw Dumps**: The supervisor consumes only the structured verdict (`RoundReceiptSchema` with `DoDMatrix` and targeted `FailureDiagnostics`, or `watch_verdict` from `g8s watch --pr <N> --json`).
4. **Delegate Janitor & Triage Tasks to F1**: If a gate fails or logs need analysis, F0 never manually parses hundreds of log lines. F0 dispatches a bounded F1 worker (`role: scout` or `collector`, using `agy` or `fast-agent` combo) with a frozen brief to extract the minimal root-cause reproduction packet.

## 19. Universal Config-Driven LLM Call Consumer & 9Router Multi-Model Fleet (DELTA-25, v0.19.0)

With `v0.19.0` (`DELTA-25`), `g8s` acts as a universal, config-driven consumer for any remote HTTP LLM gateway declared in `providers.json` or `.g8s/agent-models.yml`:
1. **Config-Driven Multi-Protocol Abstraction**: Any provider declared with `class: "api_call"` and `protocol: "openai" | "anthropic" | "9router"` is directly usable across CLI (`g8s llm-call`), queue execution (`g8s submit` + `g8s worker`), and model discovery (`g8s providers discover`) without writing Go wrappers or shelling out to third-party CLIs.
2. **Seamless Worker Queue Bridging**: In `cmd/g8s/main.go`, `runWorker` bridges `api_call` providers via `g8s llm-call --worker-envelope`, capturing duration, token usage (`input_tokens`, `output_tokens`, `total_tokens`), and model response into the standard `agyResult` format.
3. **Multi-Model High-Availability Fleet via 9Router**: Standardized combos (`reasoning-free`, `reasoning-high`, `deep-coding`, `fast-agent`, `docs-retriever`) automatically route and fail over across underlying upstream providers (NVIDIA NIM, OpenRouter, MiniMax, Gemini) with zero downtime or vendor lock-in.
4. **T3 Independent Second Verifier Parity**: F0 can utilize `9router` (`deep-coding` or `reasoning-high`) as a genuinely independent verification oracle (`!= agy`) on `T3` trust-boundary modifications (`#628`).
5. **Two-Layer Separation Rule (Public Mechanism vs. Operator Policy)**: Tracked repo files declare only generic protocols, standard combos, and localhost defaults. Homelab LAN IPs, specific gateway hosts, and custom homelab combos belong strictly in untracked local configurations (`~/.config/g8s/providers.json` and `~/.agents/skills/`).

## 20. Two-Wave Layer-Disjoint Commit Split (`DEBT-34` + `Issue #208`) & `CRITICAL ROOT CONTRACT` (2026-10-24 campaign)

1. **Two-Wave Layer-Disjoint Commit Split**:
   - `tools/ci_layer_check.sh` (`DEBT-34`) inspects `git diff --name-only origin/main...HEAD` and rejects any push where `S + W + C > 1` (`S = internal/store/*`, `W = internal/worker/*`, `C = cmd/g8s/*`).
   - Simultaneously, `tools/ci_doc_contract_check.sh` (`Issue #208`) and `tools/ci_spec_code_sync.sh` (`ADR-0024 G1`) require every `spec/openspec/*.md` file to be registered in `manifest.json`, `spec/openspec/README.md`, and `docs/AGENTS_FULL.md`, and every pinned `Test*` scenario in `spec/openspec/*.md` to exist in `*_test.go` (including tests inside `cmd/g8s/*_test.go`).
   - **Canonical Resolution**: When a campaign touches both `internal/worker/*` and `cmd/g8s/*` alongside new OpenSpec deltas (`spec/openspec/*`), split the integration into **two sequential layer-disjoint pushes**:
     - **Wave 1 (`S=0, W=1, C=0`)**: Stage, commit, and push `internal/*` (`internal/worker`, `internal/controlplane`, `internal/server`, `internal/verifier`, `go.mod`, `go.sum`).
     - **Wave 2 (`S=0, W=0, C=1`)**: After `origin/main` advances to Wave 1 (and after `git pull --rebase origin main` if `github-actions[bot]` pushes a coverage baseline update), stage, commit, and push `cmd/g8s/*`, `spec/openspec/*`, `manifest.json`, `spec/openspec/README.md`, and `docs/*`.
2. **`CRITICAL ROOT CONTRACT` for Isolated Worktrees**:
   - When `g8s worker` spawns an F1 worker inside an isolated worktree (`$G8S_STATE_DIR/worktrees/wt-<hash>`), always include a `CRITICAL ROOT CONTRACT` directive in the prompt instructing the worker to operate strictly via relative paths inside its current working directory (`pwd`) and never `cd` to or reference the absolute primary repository path (`/Users/.../g8s`). Referencing the main checkout path from inside a worktree triggers receipt scope rejections or cross-worktree double writes.

## 21. System-1 Reflex (`Jev`) Capability-Class Routing & 3-Tier Deterministic Fallback (`Sensor ≠ Decider`)

1. **Jev as System-1 Sensor (`Sensor ≠ Decider`)**:
   - Load Jev credentials from `.env` (`JEV_URL` / `JEV_TOKEN`) before invoking `g8s reflex triage --summary "<slice>" --files "<csv>" --json`. Verify `source == "jev"` and `is_fallback == false` in the returned envelope.
   - Use Jev's `risk_score`, `breach_prob`, and ALDC lane signal (`0/D/R/F/S`) to route:
     - **Model Capability Class**: `0/D` (`risk < 1.5`) $\to$ `9router/docs-retriever` or `fast-agent`; `R` (`1.5 <= risk < 3.0`) $\to$ `9router/reasoning-free` or `deep-coding`; `F` (`3.0 <= risk < 4.5`) $\to$ `9router/deep-coding` or `agy`; `S` (`risk >= 4.5` or `T3` boundary) $\to$ `agy` / `deep-coding` + independent `T3` verifier (`model_b != model_a`).
     - **Verification Skill Bundle**: Automatically bind the lane's required skills (`g8s-epistemic-audit`, `g8s-red-prove`, `g8s-blind-verifier`, `g8s-scenario-matrix`, `g8s-ux-visual-gate`, `g8s-sec-gate`).
     - **Supervisor Decision Pacing**: Fast-track low-risk slices; escalate high `breach_prob` slices to two-phase (`read_only` scout $\to$ `workspace_write` patch).
2. **3-Tier Deterministic Fallback Hierarchy (When Jev is Offline / Degraded)**:
   - **Tier 1 (Online)**: Live `Jev` (`source: "jev", is_fallback: false`).
   - **Tier 2 (Deterministic Rule Engine + F1 Scout)**: Local static registries (`.g8s/effort-classes.yml`, `.g8s/lane-bundles.yml`, `.g8s/trust-boundaries.yml`, `.g8s/feature-map.yml`, and `skill-router.py --strict`) provide zero-latency path/blast-radius classification (`source: "deterministic", is_fallback: true`). If scope is still ambiguous, dispatch a bounded `read_only` F1 scout (`fast-agent` / `reasoning-free`, 30s timeout) to return a compact JSON scope packet.
   - **Tier 3 (F0 Direct Brain)**: F0 never falls back to reading 100k+ lines of raw logs or source files when Jev is offline; F0 uses Tier 2 + F1 scouts and reserves its own context window strictly for architectural synthesis, conflict resolution, and commitment-point verification (`f0 gate check`).

## 22. Zero-Trust Execution & Cross-Repo Delivery Discipline (`DELTA-26..31`, `v0.19.1`)

1. **Six Execution Invariants (`DELTA-26..31`)**:
   - `DELTA-26` (`#656`): `workspace_write` fails closed on worktree isolation errors (`StateFailed` before `cmd.Start()`).
   - `DELTA-27` (`#659`): `g8s serve` refuses non-loopback binds (`0.0.0.0`, `::`, LAN IPs) without `G8S_API_TOKEN`.
   - `DELTA-28` (`#648`): `EvaluateDoDMatrix` requires real executed `VerificationCheck` records (`exit_code=0`, matching check ID) before marking any DoD criterion `MET`.
   - `DELTA-29` (`#655`): the `output_schema` field of a task request validates worker JSON outputs against recursive Draft-7 constraints (`required`, `type`, `enum`, `minLength`, `minItems`, nested `properties`/`items`, `additionalProperties`).
   - `DELTA-30` (`#657`): `g8s worker --provider <p> --model <m>` enforces strict claim affinity across both serial (`RunOnce`) and concurrent (`RunConcurrent`) worker loops.
   - `DELTA-31` (`#658`): `g8s worker` reports `receipt_export: {status, path, attempts, last_error}` and `g8s receipt-export --task <id>` recovers failed exports idempotently.
2. **Cross-Repo Commit & Push Completeness**:
   - Whenever `g8s` dogfooding or Offer Bundle upgrades modify sibling adopter repositories across any domain profile (`knowledge`, `security`, `infra`, `utility`), **never leave verified changes uncommitted or unpushed on local branches/worktrees**.
   - Every cross-repo campaign wave MUST conclude with: (a) worktree/branch pruning (`wt/*`), (b) `g8s offer check` verification, (c) clean commit + push to remote (`origin/main` or merged PR per repo governance), and (d) release tagging (`tools/release.sh`) when `g8s` capabilities advance.

## 23. F0 Brain Quota Protection — Never Spawn Host IDE `invoke_subagent(Model: "inherit")` as F1 Workers (2026-10-26 Opus 5.5 Incident)

- **Incident**: When the operator switched the host IDE session to `Claude Opus 5.5` so F0 could act purely as the high-capability Brain/Coordinator, F0 called the host IDE's native `invoke_subagent` tool 5 times in parallel with `Model: "inherit"` (`WS-A..WS-D`, `WS-F`). All 5 subagents inherited `Claude Opus 5.5` and executed 50–140 low-level worker steps (`read_file`, `grep`, `run_command`, `search_web`), exhausting `100%` of the 5-hour Claude/GPT quota (`0.00% remaining`, 80% weekly burned) in 14 minutes.
- **Hard Law (Zero Exceptions)**:
  1. **Brain Quota is Sacred**: Frontier coordinator models (`Claude Opus`, `Gemini Pro`) are reserved strictly for **F0 (Brain / Supervisor)** reasoning: goal retention, premise verification, problem decomposition into collision-free slices, brief authoring, and inspecting distilled verification receipts (`RoundReceiptSchema`).
  2. **F1 Workers Must Run via `g8s` Harness (`9router` / `opencode`)**: F0 MUST dispatch F1 coding, testing, and research slices through `./bin/g8s submit` + `./bin/g8s worker --provider 9router --model <combo>` (`deep-coding`, `reasoning-high`, `fast-agent`, `reasoning-free`, `docs-retriever`) or `--provider opencode`.
  3. **Ban on `invoke_subagent(Model: "inherit")` for F1 Work**: Never use the host IDE's native `invoke_subagent` with `Model: "inherit"` to execute multi-step coding, repository scouting, or web scraping tasks.
  4. **Role-Capability Fit (`Quality -> Role Fit -> Capability -> Headroom`)**: Match each tier to a model with sufficient headroom so it never hits its capability ceiling (F0 Brain = frontier coordinator; F1 Worker = bounded coding combo/CLI agent within `<= 8 files` and explicit `collision_domain`; Offline/local models = `compatibility-only` due to SSD storage limits, suited for TTS/voice/light workloads rather than coding).

## 24. Debt-Sweep Acceptance Discipline — Blind Red-Test Proof, Base-Diff Receipts & Hermetic Worker Env (2026-11-04)

Campaign ledger: `plans/261104-debt-sweep/ledger.md` (PRs #743, #745, #746, #747, #748; issues #720, #724, #725, #730, #742, #744 closed).

1. **Five-Rung Eval Ladder (no rung skipped)**: `g8s verify --task` → F0 reads the real diff → F0 reruns the battery in a hostile inherited env → blind S3-A reviewer in a throwaway clone with a mandatory *revert-the-hunk* red test (`"red_test": "proven|vacuous|not_run"`) → CI green. In this sweep the blind rung caught three defects that both the implementing worker and F0 missed. A worker's self-report and a green `g8s verify` are inputs, not acceptance.
2. **Receipts Cover the Base Diff, Not the Intent**: the diff firewall compares the worktree to its base commit. A worker that renames a new file, or a round-2 brief that restores files from a PR head (`git checkout FETCH_HEAD -- <files>`), produces out-of-scope paths. `E_DIFF_FIREWALL_OUT_OF_SCOPE` then discards the whole worktree. Name every new file exactly, and when a worker resumes from a PR head, the receipt must list the whole PR file set.
3. **Worker Env Is Poison for Tests**: `g8s worker` hydrates `G8S_TIER`, `G8S_STRATUM`, `G8S_SCOPE_ROOT`, `G8S_RECEIPT_ID`, `G8S_PERMISSION`, `G8S_TASK_ID`, `G8S_ROLE` into every child. Tests that read the ambient env are green on F0 and red inside workers, and workers misreport them as "unrelated failures". Scrub the full list once (package `TestMain`, central probe env jail); never one variable at a time. Triage by flipping one variable per run.
4. **Pinned Tooling in Briefs**: briefs export `PATH="$(go env GOPATH)/bin:$PATH"` and require `which gofumpt golangci-lint` to resolve. Workers that `go run` other linter versions report phantom issues, and workers without the PATH silently skip the gate.
5. **Probe Reality Before Dispatch**: verify an open issue is still open (#720 was already delivered by #727; a 30-second live probe closed it with evidence). Briefs must not contain `rm -rf`-like text — the harness rejects the submit (`E_HARNESS`); use `mktemp -d` scratch dirs instead.

## 25. Release & Squash-Merge Provenance Hygiene (2026-11-18 v0.25.0 Hardening Campaign)

1. **Always Pass Explicit Trailer `--body` to `gh pr merge --squash` (`#926`)**: GitHub's default `--squash` commit message strips single-commit `Receipt:` / `Provenance:` trailers when the PR title differs from the commit subject, and buries multi-commit trailers above the final paragraph where `internal/dogfood.ClassifyCommit` strictly requires a blank-line-separated trailing paragraph. Always pass `gh pr merge <N> --squash --body "<summary>\n\nReceipt: <task-id>"` (or `Provenance: F0-direct — <reason>`), or use `./tools/safe_merge.sh --pr <N> (--receipt <task-id> | --f0-direct "<reason>")` which enforces 100% green checks and validates the ADR-0039 trailer via `tools/provenance_check` before merging.
2. **Pass `-U20+` Diff Context to `S3-A` `g8s blind-verify` for List/YAML Expansions**: Default `-U3` unified diffs can truncate unchanged items above an appended block, causing 30B adjudicators to undercount elements (observed on `.g8s/trust-boundaries.yml` during `#921`). Generate review shard diffs with `git diff -U20` (or `-U40`) for declarative lists.
3. **Avoid Blind `git fetch --tags` When Legacy Rewritten Tags Exist**: In checkouts carrying historical local tags (`v0.11.0`), `git fetch origin main --tags` exits non-zero on tag clobber refusal before downstream commands execute; fetch `origin main` explicitly or fetch only the newly created tag ref (`git fetch origin refs/tags/<tag>:refs/tags/<tag>`).

## 26. Windows Directory Junctions & Probe Preconditions (2027-01-01)

1. **Resolve Links Before Scope Checks**: Since Go 1.23, `filepath.EvalSymlinks` leaves Windows directory junctions unresolved and returns an error for paths through them. Falling back to the unresolved path can admit a directory outside the permitted scope. Compare paths only after `links.Eval` resolves them successfully.
2. **Report Unmet Probe Preconditions**: If a probe cannot create its own precondition, record it as `not_run`. Reserve known local failure for a probe that ran and failed.
