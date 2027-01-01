#!/usr/bin/env bash
#
# tools/pre_push.sh — Local Pre-Push CI/CD Quality Gate Harness
#
# Local pre-push parity with .github/workflows/quality.yml (ADR-0031 two lanes).
# Docs lane: hygiene, AI/brief lint, doc-contract, claims, version sync, link integrity.
# Build lane: above doc gates + format, layer, vet, golangci (gosec/staticcheck), semgrep,
#   tests/coverage (80%), optional -race, dogfood, optional cross-platform.
# Every check runs, and the end lists all that failed: one run, not one failure for each push.
# tools/local_gate_test.sh fails when quality.yml runs a check script that is missing here.
# CI-only (not claimed here): gitleaks, govulncheck, CodeQL, fuzzing, D-09 reflection.
#
# Usage:
#   ./tools/pre_push.sh              # Run full suite before push
#   ./tools/pre_push.sh --fast       # Fast mode (skips -race & cross-platform)
#   ./tools/pre_push.sh --lint       # Everything except the Go tests and builds (minutes)
#   ./tools/pre_push.sh --impacted   # Scope Go tests via .g8s/feature-map.yml (fallback to full on hotspots/core)
#   ./tools/pre_push.sh --fix        # Auto-format with gofmt & gofumpt first
#

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

# Unset git hook environment variables so sub-tests (e.g. TestCleanupWorktrees) don't bleed into git repo
unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES GIT_PREFIX

# Ensure tools in GOPATH/bin are available
GOPATH_BIN="$(go env GOPATH)/bin"
export PATH="$GOPATH_BIN:$PATH"
export GOTOOLCHAIN="${GOTOOLCHAIN:-auto}"

FAST_MODE=0
LINT_MODE=0
AUTO_FIX=0
IMPACTED_MODE=0
IMPACTED_PLAN_ONLY=0
IMPACTED_OVERRIDE_PATHS=""
VERIFY_SCOPED_LOG=""
RESOLVE_EXPECTED_PKGS=0
# Build-lane step count (--fast skips race + cross-platform sub-steps only).
BUILD_STEPS=8

while [ $# -gt 0 ]; do
    case "$1" in
        --fast|-f)
            FAST_MODE=1
            shift
            ;;
        --lint)
            LINT_MODE=1
            shift
            ;;
        --fix)
            AUTO_FIX=1
            shift
            ;;
        --impacted)
            IMPACTED_MODE=1
            shift
            ;;
        --impacted-plan)
            IMPACTED_MODE=1
            IMPACTED_PLAN_ONLY=1
            shift
            if [ $# -gt 0 ] && [ "${1:-}" = "--paths" ]; then
                if [ $# -lt 2 ]; then
                    echo "ERROR: --paths requires a comma-separated path list" >&2
                    exit 1
                fi
                IMPACTED_OVERRIDE_PATHS="$2"
                shift 2
            fi
            ;;
        --verify-scoped-log)
            if [ $# -lt 2 ]; then
                echo "ERROR: --verify-scoped-log requires a log file path" >&2
                exit 1
            fi
            VERIFY_SCOPED_LOG="$2"
            shift 2
            break
            ;;
        --resolve-expected-pkgs)
            RESOLVE_EXPECTED_PKGS=1
            shift
            break
            ;;
        --help|-h)
            echo "Usage: $0 [--fast|-f] [--lint] [--impacted] [--fix] [--help|-h]"
            echo ""
            echo "Options:"
            echo "  --fast, -f    Skip race detector, runtime feature/claims/benchmark audit, and Linux/Darwin cross-build (keeps Windows smoke build)"
            echo "  --lint        Everything except the Go tests and builds"
            echo "  --impacted    Scope Go tests to impacted features/consumers via .g8s/feature-map.yml"
            echo "                (falls back to full ./... suite on hotspots, core/shared packages, or unmapped paths)"
            echo "  --fix         Auto-apply gofmt and gofumpt fixes before checking"
            echo "  --help, -h    Show this help message"
            exit 0
            ;;
        *)
            echo "Unknown argument: $1"
            echo "Run '$0 --help' for usage."
            exit 1
            ;;
    esac
done

# resolve_impacted_packages prints either "FULL|<reason>" or "SCOPED|<space-separated ./pkg/... list>".
resolve_impacted_packages() {
    local override_csv="${1:-}"
    if [ ! -f ".g8s/feature-map.yml" ]; then
        echo "FULL|missing .g8s/feature-map.yml"
        return 0
    fi
    if ! command -v python3 >/dev/null 2>&1; then
        echo "FULL|python3 unavailable"
        return 0
    fi
    local g8s_bin="${G8S_IMPACTED_G8S_BIN:-./bin/g8s}"
    if [ ! -x "$g8s_bin" ] || ! "$g8s_bin" feature help >/dev/null 2>&1; then
        echo "FULL|g8s binary unavailable ($g8s_bin)"
        return 0
    fi

    python3 - "$override_csv" "$g8s_bin" "${G8S_IMPACTED_GIT_BIN:-git}" <<'PY'
import glob
import json
import os
import subprocess
import sys

override_csv = sys.argv[1].strip()
g8s_bin = sys.argv[2]
git_bin = sys.argv[3]

def run_lines(cmd):
    try:
        proc = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
    except OSError:
        return None
    if proc.returncode != 0:
        return None
    return [ln.strip() for ln in proc.stdout.splitlines() if ln.strip()]

if override_csv == "__EMPTY__":
    changed = []
elif override_csv:
    changed = [p.strip() for p in override_csv.split(",") if p.strip()]
else:
    base_lines = run_lines([git_bin, "diff", "--no-renames", "--name-only", "origin/main...HEAD"])
    wt_lines = run_lines([git_bin, "diff", "--no-renames", "--name-only"])
    st_lines = run_lines([git_bin, "diff", "--no-renames", "--cached", "--name-only"])
    ut_lines = run_lines([git_bin, "ls-files", "--others", "--exclude-standard"])
    if base_lines is None or wt_lines is None or st_lines is None or ut_lines is None:
        print("FULL|git changed-path discovery failed")
        sys.exit(0)
    changed = sorted(set(base_lines + wt_lines + st_lines + ut_lines))

if not changed:
    print("FULL|no diff vs origin/main")
    sys.exit(0)

full_trigger_exact = {"go.mod", "go.sum", "offer.go", "offer_test.go", "Makefile", ".golangci.yml"}
for p in changed:
    if "," in p:
        print("FULL|comma in changed path")
        sys.exit(0)
    if p in full_trigger_exact or ("/" not in p and p.endswith(".go")):
        print(f"FULL|root build/module file changed ({p})")
        sys.exit(0)

def safe_run(cmd):
    try:
        return subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
    except (OSError, subprocess.SubprocessError):
        return None

csv_arg = ",".join(changed)
col_proc = safe_run([g8s_bin, "feature", "collisions", "--file", ".g8s/feature-map.yml", "--paths", csv_arg, "--json"])
if col_proc is None or col_proc.returncode != 0:
    print("FULL|feature collisions query failed")
    sys.exit(0)

try:
    col = json.loads(col_proc.stdout)
except Exception:
    print("FULL|invalid collisions JSON")
    sys.exit(0)

if not isinstance(col, dict) or "features" not in col or "hotspots" not in col or "touches" not in col:
    print("FULL|malformed collisions schema")
    sys.exit(0)

if col.get("unmapped_paths"):
    print("FULL|unmapped paths present")
    sys.exit(0)

touches = col.get("touches")
if not isinstance(touches, list) or len(touches) != len(changed):
    print("FULL|incomplete collisions touch mapping")
    sys.exit(0)
for t_entry in touches:
    if not isinstance(t_entry, dict) or (not t_entry.get("features") and not t_entry.get("hotspots")):
        print("FULL|untouched/unowned path in collisions response")
        sys.exit(0)

for hs in col.get("hotspots") or []:
    hid = hs.get("id", "") if isinstance(hs, dict) else str(hs)
    print(f"FULL|hotspot touched ({hid or 'unknown'})")
    sys.exit(0)

seed_features = list(col.get("features") or [])
if not seed_features:
    print("FULL|no feature-owned paths in diff")
    sys.exit(0)

core_features = {"FEAT-CONTROLPLANE-01", "FEAT-HARNESS-CORE-01", "FEAT-FSOPS-01"}
for fid in seed_features:
    if fid in core_features:
        print(f"FULL|core shared feature touched ({fid})")
        sys.exit(0)

all_features = set(seed_features)
pkgs = set()

def add_pkg_from_path(rel):
    rel = rel.lstrip("./")
    if rel.startswith("cmd/g8s/") or rel == "cmd/g8s":
        pkgs.add("./cmd/g8s/...")
    elif rel.startswith("internal/"):
        parts = rel.split("/")
        if len(parts) >= 2 and parts[1] and "*" not in parts[1]:
            pkgs.add(f"./internal/{parts[1]}/...")

for p in changed:
    if p.endswith(".go"):
        add_pkg_from_path(p)

inspected = {}
queue = list(seed_features)
while queue:
    fid = queue.pop(0)
    if fid in inspected:
        continue
    iproc = safe_run([g8s_bin, "feature", "inspect", fid, "--file", ".g8s/feature-map.yml", "--json"])
    if iproc is None or iproc.returncode != 0:
        print(f"FULL|feature inspect failed for {fid}")
        sys.exit(0)
    try:
        idata = json.loads(iproc.stdout)
    except Exception:
        print(f"FULL|invalid inspect JSON for {fid}")
        sys.exit(0)
    if not isinstance(idata, dict) or not isinstance(idata.get("feature"), dict):
        print(f"FULL|malformed inspect schema for {fid}")
        sys.exit(0)
    feat_obj = idata["feature"]
    if feat_obj.get("id") != fid or not isinstance(feat_obj.get("interfaces"), dict) or "transitive_consumers" not in idata:
        print(f"FULL|incomplete inspect payload for {fid}")
        sys.exit(0)
    inspected[fid] = idata
    for tc in idata.get("transitive_consumers") or []:
        if tc in core_features:
            print(f"FULL|core shared consumer impacted ({tc})")
            sys.exit(0)
        if tc not in all_features:
            all_features.add(tc)
            queue.append(tc)

if len(all_features) > 6:
    print(f"FULL|wide blast radius ({len(all_features)} features impacted)")
    sys.exit(0)

for fid, idata in inspected.items():
    feat = idata["feature"]
    ifaces = feat["interfaces"]
    for gp in ifaces.get("go_packages") or []:
        gp = gp.strip().lstrip("./").rstrip("/")
        if gp:
            pkgs.add(f"./{gp}/...")
    if fid in seed_features:
        for vpath in (feat.get("visible_tests") or []):
            add_pkg_from_path(vpath)

if not pkgs:
    print("FULL|no scoped Go packages resolved on build lane")
    sys.exit(0)

sorted_pkgs = sorted(pkgs)
list_proc = safe_run([os.environ.get("G8S_IMPACTED_GO_BIN", "go"), "list", "-f", "{{.Dir}}|{{len .TestGoFiles}}|{{len .XTestGoFiles}}"] + sorted_pkgs)
if list_proc is None or list_proc.returncode != 0 or "matched no packages" in (list_proc.stderr or ""):
    print("FULL|scoped package target failed go list validation")
    sys.exit(0)

list_lines = [ln.strip() for ln in list_proc.stdout.splitlines() if ln.strip()]
if not list_lines:
    print("FULL|scoped package target resolved zero Go packages")
    sys.exit(0)

total_test_files = 0
for ln in list_lines:
    parts = ln.split("|")
    if len(parts) != 3:
        print("FULL|malformed go list validation output")
        sys.exit(0)
    try:
        total_test_files += int(parts[1]) + int(parts[2])
    except ValueError:
        print("FULL|malformed go list test counts")
        sys.exit(0)
if total_test_files == 0:
    print("FULL|scoped packages contain zero Go test files")
    sys.exit(0)

print("SCOPED|" + " ".join(sorted_pkgs))
PY
}

# verify_scoped_test_log validates structured `go test -json` event streams:
# - rejects any non-JSON line (e.g. "matched no packages" or build error text),
# - rejects any Action=="fail" event,
# - ignores arbitrary text inside Action=="output" (defeating forged "--- PASS:" via t.Log),
# - requires >=1 test-level Action=="pass" (non-empty Test) AND, for every expected test-bearing
#   import path passed after log_file, requires both package-level Action=="pass" and >=1 test-level Action=="pass".
verify_scoped_test_log() {
    local log_file="$1"
    shift || true
    if [ ! -f "$log_file" ]; then
        echo "missing test log: $log_file" >&2
        return 1
    fi
    python3 - "$log_file" "$@" <<'PY'
import json
import sys

log_path = sys.argv[1]
expected_test_pkgs = [p.strip() for p in sys.argv[2:] if p.strip()]

pkg_passed = set()
test_passes_by_pkg = {}
total_test_passes = 0
line_count = 0

with open(log_path, "r", encoding="utf-8", errors="replace") as fh:
    for idx, raw in enumerate(fh, 1):
        ln = raw.strip()
        if not ln:
            continue
        line_count += 1
        try:
            ev = json.loads(ln)
        except Exception:
            sys.stderr.write(f"non-JSON line {idx} in go test -json stream: {ln[:120]}\n")
            sys.exit(1)
        if not isinstance(ev, dict):
            sys.stderr.write(f"non-object JSON event on line {idx}\n")
            sys.exit(1)
        action = ev.get("Action")
        pkg = ev.get("Package")
        test_name = ev.get("Test")
        if action == "fail":
            sys.stderr.write(f"failing event detected for package={pkg} test={test_name}\n")
            sys.exit(1)
        if action == "pass" and isinstance(pkg, str) and pkg:
            if isinstance(test_name, str) and test_name:
                total_test_passes += 1
                test_passes_by_pkg[pkg] = test_passes_by_pkg.get(pkg, 0) + 1
            elif test_name is None or test_name == "":
                pkg_passed.add(pkg)

if line_count == 0 or not pkg_passed:
    sys.stderr.write("scoped go test -json stream produced zero passing package events\n")
    sys.exit(1)
if total_test_passes < 1:
    sys.stderr.write("scoped go test -json stream executed zero test-level Action=pass verdicts\n")
    sys.exit(1)

for req_pkg in expected_test_pkgs:
    if req_pkg not in pkg_passed:
        sys.stderr.write(f"expected test package did not emit package-level Action=pass: {req_pkg}\n")
        sys.exit(1)
    if test_passes_by_pkg.get(req_pkg, 0) < 1:
        sys.stderr.write(f"expected test package had zero test-level Action=pass verdicts (all skipped/vacuous): {req_pkg}\n")
        sys.exit(1)

print(f"PASS_COUNT={total_test_passes}")
PY
}

# resolve_expected_test_pkgs runs `go list` on scoped target patterns, checks exit status AND
# "matched no packages" stderr BEFORE emitting any stdout, and outputs newline-separated
# test-bearing import paths. On nonzero exit, stderr warning, or empty package list, partial
# stdout is discarded and status 1 is returned so callers fall back cleanly to FULL (./...).
resolve_expected_test_pkgs() {
    if [ $# -eq 0 ]; then
        return 1
    fi
    local go_bin="${G8S_IMPACTED_GO_BIN:-go}"
    local out err_file rc
    err_file=$(mktemp)
    set +e
    out=$(CGO_ENABLED=0 "$go_bin" list -f '{{if or (gt (len .TestGoFiles) 0) (gt (len .XTestGoFiles) 0)}}{{.ImportPath}}{{end}}' "$@" 2>"$err_file")
    rc=$?
    set -e
    if [ "$rc" -ne 0 ] || grep -qi "matched no packages" "$err_file" 2>/dev/null; then
        rm -f "$err_file"
        return 1
    fi
    rm -f "$err_file"
    local filtered
    filtered=$(printf '%s\n' "$out" | awk 'NF > 0')
    if [ -z "$filtered" ]; then
        return 1
    fi
    printf '%s\n' "$filtered"
    return 0
}

if [ "$RESOLVE_EXPECTED_PKGS" -eq 1 ]; then
    resolve_expected_test_pkgs "$@"
    exit $?
fi

if [ -n "$VERIFY_SCOPED_LOG" ]; then
    verify_scoped_test_log "$VERIFY_SCOPED_LOG" "$@"
    exit $?
fi

if [ "$IMPACTED_PLAN_ONLY" -eq 1 ]; then
    resolve_impacted_packages "$IMPACTED_OVERRIDE_PATHS"
    exit 0
fi

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
BOLD='\033[1m'
NC='\033[0m' # No Color

FAILURES=()
NOT_RUN=()
STEP_FAILED=0

# A pass that follows a failure belongs to the same check.
pass() {
    if [ "$STEP_FAILED" -eq 1 ]; then
        STEP_FAILED=0
        return 0
    fi
    printf "  ${GREEN}✓${NC} %s\n" "$1"
}

fail() {
    printf "  ${RED}✗ [FAILED]${NC} %s\n" "$1"
    FAILURES+=("$1")
    STEP_FAILED=1
}

# finish ends the run with the list of every failed check.
finish() {
    echo ""
    if [ "${#NOT_RUN[@]}" -gt 0 ]; then
        echo "Not run here, only CI checks it:"
        printf '  - %s\n' "${NOT_RUN[@]}"
    fi
    if [ "${#FAILURES[@]}" -gt 0 ]; then
        echo -e "${RED}${BOLD}Pre-push checks FAILED (${#FAILURES[@]}).${NC} Fix them together before pushing:"
        printf '  - %s\n' "${FAILURES[@]}"
        exit 1
    fi
    echo -e "${GREEN}${BOLD}✓ ALL PRE-PUSH CHECKS PASSED ($1).${NC}"
    exit 0
}

# check starts one command as one check beside the others, at most G8S_GATE_JOBS at a time.
# collect waits and shows the output of those that failed.
CHECK_DIR=""
CHECK_NAMES=()
CHECK_PIDS=()
check() {
    [ -n "$CHECK_DIR" ] || CHECK_DIR=$(mktemp -d)
    while [ "$(jobs -rp | wc -l)" -ge "${G8S_GATE_JOBS:-4}" ]; do
        sleep 0.2
    done
    CHECK_NAMES+=("$1")
    shift
    "$@" >"$CHECK_DIR/${#CHECK_NAMES[@]}" 2>&1 </dev/null &
    CHECK_PIDS+=("$!")
}

collect() {
    local i
    for i in "${!CHECK_PIDS[@]}"; do
        if wait "${CHECK_PIDS[$i]}"; then
            pass "${CHECK_NAMES[$i]}"
        else
            cat "$CHECK_DIR/$((i + 1))"
            fail "${CHECK_NAMES[$i]}"
            STEP_FAILED=0
        fi
    done
    rm -rf "$CHECK_DIR"
    CHECK_DIR=""
    CHECK_NAMES=()
    CHECK_PIDS=()
}

# Checks of both lanes: they read the tree and change nothing.
both_lanes_checks() {
    check "Doc-code contract" bash tools/ci_doc_contract_check.sh
    check "Quantitative claims" bash tools/claims_check.sh
    check "Brief anti-patterns" bash tools/brief_lint.sh docs/ spec/ docs/decisions/ skills/
    check "AI anti-patterns" bash tools/ai_lint.sh
    check "AI lint self-test" bash tools/ai_lint_test.sh
    check "Brief lint self-test" bash tools/brief_lint_test.sh
    check "Link integrity" bash tools/ci_link_integrity.sh
    check "Version sync" bash tools/ci_version_sync_check.sh
    check "Feature map in sync" bash tools/ci_feature_map_sync.sh
    check "Platform matrix" bash tools/ci_platform_matrix_check.sh
    check "Workflow supply chain" bash tools/ci_workflow_supply_check.sh
    check "Semgrep policy" bash tools/ci_semgrep_check.sh
    check "Local gate covers CI" bash tools/local_gate_test.sh
}

build_lane_checks() {
    check "Layer ownership" bash tools/ci_layer_check.sh
    check "Layer self-test" bash tools/ci_layer_check_test.sh
    check "Semgrep self-test" bash tools/ci_semgrep_check_test.sh
    check "Safe-merge self-test" bash tools/safe_merge_test.sh
}

documented_commands() {
    local bin_dir rc=0
    bin_dir=$(mktemp -d)
    CGO_ENABLED=0 go build -o "$bin_dir/g8s" ./cmd/g8s && python3 tools/doc_commands_check.py --bin "$bin_dir/g8s" || rc=$?
    rm -rf "$bin_dir"
    return "$rc"
}

step() {
    STEP_FAILED=0
    printf "\n${BLUE}${BOLD}[%s] %s${NC}\n" "$1" "$2"
}

# ADR-0031: CI/CD two-lane detection (Docs Lane vs Build Lane)
DETECTED_LANE_RAW="$(bash tools/ci_lane_detect.sh origin/main 2>/dev/null || echo "lane=build")"
if [ "$DETECTED_LANE_RAW" = "lane=docs" ] || [ "$DETECTED_LANE_RAW" = "docs" ]; then
    DETECTED_LANE="docs"
else
    DETECTED_LANE="build"
fi

if [ "$DETECTED_LANE" = "docs" ]; then
    echo -e "${BOLD}======================================================${NC}"
    echo -e "${BOLD}       g8s Pre-Push Verification Harness (DOCS)       ${NC}"
    echo -e "${BOLD}======================================================${NC}"
    # 1. Git Hygiene Gate
    step "1/2" "Verifying Git Hygiene..."
    for f in coverage.out cover.out *.cover; do
        if git diff --cached --name-only | grep -q "^$f\$"; then
            fail "Test artifact $f is staged for commit. Remove it and add to .gitignore."
        fi
    done
    UNTRACKED=$(git status --porcelain -uall 2>&1 | grep -c '^??' || true)
    if [ "$UNTRACKED" -gt 15 ]; then
        fail "Too many untracked files ($UNTRACKED > 15). Clean up or gitignore."
    fi
    pass "Git hygiene clean"

    step "2/2" "Checking documents and contracts..."
    both_lanes_checks
    if [ "$LINT_MODE" -eq 0 ]; then
        check "Documented commands exist" documented_commands
    fi
    collect
    finish "docs lane"
fi

echo -e "${BOLD}======================================================${NC}"
echo -e "${BOLD}       g8s Pre-Push Verification Harness (BUILD)      ${NC}"
echo -e "${BOLD}======================================================${NC}"

# 1. Git Hygiene Gate
step "1/${BUILD_STEPS}" "Verifying Git Hygiene..."
for f in coverage.out cover.out *.cover; do
    if git diff --cached --name-only | grep -q "^$f\$"; then
        fail "Test artifact $f is staged for commit. Remove it and add to .gitignore."
    fi
done
UNTRACKED=$(git status --porcelain -uall 2>&1 | grep -c '^??' || true)
if [ "$UNTRACKED" -gt 15 ]; then
    fail "Too many untracked files ($UNTRACKED > 15). Clean up or gitignore."
fi
pass "Git hygiene clean"

# 2. Formatting Gate
step "2/${BUILD_STEPS}" "Verifying Code Formatting (gofmt & gofumpt)..."
if [ "$AUTO_FIX" -eq 1 ]; then
    gofmt -w .
    if command -v gofumpt >/dev/null 2>&1; then
        gofumpt -w .
    fi
fi
UNFORMATTED=$(gofmt -l . | grep -v '^reference/' || true)
if [ -n "$UNFORMATTED" ]; then
    echo "Unformatted files found by gofmt:"
    echo "$UNFORMATTED"
    fail "Files above are not gofmt-clean. Run 'gofmt -w <file>' or '$0 --fix'."
fi
if ! bash tools/gofumpt_check.sh .; then
    fail "gofumpt is missing or files are not clean. Run 'gofumpt -w <file>' or '$0 --fix'."
fi
pass "gofmt and gofumpt formatting clean"

# 3. Documents, contracts, policies
step "3/${BUILD_STEPS}" "Checking documents, contracts and policies..."
both_lanes_checks
build_lane_checks
collect

# 4. Pure-Go Vet Gate
step "4/${BUILD_STEPS}" "Running Pure-Go Vet Gate (CGO_ENABLED=0)..."
if ! CGO_ENABLED=0 go vet ./...; then
    fail "go vet reported errors."
fi
pass "go vet clean"

# 5. GolangCI-Lint & Gosec SAST Quality Gate
step "5/${BUILD_STEPS}" "Running GolangCI-Lint & Gosec SAST Quality Gate..."
LINTER_BIN=""
if [ -x "$GOPATH_BIN/golangci-lint" ]; then
    LINTER_BIN="$GOPATH_BIN/golangci-lint"
elif command -v golangci-lint >/dev/null 2>&1; then
    LINTER_BIN="golangci-lint"
fi

if [ -n "$LINTER_BIN" ]; then
    GO_MOD_TOOLCHAIN="go$(awk '/^go / {print $2}' go.mod)"
    WANTED_LINTER=$(awk '/golangci-lint-action/ {found=1} found && /version:/ {sub("v", "", $2); print $2; exit}' .github/workflows/quality.yml)
    if ! "$LINTER_BIN" version 2>/dev/null | grep -qF "$WANTED_LINTER"; then
        echo "  -> CI runs golangci-lint $WANTED_LINTER, this is another version; the findings can differ"
    fi
    # CI lints on Linux. Files for the other systems are seen only here.
    for target in linux windows darwin; do
        if ! GOOS="$target" GOTOOLCHAIN="$GO_MOD_TOOLCHAIN" "$LINTER_BIN" run --timeout=10m; then
            fail "golangci-lint (including gosec) reported issues for $target."
        fi
        pass "golangci-lint + gosec clean for $target"
    done
else
    fail "golangci-lint not found (install to $GOPATH_BIN or PATH). quality.yml requires gosec/staticcheck/errcheck."
fi

if [ "$LINT_MODE" -eq 1 ]; then
    finish "lint only: no Go tests, no builds"
fi

# 6. Dual-Pass Test Suite & Coverage Verification
step "6/${BUILD_STEPS}" "Running Dual-Pass Test Suite & Coverage Verification..."
SCOPED_RUN=0
TEST_TARGETS=("./...")
RACE_TARGETS=("./internal/...")
if [ "$IMPACTED_MODE" -eq 1 ]; then
    IMPACTED_PLAN="$(resolve_impacted_packages "" 2>/dev/null || echo 'FULL|planner invocation failed')"
    IMPACTED_KIND="${IMPACTED_PLAN%%|*}"
    IMPACTED_DETAIL="${IMPACTED_PLAN#*|}"
    if [ "$IMPACTED_KIND" = "SCOPED" ] && [ -n "$IMPACTED_DETAIL" ]; then
        SCOPED_RUN=1
        read -r -a TEST_TARGETS <<< "$IMPACTED_DETAIL"
        RACE_TARGETS=()
        for pkg in "${TEST_TARGETS[@]}"; do
            if [[ "$pkg" == ./internal/* ]]; then
                RACE_TARGETS+=("$pkg")
            fi
        done
        echo "  -> Scoped (--impacted via .g8s/feature-map.yml): ${TEST_TARGETS[*]}"
    else
        echo "  -> --impacted fallback to full suite (${IMPACTED_DETAIL})"
    fi
fi

echo "  -> Pass 1: Pure-Go (Zero-CGO) with coverage..."
COV_FILE=$(mktemp)
AUDIT_BIN=""
trap 'rm -f "$COV_FILE" "${AUDIT_BIN:-}"' EXIT
EXPECTED_TEST_PKGS=()
if [ "$SCOPED_RUN" -eq 1 ]; then
    set +e
    EXPECTED_RAW=$(resolve_expected_test_pkgs "${TEST_TARGETS[@]}")
    EXPECTED_RC=$?
    set -e
    if [ "$EXPECTED_RC" -eq 0 ] && [ -n "$EXPECTED_RAW" ]; then
        while IFS= read -r tpkg; do
            [ -n "$tpkg" ] && EXPECTED_TEST_PKGS+=("$tpkg")
        done <<< "$EXPECTED_RAW"
    fi
    if [ "$EXPECTED_RC" -ne 0 ] || [ "${#EXPECTED_TEST_PKGS[@]}" -eq 0 ]; then
        echo "  -> --impacted execution-stage go list failed or resolved zero test packages; falling back to full suite (./...)"
        EXPECTED_TEST_PKGS=()
        SCOPED_RUN=0
        TEST_TARGETS=("./...")
        RACE_TARGETS=("./internal/...")
    fi
fi
if [ "$SCOPED_RUN" -eq 1 ]; then
    set +e
    CGO_ENABLED=0 go test -json -count=1 -cover "${TEST_TARGETS[@]}" >"$COV_FILE" 2>&1
    TEST_EXIT=$?
    set -e
else
    set +e
    CGO_ENABLED=0 go test -count=1 -v -cover "${TEST_TARGETS[@]}" >"$COV_FILE" 2>&1
    TEST_EXIT=$?
    set -e
fi
if [ "$TEST_EXIT" -ne 0 ]; then
    echo "  --- Failing Test Diagnostics ---" >&2
    grep -E "(--- FAIL:|^FAIL[[:space:]]|\"Action\":\"fail\"|panic:)" -B 1 -A 6 "$COV_FILE" >&2 || tail -n 40 "$COV_FILE" >&2
    fail "CGO_ENABLED=0 tests failed."
fi
pass "Pure-Go tests passed"

if [ "$TEST_EXIT" -ne 0 ]; then
    echo "  -> Coverage and audit skipped: they need a green test run"
elif [ "$SCOPED_RUN" -eq 0 ]; then
    echo "  -> Checking aggregate coverage >= 80% (matching CI Quality Gate)..."
    COV_RESULT=$(awk '
      /^ok[ \t]/ && !/cmd\/g8s/ {
        for (i = 1; i <= NF; i++) {
          if ($i ~ /^coverage:/) {
            pct = $(i+1)
            gsub(/%/, "", pct)
            total += pct
            count++
            break
          }
        }
      }
      END {
        if (count == 0) exit 1
        avg = total / count
        printf "%.2f %d", avg, count
      }
    ' "$COV_FILE" || true)

    if [ -z "$COV_RESULT" ]; then
        fail "Coverage extraction failed."
    fi

    avg=$(echo "$COV_RESULT" | awk '{print $1}')
    count=$(echo "$COV_RESULT" | awk '{print $2}')
    echo "     Aggregate coverage: ${avg}% across ${count} packages (cmd/g8s excluded)"

    if awk -v a="$avg" 'BEGIN { exit !(a+0 < 80) }'; then
        fail "Aggregate coverage ${avg}% is below 80% threshold."
    fi
    pass "Coverage threshold met (${avg}% >= 80%)"
    # The baseline was measured on Linux; other systems compile other files.
    if ! bash tools/ci_coverage_ratchet.sh --baseline .g8s/coverage-baseline --current "$avg"; then
        if [ "$(uname -s)" = "Linux" ]; then
            fail "Coverage is below the baseline."
        else
            echo "  -> Warning only: the number of CI can differ. New functions without a test are the usual cause."
        fi
    fi

    if [ "$FAST_MODE" -eq 0 ]; then
        echo "  -> Checking 100% RUNTIME_PROVEN Feature Audit, Claims Registry & Assurance Benchmark..."
        AUDIT_BIN=$(mktemp)
        if ! CGO_ENABLED=0 go build -o "$AUDIT_BIN" ./cmd/g8s; then
            fail "Failed to build audit binary for feature/claims/benchmark checks."
        fi
        set +e
        AUDIT_JSON=$("$AUDIT_BIN" feature audit --test-report "$COV_FILE" --json)
        AUDIT_RC=$?
        set -e
        if [ "$AUDIT_RC" -ne 0 ] || ! echo "$AUDIT_JSON" | jq -e '.data.valid == true and .data.total_features > 0 and .data.runtime_proven_count == .data.total_features and .data.static_only_count == 0 and .data.broken_runtime_count == 0 and .data.drifted_contract_count == 0' > /dev/null; then
            echo "$AUDIT_JSON" >&2
            fail "Feature audit failed 100% RUNTIME_PROVEN gate."
        fi
        pass "Feature audit 100% RUNTIME_PROVEN"

        if ! bash tools/claims_check.sh --test-report "$COV_FILE"; then
            fail "Runtime-proven quantitative claims check failed."
        fi
        pass "Runtime-proven quantitative claims verified"

        if ! bash tools/assurance_benchmark.sh --bin "$AUDIT_BIN" --json | jq -e '.score == 1 and .failed_probes == 0 and .passed_probes == 5' > /dev/null; then
            fail "Offline assurance benchmark failed."
        fi
        rm -f "$AUDIT_BIN"
        AUDIT_BIN=""
        pass "Offline assurance benchmark passed (5/5)"
    fi
else
    SCOPED_CHECK_OUT="$(verify_scoped_test_log "$COV_FILE" "${EXPECTED_TEST_PKGS[@]}" 2>&1)" || fail "Scoped --impacted run was vacuous: ${SCOPED_CHECK_OUT}"
    SCOPED_PASS="${SCOPED_CHECK_OUT#PASS_COUNT=}"
    pass "Scoped --impacted non-vacuous JSON event stream verified (${SCOPED_PASS} passing test(s) across ${#EXPECTED_TEST_PKGS[@]} test package(s); whole-repo 80% aggregate runs in full pre_push / CI)"
fi

if [ "$FAST_MODE" -eq 0 ]; then
    if [ "${#RACE_TARGETS[@]}" -gt 0 ]; then
        echo "  -> Pass 2: Race Detector (CGO_ENABLED=1 -race)..."
        if ! CGO_ENABLED=1 go test -race -count=1 "${RACE_TARGETS[@]}"; then
            fail "Race detector reported data races."
        fi
        pass "Race detector clean (zero warnings)"
    else
        echo "  -> Pass 2: Skipped (no internal packages in scoped --impacted target)"
    fi
else
    echo "  -> Pass 2: Skipped (fast mode)"
fi

# 7. Dogfooding and documented commands
step "7/${BUILD_STEPS}" "Running Dogfooding and documented commands..."
if ! command -v make >/dev/null 2>&1; then
    NOT_RUN+=("Dogfooding roundtrip: make is not installed here")
elif ! make dogfood; then
    fail "Dogfooding roundtrip failed."
else
    pass "Dogfooding roundtrip verified"
fi
documented_commands || fail "A document names a command that does not exist."
pass "Documented commands exist"

# 8. Cross-Platform Compilation Gate
step "8/${BUILD_STEPS}" "Running Cross-Platform Build Gate..."
if [ "$FAST_MODE" -eq 0 ]; then
    for target in linux/amd64 darwin/arm64 windows/amd64; do
        if ! GOOS="${target%/*}" GOARCH="${target#*/}" go build ./...; then
            fail "Build failed for $target."
        fi
    done
    bash tools/binary_size_check.sh --all-targets || fail "Binary size claim."
    pass "Linux, macOS, and Windows compilation successful"
else
    echo "  -> Fast mode: running Windows cross-build smoke (GOOS=windows GOARCH=amd64)..."
    if ! GOOS=windows GOARCH=amd64 go build ./...; then
        fail "Windows cross-platform build failed."
    fi
    pass "Windows cross-platform smoke build successful (Linux/Darwin skipped in fast mode)"
fi

finish "build lane"
