#!/usr/bin/env bash
#
# tools/ci_doc_contract_check.sh — Doc↔Code Contract Gate (Issue #208)
#
# Enforces that documentation and architecture specifications do not drift
# from the reality of the codebase:
#   1. Orchestrator FSM state contract: checks all 8 states in internal/state and internal/orchestrator
#   2. Task FSM state contract: checks all 8 task states in internal/state and internal/controlplane
#   3. Go toolchain version contract: checks go.mod vs docs
#   4. Receipt verification contract: checks presence of ReceiptVerifier & StdoutEnvelopeVerifier
#   5. Unowned TODO/FIXME scanning in docs
#   6. OpenSpec registry file existence
#   7. Session-type markers on campaign ledgers (ADR-0022 §6)
#   8. Spec↔code sync: delta scenarios pinned to real Go tests (ADR-0024 G1)
#   9. README structure sync: Project Structure matches the filesystem (ADR-0024 G2)
#   10. Root hygiene (no tracked build artifacts or scratch)
#   11. SAST Triad & Linter Configuration Contract
#   12. Zero-Stale Manifest Contract
#   13. Declarative Feature Map contract (#649)
#   14. Verification Skills Suite contract (#651)
#   15. MCP Tool Inventory & Harness Roles SSoT Parity (DELTA-34/35)

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$REPO_ROOT"

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

FAILED=0

echo "==> Running Documentation ↔ Code Contract Checks..."

# 1. Orchestrator FSM States Contract
echo "--> [1/14] Verifying Orchestrator FSM states contract..."
EXPECTED_ORCH_STATES=("PLAN" "SPAWN" "MONITOR" "RECEIPT" "MERGE" "ESCALATE" "CANCEL" "CONFLICT")
for state in "${EXPECTED_ORCH_STATES[@]}"; do
    if ! grep -qi "OrchestratorState$state" internal/state/state.go; then
        echo "::error::Orchestrator state $state missing in internal/state/state.go"
        FAILED=$((FAILED + 1))
    fi
    if ! grep -qi "State$state" internal/orchestrator/fsm.go; then
        echo "::error::Orchestrator state $state missing in internal/orchestrator/fsm.go"
        FAILED=$((FAILED + 1))
    fi
done

# 2. Task FSM States Contract
echo "--> [2/14] Verifying Task FSM states contract..."
EXPECTED_TASK_STATES=("QUEUED" "LEASED" "RUNNING" "NEEDS_INFO" "BLOCKED" "SUCCEEDED" "FAILED" "CANCELLED")
for state in "${EXPECTED_TASK_STATES[@]}"; do
    clean_state="${state//_/}"
    if ! grep -qiE "TaskState($state|$clean_state)" internal/state/state.go; then
        echo "::error::Task state $state missing in internal/state/state.go"
        FAILED=$((FAILED + 1))
    fi
done

# 3. Go Version Contract
echo "--> [3/14] Verifying Go version consistency across SSoT docs..."
GO_MOD_VER=$(grep -E '^go ' go.mod | awk '{print $2}')
if [ -z "$GO_MOD_VER" ]; then
    echo "::error::Unable to determine go version in go.mod"
    FAILED=$((FAILED + 1))
else
    if ! grep -q "$GO_MOD_VER" docs/ARCHITECTURE_ROADMAP.md; then
        echo "::error::docs/ARCHITECTURE_ROADMAP.md does not reference current go version $GO_MOD_VER"
        FAILED=$((FAILED + 1))
    fi
    if ! grep -q "$GO_MOD_VER" spec/constitution.md; then
        echo "::error::spec/constitution.md does not reference current go version $GO_MOD_VER"
        FAILED=$((FAILED + 1))
    fi
    if ! grep -q "\"go_version\": \"$GO_MOD_VER\"" manifest.json; then
        echo "::error::manifest.json does not reference current go version $GO_MOD_VER"
        FAILED=$((FAILED + 1))
    fi
    if ! grep -q "$GO_MOD_VER" README.md; then
        echo "::error::README.md does not reference current go version $GO_MOD_VER"
        FAILED=$((FAILED + 1))
    fi
    if ! grep -q "$GO_MOD_VER" README.vi.md; then
        echo "::error::README.vi.md does not reference current go version $GO_MOD_VER"
        FAILED=$((FAILED + 1))
    fi
fi

# 4. Receipt Verification Contract
echo "--> [4/14] Verifying Receipt Verifier layer contract..."
if [ ! -f "internal/orchestrator/verify.go" ]; then
    echo "::error::internal/orchestrator/verify.go missing (ReceiptVerifier layer contract)"
    FAILED=$((FAILED + 1))
fi
if ! grep -q "ReceiptVerifier" internal/orchestrator/verify.go; then
    echo "::error::ReceiptVerifier interface missing in internal/orchestrator/"
    FAILED=$((FAILED + 1))
fi
if ! grep -q "StdoutEnvelopeVerifier" internal/orchestrator/verify.go; then
    echo "::error::StdoutEnvelopeVerifier missing in internal/orchestrator/"
    FAILED=$((FAILED + 1))
fi

# 5. Doc Unowned TODO Check
echo "--> [5/14] Checking for unowned TODO/FIXME in documentation..."
UNOWNED_DOC_TODOS=$(grep -rnE '(^|[[:space:]])//\s*(TODO|FIXME|XXX)' docs/ spec/ 2>/dev/null | grep -v 'OWNER=' | grep -v '`//' || true)
if [ -n "$UNOWNED_DOC_TODOS" ]; then
    echo "::error::Found unowned TODO/FIXME in documentation:"
    echo "$UNOWNED_DOC_TODOS"
    FAILED=$((FAILED + 1))
fi

# 6. OpenSpec File Link & Registry Bi-Directional Consistency
echo "--> [6/14] Verifying OpenSpec registry bi-directional consistency..."
while IFS= read -r link; do
    if [ ! -f "spec/openspec/$link" ]; then
        echo "::error::spec/openspec/README.md references missing spec file: spec/openspec/$link"
        FAILED=$((FAILED + 1))
    fi
done < <(grep -oE '\([0-9A-Za-z_-]+\.md\)' spec/openspec/README.md | tr -d '()')

for spec_file in spec/openspec/[0-9]*.md; do
    [ -e "$spec_file" ] || continue
    base_spec=$(basename "$spec_file")
    if ! grep -qF "($base_spec)" spec/openspec/README.md; then
        echo "::error::$spec_file is not registered in spec/openspec/README.md"
        FAILED=$((FAILED + 1))
    fi
    if ! grep -qF "\"$spec_file\"" manifest.json; then
        echo "::error::$spec_file is not registered in manifest.json"
        FAILED=$((FAILED + 1))
    fi
    if ! grep -qF "$base_spec" docs/AGENTS_FULL.md; then
        echo "::error::$spec_file is not registered in docs/AGENTS_FULL.md (anti-stale contract)"
        FAILED=$((FAILED + 1))
    fi
    if ! grep -qE '^(\* )?\*\*Status\*\*:' "$spec_file"; then
        echo "::error::$spec_file is missing an explicit '**Status**:' header"
        FAILED=$((FAILED + 1))
    fi
    if ! grep -qE '^#### Scenario:' "$spec_file"; then
        echo "::error::$spec_file is missing at least one '#### Scenario:' verification block"
        FAILED=$((FAILED + 1))
    fi
done

# 7. Session-type marker contract (ADR-0022 §6, #397): every campaign ledger
#    declares which session type produced it — T1 (strategy) or T2 (execution).
echo "--> [7/14] Verifying session-type markers (ADR-0022)..."
for ledger in plans/*/plan.md plans/handoffs/*.md; do
    [ -e "$ledger" ] || continue
    if ! grep -qE '\*\*Session type\*\*: *T[12]' "$ledger"; then
        echo "::error::$ledger missing session-type marker (ADR-0022 §6)"
        echo "        add '**Session type**: T1 (strategy)' or '**Session type**: T2 (execution)' to the ledger header"
        FAILED=$((FAILED + 1))
    fi
done

# 8. Spec↔code sync contract (S6-1 G1, #420): every scenario in an
#    APPLIED/ACCEPTED delta must be pinned to a real Go test with zero
#    grandfathered warnings.
echo "--> [8/14] Verifying spec↔code sync (ADR-0024 G1)..."
SYNC_OUT=$(bash "$SCRIPT_DIR/ci_spec_code_sync.sh" 2>&1) || {
    echo "$SYNC_OUT"
    FAILED=$((FAILED + 1))
}
echo "$SYNC_OUT"
if printf '%s\n' "$SYNC_OUT" | grep -qF '[grandfathered]'; then
    echo "::error::spec-code sync: unpinned scenarios detected (0 grandfathered warnings allowed)"
    FAILED=$((FAILED + 1))
fi

# 9. Structure regen contract (S6-1 G2, #420): the README Project Structure
#    region must match a fresh render from the live filesystem.
echo "--> [9/14] Verifying README structure sync (ADR-0024 G2)..."
if ! bash "$SCRIPT_DIR/ci_structure_sync.sh" 2>&1; then
    FAILED=$((FAILED + 1))
fi

# 10. Root hygiene (2026-10-02): build artifacts and session scratch must
#     never be TRACKED at the repository root — the tree a fresh clone sees
#     is the product surface. Local-only junk is a session cleanup matter;
#     committed junk fails this gate.
echo "--> [10/14] Verifying root & agent-runtime hygiene (no tracked build artifacts or local agent configs)..."
HYGIENE_VIOLATIONS=$( { git ls-files '*.out' '*.test' '*.exe' 'g8s.exe' \
    '*.patch' '*.orig' '*.bak' 'go.work.bak' '.g8s-drain-*' 'worktrees/*' 'dist/*' \
    '.opencode/*' '.jules/*' '.claude/*' '.sisyphus/*' '.superpowers/*' \
    'docs/superpowers/*' 'docs/goals/*' 'reference/python/scripts/scratch/*'; } 2>/dev/null)
if [ -n "$HYGIENE_VIOLATIONS" ]; then
    echo "::error::root hygiene: tracked build artifacts / scratch / local agent configs:"
    echo "$HYGIENE_VIOLATIONS"
    FAILED=$((FAILED + 1))
fi

# 11. SAST Triad & Linter Configuration Contract (Anti-Stale Guard):
#     Ensures gosec remains enabled in .golangci.yml, Semgrep rules and gate
#     script remain wired in pre_push.sh & quality.yml, and CodeQL workflow exists.
echo "--> [11/14] Verifying SAST Triad (Gosec + Semgrep + CodeQL) contract..."
for req_linter in errcheck gosec govet ineffassign staticcheck unused; do
    if ! grep -qE "^[[:space:]]*-[[:space:]]*${req_linter}\b" .golangci.yml; then
        echo "::error::.golangci.yml is missing required enabled linter: ${req_linter}"
        FAILED=$((FAILED + 1))
    fi
done
for sast_file in .semgrep/g8s-rules.yml tools/ci_semgrep_check.sh tools/ci_semgrep_check_test.sh .github/workflows/codeql.yml; do
    if [ ! -f "$sast_file" ]; then
        echo "::error::Missing required SAST Triad file: $sast_file"
        FAILED=$((FAILED + 1))
    fi
done
if ! grep -qF "ci_semgrep_check.sh" .github/workflows/quality.yml; then
    echo "::error::.github/workflows/quality.yml does not invoke tools/ci_semgrep_check.sh"
    FAILED=$((FAILED + 1))
fi
if ! grep -qF "ci_semgrep_check.sh" tools/pre_push.sh; then
    echo "::error::tools/pre_push.sh does not invoke tools/ci_semgrep_check.sh"
    FAILED=$((FAILED + 1))
fi

# 12. Zero-Stale Manifest Contract (Issue #638):
#     Ensures every path referenced in manifest.json exists on disk.
echo "--> [12/14] Verifying manifest.json path-existence (zero-stale contract)..."
while IFS= read -r fpath; do
    fpath="${fpath%$'\r'}" # Python on Windows ends its lines with CR LF
    if [ ! -e "$fpath" ]; then
        echo "::error::manifest.json references non-existent path: $fpath"
        FAILED=$((FAILED + 1))
    fi
done < <(python3 -c "
import json
data = json.load(open('manifest.json'))
for section in ['governance', 'declarative_registries', 'documentation_index', 'schemas']:
    for p in data.get(section, {}).values():
        print(p)
for s in data.get('specifications', []):
    if 'path' in s:
        print(s['path'])
")

# 13. Declarative Feature Map Contract (Issue #649):
echo "--> [13/14] Verifying Declarative Feature Map (.g8s/feature-map.yml) contract (#649)..."
if ! bash "$SCRIPT_DIR/ci_feature_map_sync.sh" >/dev/null 2>&1; then
    echo "::error::Declarative Feature Map check (ci_feature_map_sync.sh) failed"
    FAILED=$((FAILED + 1))
fi

# 14. Verification Skills Suite & Gate Command Contract (Issues #651, #905):
echo "--> [14/16] Verifying Verification Skills Suite & gate_command/args_syntax contract (#651, #905)..."
if ! python3 -c "
import json, os, re, sys

manifest_path = 'skills/manifest.json'
if not os.path.exists(manifest_path):
    print(f'::error::{manifest_path} does not exist')
    sys.exit(1)

with open(manifest_path, 'r', encoding='utf-8') as f:
    data = json.load(f)

skills = data.get('skills', [])
skill_names = {s.get('name') for s in skills if isinstance(s, dict)}
required_skills = [
    'g8s-blind-verifier',
    'g8s-red-prove',
    'g8s-scenario-matrix',
    'g8s-ux-visual-gate',
    'g8s-sec-gate',
    'g8s-epistemic-audit',
]

err = False
for req in required_skills:
    if req not in skill_names:
        print(f'::error::skills/manifest.json is missing required verification skill: {req}')
        err = True

valid_commands = set()
cli_registry_path = 'internal/cli/registry.go'
if os.path.exists(cli_registry_path):
    with open(cli_registry_path, 'r', encoding='utf-8') as f:
        reg_src = f.read()
    for m in re.finditer(r'Name:\s*\"([a-z0-9-]+)\"', reg_src):
        valid_commands.add(m.group(1))

for s in skills:
    if not isinstance(s, dict):
        continue
    sname = s.get('name', 'unknown')
    entry = s.get('entry')
    if not entry:
        print(f'::error::Skill {sname} missing entry path')
        err = True
    elif not os.path.exists(entry):
        print(f'::error::Skill {sname} entry does not exist on disk: {entry}')
        err = True

    args_syntax = s.get('args_syntax', '').strip()
    if args_syntax.startswith('./bin/g8s ') or args_syntax.startswith('g8s '):
        parts = args_syntax.split()
        if len(parts) >= 2 and parts[1] not in valid_commands:
            print(f'::error::Skill {sname} args_syntax references unknown g8s subcommand: {parts[1]}')
            err = True
    elif args_syntax.startswith('g8s-'):
        skill_tok = args_syntax.split()[0]
        if not os.path.exists(f'skills/{skill_tok}/SKILL.md'):
            print(f'::error::Skill {sname} args_syntax references missing skill directory: skills/{skill_tok}/SKILL.md')
            err = True

verifier_classes_path = '.g8s/verifier-classes.yml'
if not os.path.exists(verifier_classes_path):
    print(f'::error::{verifier_classes_path} does not exist')
    err = True
else:
    with open(verifier_classes_path, 'r', encoding='utf-8') as f:
        vc_src = f.read()
    in_vs = False
    cur_skill = 'unknown'
    seen_gate_cmds = 0
    for raw in vc_src.splitlines():
        line = raw.split('#', 1)[0].rstrip()
        if not line.strip():
            continue
        indent = len(line) - len(line.lstrip(' '))
        stripped = line.strip()
        if indent == 0:
            in_vs = (stripped == 'verification_skills:')
            continue
        if not in_vs:
            continue
        if stripped.startswith('- name:'):
            cur_skill = stripped.split(':', 1)[1].strip().strip('\"')
        elif stripped.startswith('gate_command:'):
            seen_gate_cmds += 1
            gate_cmd = stripped.split(':', 1)[1].strip().strip('\"')
            if gate_cmd.startswith('./bin/g8s ') or gate_cmd.startswith('g8s '):
                parts = gate_cmd.split()
                if len(parts) >= 2 and parts[1] not in valid_commands:
                    print(f'::error::.g8s/verifier-classes.yml skill {cur_skill} gate_command references unknown subcommand: {parts[1]}')
                    err = True
            elif gate_cmd.startswith('skill-protocol:'):
                target_path = gate_cmd[len('skill-protocol:'):].strip()
                if not os.path.exists(target_path):
                    print(f'::error::.g8s/verifier-classes.yml skill {cur_skill} skill-protocol target missing: {target_path}')
                    err = True
            else:
                print(f'::error::.g8s/verifier-classes.yml skill {cur_skill} has unrecognized gate_command format: {gate_cmd}')
                err = True
    if seen_gate_cmds != len(required_skills):
        print(f'::error::.g8s/verifier-classes.yml expected {len(required_skills)} verification_skills gate_command entries, got {seen_gate_cmds}')
        err = True

if err:
    sys.exit(1)
"; then
    FAILED=$((FAILED + 1))
fi

# 15. MCP Tool Inventory & Harness Roles SSoT Parity (DELTA-34/35):
echo "--> [15/16] Verifying MCP Tool Inventory & Harness Roles SSoT parity..."
if ! python3 -c "
import json, re, sys

with open('internal/mcp/server.go', 'r', encoding='utf-8') as f:
    server_src = f.read()
mcp_tools = sorted(set(re.findall(r'\"(g8s_[a-z0-9_]+)\"\s*:\s*s\.\w+Tool', server_src)))
if not mcp_tools:
    print('::error::Failed to extract MCP tools from internal/mcp/server.go')
    sys.exit(1)

err = False
for doc_path in ['README.md', 'README.vi.md', 'docs/user-guide/mcp-tools.md']:
    with open(doc_path, 'r', encoding='utf-8') as df:
        doc_text = df.read()
    for tool in mcp_tools:
        if f'\`{tool}\`' not in doc_text:
            print(f'::error::{doc_path} is missing documented MCP tool: {tool}')
            err = True

with open('internal/harness/roles.go', 'r', encoding='utf-8') as rf:
    roles_src = rf.read()
code_roles = sorted(set(re.findall(r'\"([a-z0-9-]+)\"\s*:\s*\{', roles_src)))
with open('manifest.json', 'r', encoding='utf-8') as mf:
    manifest_data = json.load(mf)
manifest_roles = sorted(r.get('name') for r in manifest_data.get('roles', []) if isinstance(r, dict))

if code_roles != manifest_roles:
    print(f'::error::Role mismatch between internal/harness/roles.go ({code_roles}) and manifest.json ({manifest_roles})')
    err = True

if err:
    sys.exit(1)
"; then
    FAILED=$((FAILED + 1))
fi

# 16. DELTA-48 Declarative Model Adoption & Adapter-Neutrality Contract:
echo "--> [16/16] Verifying DELTA-48 Declarative Model Adoption & Adapter-Neutrality contract..."
if ! python3 -c "
import json, re, sys

err = False

with open('.g8s/agent-models.yml', 'r', encoding='utf-8') as f:
    cat_text = f.read()

m_ver = re.search(r'^catalog_version:\s*(\d+)', cat_text, re.M)
if not m_ver or int(m_ver.group(1)) < 3:
    print('::error::.g8s/agent-models.yml catalog_version must be >= 3 for DELTA-48')
    err = True

# Parse providers & models and profiles from .g8s/agent-models.yml (stdlib only)
section = None
cur_prov = None
cur_model = None
cur_prof = None
prov_models = {}
active_models = []
profiles = {}

for raw in cat_text.splitlines():
    line = raw.split('#', 1)[0].rstrip()
    if not line.strip():
        continue
    indent = len(line) - len(line.lstrip(' '))
    stripped = line.strip()
    if indent == 0:
        if stripped == 'providers:':
            section = 'providers'
        elif stripped == 'profiles:':
            section = 'profiles'
        else:
            section = None
        continue
    if section == 'providers':
        if indent == 2 and stripped.endswith(':'):
            cur_prov = stripped[:-1].strip().strip('\"')
            prov_models.setdefault(cur_prov, [])
            cur_model = None
        elif indent == 6 and stripped.startswith('- id:'):
            mid = stripped.split(':', 1)[1].strip().strip('\"')
            cur_model = {'provider': cur_prov, 'id': mid, 'family': '', 'cost_tier': '', 'status': ''}
            prov_models[cur_prov].append(mid)
            active_models.append(cur_model)
        elif indent == 8 and cur_model is not None and ':' in stripped:
            k, v = stripped.split(':', 1)
            k = k.strip()
            v = v.strip().strip('\"')
            if k in ('family', 'cost_tier', 'status'):
                cur_model[k] = v
    elif section == 'profiles':
        if indent == 2 and stripped.endswith(':'):
            cur_prof = stripped[:-1].strip().strip('\"')
            profiles[cur_prof] = {'provider': '', 'model': ''}
        elif indent == 4 and cur_prof is not None and ':' in stripped:
            k, v = stripped.split(':', 1)
            k = k.strip()
            v = v.strip().strip('\"')
            if k in ('provider', 'model'):
                profiles[cur_prof][k] = v

def match_model(pattern, mid):
    if pattern == mid:
        return True
    if pattern.endswith('/*') and mid.startswith(pattern[:-1]):
        return True
    return False

for pname, pdata in profiles.items():
    prov = pdata['provider']
    mod = pdata['model']
    if prov not in prov_models:
        print(f'::error::Profile {pname} references undeclared provider {prov}')
        err = True
    elif not any(match_model(pat, mod) for pat in prov_models[prov]):
        print(f'::error::Profile {pname} references undeclared model {mod} under provider {prov}')
        err = True

for m in active_models:
    if m['status'] == 'active' and (not m['family'] or not m['cost_tier']):
        print(f\"::error::Active catalog model {m['provider']}/{m['id']} must declare both family and cost_tier\")
        err = True

with open('offer/templates/providers.example.json', 'r', encoding='utf-8') as f:
    tpl = json.load(f)
pd_provs = [p for p in tpl.get('providers', []) if p.get('class') == 'platform_dispatch']
if len(pd_provs) < 3:
    print(f'::error::offer/templates/providers.example.json must declare >= 3 peer platform_dispatch providers (found {len(pd_provs)})')
    err = True
for p in pd_provs:
    if p.get('name') == 'agy' and p.get('default_model') != 'gemini-4-hydrogen-high':
        print(f\"::error::offer/templates/providers.example.json agy default_model must be gemini-4-hydrogen-high (found {p.get('default_model')})\")
        err = True

banned_phrases = [
    'natively designed to supervise and isolate',
    'agy subdispatch',
    'AGY_MCP_ALLOW_WORKSPACE_WRITE=1',
]
target_docs = [
    'docs/integrations/antigravity.md',
    'docs/quickstart.md',
    'docs/user-guide/providers.md',
    'docs/user-guide/effort.md',
    'docs/user-guide/cli-reference.md',
    'offer/ONBOARDING.md',
    'offer/templates/providers.example.json',
]
for doc in target_docs:
    with open(doc, 'r', encoding='utf-8') as df:
        txt = df.read()
    for phrase in banned_phrases:
        if phrase in txt:
            print(f'::error::{doc} contains banned adapter-exclusivity phrase: {phrase}')
            err = True
    for lineno, line in enumerate(txt.splitlines(), 1):
        if 'gemini-3.8-flash' in line and 'deprecated' not in line.lower() and 'legacy' not in line.lower():
            print(f'::error::{doc}:{lineno} recommends deprecated gemini-3.8-flash without legacy/deprecated qualifier')
            err = True

if err:
    sys.exit(1)
"; then
    FAILED=$((FAILED + 1))
fi

# 17. DELTA-48 Declarative Model Adoption: Zero occurrences of 'gemini-3.8-'
#     in non-test .go files under cmd/g8s/, internal/initwiz/, internal/completion/,
#     internal/controlplane/, internal/conv/, and internal/harness/.
echo "--> [17/17] Verifying zero 'gemini-3.8-' in non-test .go files (DELTA-48)..."
if ! python3 -c "
import os, sys

target_dirs = [
    'cmd/g8s',
    'internal/initwiz',
    'internal/completion',
    'internal/controlplane',
    'internal/conv',
    'internal/harness',
]

err = False
for d in target_dirs:
    if not os.path.isdir(d):
        continue
    for root, dirs, files in os.walk(d):
        # Skip test files
        for f in files:
            if f.endswith('_test.go'):
                continue
            if f.endswith('.go'):
                path = os.path.join(root, f)
                with open(path, 'r', encoding='utf-8') as fp:
                    content = fp.read()
                if 'gemini-3.8-' in content:
                    print(f'::error::{path} contains deprecated gemini-3.8- reference')
                    err = True

if err:
    sys.exit(1)
"; then
    FAILED=$((FAILED + 1))
fi

# 18. #921 Trust-Boundary Parity & Live Surface Coverage: .g8s/trust-boundaries.yml
#     matches DefaultTrustBoundaries in internal/lane/lane.go 1:1, every pattern matches
#     tracked files on disk, and all core security/trust packages are registered.
echo "--> [18/18] Verifying .g8s/trust-boundaries.yml parity with DefaultTrustBoundaries and security surfaces (#921)..."
if ! python3 -c "
import glob, re, sys

with open('.g8s/trust-boundaries.yml', 'r', encoding='utf-8') as f:
    yml_lines = []
    in_section = False
    for line in f:
        s = line.strip()
        if s.startswith('#') or not s:
            continue
        if s == 'trust_boundaries:':
            in_section = True
            continue
        if in_section and s.startswith('- '):
            val = s[2:].strip().strip('\"').strip(\"'\")
            yml_lines.append(val)

with open('internal/lane/lane.go', 'r', encoding='utf-8') as f:
    lane_go = f.read()

m = re.search(r'var DefaultTrustBoundaries = \[\]string\{(.*?)\}', lane_go, re.S)
if not m:
    print('::error::DefaultTrustBoundaries not found in internal/lane/lane.go')
    sys.exit(1)
go_lines = re.findall(r'\"([^\"]+)\"', m.group(1))

err = False
if yml_lines != go_lines:
    print(f'::error::.g8s/trust-boundaries.yml ({yml_lines}) != DefaultTrustBoundaries ({go_lines})')
    err = True

for pat in yml_lines:
    matches = glob.glob(pat)
    if not matches:
        print(f'::error::trust boundary pattern {pat!r} matches zero files on disk')
        err = True

required = [
    'internal/receipt/*',
    'internal/worker/diff_firewall*',
    'internal/sandbox/*',
    'internal/signing/*',
    'internal/charter/*',
    'internal/fsops/*',
    'internal/verifier/*',
    'internal/premise/*',
    'internal/provider/conformance/*',
    'internal/harness/*',
    'internal/dispatch/*',
    'internal/memory/*',
    'internal/server/*',
    'cmd/g8s/deliver.go',
    'scripts/install.sh',
]
yml_set = set(yml_lines)
for req in required:
    if req not in yml_set:
        print(f'::error::core security boundary {req!r} missing from .g8s/trust-boundaries.yml')
        err = True

if err:
    sys.exit(1)
print(f'Trust boundaries verified: {len(yml_lines)} patterns synchronized and grounded on disk.')
"; then
    FAILED=$((FAILED + 1))
fi

# 19. #945 ToS Hygiene & Vendor-Neutral Gateway Separation:
#     Prevent subscription-proxy prefixes (cu/, cc/, cx/), CLIPROXY_API_KEY,
#     AgentService, or personal fork InstallHints from re-entering tracked public files.
echo "--> [19/19] Verifying ToS hygiene & vendor-neutral gateway separation (#945)..."
if ! python3 - <<'PY'; then
import os, re, subprocess, sys

files = subprocess.check_output(['git', 'ls-files'], text=True).splitlines()
skip_prefixes = ('plans/', 'reference/', 'sites/')
skip_exact = {'CHANGELOG.md', 'go.sum', 'tools/ci_doc_contract_check.sh'}
literal_bans = [
    'CLIPROXY_API_KEY',
    'AgentService',
    'https://github.com/tamld/agy',
]
prefix_re = re.compile(r'(?<![A-Za-z0-9._/-])(cu|cc|cx)/')

scanned = 0
err = False
for path in files:
    if not path or path.startswith(skip_prefixes) or path in skip_exact:
        continue
    if not os.path.isfile(path):
        continue
    with open(path, 'rb') as fp:
        raw = fp.read()
    if b'\x00' in raw:
        continue
    scanned += 1
    txt = raw.decode('utf-8', errors='replace')
    for lineno, line in enumerate(txt.splitlines(), 1):
        for tok in literal_bans:
            if tok in line:
                print(f'::error::{path}:{lineno} contains banned token {tok!r} (#945)')
                err = True
        m = prefix_re.search(line)
        if m:
            print(f'::error::{path}:{lineno} contains banned proxy prefix {m.group(0)!r} (#945)')
            err = True

if err:
    sys.exit(1)
print(f'ToS hygiene verified: 0 banned proxy prefixes/tokens across {scanned} tracked public files.')
PY
    FAILED=$((FAILED + 1))
fi

if [ "$FAILED" -gt 0 ]; then
    echo ""
    echo "[DOC-CONTRACT] FAILED: $FAILED contract violation(s) found."
    exit 1
fi

echo "[DOC-CONTRACT] PASSED: All documentation-code contracts synchronized."
exit 0
