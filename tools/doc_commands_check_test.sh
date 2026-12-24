#!/usr/bin/env bash
# Tests for tools/doc_commands_check.py with a small fake g8s.
set -euo pipefail
GATE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/doc_commands_check.py"
ROOT="$(mktemp -d)"
trap 'rm -rf "$ROOT"' EXIT
cat > "$ROOT/g8s" <<'FAKE'
#!/usr/bin/env bash
if [ "$1" = --help ]; then
  for c in get tasks doctor init update config worker memory vault serve lesson; do echo "  $c  text"; done
else
  echo "  -limit int"
fi
FAKE
chmod +x "$ROOT/g8s"
mkdir -p "$ROOT/repo/docs/decisions" && cd "$ROOT/repo" && git init -q .

check() { # description, expected exit code, expected text, document line
    printf '%s\n' "$4" > docs/guide.md
    local out rc=0
    out="$(python3 "$GATE" --bin "$ROOT/g8s" 2>&1)" || rc=$?
    if [ "$rc" -ne "$2" ] || ! grep -qF -- "$3" <<<"$out"; then
        echo "[FAIL] $1: exit $rc"; echo "$out"; exit 1
    fi
    echo "[PASS] $1"
}
check "a real command and flag pass" 0 "0 problem(s)" 'Run `g8s tasks --limit 5`.'
check "an unknown command fails" 1 "no such command: g8s matrix" 'Run `g8s matrix gen`.'
check "an unknown flag fails" 1 "no such flag: g8s tasks --nope" 'Run `g8s tasks --nope`.'
check "a missing script fails" 1 "no such script: tools/gone.sh" '`g8s tasks`, then `tools/gone.sh`.'
check "an ignored line passes" 0 "0 problem(s)" '`g8s tasks`
`g8s future` <!-- doc-check: ignore -->'
echo '`g8s matrix`' > docs/decisions/0001-old.md
check "history is not read" 0 "0 problem(s)" '`g8s tasks`'
check "no calls at all is a usage error" 2 "no g8s calls found" 'text'
echo "doc commands gate: all tests passed"
