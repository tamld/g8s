#!/usr/bin/env bash
#
# g8s AI Anti-Pattern CI Gate (DEBT-21 / Issue #87 / DEBT-61 / Issue #202)
# Enforces Constitution Axioms 1, 3, 4, 5 by detecting common AI-generated code smells:
#   1. check_no_panic: No panic("...") or panic(fmt.Sprintf(...)) in non-test code.
#   2. check_no_ignored_errors: No _ = ...Close() or defer ... _ = error swallowing.
#   3. check_no_type_assertion_in_library: No unchecked .(Type) downcasts in internal/.
#   4. check_todo_owner: No TODO/FIXME/XXX without OWNER= annotation.
#   5. check_no_ai_artifacts: No conversational LLM boilerplate in source code.
#   6. check_tdd_trap_fabricated_symbol: No test referencing fabricated/undefined symbols (DEBT-49).
#   7. check_tdd_trap_impl_detail: No test asserting on private implementation details (DEBT-49).
#   8. check_no_local_path_leak: No local filesystem paths in tracked files (DEBT-61).
#   9. check_worker_result_ok_false_reason: workerResult ok=false must carry E_* Reason (doctrine #828).
#

set -euo pipefail

TARGET_DIR="${1:-.}"
REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
G8S_BIN="${REPO_ROOT}/bin/g8s"

list_non_test_go_files() {
    local target="$1"
    if [ -x "$G8S_BIN" ]; then
        "$G8S_BIN" search --files -g "*.go" -g "!*_test.go" -g "!reference/**" "$target" 2>/dev/null | tr '\\' / || true
    elif command -v rg >/dev/null 2>&1; then
        rg --files -g "*.go" -g "!*_test.go" -g "!reference/**" "$target" 2>/dev/null | tr '\\' / || true
    else
        find "$target" -name "*.go" ! -name "*_test.go" ! -path "*/reference/*" ! -path "*/.git/*" 2>/dev/null || true
    fi
}

check_no_panic() {
    local target="$1"
    local files
    files=$(list_non_test_go_files "$target")
    if [ -z "$files" ]; then
        return 0
    fi

    local hits
    hits=$(echo "$files" | xargs grep -rnE 'panic\(\s*("|\s*fmt\.Sprintf)' 2>/dev/null || true)
    if [ -n "$hits" ]; then
        echo "::error::[check_no_panic] Found panic() in non-test code (Constitution Axiom 1/4 violation):"
        echo "$hits"
        echo "  Hint: Return explicit errors using errors.New() or fmt.Errorf() instead of panicking."
        return 1
    fi
    return 0
}

check_no_ignored_errors() {
    local target="$1"
    local files
    files=$(list_non_test_go_files "$target")
    if [ -z "$files" ]; then
        return 0
    fi

    local hits
    hits=$(echo "$files" | xargs grep -rnE '(_ =.*Close\(\)|defer.*_ =)' 2>/dev/null || true)
    if [ -n "$hits" ]; then
        echo "::error::[check_no_ignored_errors] Found silently ignored error pattern (_ = ...Close() or defer ... _ =):"
        echo "$hits"
        echo "  Hint: Use clean defer calls (e.g. defer f.Close()) or handle the error explicitly."
        return 1
    fi
    return 0
}

check_no_type_assertion_in_library() {
    local target="$1"
    local search_dir="$target"
    if [ -d "$target/internal" ]; then
        search_dir="$target/internal"
    fi

    local files
    files=$(list_non_test_go_files "$search_dir")
    if [ -z "$files" ]; then
        return 0
    fi

    local raw_hits
    raw_hits=$(echo "$files" | xargs grep -rnE '\.\(\[*[*a-zA-Z]' 2>/dev/null || true)
    if [ -n "$raw_hits" ]; then
        local unchecked_hits
        unchecked_hits=$(echo "$raw_hits" | grep -vE '(,\s*[a-zA-Z0-9_]+\s*[:=]=|switch\s+.*=\s*.*\.(\(type\)|type)|\.\(type\)|\/\/)' || true)
        if [ -n "$unchecked_hits" ]; then
            echo "::error::[check_no_type_assertion_in_library] Found unchecked type assertion in internal/ library code:"
            echo "$unchecked_hits"
            echo "  Hint: Use checked type assertions with comma-ok idiom ('v, ok := x.(Type)') or type switches ('switch v := x.(type)')."
            return 1
        fi
    fi
    return 0
}

check_todo_owner() {
    local target="$1"
    local files
    files=$(list_non_test_go_files "$target")
    if [ -z "$files" ]; then
        return 0
    fi

    local raw_hits
    raw_hits=$(echo "$files" | xargs grep -rnE '//\s*(TODO|FIXME|XXX)' 2>/dev/null || true)
    if [ -n "$raw_hits" ]; then
        local unowned_hits
        unowned_hits=$(echo "$raw_hits" | grep -v 'OWNER=' || true)
        if [ -n "$unowned_hits" ]; then
            echo "::error::[check_todo_owner] Found unassigned TODO/FIXME/XXX debt without OWNER annotation:"
            echo "$unowned_hits"
            echo "  Hint: Annotate with explicit owner, e.g. '// TODO(OWNER=username): ...' or resolve before commit."
            return 1
        fi
    fi
    return 0
}

check_no_ai_artifacts() {
    local target="$1"
    local files
    files=$(list_non_test_go_files "$target")
    if [ -z "$files" ]; then
        return 0
    fi

    local hits
    hits=$(echo "$files" | xargs grep -rniE '(I am an AI|as an? (AI |large )?language model|certainly!|sure, (here|I can)|here is the (updated )?code|I hope this helps!)' 2>/dev/null || true)
    if [ -n "$hits" ]; then
        echo "::error::[check_no_ai_artifacts] Found AI conversational artifact(s) in source code:"
        echo "$hits"
        echo "  Hint: Remove conversational LLM boilerplate and remarks from source code."
        return 1
    fi
    return 0
}

check_tdd_trap_fabricated_symbol() {
    local target="$1"
    local doctor_out
    local repo_root
    repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

    doctor_out=$(cd "$repo_root" && go run ./cmd/g8s doctor --tdd-trap-check "$target" --json 2>&1) || true

    if [[ "$doctor_out" =~ \"category\":[[:space:]]*\"fabricated\" ]]; then
        echo "::error::[check_tdd_trap_fabricated_symbol] (test-pins-fabricated-symbol) Test references fabricated/undefined symbols (DEBT-49):"
        if [ -x "$G8S_BIN" ]; then
            echo "$doctor_out" | "$G8S_BIN" select .data 2>/dev/null || echo "$doctor_out"
        elif command -v jq >/dev/null 2>&1; then
            echo "$doctor_out" | jq -r '.data[]? | select(.category == "fabricated") | "  \(.file):\(.line): symbol \(.symbol) undefined in package"'
        else
            echo "$doctor_out"
        fi
        echo "  Hint: Define symbols in production code before pinning them in unit tests."
        return 1
    fi
    return 0
}

check_test_pins_fabricated_symbol() {
    check_tdd_trap_fabricated_symbol "$@"
}

check_tdd_trap_impl_detail() {
    local target="$1"
    local doctor_out
    local repo_root
    repo_root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)

    doctor_out=$(cd "$repo_root" && go run ./cmd/g8s doctor --tdd-trap-check "$target" --json 2>&1) || true

    if [[ "$doctor_out" =~ \"category\":[[:space:]]*\"locks-impl-detail\" ]]; then
        echo "::error::[check_tdd_trap_impl_detail] (test-locks-impl-detail) Test asserts on private implementation details (DEBT-49):"
        if [ -x "$G8S_BIN" ]; then
            echo "$doctor_out" | "$G8S_BIN" select .data 2>/dev/null || echo "$doctor_out"
        elif command -v jq >/dev/null 2>&1; then
            echo "$doctor_out" | jq -r '.data[]? | select(.category == "locks-impl-detail") | "  \(.file):\(.line): asserts on private field \(.symbol)"'
        else
            echo "$doctor_out"
        fi
        echo "  Hint: Assert on observable public behavior rather than internal private fields."
        return 1
    fi
    return 0
}

check_test_locks_impl_detail() {
    check_tdd_trap_impl_detail "$@"
}

check_worker_result_ok_false_reason() {
    local target="${1:-.}"
    local worker_dir="${REPO_ROOT}/internal/worker"
    if [ -d "${target}/internal/worker" ]; then
        worker_dir="${target}/internal/worker"
    fi
    if [ ! -d "$worker_dir" ]; then
        return 0
    fi

    local hits
    hits=$(python3 - "$worker_dir" <<'PY' 2>/dev/null || true
import re, sys
from pathlib import Path

worker_dir = Path(sys.argv[1])
issues = []
lit_re = re.compile(r"workerResult\s*\{", re.MULTILINE)
ok_re = re.compile(r"\bOK:\s*false\b")
reason_re = re.compile(r"\bReason:\s*")
coded_lit_re = re.compile(r'\bReason:\s*"([^"]*)"')
for path in sorted(worker_dir.glob("*.go")):
    if path.name.endswith("_test.go"):
        continue
    text = path.read_text(encoding="utf-8")
    for m in lit_re.finditer(text):
        snippet = text[m.start():]
        end = snippet.find("}")
        if end < 0:
            continue
        block = snippet[: end + 1]
        if not ok_re.search(block):
            continue
        if not reason_re.search(block):
            line = text[: m.start()].count("\n") + 1
            issues.append(f"{path}:{line}: workerResult ok=false without Reason")
            continue
        for rm in coded_lit_re.finditer(block):
            literal = rm.group(1).strip()
            if literal and not literal.startswith("E_"):
                line = text[: m.start() + rm.start()].count("\n") + 1
                issues.append(f"{path}:{line}: workerResult Reason literal missing E_ code: {literal!r}")
if issues:
    print("\n".join(issues))
PY
)
    if [ -n "$hits" ]; then
        echo "::error::[check_worker_result_ok_false_reason] workerResult ok=false construction lacks Reason or E_* code:"
        echo "$hits"
        echo "  Hint: Prefix failure reasons with typed E_* codes, e.g. \"E_WORKER_*: ...\"."
        return 1
    fi
    return 0
}

check_no_local_path_leak() {
    local target="$1"
    local files
    files=$(find "$target" -type f \( -name "*.md" -o \( -name "*.go" ! -name "*_test.go" \) \
        -o -name "*.yaml" -o -name "*.yml" \) \
        ! -path "*/reference/*" ! -path "*/.git/*" ! -path "*/.opencode/*" ! -path "*/.claude/scratch/*" \
        ! -path "*/node_modules/*" 2>/dev/null || true)
    if [ -z "$files" ]; then
        return 0
    fi

    local hits
    hits=$(echo "$files" | xargs grep -rnE \
        '(/Users/[A-Za-z][A-Za-z0-9_.-]*/|(^|[^A-Za-z0-9_.-])/home/[A-Za-z][A-Za-z0-9_.-]*/|~/Documents/|~/Downloads/|/private/var/folders/|/var/folders/.*/T/|/Users/tamld/|(C:\\\\Users\\\\|[A-Za-z]):\\\\Users\\\\)' 2>/dev/null || true)
    if [ -n "$hits" ]; then
        echo "::error::[check_no_local_path_leak] Found local filesystem paths in tracked files:"
        echo "$hits"
        echo "  Hint: Use ~/Documents or \$HOME instead of /Users/<name>/..."
        echo "  Hint: Or use just 'github.com/tamld/g8s' without local path"
        return 1
    fi
    return 0
}

run_linter() {
    local target="$1"
    local failed=0

    echo "==> Running AI Anti-Pattern Gate against target: $target"

    if ! check_no_panic "$target"; then
        failed=$((failed + 1))
    fi

    if ! check_no_ignored_errors "$target"; then
        failed=$((failed + 1))
    fi

    if ! check_no_type_assertion_in_library "$target"; then
        failed=$((failed + 1))
    fi

    if ! check_todo_owner "$target"; then
        failed=$((failed + 1))
    fi

    if ! check_no_ai_artifacts "$target"; then
        failed=$((failed + 1))
    fi

    if ! check_tdd_trap_fabricated_symbol "$target"; then
        failed=$((failed + 1))
    fi

    if ! check_tdd_trap_impl_detail "$target"; then
        failed=$((failed + 1))
    fi

    if ! check_no_local_path_leak "$target"; then
        failed=$((failed + 1))
    fi

    if ! check_worker_result_ok_false_reason "$target"; then
        failed=$((failed + 1))
    fi

    if [ "$failed" -gt 0 ]; then
        echo ""
        echo "[AI-LINT] FAILED: $failed check(s) found violations."
        return 1
    else
        echo "[AI-LINT] PASSED: All 9 AI anti-pattern checks clean."
        return 0
    fi
}

# If script is executed directly, run linter
if [ "${BASH_SOURCE[0]:-$0}" = "$0" ]; then
    run_linter "$TARGET_DIR"
fi
