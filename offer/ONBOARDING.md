# Onboarding — self-service for a project's main agent

Pull-based adoption (ADR-0024 distribution model): the project's main agent
performs these steps itself, at its own pace. Nothing is pushed.

## Step 1 — Choose a profile

Read [`profiles/`](profiles/): `knowledge` (wiki/vault), `security`
(guard repos), `infra` (IaC/platform), `utility` (libs/tools). Pick the
closest; tune the seeds to the project.

## Step 2 — Scaffold `.g8s/`

Run `g8s offer init --profile <knowledge|security|infra|utility> --dir <repo>`
(or `--gates-only` to refresh `tools/ci_*.sh` without overwriting customized
`.g8s/*.yml` registries). This creates:

```text
.g8s/
├── trust-boundaries.yml   # seeded from the profile; tuned to the project
├── lane-bundles.yml       # lane → gate-bundle map from the profile
└── effort-classes.yml     # path/signal-driven effort-class defaults
```

Tuning is expected: the profile is the pattern, the project is the
instance. Any change to a seeded boundary follows the ADR-0024 lifecycle
(supervisor exception → recorded → promoted via PR when the pattern
repeats).

## Step 3 — Wire the three generic gates

Run `g8s offer check --dir <repo>` (executes `<repo>/tools/ci_*.sh` when
present, or falls back automatically to the embedded gate scripts in `g8s`
for L1-domain-locked repositories that forbid top-level `tools/*.sh`):

| Script | Enforces | Needs |
|---|---|---|
| `ci_spec_code_sync.sh` (+test) | Delta scenarios pinned to real tests (`func TestX(` or `tests/<file>`) | `spec/openspec/` or `docs/openspec/specs/` (`*.md` & `*/*.md`; skips gracefully if absent) |
| `ci_structure_sync.sh` (+test) | README structure truth (`go list` or `docs/README.md` taxonomy) | README markers + `go.mod` or `docs/README.md` (skips gracefully when neither is present) |
| `ci_link_integrity.sh` (+test) | No dead relative links | Nothing |

## Step 4 — Run the first brief & cross-repo remediation (DELTA-48: Adapter-Neutral)

Dispatch the first audit (`read_only`) or bounded fix (`workspace_write`) through `g8s` using any configured adapter:

```bash
# Read-only first audit (9router)
g8s submit --idempotency-key <key> --prompt "..." --role verifier --provider 9router --model reasoning-high --add-dir <repo>
g8s worker --once

# Delegated cross-repo write (isolated git worktree + single-use receipt)
RID=$(g8s receipt issue --path "docs/**" --select .data.receipt_id)
g8s submit --idempotency-key <key> --prompt "..." \
  --allow-workspace-write --permission workspace_write --receipt-id "$RID" \
  --provider opencode --model 9router/deep-coding --scope-root <repo> --add-dir <repo> --skip-permissions
g8s worker --once --allow-workspace-write --provider opencode
g8s verify --task <task-id>   # deliver takes accepted tasks only
g8s deliver <task-id> --prune-worktree
```

Report the outcome — including failures — per the charter's Mode 3
(sanitized contribution packet → PR to g8s). That report is the learning
loop closing.

## Step 5 — Adopt the cadence & cross-platform search discipline

From the profile's audit-cadence recommendation. The deep-audit runner
(`tools/run_audit_fanout.sh` in the g8s repo) is the reference for
multi-dimension sweeps; adopt or adapt. Follow [`SEARCH_GUIDE.md`](SEARCH_GUIDE.md)
for cross-platform `ripgrep` (`rg`) vs `grep`/`find` usage across macOS,
Linux, and Windows so F1 workers never stall scanning `node_modules/`,
`vendor/`, or `.git/`.

## Step 6 — Leverage Agent I/O & Universal LLM Calls (`DELTA-23` & `DELTA-25`)

Sibling repositories can consume `g8s` native Agent I/O and configured LLM providers without external CLI dependencies:

### 1. Direct LLM Invocation (`g8s llm-call`)
Query any configured provider from `~/.config/g8s/providers.json` (see [`offer/templates/providers.example.json`](templates/providers.example.json) for ready-to-use `openai`, `anthropic`, `google`, `openrouter`, optional Layer 2 local gateway `9router`, and official CLI templates):
```bash
# Official OpenAI-compatible HTTP invocation
g8s llm-call --provider openai --model gpt-5.5 --prompt "Summarize architecture"

# Optional Layer 2 self-hosted local gateway invocation (configured in ~/.config/g8s/providers.json)
g8s llm-call --provider 9router --model fast-agent --prompt "Summarize architecture"

# Any configured provider using default_model from ~/.config/g8s/providers.json
cp offer/templates/providers.example.json ~/.config/g8s/providers.json
g8s llm-call --provider openrouter --prompt "Extract security risks" --json --select data.response
```

### 2. Native MCP Tools Suite (`g8s mcp`)
Connect your agent runtime (Claude Desktop, Cursor, Codex) to `g8s mcp` to leverage full I/O parity with receipt confinement:
- `g8s_search`: Pure-Go regex and glob search respecting `.gitignore`.
- `g8s_read`: Bounded line-range reading with SHA-256 fingerprinting.
- `g8s_edit`: Atomic CAS replacement gated by single-use `WriteReceipt`.
- `g8s_select`: In-process dot-path JSON extraction (replaces `jq`).
- `g8s_llm_call`: Multi-protocol LLM proxy delegating to configured gateways.

## Step 7 — Adopt Feature Map & the 3-Layer Blind Verification Loop

To defend against AI evaluation awareness, test overfitting, and reviewer sycophancy, sibling projects can adopt `g8s`'s end-to-end verification architecture:

### 1. Declarative Feature Map (`.g8s/feature-map.yml`)
Maintain a machine-checkable traceability DAG connecting user stories to OpenSpec requirements, code paths, invariants, and test suites:
- Auto-derive worker `WriteReceipt.AllowedPaths` directly from feature definitions.
- Automatically verify downstream consumers using blast-radius routing (`g8s verify --feature <id>`).

### 2. The 3-Layer Blind Verification Loop
Run verification in three isolated tiers:
- **Layer 1 (Holdout Suite)**: Store acceptance tests outside the worker worktree at `$G8S_STATE_DIR/holdout/<feature-id>`. Mount only during verification (`g8s verify --holdout-dir`).
- **Layer 2 (Double-Blind Packet)**: Pass candidate patches through `BlindReviewPacket` stripping model identity, author information, and self-summary prose. Independent verifiers falsify code directly against invariants.
- **Layer 3 (Canary Mutant Check)**: Inject synthetic regressions (`--canary-mutant`) into target code to ensure test harnesses catch intentional defects (`CanaryCaught == true`).

### 3. Verification Skills Suite
Copy or symlink modular verification charters from `skills/`:
- [`g8s-blind-verifier`](../skills/g8s-blind-verifier/SKILL.md): Sanitized packet falsification review.
- [`g8s-red-prove`](../skills/g8s-red-prove/SKILL.md): Mechanical `Red -> Green` reproduction + mutation proof.
- [`g8s-scenario-matrix`](../skills/g8s-scenario-matrix/SKILL.md): 12-dimension edge matrix generator and holdouts.
- [`g8s-ux-visual-gate`](../skills/g8s-ux-visual-gate/SKILL.md): Headless DOM geometry, contrast & media playback gate.
- [`g8s-sec-gate`](../skills/g8s-sec-gate/SKILL.md): Zero-trust SAST + live DAST probe runner.
- [`g8s-epistemic-audit`](../skills/g8s-epistemic-audit/SKILL.md): Claim decomposition & evidence-tier classifier enforcing the 4 Epistemic Laws.
- Supervisor integration guide: [`skills/g8s-supervisor/references/verification-skills-suite.md`](../skills/g8s-supervisor/references/verification-skills-suite.md).

## Step 8 — Multi-Adapter Parity & Declarative Model Adoption (DELTA-48)

The offer bundle supports **adapter-neutral execution** — `9router`, `opencode`, `codex`, `claude`, `agy`, and others are all peers. No adapter is privileged.

### 4-Step Protocol (Discover → Declare → Evaluate → Blind-Verify)

Run for each adapter you intend to use:

```bash
# 1. Discover installed adapters and live models from providers
g8s providers --json
g8s providers discover --provider 9router --json
g8s providers discover --provider agy --json
g8s providers discover --provider cursor --json

# 2. Declare models with declarative metadata in ~/.config/g8s/providers.json
#    (family, cost_tier, status, effort_style)
#    See offer/templates/providers.example.json for reference entries.

# 3. Evaluate capability parity
g8s providers evaluate --provider 9router --audit-catalog --json
g8s eval run --provider 9router --model reasoning-high --json
g8s eval run --provider agy --model gemini-4-hydrogen-high --json

# 4. Disjoint S3-A Blind-Verify (all adapters symmetrically)
g8s blind-verify --spec SPEC.md --invariants INVARIANTS.md --diff changes.diff \
  --model deep-coding --provider 9router --json
```

### Gemini 4 Element Series (catalog_version: 3)
- `gemini-4-hydrogen-{low,medium,high,xhigh}` (economy)
- `gemini-4-argon-{low,medium,high}` (standard)
- `gemini-4-carbon-{low,medium,high}` (frontier)
- `gemini-pro-orchestrator` (frontier, `effort_style: none`)
- `gemini-3.8-*` retained as `deprecated`

## Agent pull path (fastest — no git)

An autonomous agent pulls the offer without cloning:

```bash
# 1. the onboarding guide & cross-platform search standard
curl -fsSL https://raw.githubusercontent.com/tamld/g8s/main/offer/ONBOARDING.md
curl -fsSL https://raw.githubusercontent.com/tamld/g8s/main/offer/SEARCH_GUIDE.md
# 2. the profile for the project's nature
curl -fsSL https://raw.githubusercontent.com/tamld/g8s/main/offer/profiles/security.md
# 3. the three generic gate scripts (+ their test suites)
curl -fsSL https://raw.githubusercontent.com/tamld/g8s/main/tools/ci_link_integrity.sh
```

5 HTTP GET requests retrieve all bundle files with zero git clones. The
profile text is self-sufficient for the agent to scaffold `.g8s/` itself —
the offer's value is the knowledge, not the files.
