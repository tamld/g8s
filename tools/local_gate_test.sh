#!/usr/bin/env bash
# The local gate must name every check of CI, and report all failures in one run.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
bad=0

# A check that only CI knows is found after the push. Self-tests and fetch helpers are not checks.
while read -r script; do
    if ! grep -qF "$script" tools/pre_push.sh; then
        echo "::error::quality.yml runs $script, tools/pre_push.sh does not"
        bad=1
    fi
done < <(grep -oE '(bash|python3) tools/[a-z0-9_]+\.(sh|py)' .github/workflows/quality.yml | awk '{print $2}' | grep -v '_test\.sh$' | grep -v 'ci_lane_detect' | sort -u)

repo=$(mktemp -d)
trap 'rm -rf "$repo"' EXIT
mkdir "$repo/tools"
cp tools/pre_push.sh "$repo/tools/"
for script in tools/*.sh tools/*.py; do
    [ "$script" = tools/pre_push.sh ] || echo 'exit 0' > "$repo/$script"
done
echo 'echo lane=docs' > "$repo/tools/ci_lane_detect.sh"
echo 'echo first; exit 1' > "$repo/tools/claims_check.sh"
echo 'echo last; exit 1' > "$repo/tools/ci_link_integrity.sh"
git init -q "$repo"
if out=$(bash "$repo/tools/pre_push.sh" --lint 2>&1); then
    echo "::error::two failing checks, and the local gate says yes"
    bad=1
fi
out=$(sed $'s/\x1b\\[[0-9;]*m//g' <<< "$out")
for want in first last "- Quantitative claims" "- Link integrity"; do
    if ! grep -qF -- "$want" <<< "$out"; then
        echo "::error::the local gate does not report: $want"
        bad=1
    fi
done
if grep -qF "✓ Link integrity" <<< "$out"; then
    echo "::error::a failed check is also reported as passed"
    bad=1
fi
[ "$bad" -eq 0 ] && echo "[PASS] local gate"
exit "$bad"
