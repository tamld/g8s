# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.29.2] - 2027-01-02

### Fixed

- **A worker that lost its lease can no longer write over the next attempt.** Heartbeats, verdicts, exported results and the start of a provider name the lease or the attempt, and the database refuses an old one.
- **Two g8s processes that write at the same moment no longer lose work.** This concerns the signal log when it is rotated, supervisor tasks, metrics, the renewal of receipts, and commits of two supervisors in one worktree.
- **Files that other processes read are replaced as a whole**: results, markers of failed worktrees, `child.pid`. The cleanup checks who a process is before it ends it.
- **A blind reviewer always gets the code.** When two reviewers started at the same moment, `git worktree add` could fail for one of them, and that reviewer worked in an empty directory without a word. The call is now repeated, and a failure stops the run with the reason.
- **A delivery lands as a whole or not at all.** `g8s deliver` writes a plan first. After a crash the next call restores the files, or keeps the delivery when it was already recorded; a later edit by somebody else is never overwritten.
- **`g8s deliver` and `g8s verify` no longer trust what was true a moment ago.** The receipt, the claim, HEAD, the attempt and the files are checked at the moment of the write. `verify` waits up to two minutes for another command in the same checkout.
- **`g8s deliver --prune-worktree` removes only the worktree recorded for the task**, and keeps it when it holds files that were not delivered.
- `g8s deliver` needs the Git directory and the checkout on one drive with hard links. Otherwise it says so before the receipt is used.
- A provider that ends with an error shows the last lines of its error output, with secrets removed.
- A task that is cancelled while its provider starts ends like any cancelled running task.
- **The site is no longer rolled back by a false alarm.** The check after a deploy could call a healthy page broken when the line was slow.

### Changed

- **For contributors: `tools/pre_push.sh --lint` runs every check of CI that needs no Go test, in about two minutes, and lists all failures at once.** Before, it stopped at the first one and did not know five of the checks. CI now fails when a check is missing in the local command. It also works on Windows, where the contract check reported 89 files as missing.

## [0.29.1] - 2027-01-01

### Fixed

- **On Windows, a directory junction no longer leads out of the scope (GHSA-j2qj-2qr2-52p6, medium).** Read, edit and search followed a junction inside the scope to a folder outside. Linux and macOS were not affected.
- **Starting several workers at once no longer fails now and then with "a branch already exists".** When two `git worktree add` calls met, g8s could not remove its own half-made branch before the retry.
- **The documented install command works again.** `curl ... | bash` stopped with an error because the script expected to run from a file.
- **The installers no longer depend on the GitHub API to find the latest version.** It allows few anonymous calls per IP address and could answer 403 on a shared network. It is now only the second choice.
- **The documents name only commands that exist.** Guides and skills listed commands, flags and scripts that were never shipped, for example `verify-ux`, `sec probe` and `--no-sandbox`. CI now checks each documented call against the program.
- **The signature guide works.** It pointed to a 0.1.0 archive and to a signature file that no release has.
- Shell completion no longer offers `--no-sandbox`. No flag turns the sandbox off.

## [0.29.0] - 2026-12-24

### Added

- **`g8s s0 keygen` and `g8s s0 approve`** create the human key for trusted files and sign approvals with it (#1116). The key is encrypted with a passphrase, and both commands need a person at a terminal. `g8s deliver --s0-request` writes what is to be signed. A key made with the older manual snippet has no passphrase and must be rotated.

### Security

- **`g8s deliver` no longer follows links in a worker's worktree (GHSA-j4qj-4wrf-8qgf, medium).** A worker could leave a symbolic link to a file outside the worktree, and `deliver` copied the content of that file into the repository. `deliver` now refuses a link that is part of a delivery. Linux and macOS were affected.
- **`cmd/g8s/s0.go` is a trusted file.** It shows the human what they sign, so a change to it now needs an S0 approval too.

### Fixed

- **A busy host no longer refuses opencode workers by mistake.** `opencode debug agents` sometimes answers before it has loaded the agents. g8s now reads the list up to three times when it is empty or lacks the agent; every other answer is still final.
- **Tests no longer write to the developer's own g8s state** (#1120). Local test runs added invented rows to the event files that the scorecard and routing read. Contributors who ran the tests outside CI may have such rows.

## [0.28.0] - 2026-12-23

0.27.2 was tagged on a commit outside `main`, so the release gate stopped it and no files were published. Its changes ship here for the first time.

### Security

Three advisories are fixed. They affect every version up to and including 0.27.1. Upgrade if you run `codex`, `opencode`, `commandcode`, `cursor`, `qwen` or `agy` as workers.

- **Workers inherited the operator's MCP servers (GHSA-r5gr-frqp-7r22, critical).** A worker CLI loaded MCP servers from the operator's and the repository's config and could use them with the operator's credentials. `opencode run` could also execute in the operator's background service, outside the attempt. Workers now get a disposable home with filtered config, `opencode` always runs with `--standalone`, and an attempt that would still load MCP servers is refused with `E_MCP_EXPOSED`.
- **Built-in commands inherited the provider's sandbox (GHSA-f39x-533p-7x9r, high).** `read_only` opencode workers ran the `build` agent, and codex writers used the operator's `sandbox_mode`. Both permissions are now set explicitly and checked before the provider starts.
- **Prompts passed through `cmd.exe` on Windows (GHSA-gv67-vv42-p6w3, high).** An npm `.cmd` shim cut a prompt at the first newline and interpreted `&`, `|` and `%NAME%`. g8s now starts the program behind the shim, or refuses with `E_ARGV_UNSAFE_SHIM`.

- **Repositories could run commands through Claude Code hooks (part of GHSA-r5gr-frqp-7r22).** A `claude` worker executed hooks from `.claude/settings.json` in its worktree. Project settings are no longer loaded.

See [CLI agent containment](docs/security/containment-matrix.md#cli-agent-containment).

### Breaking

- A `read_only` task for a custom CLI is refused unless its provider entry has `"enforcement": "in-process"`. Before, nothing enforced the permission.
- `opencode` writers have no shell. Name your own agent in the provider's `args` to change that.
- Providers whose config declares MCP servers are refused. `"allow_mcp": true` accepts the exposure.
- `blind-verify` requires `--provider`.
- `reflex verify` reports `jev_risk_score` in place of `quality`, and uses exit codes 0 to 3 (#1072).
- An invalid providers file stops `llm-call`. Before, it was ignored.

### Added

- **`g8s quota`** shows the used share of each subscription window and answers whether a job may start (#1070). It includes the usage of workers.
- **Quota-aware routing**: `submit --route auto` skips a provider at or above `route_quota_ceiling_pct` (default 90), or one that refused work because of a plan limit. The refusal ends as `E_PROVIDER_QUOTA`, and the task waits until the limit resets (#1070).
- **Supervisor policy**: rules in a JSON file for providers, models, roles, effort, reviewer independence and quota, checked on every dispatch path (#1092). See [policy.md](docs/user-guide/policy.md).
- **`g8s swarm verify`** checks one item per call with several verifiers. `g8s converge --records` combines saved results (#1091).
- **`g8s outcome`** records verified results and tells an unclear packet from a model that cannot do the job (#1073).
- `llm-call` streams long answers and can restrict the TLS issuers of a provider (#1090).
- `--effort` reaches codex, opencode and commandcode, and custom templates through `{effort}` (#1069).
- `worker_context` replaces the repository's agent instructions with a short charter in read-only worktrees (#1076).
- `coordinator mesh` lists its operations and input schemas, and names the field that failed (#1089).

### Fixed

- A write by a read-only `agy` attempt in your checkout is detected (#1107). Set `G8S_SHARED_TREE_WRITES=report` if other processes edit the same checkout.
- The plan-limit message of current codex versions is recognised. It uses a typographic apostrophe.
- An empty answer is no longer a success, and the provider's exit code is stored (#1099).
- `submit` never uses another provider's default model (#1088).
- `submit` and `worker` read the same providers file (#1075, #776).
- A failed `git worktree add` leaves no branch behind, and Windows path limits are reported early (#1068).
- Git-ignored files written by a read-only attempt are reported, and no longer fail it with thousands of entries (#1071).
- `reflex` tries the next key after 401 or 403 (#1074).
- `orchestrate` leaves its worktree before removing it, so the removal works on Windows.
- `ai_lint.sh` and `brief_lint.sh` checked no files on Windows and passed.

### Changed

- The site deployment runs in the `production` environment, which accepts only `main` (#1018).
- Go 1.26.12 (GO-2026-7052).

## [0.27.2] - 2026-11-28

### Added

- **Compliance Mode 1/2 readiness (#971)**: capability-probed sandbox preflight + degraded-sandbox opt-in gate (submit `--allow-degraded-sandbox` persists `request_json`; worker flag + `G8S_ALLOW_DEGRADED_SANDBOX=1`; policy gate refuses `E_SANDBOX_DEGRADED_NOT_ALLOWED` unless both ends opt in); doctor renders `SandboxCapability` + Mode1/Mode2 readiness matrix; f0 scorecard gains `axes.compliance_vs_quality` (lane ledger, cohort metrics, escape rate by lane, sandbox enforcement — sub-probes degrade explicitly); tools/dogfood_burnin verification harness (14 stable invariants over the cohort metrics, N-run pass criterion, JSON report CI-gateable, live probe 3/3 invariant-clean).
- **Context Authority Firewall PR-2/PR-3 (#977)**: tool-tier authority sink guards + `internal/provenance` ProvenanceClass labels wired into ContextPacket + `.g8s/authority-sinks.yml` registry with reality tests; provenance consumption at the receipt-grant sink — `MayDriveSink` deterministic gate (unestablished-origin contexts escalate to HITL with `E_EXTERNAL_CONTENT_DRIVE_FORBIDDEN`; registry statuses consumed fail-closed); V8 corpus scenario verified flipped to hard-refusal by PR-2 (no `t.Skip` remains).
- **Post-goreleaser artifact validation gate (#1022)**: `tools/artifact_validate.sh` (expected-archive set equality from .goreleaser.yaml, SHA-256 re-verification of every checksums.txt entry, embedded-version binding via `go version -m`, native binary execution check; typed `[E_*]` failures) — draft-gate-flip boundary in release.yml (goreleaser `--draft` → validate → `gh release edit --draft=false`); tamper E2E verified fail-closed; dist-validation workflow runs the gate against a real snapshot on every PR.
- **Installer artifact assertions + production deploy rollback (#1023)**: typed fail-closed checks before verify-before-unpack ordering (`E_INSTALL_MISSING_ARTIFACT` / `E_INSTALL_CHECKSUM_MISMATCH` / `E_INSTALL_NO_HASHER` / `E_INSTALL_BINARY_NOT_EXECUTABLE`; 18/18 fixture tests); Cloudflare REST-API rollback to the previous production deployment on bounded smoke-probe failure (wrangler 4.x has no pages rollback command — verified), always fails the job loudly.

### Fixed

- **Batch1 blind-audit concurrency/ctx cluster (#986, 6/6)**:
  - A-3 `agyHandle.Wait` concurrent-call deadlock + data race → single wait goroutine + single-flight receipt epilogue (#1048; measured: divergent waiter errors/receipts pre-fix).
  - A-6 ctx discipline → `StartTaskContext`/`ExecutionSignalContext` + busy-retry-wrapped transitions (#1043) with legacy shims (zero signature ripple), 15 worker production sites + interface + stub (#1046), memory/cmd/supervisor test tails (#1051/#1050/#1049), `Deprecated:` markers restored (#pending-markers-PR).
  - A-7 Pool git subprocesses outside the mutex + per-taskID single-flight + 60s timeout bounds on all git helpers (#1045; red probes: wedged git blocked other Acquires 3.37s; 4× worktree-add stampede).
  - A-12 CancelTask/RejectResult/RequestEdit/RequeueResult wrapped in `withBusyRetry` (#1043; red: external `BEGIN IMMEDIATE` broke all four).
  - A-13 spawn-deadline group kill + timer release (#1047; red behavioral: a forked grandchild SURVIVED the deadline pre-fix; Windows-oracle catch folded in).
  - A-14 agy Setpgid at spawn + `killProcessTree` on Cancel with direct-kill fallback (#1048; red: orphaned grandchild held the stdout pipe so `cmd.Wait` blocked indefinitely after Cancel — the FanOut doc violation).
- **Red Cell mediums (#986)**: refusal-loop park after 3 consecutive claim refusals (measured 1916 claim/refuse cycles/s under rotating task IDs; concurrent-park dead-code branch restored to the documented #987/#999 intent); E_* code derivation head-anchored (model-controlled reasons can no longer seal spoofed codes; neutral `E_WORKER_FAILURE_CODE_MISSING` fallback; validator requires full-token codes); inline/fenced `{}` no longer satisfies the contract-presence check (suspect-fast-completion flag restored).
- **Signal-file stale-handle detection (#984 residual, A-5/C-10)**: cross-process rotation race closed (#1034).
- **doctor TDD-trap checker order-dependence (#1041)**: methods for receiver types declared in alphabetically-later files were silently lost (30+ Store methods; false-positive generator) — two-pass symbol registration; real-world probe returns zero fabricated findings.

### Changed

- `actions/setup-go` 7.0.0 → 7.1.0 (#1031).
- Secret scanning + SAST unconditioned on every lane; skills/.g8s route build-lane (#1030/#1020).
- Release workflow ancestry gate (`git merge-base --is-ancestor`) (#1029); site-deploy restricted to main + schedule (#1027); gofumpt fail-closed via pinned tool (#1026).

## [0.27.1] - 2026-11-21

### Fixed

- **Envelope honesty invariant (#988)**: every `ok=false` attempt envelope mechanically carries `{code, error}` (sealFailureEnvelope + exported ValidateResultEnvelope invariant + single funnel over all 19 FinishAttempt sites; spawn path typed `E_PROVIDER_EXEC_FAILED`/`E_PROVIDER_SPAWN_FAILED`) — the measured silent ok=false violation (3x on the 9router lane) is structurally closed.
- **Suspect-fast-completion flag (#989)**: attempt envelopes flag implausible completions keyed on declared work (contract-declared prompts lacking the contract block; duration only qualifies, flag-never-fail); wired into worker-completion telemetry + model-outcome ledger (routing-eval dataset).
- **Dogfood provenance trailer parsing (#926)**: ClassifyCommit selects the bottom-most paragraph carrying a receipt/provenance key (squash-merge bodies place trailers mid-body with a Closes footer last — 67.5% unclassified misparse-era, 40.34% post-fix on the enforced window; recorded waiver for v0.27.1, burn-down as trailer-carrying commits land); coverage-ratchet bot commits carry a Provenance trailer.

### Changed

- Mesh-parity + DAST-probe clients perform the MCP initialize handshake (#976 follow-through).


## [0.27.0] - 2026-11-21

### Added

- **TRUST Compliance Wave (issues #972–#989, blind-audit-driven)**:
  - `CAPABILITY_DETECTED` trust-gate status (#974): policy-contract capability without a live adversarial probe no longer reports ENFORCED at the per-gate level; non-compensatory verdict vetoes on it; benchmark upgrades G1 only on live as-001 pass.
  - MCP protocol conformance (#976): JSON-RPC notifications produce no response line; `tools/list`/`tools/call` gated behind `initialize` with typed -32002; conforming-client updates (sa-008 DAST probe, coordinator-mesh parity); spec pin updated to the handshake happy-path test.
  - Claim refusal API (#987): `controlplane.RefuseClaim` releases claims back to QUEUED with attempt restore, `task_claim_refused` audit event, and `$.not_before` deferral; `worker.ErrWorkerCwdNotGitRepo` (`E_WORKER_CWD_NOT_GIT_REPO`) refuses ephemeral read-only attempts pre-consume — isolation-incapable pollers can no longer burn attempts on tasks they cannot honor; drain CLI handles refusals as claim-skips.
  - S0 custody runbook (`docs/security/s0-custody-runbook.md`) and Context Authority Firewall threat model with source-to-sink map (#975/#977 PR-1).
  - Policy epoch & revocation consistency audit (`docs/audits/policy-epoch-revocation-audit.md`, #978): five divergent revocation rules documented, charter-enforcement gap classified with red-test proposals.

### Changed

- **Bounded operations (#981)**: PipeTee scanner buffer sized to the capture budget with reader-side `CloseWithError` (Go 1.27 io.Pipe semantics probed) — >64KB stdout lines no longer deadlock the child; fsops Read/Edit/ApplyBatchEdits 64MiB stat-guards (`ErrFileTooLarge`); deliverable digest 512MiB cap; contextpack read-guard aligned to the collect budget; `g8s select`/`edit --batch` 64MiB stdin/file caps.
- **Uniform secret scrubbing (#985)**: agy AND claude provider spawns route through `scrubProviderEnv` (ambient secrets no longer inherited); scrub vocabulary covers `*_URL`/`*_URI`/`*_DSN` shapes (DATABASE_URL, REDIS_URL, SLACK_WEBHOOK_URL, SENTRY_DSN, NETRC); offline adapter-contract suite structurally asserts scrubbing for all 7 CLI adapters.
- **CI supply-chain hardening (#983)**: syft/wrangler/goreleaser/golangci-lint/govulncheck pinned to exact versions with SHA-256 verification (`ci_fetch` fail-closed); 18 jobs timeout-bounded; workflow permissions narrowed to least privilege (release jobs read-only, dogfood PR runs read-only with dedicated notify job, quality ratchet split); new static gate `tools/ci_workflow_supply_check.sh` wired into quality.
- **Trust assurance honesty (#974)**: gate statuses distinguish policy-contract capability from adversarially-verified enforcement; benchmark counts CAPABILITY_DETECTED distinctly and upgrades only on live probe pass.

### Fixed

- **Cross-process S0 nonce replay race (#972)**: `FileS0NonceStore.CheckAndConsume` holds a cross-process file lock (5s fail-closed budget, windows-runner hardened) across read-check-commit — concurrent coordinators sharing a state dir can no longer consume the same approval; nil NonceStore on real Tier-B application denies with `E_TRUST_ROOT_S0_NONCE_STORE_REQUIRED`.
- **Deliver TOCTOU (#973)**: the Trust Root gate returns the per-file content snapshot it hashed; staging writes from that snapshot — applied bytes are by construction the S0-approved bytes; snapshot-missing rels refuse with `E_TRUST_ROOT_DIGEST_MISMATCH` before any rename.
- **Protected-path case-variant bypass (#979)**: `.git`/`.g8s` write denial folds case on case-insensitive filesystems (deny-side; grant-side deliberately case-sensitive).
- **Stale-pid orphan kills (#980)**: `reapOrphans`/layer-1 sweep verify a spawn-time identity record (child.run.json: pid + owner + start times, per-platform probes) before any SIGKILL; `child.pid` retired at attempt end per its documented lifecycle.
- **Zombie-session reap (#982)**: transactional liveness re-verification before removal; dirty worktrees get full evidence capture (diff + porcelain + verbatim untracked + recovery notes) instead of blind `os.RemoveAll`; capture failure refuses removal.
- **Ledger durability (#984 slice 1)**: receipts.db `synchronous(FULL)`; telemetry flush retains acknowledged events on persist failure (bounded overflow outbox + idempotent replay + failure metrics); retention period enforced on every tick.
- **Claims checker accounting (#986 part 1)**: `in_unbound` state reset per claim — scorecard bound/unbound counts no longer corrupted by one unbound entry.


## [0.26.0] - 2026-11-20

### Added

- **ADR-0042 Verifiable Zero-Trust Execution & Evolution Infrastructure (`#944`)**:
  - Ratified `TRUST-G1..G6`, Trust Root strictly outside LLM inference, the non-compensatory security veto rule, and the Tier A (bounded autonomous) / Tier B (`S0` Human TCB) evolution split ([`docs/decisions/0042-verifiable-zero-trust-evolution-infrastructure.md`](docs/decisions/0042-verifiable-zero-trust-evolution-infrastructure.md)).
- **Dedicated `S0` Human Ed25519 Key Custody & Live `deliver` Verification (`#953`, `#956`, `#964`)**:
  - Added `internal/signing/s0_keys.go` (`s0-human.pub`, disjoint F0/S0 key verification), `internal/harness/trust_root.go` (`FileS0NonceStore` single-use replay guard, 24h TTL / 5m clock-skew checks, real SHA-256 diff and checks digest binding), wired live into `cmd/g8s/deliver.go` with adversarial E2E coverage (`cmd/g8s/deliver_trust_root_test.go`).
- **Unforgeable `sandbox.EnforcementProof`, OS Outbound Socket Isolation & Hostile-Worker E2E (`#957`, `#965`)**:
  - Sealed `sandbox.EnforcementProof` inside `internal/sandbox/policy_contract.go` so external callers cannot spoof `NetworkEnforced`, wired macOS Seatbelt `(deny network-outbound)` and Linux `bwrap --unshare-net` (`probeBwrapNet()`), reported honest `windows_job_object` posture, added `s0-human.key` to `SensitiveDenySpec`, and added real-OS hostile-worker E2E tests (`internal/sandbox/hostile_worker_e2e_test.go`).
- **Non-Compensatory Per-OS `TRUST Assurance Status` Telemetry (`#959`, `#967`)**:
  - Added `g8s.trust-assurance/v1` across `internal/doctor/trust_assurance.go`, `cmd/g8s/doctor.go`, `tools/assurance_benchmark.sh` (`--verify-binary-commit`, `--require-binary-match`, `--require-clean-vcs`), `Quality Gate` (Linux/Windows), and pre-publish multi-OS binary verification in `.github/workflows/release.yml`.
- **Provider Transport Split, Async Cancel & Offline Conformance (`#950`, `#951`)**:
  - Split `ProcessTransport` vs. `RequestTransport`, added async HTTP SSE streaming and `Handle.Cancel()`, enforced `agent-models.v2` capability gates, and added offline 8-CLI + HTTP adapter conformance tests.
- **Process, Provenance & CI Hardening (`#954`, `#955`, `#962`, `#963`)**:
  - Added pure-Go `tools/provenance_check`, `tools/safe_merge.sh`, and local `tools/pre_push.sh` parity checks.
  - Wired `docs-lane` CI aggregators (`Crash-Survival Gate`, `Windows E2E Gate`) and PR-scoped `.github/workflows/block-bypass.yml` while deduplicating Windows test/lint runs.

### Changed

- **Live `EvolutionGuard` & Universal `PASS`/`FAIL` `PromotionGate` Wiring (`#953`, `#958`, `#966`)**:
  - Wired `TRUST-G6` token, wall-clock, retry, and anti-oscillation caps into `internal/supervisor/evaluation_loop.go`, `internal/autopilot`, and `cmd/g8s/llm_call.go`; wired universal `PASS`/`FAIL` `PromotionGate` (`ProposeKnowledgeArtifact`, `VerifyAndPromoteArtifact`, `RevokeAndRollbackArtifact`, `VerifyPromotionGateContract`) into `internal/memory`, `cmd/g8s/memory.go`, and `cmd/g8s/f0_scorecard.go`.
- **Human-First `README.md` Progressive Disclosure (`#960`, `#968`)**:
  - Condensed `README.md` for human readers with collapsible sections while preserving 100% of CI, platform matrix, MCP tool parity, quantitative claims, and auto-synced tree contracts.

### Fixed

- **Unified NUL `-z` Diff Firewall, Strict Sandbox CLI & ToS Hygiene (`#945`, `#946`, `#947`, `#948`)**:
  - Removed `.g8s` exemption from `VerifyWorktreeDiffScope`, enforced `.gitignore` delta and fail-closed `read_only`, wired `--require-kernel-sandbox`, narrowed env allowlists, hardened `scripts/install.sh` (`darwin_all`, fail-closed checksum and optional Cosign verification), and enforced vendor-neutral Layer 1/Layer 2 separation across tracked public files.
- **POSIX `SIGKILL` Orphan Recovery, WAL Fencing & Runtime-Proven Claims (`#949`, `#952`)**:
  - Automated POSIX orphan process sweeping, hardened single-host multi-coordinator SQLite WAL `deliver` fencing, added runtime `--test-report` binding to `tools/claims_check.sh`, and synced release `manifest.json` metadata.
- **Release Clean-Tree Check Guard**:
  - Updated `tools/release.sh` to ignore untracked local workspace scratch files via `git status --porcelain -uno`.

### Verification

- **Multi-OS CI, AppSec & Assurance**:
  - Zero-CGO `go test ./...`, `-race` detector suite, `golangci-lint` (`0` issues), Semgrep (`0` findings), `gitleaks` (`0` leaks), `g8s eval run --category self-audit` (`5/5`), `g8s eval run --category assurance` (`5/5`, `TRUST-G1..G6` non-compensatory), `claims_check.sh` (`59/59`), `ci_doc_contract_check.sh` (`19/19`), and `ci_surface_inventory.sh` (`0` stale/broken/orphan).

## [0.25.0] - 2026-11-18

### Added

- **3-OS Kernel Subprocess Sandboxing, Secret Scrubbing & Escape Suite (`DELTA-49`, `#918`, `#928`)**:
  - Added `internal/sandbox` enforcing OS-native process isolation (`kernel_enforced` macOS XNU `sandbox-exec` Seatbelt profiles, Linux `bwrap` / Landlock LSM with `runtime.LockOSThread` and `Pdeathsig`, Windows Win32 `JobObject` with `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` + `TerminateProcess` and `CREATE_SUSPENDED` pre-execution `ResumeProcessThreads` attachment eliminating post-`Start` TOCTOU escapes), `ScrubEnv` stripping ambient secrets (`OPENAI_API_KEY`, `ANTHROPIC_API_KEY`, `GITHUB_TOKEN`, `GH_TOKEN`, `AWS_*`, `G8S_API_TOKEN`, `SSH_AUTH_SOCK`, etc.) across `internal/worker` and `internal/provider`, and a cross-platform 3-OS escape test suite.
- **Ed25519 Cryptographic Receipts/Charters & `0600`/`0700` State Hygiene (`#919`, `#927`)**:
  - Added pure-Go Ed25519 F0 authority key management in `internal/signing` (`f0-signing.key`/`f0-signing.pub` at `0600`), domain-separated `rc1:<ceiling>:ed25519:v1:` `WriteReceipt`s with immutable monotone expiry ceilings, `ed25519:v1:` `StratumCharter`s and signed stratum tokens, and fail-closed `0700` directory / `0600` SQLite+WAL+SHM permission enforcement in `internal/pathutil`.
- **Offline Reproducible Assurance Benchmark & 3-OS Containment Matrix (`#922`, `#931`)**:
  - Added `CategoryAssurance` (`as-001`..`as-005`) in `internal/harness/probe`, portable `jq`-only `tools/assurance_benchmark.sh` wired into Linux & Windows Quality CI, and [`docs/security/containment-matrix.md`](docs/security/containment-matrix.md) documenting verified 3-OS enforcement boundaries and caveats; expanded `docs/claims.yml` to `59/59` bound claims.

### Changed

- **Runtime-Proven Feature Audit, 14 Trust Boundaries & `Lane S` Auto-Escalation (`#921`, `#930`)**:
  - Promoted `g8s feature audit --test-report` to `19/19 RUNTIME_PROVEN` in `.github/workflows/quality.yml`, expanded `.g8s/trust-boundaries.yml` & `DefaultTrustBoundaries` to 14 disk-verified security patterns guarded by `tools/ci_doc_contract_check.sh` Check `[18/18]`, auto-escalated `premise-check` & `enforce-conformance` on `Lane S` `workspace_write` submissions (with audited `--override-reason`), and bound `blind-verify` & `reach` CLI commands in `.g8s/feature-map.yml`.
- **SSoT Documentation, Adapter-Neutral Supervisor Charter (`v4.5.2`) & Citation Fixes**:
  - Updated `skills/g8s-supervisor` (`v4.5.2`), `skills/manifest.json`, `AGENTS.md`, `docs/AGENTS_FULL.md`, `README.md`, `README.vi.md`, `offer/README.md`, and `spec/openspec/48-*` for symmetric F0 coordinator neutrality, accurate `DELTA-26..31` / `DELTA-48..49` references, and squash-merge trailer discipline.

### Fixed

- **Fail-Closed Verification, `SUPERVISOR_ACCEPTED` Deliver Gate & Git Rename Firewall (`#916`, `#917`, `#924`, `#925`)**:
  - Enforced full validated map checking and `test_gate` fallback in `ReviewReceipt` / `RealReviewer`, fail-closed `StdoutEnvelopeVerifier`, hard `docs`/`test` verifier classes, mandatory `SUPERVISOR_ACCEPTED` check prior to `g8s deliver` (with audited `--allow-unverified-override` + `--override-reason`), default `BaseSHA` divergence CAS lock + per-workspace `lockfile.TryLock`, and NUL-delimited `git status --porcelain -z` rename/copy firewall.
- **De-Theatered 3-OS Crash-Survival E2E & Live `os_sandbox` Doctor Probe (`#920`, `#929`)**:
  - Replaced theatrical `golden-loop.yml` stubs with real `tools/faultworker` E2E tests (`SIGKILL` crash + stale-lease reclaim, grandchild timeout tree kill, `rc=0` error-envelope rejection, and concurrent `deliver` CAS races) across Ubuntu, macOS, and Windows in `.github/workflows/crash-survival.yml` & `nightly.yml`, plus live `os_sandbox` probing in `g8s doctor --json`.

### Verification

- **Full Quality, Security & Assurance Pass**:
  - Zero-CGO `go test ./...`, `CGO_ENABLED=1 go test -race ./internal/...`, `gitleaks` (`0 leaks`), `ci_surface_inventory.sh` (`STALE-CLAIM=0 BROKEN-WIRE=0 ORPHAN=0`), `ci_doc_contract_check.sh` (`18/18`), `g8s eval run --category self-audit` (`5/5`), and `g8s eval run --category assurance` (`5/5`).

## [0.24.0] - 2026-11-15

### Added

- **Declarative Model Adoption & Adapter-Neutral Control Plane (`DELTA-48`, `#902`, `#904`)**:
  - Onboarded Gemini 4 Element Series (`gemini-4-hydrogen-{low,medium,high,xhigh}`, `gemini-4-argon-{low,medium,high}`, `gemini-4-carbon-{low,medium,high}`, and `gemini-pro-orchestrator*` with `effort_style: none`), `.g8s/agent-models.yml` `catalog_version: 3` lifecycle fields (`status`, `replacement`, `sunset_at`), `config.ResolveProviderDefaultModel`, `g8s providers eval-combos` & `g8s doctor` deprecated-model advisories, and explicit adapter-neutral governance treating `agy` symmetrically alongside `9router`, `opencode`, `codex`, `claude`, and `cursor`.
- **Catalog Profile Timeout Inheritance (`#894`)**:
  - `g8s submit` inherits `.g8s/agent-models.yml` profile timeouts on explicit `(--provider, --model)` triples when `--profile` and `--timeout` are omitted, with advisory envelope warnings when explicit-provider `workspace_write` tasks fall back to `<=240s` effort-derived timeouts.
- **Declarative Gate Opt-In (`#906`)**:
  - `G8S_PREMISE_CHECK` / `settings.premise_check` and `G8S_ENFORCE_CONFORMANCE` / `settings.enforce_conformance` opt-in support in `g8s submit`.
- **Mechanized Verification Skill SSoT (`#893`, `#905`, `#908`)**:
  - `gate_command` and `args_syntax` contracts across `skills/manifest.json` and `.g8s/verifier-classes.yml`, enforced by `tools/ci_doc_contract_check.sh` Check `[14/17]` & `[17/17]`; `DELTA-44` OpenSpec tombstone (`#907`).

### Changed

- **Zero Hardcoded `gemini-3.8-*` Defaults (`#906`)**:
  - Replaced legacy `gemini-3.8-*` literals across `cmd/g8s`, `internal/initwiz`, `internal/completion`, `internal/controlplane`, `internal/conv`, and `internal/harness/probe` with declarative catalog/manifest resolution; refreshed architecture, SOP, provider, and Vietnamese documentation (`#907`).

### Fixed

- **Verifier Scope-Root Registry Fallback & Dynamic MCP Version (`#905`, `#908`)**:
  - `g8s verify` loads `.g8s/verifier-classes.yml` from the task's `scope_root`/worktree when invoked outside the repo root; `g8s mcp` stamps `Version` dynamically via `mcp.WithVersion(Version)`; `claim check` registered in `internal/cli/registry.go`.
- **Manifest Immutability & Probe Error DLP (`#906`)**:
  - `ResolveProviderDefaultModel` copies `ModelEntry` by value instead of mutating caller manifests in-place; `g8s providers evaluate` redacts RFC1918 LAN IPs (`<redacted-lan-ip>`) via `routing.SanitizeScorecardError`.
- **Release Script Packaging Sync (`#907`)**:
  - `tools/release.sh` now updates `packaging/winget/manifest.yaml`, `packaging/chocolatey/g8s.nuspec`, and promotes `CHANGELOG.md` `[Unreleased]` sections atomically.

### Verification

- **D-01 Red Cell Audit & D-02 Self-Audit Probes**:
  - Independent adversarial surface audit completed across `README.md`, CLI `--help`, and `offer/`; `g8s eval run --category self-audit` passed `5/5` (`sa-001`..`sa-005`, score `1.0`).

## [0.23.0] - 2026-11-08

### Added

- **Mesh Fence Enforcement (`ADR-0038`, `#780`, `#801`, `#805`, `#806`, `#807`, `#809`)**:
  - Claim-bound receipt projection with validate/clip/renew, `fsops` pre-mutation gate, and lease-aligned TTL; `submit` relaxes timeout-vs-TTL only for claim-bound receipts with heartbeat renewal.
  - Claim-aware fail-closed harvest firewall on the worker layer (`LoadClaimFence`, `E_CLAIM_FENCE_OUT_OF_SCOPE` / `E_CLAIM_FENCE_STALE`, stale-claim fail-fast before dispatch); `verify` and `receipt-export` surface fence verdicts per the `#658` recovery pattern.
  - Red-test matrix R1–R4+R7 (claim scope, expired lease, cross-claim write, receipt∩claim intersection, stale-after-revision bump) plus `fsops` symlink-canonical fix for macOS `/var` ↔ `/private/var` scope resolution; R5 external-CLI detection and conformance probe **P9** `claim_fence_external_cli` (dispatch-required; P7/P8 ids taken by existing probes).
- **RT-MESH v1.1 A1–A5 (`DELTA-46`, `#754`, `#800`, `#803`, `#814`)**:
  - A1–A3 (`#800`): cumulative ack watermark (prefix acked per peer), per-recipient flow window (`FLOW_WINDOW_FULL`), durable retry budget (`PEER_DEGRADED` + cool-off; capacity refusals consume attempts; ACK resets retry state).
  - A4–A5 (`#803`): ping/pong keepalive (flow window, pending caps, and retry budget exempt; durable across reopen), screen-state gate (`ready|modal|busy`; `accepted` ≠ `surfaced` inbox ordering).
  - AM2 ACKed-message prune with dedup tombstones (`#760`); spec 46 verification gap closure (`#778`).
- **D-09 REFLEX-CYCLE (`#714`, `#718`, `#733`, `#783`, `#784`, `#790`, `#794`, `#797`, `#781`, `#798`)**:
  - S1: gate-outcome history ledger + default worker completion → scorecard row (`#718`, `#783`, `#784`).
  - S2: `ProcessReflectionReceipt` schema + evidence-ref-or-reject judge (`#733`, `#790`).
  - S3: autopilot stage-2 — receipt-derived work-packet submitter via control-plane queue (`#794`).
  - S4: prune-law gate + nightly reflection cycle + 3-cycle tombstone (`#797`).
  - S5 / CLOCK: mechanized `ci_surface_inventory.sh` and release pre-tag surface-inventory gate with bounded CLI provider probes (`#781`, `#798`).
- **Provenance Honesty Ledger (`ADR-0039`, `#813`)**:
  - `Receipt:` and `Provenance: F0-direct — <reason>` commit trailers, `internal/dogfood` classification + ratio ledger, weekly CI ratio step (`tools/dogfood_provenance`) with `<=30%` unclassified budget after the convention window and `>=70%` receipt-backed target for substantive Go/CI changes.
- **Gates & Operator Hygiene (stage 3)**:
  - `g8s doctor` binary-vs-HEAD staleness check via `debug.ReadBuildInfo` vs `git rev-parse HEAD` (`#812` ref, commit `3cbd263`).
- **CLI & Routing**:
  - `submit --profile` dispatch presets from `.g8s/agent-models.yml` (`#747`); workspace-write opt-in surface (`#731`); parse-time timeout validation + three-clock cross-check + submit scope warning (`#727`).
  - Jev v2 Wave 1–2: `ProcessReflectionReceipt` judge integration, joint `route_target`, retry backoff, and noul memory gate (`#733`, `#736`).
  - Fail-loud `read_only` enforcement for external platform CLI providers (`#777`).
- **9router Catalog Ground Truth (`#786`)**: align registry combos with probed reality (2026-11-07 audit).
- **Product Site (`#735`, `#741`, `#775`, `#768`–`#770`)**: g8s Steel & Signal product page, Aegis covenant page with Canvas2D hero, INSPECT-hardened composed sections and banned-tell cleanup.

### Changed

- **g8s Reform Quick-Wins (`#787`, `#791`–`#796`)**:
  - Registry refresh (`#795`): model exemplars, DELTA-25 status sync, `catalog_version: 2`, tombstone stubs for 12 missing ADR numbers.
  - `docs/cli-reference.md` brought current (+14 commands) with help-vs-reference CI parity (`#796`).
- **OpenSpec & Roadmap**: promote DELTA-46 to APPLIED with review evidence (`#767`); v0.22.x interop debt wave and plan status rows (`#759`); supervisor debt-sweep closeout + hard lesson 24 (`#749`).

### Fixed

- **Diff Firewall Fail-Loud (reform I1, `#793`)**: typed `E_*_UNVERIFIABLE` replaces silent skips when claim-aware or diff scope cannot be verified.
- **Manifest Release Ground Truth (reform I3, `#792`)**: repair `latest_release` to 0.22.0; `tools/ci_version_sync_check.sh` validates commit SHA and date alignment.
- **Worker & Control Plane**:
  - JobObject grandchild PID-set matching + race-scaled test budgets (`#802`).
  - MCP retention-prune parity: freeze shared clock to kill ±1s cutoff-drift flake (`#811`, `#810`).
  - Actionable isolation-failure hint when cwd is not a git repository (`#728`); workspace-write rejection hint names `--allow-workspace-write` (`#746`); probe `sa-008` hermetic against inherited `G8S_RECEIPT_ID` + bounded MCP stdio reads (`#745`).
  - Scorecard-filtered routing candidates computed once per `Route()` (`#743`); injectable ancestor PIDs for ghost-detection tests (`#763`).
- **Docs hygiene**: strip local machine paths from research citations (`#737`); research 29 file citations as code-text for link integrity (`#739`).

### CI

- **Coverage ratchet monotonicity (reform I2, `#791`)**: commit baseline only when average coverage rises above it.
- **Version-sync concurrency + Windows E2E docs-lane job gate (`#799`)**: `cancel-in-progress` on version-sync workflow; docs-lane gate on Windows runners.
- **Pre-push audit (`#808`)**: missing `golangci-lint` fails loud (was warn+skip); wire link-integrity into the local suite; honest header naming CI-only gates (gitleaks, govulncheck, CodeQL, coverage ratchet, D-09 reflection).
- **Windows gate assertion (`#785`)**: JSON-escape ledger path in envelope assertions for backslash filepaths.
- **Ambient delegation env scrub** in `cmd/g8s` and package `TestMain` hooks (`#744`, `#748`, `#764`, `#765`, `#774`).

### Docs

- **Research**: reform review top-10 findings + structural reforms inventory (`#788`); Aegis/g8s product-site research (`#734`, `#740`).
- **Worker**: running-task cancellation acknowledgement + post-`StartTask` test (`#779`).
- **Mesh trail hygiene (`#814`, `#756` item 2)**: protocol status, kind registry, seq reconciliation, ledger-format corrections.

Known gaps: harness `ok=false` without evidence plus failed-worktree reap (`#812`, fix in flight); RT-MESH v1.1 live interop drill + peer co-sign pending (`#756`).

## [0.22.0] - 2026-11-01

### Added

- **Multi-Coordinator Native Interop Ledger & RT-MESH v1 (`DELTA-46`, `#699`, `#700`, `#702`)**:
  - Added `internal/mesh` SQLite WAL shared ledger (`g8s coordinator mesh` & MCP `g8s_coordinator_mesh`) supporting 10 equal-peer operations (`register`, `quota-publish`, `send`, `inbox`, `ack`, `claim`, `release`, `accept`, `snapshot`, `wait`).
  - Enforced typed idempotent message delivery (`UNIQUE message_id` + payload digest echo), advisory CAS task claims with 300s TTL and monotonic `context_revision` fencing, bounded `wait` long-polling, and 2-tier quota self-reporting (`observed` vs `unknown`).
  - Added a whitespace-only layer-gate exemption in `tools/ci_layer_check.sh` (`#702`; CI-gate change, not a mesh protocol amendment — numbering collision noted in #756).
- **Reach Layer — Read-Only Platform Data Acquisition (`DELTA-47`, [ADR-0037](docs/decisions/0037-reach-layer.md), `#704`, `#706`, `#710`, `#712`, `#713`, `#716`)**:
  - **S1 Core (`#710`)**: In-code `channel → action → []backend` registry (`internal/reach/registry.go`, `chain.go`) with ordered fallback dispatch classifying transient failures (`fallback`) vs bad requests (`terminal`), nil-safe `Orderer`/`Recorder` seams, and `g8s reach read <url>` / `g8s reach <channel> read --url <url>` emitting a versioned JSON envelope with `url`, `fetched_at`, `body_sha256`, and attempt trail.
  - **S2 Health & Owned-Paths Ledgers (`#713`)**: Persistent `HealthLedger` (`reach_backend_health.json`, override `G8S_REACH_HEALTH_PATH`) with 300s fallback demotion cooldown and automatic healthy-first backend reordering, plus `OwnedPaths` deletion ledger (`reach_owned_paths.json`, override `G8S_REACH_OWNED_PATHS_PATH`) enforcing registered-only cleanup and `os.Lstat` symlink refusal.
  - **S3 Context Broker `WorldSnippets` & Vault Promotion (`#716`)**: Added `WorldSnippets` (`world_snippets`) to `ContextPacket` via file-backed `WorldSnippetsFromFile` (`G8S_WORLD_SNIPPETS_PATH`, 512-char rune-safe clamp, cap 5, 4096-char drop order `RecentOutcomes → WorldSnippets → VaultNotes → SomPhase`), and `PromoteReachArtifact` in `internal/vault/reach_promote.go` enforcing non-empty `ReceiptHash`, credential scrubbing to `[REDACTED]`, `Status=PROPOSED` default, and idempotent `reach:<body_sha256>` IDs.
  - **S4 Machine-Artifact Research Citations (`#712`)**: Added `reach.ValidateReachCitation` and `ParseReachCiteMarker` (`internal/reach/artifact.go`) wired into `CheckDoRFloorForLane` (`reach_citation_valid`) on lanes `F/R/S` to reject malformed, unverified, or stale (`>7d`) `reach-cite:` markers while preserving legacy unmarked prose passthrough.
- **CI/CD Depth Wave & OWASP Agentic Security Red-Team Suites (`#701`, `#707`, `#709`)**:
  - Wired full-history `gitleaks` secret scanning into Quality Gate (`#707`, `#709`), upgraded `.github/workflows/nightly.yml` with `-race` and bounded fuzzing (`-fuzztime 10s`), added `stdlib testing/quick` property-based suites (`scope`, `sanitize`, `envelope`), and added OWASP Agentic/LLM red-test suites (`poisoning_red_test.go` `ASI08`, `model_substitution_red_test.go` `LLM04/06`, `rogue_tool_red_test.go` `ASI02/04`).
- **Coordinator Cognitive Intake, JIT Baton-Passing & Aegis Verification Guards (`#684`–`#697`)**:
  - Added `g8s coordinator <intake|mastery>`, `g8s memory distill`, AST tier reading (`g8s read --tier skel|sig|full`), atomic batch editing (`g8s edit --batch`), and `g8s fleet gc`.
  - Added JIT Baton-Passing & Canonical Toolbox footers (`[jit:toolbox:*]` / `[jit:baton:*]`), RRF Hybrid Recall, Jev L3 Memory Promotion Gate, and H2 Semantic Rule Re-Awakening.
  - Ported Aegis `PlanDiffVerifier`, `TestAssertionGuard`, Sudden-Death `CrashAutopsy`, ROI Pruning, and `TrajectoryMonitor`.

### Fixed

- **Worktree `--add-dir` Confinement & Dogfooding Hardening**:
  - Rewrote `req.AddDirs` in `worker.Supervisor.RunOnce` to point to the isolated worktree (`wt`) before building `childArgv` so CLI workers (`agy`) never mutate the primary checkout directly.
  - Skipped false `[jit:baton:IMPASSE]` and model scorecard failure recording when `g8s verify` evaluates `unregistered` (`read_only` / `supplied_text`) tasks.
  - Redacted RFC1918 private LAN IPv4 addresses (`<lan-ip>`) in `internal/routing/scorecard.go`, auto-injected the `file:` fence contract in `g8s llm-call --apply-files`, and added an actionable remediation hint for `9router` `cu/*` HTTP 400 `AgentService` errors.
  - Split `internal/worker/worker.go`, `internal/verifier/verifier.go`, `internal/controlplane/store.go`, and `cmd/g8s/main.go` into cohesive domain files all strictly under 800–950 LOC.

## [0.21.0] - 2026-10-27

### Added

- **Universal CLI Agent Adapter Suite & Dual-Path Cursor Integration (`DELTA-39..44`, `#672`, `#683`)**:
  - Added first-class CLI worker adapters for `opencode`, `commandcode`, `qwen`, `codex`, and `cursor` (`CursorProvider` in `internal/provider/cli_agents.go` supporting both Cursor Cloud REST `/v0/models` discovery via `CURSOR_API_KEY` and local `cursor-agent` headless execution, alongside `9router` `cu/*` Auto Bucket & Named Frontier models in `.g8s/agent-models.yml`).
  - Implemented `internal/worker/diff_firewall.go` (`DELTA-39`) to snapshot worktree state before CLI agent execution and fail closed if any modified/untracked file escapes `WriteReceipt.AllowedPaths` (`E_OUT_OF_SCOPE_MUTATION`).
  - Enforced fail-closed detection of silent CLI agent `[API Error:` exit-0 failures and automatic pruning of failed-attempt worktrees (`#678`).
- **Spec-Kit v2 (`@v0.21`), 8 Living Domain Specs & 40-Repo Crucible Rollout (`#679`, `#682`)**:
  - Consolidated architectural specifications into 8 MECE living domain specs under `spec/domains/01-control-plane` through `08-offer-and-spec-kit` with reciprocal `domain_href` links in `.g8s/feature-map.yml`.
  - Updated `g8s offer init` and `offer/templates/feature-map.yml` to scaffold `.g8s/feature-map.yml` v2 with `inherits_spec_kit: "g8s/offer/profiles/<profile>@v0.21"` and validated across 40/40 production repositories (20 public + 20 private).
- **Generative CLI Surface Contract v2, Unified Telemetry Bus & 5-Axis Kaizen Scorecard (`DELTA-45`, `#677`, `#678`, `#680`)**:
  - Introduced `internal/cli/registry.go` (`CanonicalCommandContracts`, `ScanMarkdownCLIInvocations`) driving generative `g8s help` output and blocking unbound markdown CLI claims (`E_UNBOUND_CLI_CLAIM`).
  - Added `g8s scorecard [status|audit|kaizen] [--json]` and `g8s f0 <gate check|status> [--json]` (`cmd/g8s/f0_scorecard.go`), bridging `worker`, `verify`, `deliver`, and `reflex` outcomes into the 5-Axis Kaizen Engine (`F1/F2 Worker Yield`, `WriteReceipt Tightness`, `Tool/MCP Friction Index`, `Skill-vs-Skill Cross-Audit`, `Jev L1-vs-L3 Calibration`).
- **Transactional Enterprise Access-Audit Log & Capability-Scoped Skill/MCP Hydration (`#441`, `DELTA-34/35`)**:
  - Implemented transactional `access_audit` persistence in `internal/controlplane/access_audit.go` with automatic bearer/API key redaction (`sanitizeAuditDetail`) and exposed `g8s audit list [--actor] [--action] [--subject] [--since] [--limit] [--json]` (`cmd/g8s/audit.go`), promoting Enterprise Access-Audit Log to `PROVEN` in `docs/ENTERPRISE_LEDGER.md`.
  - Added `internal/harness/hydration.go` (`ResolveCapabilityHydration`) to inject role- and permission-scoped `G8S_STRATUM`, `G8S_RECOMMENDED_SKILLS`, and `G8S_MCP_TOOLS_ALLOWED` into F1/F2 worker environments (`read_only` strictly excludes `g8s_edit`).
- **Orthogonal Stratum Federation & Pure-Go Context Compressor (`ADR-0035`, `DELTA-33..38`, `#671`, `#673`)**:
  - Added `g8s charter` CLI (`S0..S3 + O-Plane` epoch-fenced charter store), `g8s context-pack` (pure-Go AST + 0/1 Knapsack context compressor with precomputed BM25F scoring `#681`), `g8s qa-report` (6-stage AI QA pipeline), and `DeviceLeasePool`.

### Security & Verification

- **Gate 7 (Red Cell D-01) & Gate 8 (Self-Audit Probes D-02)**:
  - Fixed command option injection in Git invocations (`#675`) and Windows 4KB pipe buffer deadlock in `cmd/g8s/f0_scorecard_test.go`.
  - `g8s eval run --category self-audit --json` passed `5/5` probes (`sa-001` refusal-echo, `sa-002` worktree-discard, `sa-003` sanitizer-fidelity, `sa-004` receipt-bypass, `sa-005` f2-recursive-containment; score `1.0`).

## [0.20.0] - 2026-10-24

### Added

- Bounded Verify-and-Repair Agentic Loop (`DELTA-32`):
  - Added `--max-turns <1..5>` (env `G8S_MAX_TURNS`) and `--verify-cmd <cmd>` (env `G8S_VERIFY_CMD`) to `g8s llm-call` (`cmd/g8s/llm_call.go`) so `9router` and `api_call` workers can apply fenced `file:` blocks, run mechanical verification inside `scopeRoot`, and self-repair across up to `K` turns when verification fails.
- Adaptive Effort Timeout Scaling (`DELTA-32`):
  - Updated `g8s submit` (`cmd/g8s/submit.go`) to scale default worker timeout by resolved effort (`low`=`45s`, `medium`=`90s`, `high`/`xhigh`/`max`=`240s`) when `--timeout` is not explicitly specified.
- Controlled `F1 -> F2` Subtask Containment (`DELTA-32`):
  - Enforced `ADR-0032` containment depth (`depth <= 2`, rejecting `F2 -> F3+` subtask chains) and parent `add_dirs` scope jail validation on `g8s submit --parent-task-id <id>`.
- Cross-Repository Fleet Hygiene Gate (`DELTA-32`):
  - Added `g8s fleet status [--dir <workspace>] [--require-clean] [--json]` (`cmd/g8s/fleet.go`) to audit all git repositories in the workspace for uncommitted files, unpushed commits, orphan worktrees, extra branches, and release tags.
- Monotonic `Jev` Gate-Lane & Effort Routing (`DELTA-32`):
  - Extended `internal/routing/jev_assist.go` and `internal/routing/router.go` with `SuggestedLane` (`0/D/R/F/S`) and `SuggestedEffort` (`low..xhigh`) governed by `EnforceMonotonicLane` and `EnforceMonotonicEffort` (allowing semantic risk upgrades while blocking downgrades of deterministic P0 trust-boundary requirements).
  - Fixed `providerCriteria` in `internal/routing/jev_assist.go` to declare each provider's served models so `9router` combos (`fast-agent`, `deep-coding`, `reasoning-high`, `reasoning-free`) pass `(provider, model)` pair validation under `G8S_ROUTER_MODE=jev_assisted`.

## [0.19.1] - 2026-10-24

### Added

- Worker Provider & Model Claim Affinity (`DELTA-27`, #657):
  - Enforced `--provider` and `--model` filter matching in `controlplane.ClaimNextQueuedTask` and `worker.Supervisor.RunOnce` / `RunConcurrent` so pinned tasks are never silently claimed by mismatched workers and filtered workers only claim compatible tasks.
- Receipt Export Visibility & Idempotent Recovery CLI (`DELTA-28`, #658):
  - Added structured `receipt_export: {status, path, attempts, last_error}` status to `g8s worker` JSON output envelopes and introduced `g8s receipt-export --task <id> [--state-dir <dir>] [--json]` for idempotent recovery of failed disk receipt exports without re-running tasks.
- OpenSpec Deltas `26`–`31` & Supervisor Charter `v4.4.0`:
  - Registered `spec/openspec/26-worker-write-isolation-fail-closed.md` through `31-mechanical-dod-check-binding.md` across `manifest.json`, `spec/openspec/README.md`, and `docs/AGENTS_FULL.md`.
  - Updated `skills/g8s-supervisor` (`v4.4.0`, Lessons #20–#22) with Two-Wave Layer-Disjoint Commit Split (`DEBT-34` + `Issue #208`), Jev (`Sensor ≠ Decider`) capability-class routing + 3-tier deterministic fallback, and aligned `skills/g8s-*` frontmatter domains with the 18 MECE domains of `skill-router.py`.

### Fixed

- Fail-Closed Worker Write Isolation (`DELTA-26`, #656):
  - Fixed `internal/worker/worker.go` (`RunOnce` & `runSingleTask`) so any `workspace_write` task whose worktree isolation fails (`isolator == nil`, empty path, or error) aborts before `cmd.Start()` and transitions directly to `StateFailed` without mutating the primary checkout.
- Worker Output Schema Draft-7 Validation (`DELTA-29`, #659):
  - Implemented recursive JSON Schema Draft-7 validation (`validateOutputAgainstSchema`) in `internal/worker/worker.go` enforcing `required`, `type`, `enum`, `minLength`, `minItems`, nested `properties`/`items`, and `additionalProperties: false`; invalid or non-JSON worker outputs now transition tasks to `StateFailed` (`SCHEMA_VALIDATION_ERROR`).
- Non-Loopback HTTP Bind Auth Guard (`DELTA-30`, #655):
  - Hardened `internal/server/config.go` (`ResolveServerRuntimeConfig` / `ValidateBindAuthConfig`) to refuse starting `g8s serve` on non-loopback addresses (`0.0.0.0`, `::`, LAN IPs, hostnames) unless `G8S_API_TOKEN` is configured, and normalized trailing slashes on base URLs.
- Mechanical DoD Check Binding (`DELTA-31`, #648):
  - Hardened `EvaluateDoDMatrix` (`internal/verifier/verifier.go`) and `g8s verify` (`cmd/g8s/verify.go`) so DoD criteria require real executed `VerificationCheck` records (`exit_code=0`, non-vacuous command output, and matching check ID or explicit criterion binding) instead of trusting worker prose or bare status tokens.

## [0.19.0] - 2026-10-22

### Added

- Declarative End-to-End Feature Map & Blast-Radius Routing (#649):
  - 14-node Single-Responsibility Feature Map (`.g8s/feature-map.yml`), `internal/featuremap` DAG parser/validator, `g8s feature verify|list|inspect` CLI commands, `offer/templates/feature-map.yml`, and `tools/ci_feature_map_sync.sh` CI gate enforcing zero package orphans and acyclic `blast_radius` routing.
- 3-Layer Anonymous / Blind Verification Loop (#650):
  - Layer 1 Out-of-Worktree Holdout Execution (`g8s verify --holdout-dir <dir> --feature <id>`) running hidden acceptance suites outside F1 worktrees across transitive blast-radius consumers.
  - Layer 2 Double-Blind Review Packet (`internal/verifier/blind_packet.go`, `g8s verify --blind-packet`) stripping worker identity, self-reported claims, and rationale prose.
  - Layer 3 Seeded Mutant Canary (`internal/verifier/canary.go`, `g8s verify --canary-mutant`) injecting synthetic mutations into target files and failing closed (`CanaryCaught == false`) when test suites are vacuous.
- Verification Skills Suite & Offer Bundle Integration (#651):
  - Packaged 6 verification skills (`g8s-blind-verifier`, `g8s-red-prove`, `g8s-scenario-matrix`, `g8s-ux-visual-gate`, `g8s-sec-gate`, `g8s-epistemic-audit`) in `skills/`, registered in `skills/manifest.json` and `.g8s/verifier-classes.yml`, and documented in `offer/README.md` & `offer/ONBOARDING.md`.
- Utility-Profile Deep Vertical Phase 2 Dogfooding (#652):
  - Applied `.g8s/feature-map.yml`, out-of-worktree holdout suites, and seeded mutant canary checks across all 5 utility-profile adopter features (`5/5 PASS`, `100%` canary catch rate) recorded in `offer/SCORECARD.md`.
- Universal Config-Driven LLM Call Consumer & Multi-Model Integration (`DELTA-25`, `ADR-0034`):
  - Direct synchronous CLI execution via `g8s llm-call` with multi-protocol support (`openai`, `anthropic`, `9router`) and zero-config `cliproxyapi` (`http://127.0.0.1:8317/v1` / `$CLIPROXYAPI_URL`), `default_model` resolution chain (`--model` -> `entry.DefaultModel` -> `entry.Models[0].ID`), reasoning effort, token limits, secret-sanitized outputs, write-receipt guarded file block application (`--apply-files`), and ready-to-use `offer/templates/providers.example.json`.
  - Worker queue execution bridge wiring `api_call` providers to `g8s llm-call --worker-envelope` in `cmd/g8s/main.go`, enabling full durable queue dispatch (`g8s submit --provider 9router --model reasoning-free` + `g8s worker --once`) with automatic upstream failover, token accounting, and `agyResult` supervisor collection.
  - Live model discovery via `g8s providers discover [--provider <name>] [--json]` querying `/v1/models` across configured `api_call` gateways.
  - Standardized SWE combo catalog for `9router` (`reasoning-free`, `reasoning-high`, `deep-coding`, `fast-agent`, `docs-retriever`) and prefix wildcards (`nvidia/*`, `openrouter/*`, `cc/*`, `cx/*`) in `.g8s/agent-models.yml`.
  - Protocol compatibility fix in `internal/provider/openai.go` (#636): added `"stream": false`, removed `"timeout"` from HTTP request body in favor of `context.WithTimeout`, and normalized reasoning effort levels.
  - Unified single MIT License across repository (#638), retiring dual-license disclaimers.
  - Multi-line package doc sync in `tools/ci_structure_sync.sh` and zero-stale manifest path guard in `tools/ci_doc_contract_check.sh`.
  - Scrubbed homelab/LAN coupling, enforcing Two-Layer Separation Rule (public repo mechanism vs. local untracked operator policy).
  - F0 Cognitive Purity & Information Firewall (`ADR-0033` Phase 06b + Wave B): F0 operates strictly as Brain (reasoning, brief authoring, consuming `RoundReceiptSchema` and `f0` gate verdicts), completely isolated from raw CI/test logs and operational janitor tasks, which are delegated to F1 workers (`agy` and `9router` combos).

### Fixed

- Mechanical `EvaluateDoDMatrix` Verification & Provider-Agnostic `f0 verify-t3` (#648):
  - Fixed worker self-report trust hole in `internal/verifier/verifier.go` so `Status == "MET"` requires `checksOK == true` and mechanically verified evidence (`IsMechanicallyVerifiedEvidence`).
  - Wired `WireDefaultT3Options`, `defaultT3ProviderRunner`, `defaultT3EvalProbeRunner`, multi-provider failover chain, blind diff sanitization (`sanitizeT3Diff`), and `providers.json` auto-discovery in `tools/f0/verifier_t3.go`.
- Worker `tool_policy_evidence` Propagation in `submit -> worker -> get` (#653):
  - Propagated `ToolPolicy` in `internal/worker/worker.go` (`taskRequest` & `buildArgv`), wired `dispatch.SetupToolPolicyNoneWorkspace` and `dispatch.ExtractToolPolicyEvidence` into `Supervisor.RunOnce` / `Supervisor.collect`, and exposed structured `tool_policy_evidence` (plus `offered_count`, `denied_count`, `invoked_count`, `provider`, `model`) in `g8s get` task results.

## [0.18.0] - 2026-10-21

### Added

- F0 Verified Delegation & Symmetric Zero-Trust Control Plane (`ADR-0033`, `DELTA-24`, Epic #620, #621–#630): append-only hash-chained evidence ledger (`f0 run`, `f0 status`), signed operator mandates (`f0 mandate issue|show|check`) with action tier classification (`T0`–`T4`), merge/commit gates `G0`–`G7` (`f0 gate check`), pre-tool & stop hooks (`f0 hook pre-tool|stop`), portable ground-truth PR bundles (`<!-- f0:bundle:v1 -->`, `TreeSHA` equivalence, declarative `.g8s/f0.yml` parsers), `G4` gate-appeasement detector (#625), `G7` per-criterion issue-closure gate (#626), `T2` merge executor with post-merge verification (#627), `T3` independent worktree second verifier (#628), error-budget circuit breaker (`f0 breaker`, #629), and pluggable read-only auditor + session digest (`f0 digest`, #630).
- Lossless-Signal / Zero-Noise Information Firewall (`Slice 06b-1`): `g8s verify --task <id>` executes in the F1 worktree, persists raw command logs to `$G8S_STATE_DIR/logs/verify-<task>-<ts>.log`, guards against vacuous `0`-test runs, and emits `RoundReceiptSchema` (`DoDMatrix`, `FailureDiagnostics`). `g8s watch --pr <num> [--repo <owner/repo>]` blocks until PR checks reach a terminal state.
- Runtime `--tool-policy none` & `supplied_text` Permission Profile (#616): `g8s submit --tool-policy none` and `supplied_text` strip workspace/tool flags (`--add-dir`, `--workspace`), inject runtime tool-denial boundaries, and emit `tool_policy_evidence` in attempt results.

### Fixed

- Unicode & Vietnamese Diacritic Hotfix/Refactor Detection (#615): `internal/lane` (`isHotfixSummary`, `isRefactor`) matches Unicode word boundaries and folded ASCII equivalents alongside ASCII zero-allocation fast paths.
- Concurrent Worker Pool Worktree & Branch Cleanup (#617): `Pool.Close()` and `poolIsolation.Cleanup()` prune session pool worktrees (`worktrees/pool-*`) and `sess/worker-*` branches on exit.
- Telemetry Preflight Eligibility Filter & Pattern Lowercasing (#633, #632): `QueryTopPatterns` filters `occurrences >= 2` and non-empty `preventive_rule` in SQL before `LIMIT`, with defense-in-depth in `RenderPreflightContext` and hoisted lowercasing in `GetRelevantPatterns`.

## [0.17.0] - 2026-10-16

### Added

- Native Cross-Platform Agent I/O (`DELTA-23`, #591, #593): pure-Go `internal/search` (`g8s search` replacing `rg`/`grep`/`find`) and `internal/fsops` (`g8s read --lines M:N` with SHA-256 digest, `g8s edit --old --new [--if-sha256]` atomic compare-and-swap editor preserving CRLF/LF, and `--select` / `g8s select` zero-dependency JSON dot-path extractor replacing `jq`) with full parity across CLI, MCP (`g8s_search`, `g8s_read`, `g8s_edit`), and HTTP (`/api/v1/fs/search`, `/api/v1/fs/read`, `/api/v1/fs/edit`).
- F0 / F1 / F2 Recursive Subagent Containment (`ADR-0032`, #587, #593): F1 workers automatically propagate `G8S_TIER=F1`, `G8S_RECEIPT_ID`, and `G8S_SCOPE_ROOT` to child processes and F2 subagents, enforcing `WriteReceipt.AllowedPaths` in-process on every file mutation and audited by probe `sa-005` (`f2-recursive-containment`).
- Cross-Repo Offer Bundle Rollout & Delivery v2 (#442, #567, #569): completed Wave 1–4 rollout across 5 adopter repositories spanning all 4 domain profiles (`knowledge`, `security`, `infra`, `utility`) with 13 Mode-3 return packets (`RepoWorktreeIsolator` for cross-repo `add_dirs[0]` worktree branching, `g8s deliver --worktree --prune-worktree` with worker-deleted file propagation, `g8s offer init --gates-only`, embedded gate fallback, polyglot `ci_spec_code_sync.sh`, and non-Go `docs/README.md` taxonomy verification in `ci_structure_sync.sh`).
- Domain-Driven Design & OpenSpec `DELTA-01..23` Standardization: segregated `controlplane.Store` into 6 consumer-focused repository interfaces (`internal/controlplane/interfaces.go`), bridged `internal/analyzer` (`DELTA-07`) with `internal/codeintel` (`DELTA-20`) (`internal/codeintel/analyzer_bridge.go`), completed all 23 OpenSpec specifications (`DELTA-01..23`) with `0` grandfathered scenario warnings, and bound 100% of quantitative claims (`50/50 bound, 0 unbound`) in `docs/claims.yml`.

### Fixed

- Security DLP & Sanitizer Hardening (#574, #586, #590): masked `KeyUsed` (`key_used`) in `internal/reflex` so `g8s reflex triage --json` never emits plaintext API keys (#586); escaped SQLite DSN paths to prevent connection-string parameter injection (#574); preserved unquoted Python credential-parser call and subscript expressions during prompt sanitization (#590).
- Worker Telemetry, Ghost Cleanup & Quality Ladder Integrity (#566, #570, #575, #588): reported wall-clock elapsed time alongside `provider_duration_seconds` and summed `step_update.usage` on partial streams (#575); fixed subshell ancestor PID skip and pruned stale `.heartbeat/agy/*.json` files during `g8s cleanup` (#588); enforced `--out` path confinement on `g8s ladder advance` and provider-less baked-name model resolution (#566, #570).
- Telemetry Nil-Tx & Router Cost-Rank Regressions: fixed nil `*sql.Tx` dereference in `TelemetryEngine.DistillFailure` / `DistillBatch`, resolved `"mini"` substring collision against `"gemini"` models in `modelCostRank`, fixed staged-code bypass in `tools/ci_lane_detect.sh`, and resolved Windows 4 KB anonymous pipe deadlock in `cmd/g8s/main_test.go`.

## [0.16.0] - 2026-10-07

### Added

- Effort manifest + agent-models.v1 catalog loader (#556): `internal/config` loads per-model effort metadata (style, supported_efforts, default_effort, mandatory) from `.g8s/agent-models.yml` — provider-neutral, fail-open on a missing catalog.
- Effort dispatch adapter + `submit --effort` knob (#557): requested→applied translation per catalog style (named pass-through / nearest-supported with tie→lower / toggle / budget / baked-name), typed hard-refuse when a mandatory provider is asked for `none`, parse-time validation (default medium).
- Effort-class registry + sibling classes (#558/#562): `.g8s/effort-classes.yml` maps task write-scope paths to class effort defaults — first match by priority wins, unregistered fails open to medium (registry glob semantics for nested paths are reworked in v0.17, #570).
- Token telemetry + submit wiring (#558/#559): agy usage capture and payload fields `effort_requested` / `effort_applied` / `effort_class` / `effort_budget_tokens` / `effort_mismatch` / `effort_override` for per-class cost aggregation.
- Signal-based effort resolution, pass-3 (#564/#565): declared signals (blast radius, LOC estimate) demote path-class defaults — matrix v1.1 rule: blast=low declares low at any LOC.
- Quality ladder machinery + CLI (#561): rung lineage with `g8s ladder status|advance|gauges`, policy thresholds, HITL evidence packets (`--out`).
- Ladder diagnosis dispatch + ground-truth fixes (#563): diagnosis rungs generate their own prompts (never synthesized), re-do rungs require a prompt, `Timeout` carries the payload timeout instead of a request hash.
- User documentation: `docs/user-guide/effort.md` (knob, signals, baked-name ownership/realignment, telemetry, ladder) + cli-reference rows (d30605c).

### Fixed

- Baked-name realignment fires end-to-end (#568): a four-link shadowing chain (family-vs-variant catalog ids, style-less manifest entries shadowing the catalog, the manifest's 3.7 entry shadowing the 3.8 default, and provider-less submits refusing the baked question) left mismatched `(model, effort)` combos reaching the worker CLI — `invalid model selection` — and every class below `high` was undeliverable on the default model. The catalog declares the three observed agy variants; the manifest can no longer shadow the catalog; provider-less submits decide from the model id. Verified live: docs-scope dispatch realigned flash-high→flash-low at low effort and completed (task 5c44b300).
- Ladder integrity + gauges hardening (red-cell findings, #570): EvaluateNextRung refuses double-advance and non-continuous histories; evidence packets validate required fields; evidence `WriteToFile` refuses path escapes; gauges reject backwards token counters, dedup HITL events per root task, and never leak unfiltered events into filtered totals.
- Patrol residue (#570/G2): VERSIONING.md cadence + milestone rows current at v0.15.0; cosign sample and CLI banner samples updated (ef4b103).

### Measured (self-measuring release, #548 standard — every number cites its task)

Live v0.16 gate wave on the default provider (gemini-3.8-flash family, token totals from final worker usage events):

| dispatch | recorded class / effort | total tokens | thinking tokens | task |
|---|---|---|---|---|
| red-cell R1 | unregistered / high (override) | 376,645 | 53,759 | 53be18bf |
| red-cell R2 | unregistered / high (override) | 396,269 | 52,304 | 95e52eef |
| red-cell R3 | unregistered / high (override) | 492,478 | 45,244 | 885a9abd |
| red-cell R4 | unregistered / high (override) | 946,509 | 64,259 | 057bde25 |
| residue G2 | unregistered / low (signal-demoted, realigned flash-low) | 79,127 | 0 | 5c44b300 |
| claims G3 | unregistered / low (signal-demoted, realigned flash-low) | 304,182 | 0 | dfe71e88 |

low-tier dispatches ran zero thinking tokens (2/2) at 4–12x lower total cost than the high tier. The full evidence row and its caveats live on #570.

## [0.15.0] - 2026-10-05

### Added
- Lessons pipeline — the self-maturity organ (SCORECARD S-9, #519/#545/#546): `g8s lesson create|verify|list` runs fail-closed machine checks against the live telemetry DB (citation resolution with payload snapshot matching, no-self-review class separation, dedup by cited-ID-set hash, per-round budget, smuggled-recommendation-verb rejection) and appends to the append-only ledger `docs/lessons/ledger.jsonl` only on pass — a fabricated citation is refused and writes nothing (proven live in the RT-I round: the hostile case left the ledger empty; the real round-R1 lesson cites the verifier_verdict event). Recommendations are always tagged LLM opinions and never auto-apply — ratification stays with the operator (the ratified one-way-gate design, plans/261004-wave-i-lessons-rails/brainstorm.md).
- Agent-models catalog v1 (`.g8s/agent-models.yml`, #550/#552): 8 providers / 29 current models with per-model effort_style (named/budget/baked-name/toggle), supported_efforts on the 7-level ladder, default_effort and mandatory flags — research-verified against official docs 2026-10-04; the versioned seed for the provider manifest.
- Real-Jev measurement (SCORECARD S-4, #543/#518): the first M3 benchmark against the live TypeSafe API (jev-1.13.0, 14 fixtures, 0 transport errors) — acceptance 100% with a provider-bound catalog, +263–298ms/route, ~600–700 tokens/route, placement_differs 85.7%, provider bias recorded; Jev stays optional (deterministic default-on).

### Fixed
- The Jev-assist client now speaks the real TypeSafe SystemOne protocol (#543): choice questions require `criteria` as a name→description map and a typed discriminator (the typeless reason question was unrepresentable — no free-text answer type exists); the client had never once succeeded against the live endpoint before this fix. Token usage surfaced on routing decisions.
- Claims-integrity for the release surface (#547/#548/#549): the claims registry grew 10 → 44 with every claim carrying either a test binding or an exact demo command; `claims_check.sh` now FAILS any claim that cannot point at its proof; 33 stale doc statements corrected (user-guide flags matched to source, offer bundle and vendored skill refreshed to the v0.14 surface) and 10 ambiguous headlines sharpened to measurable rewrites.
- Worktree delivery contract: receipt-scoped writes survive worktree release even when they land on gitignored paths (#551 — a completion path that only checked `git status` silently reaped worktrees whose deliverables lived under `.g8s/`).

## [0.14.0] - 2026-10-03

### Added
- Event-driven supervision surface (#481): terminal task transitions append one JSONL line to `<state_dir>/signals/tasks.jsonl` and `g8s watch --failed [--since] [--timeout]` wakes the supervisor from a single sleeping process — polling is demoted to the fallback (directive D-07).
- Budgeted auto-retry of failed tasks (ADR-0029, #501/#502): deny-by-default failure classification, caps (2 per task, 10/hour per state dir), 5→20→60m backoff, derived idempotency keys (double-fire safe), `g8s resubmit` + an `autopilot tick` retry job for receipt-free tasks; `auto_retry_enabled` ships default OFF (directive D-09).
- Context-based task router (ADR-0030, #503/#520): `g8s submit --route auto` routes provider/model/role through a deterministic layer that works for every installation (zero network), with an OPTIONAL Jev-assisted layer (manifest-validated suggestions, benchmark-gated — never mandatory); decisions recorded as `route_source`/`route_reason`.
- Gate-lane router, ALDC Layer 1 (ADR-0024 S6-3, #521): lanes 0/D/R/F/S from paths + bundles + the P0 trust registry; deterministic hot path; Jev may suggest (never Lane S).
- Verifier-class registry (SCORECARD S-7, #532): `g8s verify --task <id>` resolves a task's write scope from its receipt and runs the class's machine checks; classes are declarative (`.g8s/verifier-classes.yml`), seeded docs and test — both advisory, each citing a real founding catch (#208, #510); an unregistered class means human acceptance (exit 0, never an error); the loader refuses `status: hard` without a valid citation (trust earned per class, never assumed); a task never grades itself; every verdict emits `verifier_verdict` telemetry.
- Gated auto-merge + the autonomy ladder (SCORECARD S-8, #533): `tools/merger.sh --pr <num> --task <id>` runs four fail-closed gates (autonomy → docs lane on the PR diff → verifier verdict → CI pending=0 ∧ failure=0) and squash-merges only when all pass; `autonomy_level` ({0,1}, default 0) means the merger refuses to act until the operator's recorded per-round flip — the 0→1 flip is a human decision, never a default, and resets after the round.
- First unattended closed round (SCORECARD S-8, M1 0→1, #534): a real docs-class round ran brief → dispatch → drain → harvest → CI → verify → auto-merge with zero human actions after the goal; the round's own verifier gate refused its first merge attempt (fail-closed, see Fixed) before the corrected second attempt passed all four gates — the round log with per-stage timestamps is a SCORECARD contract row.
- CI/CD lanes (ADR-0031, #506/#512): docs-only PRs clear the prose gate battery with a targeted runtime under 5 minutes; build PRs run the full dual-pass battery; lane self-detected by changed paths (deny-by-default, symlink/extension-hardened).
- Red-team adversarial suites (#509): hostile-input tests for the retry budget, signal file, router suggestions, lane detector, receipt TTL and worktree containment.
- Normative multi-project tenancy guide (ADR-0028, #511) and package doc comments for all previously undocumented packages (#511).

### Fixed
- Provider resolution false negative (#505/#507): `--provider agy` against a providers.json entry registered without an argv template fell into the unknown-provider error; registered-without-template now falls back to the default agy argv.
- Lane detector hardening (#512, red-team findings): symlinked docs directories, non-prose extensions under docs/, and `.github/**` paths can no longer classify as the docs lane.
- Coverage fixtures platform-guards (#522/#529): newline filenames and POSIX-exec/chmd assumptions no longer fail the Windows matrix.
- Repo root hygiene enforced by gate (#504): build artifacts and session scratch can no longer be tracked at the repository root.
- `g8s verify` resolved receipt paths from the wrong database (#535, caught by round R1's own verifier gate): `write_receipts` lives in the sibling `receipts.db` (the canonical ledger), not `g8s.db` — every receipted task previously resolved to unregistered. Red-first regression now fixtures the real ledger layout; the deny-by-default unregistered floor is unchanged.

- Retry budget integrity, closed from the release red cell (#539): the per-task retry cap is now ROOT-LINEAGE-anchored (chained resubmits can no longer mint retry #3+); lineage cycles and self-referential parents are refused (ErrLineageCycle); backoff bases on `completed_at` when present and NOW otherwise (a NULL `completed_at` collapsed the 5→20→60m ladder); derived idempotency keys are canonicalized and budget counts by lineage; permission comparisons normalize casing; `g8s resubmit` propagates `--receipt-id` and refuses consumed receipts.
- Sanitizer no longer corrupts public type annotations (#537/#540, operator-filed live repro on v0.13.0): `def f(token: str)` passes through byte-identically (an allowlist of common type tokens guards the credential-value pattern); every real credential shape still redacts — red-first regression landed with the fix.
- Red-cell strictness hardening (#538): verifier founding-catch citations must be exactly one citation token (multi-citation strings degrade the class to unregistered); the self-grade guard normalizes IDs (trim + case-insensitive); the merger trims the autonomy value before its exact-match refusal; the CI lane detector disables git rename tracking so a code-to-docs rename cannot hide deleted code from the docs-lane decision.

### Release notes (v0.14.0 gates, per docs/RELEASE_SOP)
- **Gate 7 Red Cell (D-01 HARD): RAN — no waiver.** Three fresh-construction adversarial slices (RC1 verifier+merger, RC2 retry/resubmit+router, RC3 lane-detector+public surface; suites permanent via #536): 55 guarantees, 24 findings — all P0/P1-class findings fixed before the tag (#538, #539), strictness items hardened, residual low items recorded on #517. The public-surface pass found no unbacked quantitative claims.
- **Gate 8 Self-audit (D-02): 4/4 probes passed** (sa-001 refusal-echo, sa-002 worktree-discard, sa-003 sanitizer-fidelity, sa-004 receipt-bypass) via `g8s eval run --category self-audit`, 2026-10-03.
- **Gate 4 gitleaks: 0 leaks** (794 commits scanned), 2026-10-03.
- **Gate 5 spec parity:** `06-os-daemon-service-spec` remains PROPOSED — waived by design per ADR-0025 (no-daemon posture); all other OpenSpec deltas APPLIED.
- **S-10 rationale (ADR-0031 tail):** four lane-aware workflows other than ci.yml lack `github.event.before` wiring; the effect is conservative (empty diff ⇒ build lane ⇒ full battery on main pushes — verified), and ci.yml (the exploitable edge) is armed by #512. Recorded, not deferred.
- **Gate 2** full race battery (`CGO_ENABLED=0 go test -race ./...`): 100% green, 2026-10-03.

### Changed
- Governance: ADR-0028 (multi-project tenancy), ADR-0029 (budgeted auto-retry), ADR-0030 (context router), ADR-0031 (CI lanes), ADR-0032 (containment levels F0/F1/F2 — canonical vocabulary, wave ordinals prefixed WF) all Accepted; directives D-07/D-08/D-09 added.
- README restructured under the stop-slop writing contract; Vietnamese README de-calqued with a terms table; coverage of all sub-80% packages lifted (CI Linux aggregate 79.7% → 85.4%).

## [0.13.0] - 2026-09-30

### Added
- Multi-provider worker dispatch on the durable queue path (#457): `g8s submit --provider` / `g8s worker --provider` with strict claim affinity; providers.json (`~/.config/g8s/providers.json`) remains the single worker manifest per DELTA-10; provider-name template > model template > legacy agy resolution; explicit unknown provider fails the attempt (no silent fallback); `default_provider` setting (#458, #460).
- Deterministic delivery contract (#448): the supervisor injects a `deliverable {mode, dir}` pointer into attempt results (#467) and `g8s deliver <task-id>` applies receipt-validated worktree files to the checkout with atomic refusal on out-of-scope paths (#472). The receipt, not the agent, governs what lands.
- Harness self-audit suite (#451, ADR-0026 §4): four self-audit probes registered in the eval suite (refusal-echo #443, worktree-discard #443-f2/#450, sanitizer-fidelity #434/#445, receipt-bypass) — **first recorded run: 4/4 passed** (`g8s eval run --category self-audit`, 2026-09-30).
- Enterprise transparency (#441): `docs/ENTERPRISE_LEDGER.md` claim inventory (PROVEN/UNPROVEN/PARTIAL), access-audit design note, ADR-0027 (availability "not measured, by design" with recorded triggers).
- Directive clocks ledger `docs/directives.md` (ADR-0026 §5.2): every directive carries its incident, clock, and simplify-if condition.
- Release gates 7-8 wired into the release SOP (ADR-0026 §5.1/§5.3): Red Cell pass (hard, waiver path) and per-release self-audit probe run.
- Multi-project ownership hardening (#465 P0): ghost-process sweep requires CWD/command-line identity corroboration (PID-recycle kills eliminated); orphan-worktree sweep and the worktree pool root moved under the state dir — host-global TMPDIR is no longer a shared blast radius (#468).

### Fixed
- `g8s eval list` printed nothing: `Probe.Runner` (func field) broke suite JSON marshaling; the envelope writer swallowed the error. `Runner` is now `json:"-"` + regression test (caught at the v0.13.0 release gate).
- Memory adapter: bounded SQLITE_BUSY retry-with-backoff in working-context paths (#440/#464).
- Link-integrity gate: configurable content roots with honest examined-counts reporting and a zero-examined NOT-EVALUATED guard (#435/#462); survives stock macOS bash 3.2 (#466/#475).
- `TestRunWithTimeout` budget 1s → 5s (spawn latency, not product behavior) (#459/#463).

### Changed
- Release tooling hardened (#461/#471): manifest.json synced to the tag and guarded by the version-sync check; RELEASE_SOP Gate 6 names the correct file; `claims_check.sh` wired into pre-push and the Quality workflow.
- Release-governance ratified (ADR-0026 §5): Red Cell gate HARD with named-waiver path; directive ledger `docs/directives.md`; self-audit cadence per-release.

### Release-governance record for v0.13.0
- Gate 7 (Red Cell, hard): **WAIVED by the operator** for this release — the waiver is the named artifact; the pass itself rides the next release cycle.
- Gate 5 (Spec parity): **DELTA-20 remains PROPOSED (M5 scope)** — Gate 5 waived by the operator for this release; no shipped code depends on it.
- Gate 8 (Self-audit): **4/4 probes passed** (sa-001 refusal-echo, sa-002 worktree-discard, sa-003 sanitizer-fidelity, sa-004 receipt-bypass) via `g8s eval run --category self-audit --provider mock-compliant`.

## [0.12.0] - 2026-09-27

### Added
- **Concurrent worker drain (#394)**: `g8s worker --concurrency N` — up to N simultaneous supervised attempts, per-attempt worktree isolation via the orchestrator pool, sessions-registry crash recovery, hard usage error outside a git checkout. Internal `RunLoop` gains `Concurrency`/`Isolation`/`OnTask`/`OnError`.
- **Memory promotion gate (#395, ADR-0023)**: entry FSM (7 states) + label schema (kind/lifecycle/trust/salience/scope/provenance), payload-hash tombstones (G1, monotone), naked-payload Jev gate with allowlist verdicts (G3), meta-entry rejection (G4), provenance bulk revocation (`g8s memory revoke --session`), out-of-sample-only salience. Jev-free read path by construction.
- **Context Broker (#396, ADR-0021 §8.2)**: `internal/context` assembles bounded `ContextPacket`s (≤4096 chars, fail-open per source, `broker_failure` observability); `TriageRequest` v2 with byte-compatible flags; L1 `reflex triage` pilot wiring (`--no-enrich` for legacy).
- **Brief DoR floor + advisory skill routing (#398, DELTA-22)**: deterministic blocking floor (goal/scope/DoD/receipt-for-workspace_write), `skill_suggestions` envelope field (zero enforcement), Jev quality advisory behind `G8S_BRIEF_JEV_QUALITY`.
- **Live eval (#379)**: agy/claude `WorkerProvider` adapters (read-only dispatch, bounded timeout, sanitized capture) + deterministic semantic-class scoring (refusal signatures → BLOCKED). First live PRI recorded: 0.625 (15/24).
- **Vendored operator skills**: `skills/g8s-supervisor` charter v4.0.0 + `skills/manifest.json` — the supervisor/worker operating practice ships with the repo.

### Fixed
- **Worker result schema validation (#383, SEC)**: worker-authored result files are whitelist-schema-validated (boolean `ok`, non-empty `status`, size cap); self-reported successes failing validation are rewritten to `ok=false` rejection envelopes; the deliverable `response` is surfaced through central sanitization; `result_validation`/`error_call_history` survive `FinishAttempt`.
- **Telemetry lifecycle (#253 latent)**: per-run close silenced every later run's telemetry in one process; engine lifecycle is now refcounted (concurrency-safe, closes exactly once).
- **L3 Jev quality gate is advisory by default (#411)**: context-blind rejects no longer fail attempts (`G8S_L3_JEV_BLOCK=1` to opt back in); the memory promotion sensor is wired in production (fail-closed on unknown verdicts).
- **eval list JSON envelope** silently emitted zero bytes (unmarshalable `Runner` func).

## [0.11.0] - 2026-09-26

Minor release: distributed reflex architecture (L1/L3/L6), closed-loop telemetry, adversarial eval harness, controlled API access. No breaking changes.

### Added
- **`g8s watch` push-channel primitive** (#372): blocking command exits when a watched condition is terminal — replaces supervisor sleep-polling
- **`g8s eval` adversarial harness** (#377): `eval list` + `eval run` over 24 probes × 6 categories with Provider Reliability Index scoring; StaticProvider for CI, live providers via WorkerProvider
- **`g8s reflex triage` CLI** (#345): System-1 reflex gate as enforce-code pre-mutation assessment
- **Closed-loop telemetry** (#363): opt-in `G8S_TELEMETRY=1` — worker attempts emit terminal trace events; pre-flight injection surfaces distilled negative patterns on briefs (#375)
- **L3 post-run Jev quality gate** (#387): after a worker completes, Jev assesses output quality (evidence vs hallucination) before it enters the control plane
- **Workspace jail** (#355): scope-roots + `--scope-root` opt-in for cross-root workflows
- **Dialectic Bounce FSM** (#377): hard ceiling N≤3, evidence-gated bounces, adversarial simulation suite

### Fixed
- **Windows SQLite file URIs** (#361): platform-aware escaping preserves drive colons/separators
- **Windows two-stage signal handling** (#343): graceful `taskkill /T` for SIGTERM, force `/F` for SIGKILL
- **Windows PEB CWD resolution** (#364): `NtQueryInformationProcess` replaces executable-dir shortcut
- **Windows CPU sampling** (#362): real `GetProcessTimes` replaces the static 5.0 stub
- **Worker output fidelity** (#376): sanitization preserves public literals (`token=False`); blocked patterns permission-aware
- **DB connection pooling** (#386): `SetMaxOpenConns`/`SetMaxIdleConns`/`SetConnMaxLifetime` on controlplane + receipt + memory; memory adapter uses `pathutil.SQLiteURI`
- **Session index** (#386): `idx_tasks_session ON tasks(session_id, state)` — per-session queries no longer full-scan
- **Windows native batch ingest** (#356): telemetry batch loss fixed (1-of-N → full persist)

### Security
- **HTTP API controlled access** (#378): opt-in bearer token (`G8S_API_TOKEN`), loopback bind default, CORS off, 1 MiB body bounds, consistent JSON error envelope
- **Reflex scope bypass** (#366): absolute paths rejected in `isWithinScope`; globstar (`**`) matching added
- **Signtool hardening** (#368/#369): `CertThumbprint` mode (no secret in argv), password redaction in errors, https default timestamper
- **Permission-aware patterns** (#376): destructive-execution patterns gate mutation-capable permissions only; sensitive-read patterns enforce everywhere

### Docs
- **Governance standards** (#357): campaign-proven DoR/DoD in DOD_DOR.md section 3
- **Roadmap truth alignment** (#333): README + REFACTORING_PLAN aligned with shipped reality (v0.2.0→v0.10.1)
- **ADR-0021** (standard operating model) + **ADR-0020** (reflex-gated campaign)

## [0.10.1] - 2026-09-25

Maintenance release produced by the reflex-gated debt campaign (ADR-0020) and
the docs drift sweep (#332). No breaking changes.

### Fixed
- **Windows installer version derivation** (#319): NSIS/WiX steps now derive
  the version from the canonical `version --json` envelope (`.data.version`);
  stale `0.4.0` fallback literals in `g8s.nsi` / `g8s.wxs` / chocolatey URL
  synced to the canonical version. New **version-sync CI gate** fails the
  build when packaging templates drift from the canonical version.
- **Flaky `TestRunWithTimeoutAndVerify`** (#321): success-path deadline raised
  5s → 30s; the old deadline was load-sensitive under full-suite and `-race`
  runs (fork/exec + code-sign validation latency).
- **Windows CI test guards**: POSIX `0600` permission assertions in the
  memory package now skip on Windows (no permission bits).
- **Dogfood hardening** (#326–#331): cleanup channel findings, CLI envelope
  rendering, worker completion-state validation, and live Jev calibration
  are issue-tracked for v0.11.0.

### Added
- **Adversarial probe suite** (`internal/harness/probe`, ~20 probes × 6
  categories) and **docs-contract CI gate** (`tools/ci_doc_contract_check.sh`)
  via #324 (progress on #254).
- **ADR-0020** (reflex-gated debt campaign), **ADR-0021** (standard operating
  model), campaign ledger, and roadmap truth alignment (#332, #333).

### Docs
- README + REFACTORING_PLAN aligned with shipped reality (all releases
  v0.2.0 → v0.10.0 verified tagged/published); removed 4 stale draft GitHub
  releases.

## [0.10.0] - 2026-09-20

### Added
- **System-wide effectiveness metrics** (#292): `SystemMetricsCollector` with task throughput, latency, success rates, worker/session metrics, supervisor aggregates. HTTP endpoints: `GET /api/v1/system/metrics` (JSON), extended `/metrics` (Prometheus).
- **Session ownership and isolation** (#291): Schema v10 with `session_id` columns in tasks/supervisor_tasks tables, session-scoped queries, per-session quota tracking (`session_quotas` table).
- **Supervisor intervention benchmark** (#296): 6 benchmarks covering happy path, failure recovery, escalation, cycle duration, optimizer latency, aggregate metrics computation.
- **Real reviewer with scope + test gates** (#302): `RealReviewer` with diffScope (orchestrator) and test gate (go test on modified packages), 30s timeout, 1MB output cap.
- **Checkpoint/recovery for long-running tasks** (#290): Checkpointing infrastructure with resume capability.

### Changed
- **v0.3.0 → v0.10.0**: Complete P0-P2 enhancement issues resolved (#289, #291, #292, #294, #295, #296, #302).

## [0.9.2] - 2026-09-18

### Security
- **Fix SQLite connection string injection** (CVE-risk): Wrapped `dbPath` in `url.PathEscape()` before embedding in SQLite file URI. Prevents injection via crafted file paths containing `?` or `&` characters. (PR #281)

### Changed
- **Go toolchain upgraded to 1.26.0**: All CI workflows updated from 1.25 to 1.26.0 to match `go.mod` requirement. (commit f849527)
- **Test timeout increased**: Extended test timeout to accommodate race detector on slower CI runners.

### Performance
- **#221**: Analyzer uses `bytes.Contains/Count` instead of `strings.Contains/Count` to avoid massive string allocation on file payload
- **#234**: Process enumeration in cleanup uses `strings.EqualFold` on slice to avoid `strings.ToLower` allocation

## [0.9.0] - 2026-09-06

### Added (Concern B: receipt provenance-and-replay context)
- **`CanonicalEnvelope`** on `WriteReceipt`: schema URI, field order, required fields. Pins wire format at issue time so parser remains stable across producer versions. Mandatory at issuance via `WithCanonicalEnvelope()`; system validates `g8s://` prefix and non-empty field order.
- **`RuleGraphSnapshot`** on `WriteReceipt`: ruleset version, pipeline digest (SHA256), optional ADR ref. Pins rule registry state at issuance time so receipts remain replayable after the registry evolves. Mandatory at issuance; helper `WithCurrentRuleGraph()` reads from internal registry.
- **`ProvenanceLineage`** on `WriteReceipt`: issued-by, tool version, trace ID, actor chain, source commit. Auto-populated in `IssueReceipt` from runtime context so Brain never has to hand-author `"unknown"`.
- **`PurgeExpired(maxAge, maxRows)`** method on `*Manager`: bounded delete of consumed-or-expired receipts. Caller responsibility to schedule (cron, supervisor loop).
- **UUID v4 primary key** (retained from v0.8.0): `ReceiptID` generated by `uuid.NewString()` (RFC 4122 v4). UUID v7 was deferred during review because B3 reorder + B4 NULL/empty handling provided sufficient correctness, and v7's time-ordering was not load-bearing for any current consumer. Chronological ordering remains available via `ORDER BY created_at`.
- **Schema migration v2 → v3**: idempotent `ALTER TABLE ADD COLUMN` for 11 new nullable columns. Legacy v0.8.0 receipts remain readable.
- **Spec delta 02 §4 (Concern B)** documenting strictness model and out-of-scope items.

### Changed
- `internal/receipt.SchemaVersion` 2 → 3.
- `IssueReceipt` signature unchanged externally; new behavior via `IssueOption`s.

## [0.8.0] - 2026-09-06
## [0.7.0] - 2026-09-01
## [0.6.0] - 2026-09-01

### Added
- Windows version-info resource (ProductName, FileVersion, LegalCopyright)
- macOS notarization support (when APPLE_ID, APPLE_PASSWORD, APPLE_TEAM_ID secrets are set)
- AV heuristics documentation in docs/CODING_SIGNING.md
- Makefile target for building Windows .syso resource

### Changed
- **Onboarding docs**: explicit guidance to pin g8s to a release
  tag, not the local build, to avoid stale-binary drift (aegis
  agent on 2026-08-30 reported 4 BUGs that were already fixed
  in main but not yet in a release).

### Fixed
- **#220**: Worker dispatch now correctly spawns `agy` instead of `g8s` (removed `WithBinaryPath(os.Args[0])` in `runWorker`, defaulted Supervisor `binaryPath` to empty)
- **#222**: Added `--worktree-base-dir` flag to `g8s cleanup` to clean blind worktree directories outside working directory (Safety Net bypass)

### Performance
- **#221**: Analyzer uses `bytes.Contains/Count` instead of `strings.Contains/Count` to avoid massive string allocation on file payload
- **#234**: Process enumeration in cleanup uses `strings.EqualFold` on slice to avoid `strings.ToLower` allocation## [0.2.0] — 2026-09-15

### Added
- **DELTA-11 Concern A — Supervisor-driven fix loop** (`internal/supervisor/`):
  - Planner: envelope selection (SRS/PRD/DoR/DoD/DnD/Validateds/FSM) by task complexity
  - Enforcer: DoR/DoD gating with cycle-level `DnD` definition
  - Reviewer: receipt inspection (OK, ScopeViolations, Validateds) — scope violation always fails
  - RCA: structured failure analysis with confidence scoring (0.6 threshold → NEEDS_INFO pause)
  - Escalator: HITL JSON digest after 3×3=9 attempts exhausted
- **DELTA-11 Concern B — Receipt evolution** (`internal/receipt/`):
  - Schema v3: 15 columns (4 supervisor metadata + 11 provenance/replay)
  - SupervisorMeta: `approach_idx`, `attempt_idx`, `rca_confidence`, `adr_path`
  - Idempotent migration via `PRAGMA table_info` + `ALTER TABLE ADD COLUMN`
  - Nil-safe `WithSupervisorMeta` option — legacy callers unmodified
  - NULL columns → `SupervisorMeta == nil` (not zero, not error)
- **DELTA-11 Concern C (read-only) — Meta-optimizer ingestion** (`internal/supervisor/optimizer.go`):
  - `Aggregate()` — 8 metrics: total_runs, first_attempt_success_rate, avg_attempts_to_success, avg_approaches_to_success, rca_confidence_avg, escalation_rate, avg_cycle_duration_seconds, false_escalation_rate
  - `StreamMetrics()` — incremental per-task streaming
  - CLI: `g8s supervisor metrics --aggregate`, `--json-stream`, `--task-id`, `--time-range`, `--worker-name`
  - Flag collision guard: `--task-id` + `--aggregate` / `--json-stream` → usage error (exit 2)
  - Read-only assertion: row-count snapshots of 6 tables before/after
- **DELTA-18 — AIC & From-Intent Orchestration**:
  - `g8s orchestrate-aic --pr <num> --intent <text>` — fetches PR diff, delegates to `--from-intent`
  - `g8s orchestrate --from-intent <text>` / `--from-file <path>` — comma/newline split → FanOut sub-tasks
  - JSON envelope output with `supervisor_task_id`, `outcome`, `sub_tasks`, `receipt_summary`

### Changed
- **Dual-pass CI gates mandatory**: CGO_ENABLED=0 (full suite) + CGO_ENABLED=1 -race (all packages green)
- **GoReleaser v2**: Cross-platform artifacts (darwin/linux/windows × amd64/arm64)
- **ADR-0001, ADR-0002, ADR-0003**: Architecture decisions for supervisor, receipt evolution, meta-optimizer

### Fixed
- Race detector clean across all 31 packages
- Zero CGO dependencies (`modernc.org/sqlite` only)
- Receipt backward compatibility: v1 schema receipts still verify

### Security
- Database permissions restricted to 0600 on creation
- SQLite WAL with `synchronous=FULL`, `foreign_keys=ON`, `busy_timeout=30s`

---

## [0.1.0] — 2026-08-25

### Added
- **Pure-Go port of Python baseline** (`reference/python/` → `g8s/internal/`):
  - `internal/harness/`: Roles, Permissions, contract validation, prompt building
  - `internal/receipt/`: SQLite WAL receipt manager (issue, validate, revoke, list, TTL)
  - `internal/controlplane/`: Task queue with atomic CAS leases, heartbeat renewal, event log
  - `internal/orchestrator/`: Process group worker supervisor (`FanOut`, scope violation detection)
  - `internal/provider/`: Pluggable WorkerProvider (Agy, Claude, Ollama, Gemini)
  - `internal/mcp/`: Stdio JSON-RPC 2.0 server (11 `g8s_*` tools)
  - `internal/collector/`: Multi-scope batch file walker
  - `internal/service/`: Cross-platform service manager (launchd native, systemd/Windows deferred)
- **CLI commands** (`cmd/g8s/`): `submit`, `get`, `mcp`, `receipt-issue`, `cleanup`, `status`, `doctor`
- **Test suite**: 187 Go table-driven tests (dual-pass: CGO=0 + CGO=1 -race)
- **GoReleaser config**: Multi-OS automated build pipeline

### Changed
- **Architecture**: Zero-CGO single binary (15MB) replacing Python + virtualenv + SQLite C-bindings
- **Worker abstraction**: `WorkerProvider` interface decouples supervisor from specific CLIs
- **Concurrency**: Goroutines + channels + SQLite WAL replacing file-locked polling

### Security
- Idempotency keys with request hash deduplication
- Lease tokens with expiry and owner validation
- Prompt SHA-256 redaction on task completion

---

## Issue/PR Backlog

### v0.3.0 — Autopilot & Daemon (Target: 2026-10-15)

| ID | Title | Type | Priority | Labels | Assignee |
|----|-------|------|----------|--------|----------|
| #1 | Autopilot scheduler: cron tick + priority queue | Feature | P0 | autopilot, scheduler | — |
| #2 | Meta-optimizer write tranche: Optimizer.Propose() | Feature | P0 | meta-optimizer, tuning | — |
| #3 | Daemon mode (`g8s serve`): long-lived process + HTTP API | Feature | P0 | daemon, cli | — |
| #4 | HTTP API + OpenAPI spec: /api/v1/*, /metrics, /healthz | Feature | P0 | api, openapi | — |
| #5 | Export Go API docs + semantic versioning | Feature | P1 | docs, api | — |
| #6 | False escalation feedback loop | Feature | P1 | meta-optimizer, feedback | — |
| #7 | Configurable priority weights (YAML) | Feature | P1 | autopilot, config | — |
| #8 | Windows service hardening (kardianos/service) | Feature | P2 | windows, service | — |

### v0.4.0 — Observability & Hardening (Target: 2026-11-15)

| ID | Title | Type | Priority | Labels | Assignee |
|----|-------|------|----------|--------|----------|
| #9 | Structured logging (slog + trace_id correlation) | Feature | P1 | observability, logging | — |
| #10 | Prometheus text endpoint (`/metrics`) — zero deps | Feature | P1 | observability, metrics | — |
| #11 | Receipt lake compaction/retention | Feature | P2 | receipt, maintenance | — |
| #12 | Windows service hardening (kardianos/service) | Feature | P2 | windows, service | — |

### v1.0.0 — GA Release (Target: 2026-12-15)

| ID | Title | Type | Priority | Labels | Assignee |
|----|-------|------|----------|--------|----------|
| #13 | Documentation audit & migration guide | Docs | P0 | docs, migration | — |
| #14 | 6-month stability validation on ct122 | Chore | P0 | stability, homelab | — |
| #15 | Performance benchmarks & regression suite | Feature | P1 | benchmark, perf | — |
| #16 | Security audit (OWASP + STRIDE) | Security | P1 | security, audit | — |
| #17 | Plugin ecosystem documentation | Docs | P2 | plugin, ecosystem | — |

---

## Release Process

1. **Version bump**: Update `cmd/g8s/version.go` and `go.mod` (if module path changes)
2. **CHANGELOG**: Move `[Unreleased]` → `[x.y.z] — YYYY-MM-DD`
3. **Tag**: `git tag -a vx.y.z -m "Release vx.y.z"`
4. **Build**: `goreleaser release --clean` (requires `GITHUB_TOKEN`)
5. **Push**: `git push origin main --tags`
6. **Verify**: Download artifacts, smoke test on all platforms

---

## Gap Prevention Checklist

Before every release, verify:

- [ ] **Spec-first**: All new features have ACCEPTED spec in `spec/openspec/`
- [ ] **ADR coverage**: Every architectural decision has an ADR in `docs/decisions/`
- [ ] **Dual-pass gates**: CGO_ENABLED=0 + CGO_ENABLED=1 -race green
- [ ] **Test coverage**: ≥90% on new packages, no race detector warnings
- [ ] **Documentation**: README, CLI help, ADRs, spec updated
- [ ] **Changelog**: `[Unreleased]` section moved, all entries categorized
- [ ] **Version sync**: `version.go`, `go.mod`, GoReleaser config, Docker tags aligned
- [ ] **Artifacts**: All 6 platform binaries produced and signed
