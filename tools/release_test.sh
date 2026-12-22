#!/usr/bin/env bash
#
# Test suite for tools/release.sh (#461 follow-up)
# Validates release script version synchronization:
#   (1) Dry-run on files pinned at 0.12.0 -> prints intended changes, files byte-identical afterwards
#   (2) Real run bumping 0.12.0 -> 0.13.0 -> version.go, manifest.json (version + latest_release.tag),
#       nsi, wxs, chocolatey URL all read 0.13.0/v0.13.0; tagged manifest.json sets date & placeholder commit; post-tag HEAD stamps tag SHA;
#       manifest guard & packaging drift checks pass cleanly on both HEAD and detached tag checkout
#   (3) Idempotency: running again on already-0.13.0 files changes nothing and still exits 0
#   (4) Missing packaging files (fixture omits one) -> script warns but does not abort, exit 0
#   (13) D-10 (#986): git fetch failure -> fail-closed abort (typed error), no version bump
#   (14) D-10 (#986): same broken remote + --allow-offline -> release proceeds with loud warning
#

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
RELEASE_SCRIPT="${REPO_ROOT}/tools/release.sh"
VERSION_SYNC_SCRIPT="${REPO_ROOT}/tools/ci_version_sync_check.sh"

if [ ! -f "$RELEASE_SCRIPT" ]; then
    echo "ERROR: release script not found at $RELEASE_SCRIPT"
    exit 1
fi

echo "==> Running Release Script Test Suite..."

FAILURES=0

run_test() {
    local desc="$1"
    local expect_code="$2"
    shift 2
    echo "Testing: $desc"
    local output=""
    local exit_code=0
    output=$("$@" 2>&1) || exit_code=$?
    if [ "$exit_code" -ne "$expect_code" ]; then
        echo "  FAIL: expected exit code $expect_code, got $exit_code"
        echo "$output" | sed 's/^/    /'
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit $exit_code)"
    fi
}

run_test_with_output() {
    local desc="$1"
    local expect_code="$2"
    local pattern="$3"
    shift 3
    echo "Testing: $desc"
    local output=""
    local exit_code=0
    output=$("$@" 2>&1) || exit_code=$?
    if [ "$exit_code" -ne "$expect_code" ]; then
        echo "  FAIL: expected exit code $expect_code, got $exit_code"
        echo "$output" | sed 's/^/    /'
        FAILURES=$((FAILURES + 1))
    elif ! echo "$output" | grep -q "$pattern"; then
        echo "  FAIL: output did not match pattern '$pattern'"
        echo "$output" | sed 's/^/    /'
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit $exit_code, pattern matched: '$pattern')"
    fi
}

# --- fixtures -------------------------------------------------------------

TEST_TMP="$(mktemp -d)"
trap 'rm -rf "$TEST_TMP"' EXIT

setup_fixture() {
    local target_dir="$1"
    local version="${2:-0.12.0}"
    local omit_file="${3:-}"
    local omit_pre_tag="${4:-0}"

    mkdir -p "$target_dir/cmd/g8s" \
             "$target_dir/tools" \
             "$target_dir/packaging/windows" \
             "$target_dir/packaging/chocolatey/tools"

    # 1. version.go
    cat > "$target_dir/cmd/g8s/version.go" <<EOF
package main

var (
	Version   = "${version}"
	Commit    = "unknown"
	BuildTime = "unknown"
)
EOF

    # 2. CHANGELOG.md
    cat > "$target_dir/CHANGELOG.md" <<EOF
# Changelog

All notable changes to this project will be documented in this file.

## [${version}] - 2026-09-27

### Added
- Initial release notes for ${version}
EOF

    # 3. manifest.json
    cat > "$target_dir/manifest.json" <<EOF
{
  "\$schema": "https://json-schema.org/draft/2020-12/schema",
  "name": "g8s",
  "display_name": "g8s (The Gatekeepers)",
  "tagline": "A Lightweight, Zero-Trust Process Execution & Capability Harness for AI Agent CLI Workers",
  "version": "${version}",
  "go_version": "1.26.0",
  "latest_release": {
    "tag": "v${version}",
    "commit": "a255bd5",
    "date": "2026-09-27"
  },
  "license": "MIT"
}
EOF

    # 4. internal/mcp/server.go
    if [ "$omit_file" != "internal/mcp/server.go" ]; then
        mkdir -p "$target_dir/internal/mcp"
        cat > "$target_dir/internal/mcp/server.go" <<EOF
package mcp

const defaultServerVersion = "${version}"
EOF
    fi

    # 5. packaging/windows/g8s.nsi
    if [ "$omit_file" != "packaging/windows/g8s.nsi" ]; then
        cat > "$target_dir/packaging/windows/g8s.nsi" <<EOF
; g8s (The Gatekeepers) - Windows installer
!include "LogicLib.nsh"

!ifndef VERSION
  !define VERSION "${version}"
!endif

Name "g8s (The Gatekeepers)"
EOF
    fi

    # 5. packaging/windows/g8s.wxs
    if [ "$omit_file" != "packaging/windows/g8s.wxs" ]; then
        cat > "$target_dir/packaging/windows/g8s.wxs" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<Wix xmlns="http://schemas.microsoft.com/wix/2006/wi">
  <?ifndef Version?>
    <?define Version = "${version}" ?>
  <?endif?>
</Wix>
EOF
    fi

    # 6. packaging/chocolatey/tools/chocolateyinstall.ps1
    if [ "$omit_file" != "packaging/chocolatey/tools/chocolateyinstall.ps1" ]; then
        cat > "$target_dir/packaging/chocolatey/tools/chocolateyinstall.ps1" <<EOF
\$toolsDir = "\$(Split-Path -Parent \$MyInvocation.MyCommand.Definition)"
\$url = 'https://github.com/tamld/g8s/releases/download/v${version}/g8s_${version}_windows_amd64.zip'
\$checksum = '<from checksums.txt>'
\$packageArgs = @{
  packageName    = 'g8s'
  unzipLocation  = \$toolsDir
  url            = \$url
  checksum       = \$checksum
  checksumType   = 'sha256'
}
Install-ChocolateyZipPackage @packageArgs
EOF
    fi

    # 7. packaging/winget/manifest.yaml
    if [ "$omit_file" != "packaging/winget/manifest.yaml" ]; then
        mkdir -p "$target_dir/packaging/winget"
        cat > "$target_dir/packaging/winget/manifest.yaml" <<EOF
PackageIdentifier: tamld.g8s
PackageVersion: ${version}
Installers:
  - Architecture: x64
    InstallerType: zip
    InstallerUrl: https://github.com/tamld/g8s/releases/download/v${version}/g8s_${version}_windows_amd64.zip
EOF
    fi

    # 8. packaging/chocolatey/g8s.nuspec
    if [ "$omit_file" != "packaging/chocolatey/g8s.nuspec" ]; then
        mkdir -p "$target_dir/packaging/chocolatey"
        cat > "$target_dir/packaging/chocolatey/g8s.nuspec" <<EOF
<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://schemas.microsoft.com/packaging/2015/06/nuspec.xsd">
  <metadata>
    <id>g8s</id>
    <version>${version}</version>
    <title>g8s (The Gatekeepers)</title>
  </metadata>
</package>
EOF
    fi

    # 9. tools/pre_tag.sh stub — a release checkout always carries the gate
    #    script; release.sh fails closed when it is missing (D-10 #986), so
    #    fixtures default to a passing stub. Case 8 opts out via omit_pre_tag.
    if [ "$omit_pre_tag" != "1" ]; then
        cat > "$target_dir/tools/pre_tag.sh" <<'EOF'
#!/usr/bin/env bash
echo "pre-tag gate: all checks pass"
exit 0
EOF
    fi

    # Copy current release.sh and ci_version_sync_check.sh
    cp "$RELEASE_SCRIPT" "$target_dir/tools/release.sh"
    chmod +x "$target_dir/tools/release.sh"
    if [ -f "$VERSION_SYNC_SCRIPT" ]; then
        cp "$VERSION_SYNC_SCRIPT" "$target_dir/tools/ci_version_sync_check.sh"
        chmod +x "$target_dir/tools/ci_version_sync_check.sh"
    fi

    # Initialize hermetic git repo with bare remote for origin
    (
        cd "$target_dir"
        git init -q
        git config user.email "test@example.com"
        git config user.name "Test User"
        git checkout -q -b main 2>/dev/null || git checkout -q -B main
        git add .
        git commit -q -m "chore: initial fixture pinned at ${version}"
        git tag -a "v${version}" -m "Release ${version}"

        mkdir -p "$TEST_TMP/remotes"
        local bare_remote="$TEST_TMP/remotes/$(basename "$target_dir").git"
        rm -rf "$bare_remote"
        git clone --bare -q . "$bare_remote"
        git remote add origin "$bare_remote"
        git branch -q --set-upstream-to=origin/main main 2>/dev/null || true
    )
}

# --- test cases -----------------------------------------------------------

# Case 1: Dry-run on files pinned at 0.12.0
echo "Testing: (1) Dry-run on files pinned at 0.12.0 prints intended changes, files byte-identical"
FIXTURE_1="$TEST_TMP/fixture_1"
setup_fixture "$FIXTURE_1" "0.12.0"

SNAPSHOT_1="$TEST_TMP/snapshot_1"
mkdir -p "$SNAPSHOT_1"
(
    cd "$FIXTURE_1"
    git status --porcelain > "$SNAPSHOT_1/status.before"
    git rev-parse HEAD > "$SNAPSHOT_1/head.before"
    shasum cmd/g8s/version.go CHANGELOG.md manifest.json internal/mcp/server.go packaging/windows/g8s.nsi packaging/windows/g8s.wxs packaging/chocolatey/tools/chocolateyinstall.ps1 > "$SNAPSHOT_1/checksums.before"
)

output_1=""
exit_code_1=0
output_1=$( (cd "$FIXTURE_1" && bash tools/release.sh 0.13.0 --dry-run) 2>&1 ) || exit_code_1=$?

if [ "$exit_code_1" -ne 0 ]; then
    echo "  FAIL: dry-run returned exit code $exit_code_1"
    echo "$output_1" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_1" | grep -q "DRY RUN"; then
    echo "  FAIL: dry-run output missing 'DRY RUN'"
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_1" | grep -q "manifest.json"; then
    echo "  FAIL: dry-run output did not mention manifest.json"
    FAILURES=$((FAILURES + 1))
else
    # Verify files are byte-identical
    (
        cd "$FIXTURE_1"
        shasum cmd/g8s/version.go CHANGELOG.md manifest.json internal/mcp/server.go packaging/windows/g8s.nsi packaging/windows/g8s.wxs packaging/chocolatey/tools/chocolateyinstall.ps1 > "$SNAPSHOT_1/checksums.after"
    )
    if ! diff -u "$SNAPSHOT_1/checksums.before" "$SNAPSHOT_1/checksums.after" >/dev/null; then
        echo "  FAIL: dry-run modified repository files!"
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit 0, dry-run clean, files byte-identical)"
    fi
fi

# Case 2: Real run bumping 0.12.0 -> 0.13.0
echo "Testing: (2) Real run bumping 0.12.0 -> 0.13.0 updates all files, stamps tag manifest date/placeholder + post-tag SHA, passes sync checks"
FIXTURE_2="$TEST_TMP/fixture_2"
setup_fixture "$FIXTURE_2" "0.12.0"

output_2=""
exit_code_2=0
output_2=$( (cd "$FIXTURE_2" && bash tools/release.sh 0.13.0) 2>&1 ) || exit_code_2=$?

if [ "$exit_code_2" -ne 0 ]; then
    echo "  FAIL: real run returned exit code $exit_code_2"
    echo "$output_2" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    # 2a. version.go
    actual_ver_go=$(grep 'Version' "$FIXTURE_2/cmd/g8s/version.go" | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
    if [ "$actual_ver_go" != "0.13.0" ]; then
        echo "  FAIL: version.go has '$actual_ver_go', expected '0.13.0'"
        FAILURES=$((FAILURES + 1))
    fi

    # 2b. manifest.json version, latest_release.tag, tagged placeholder/date, and post-tag HEAD SHA
    manifest_ver=$(grep -E '^[[:space:]]*"version":' "$FIXTURE_2/manifest.json" | head -1 | sed -E 's/.*"version":[[:space:]]*"([^"]+)".*/\1/')
    manifest_tag=$(sed -n '/"latest_release"[[:space:]]*:[[:space:]]*{/,/}/p' "$FIXTURE_2/manifest.json" | grep -E '"tag":' | head -1 | sed -E 's/.*"tag":[[:space:]]*"([^"]+)".*/\1/')
    release_cut_sha=$(cd "$FIXTURE_2" && git log -1 --format=%H --grep='^chore: release 0\.13\.0$' 2>/dev/null || true)
    manifest_commit=$(cd "$FIXTURE_2" && git show "${release_cut_sha}:manifest.json" 2>/dev/null | sed -n '/"latest_release"[[:space:]]*:[[:space:]]*{/,/}/p' | grep -E '"commit":' | head -1 | sed -E 's/.*"commit":[[:space:]]*"([^"]+)".*/\1/')
    manifest_tag_date=$(cd "$FIXTURE_2" && git show "${release_cut_sha}:manifest.json" 2>/dev/null | sed -n '/"latest_release"[[:space:]]*:[[:space:]]*{/,/}/p' | grep -E '"date":' | head -1 | sed -E 's/.*"date":[[:space:]]*"([^"]+)".*/\1/')
    expected_tag_date=$(cd "$FIXTURE_2" && git show -s --format=%cs "${release_cut_sha}" 2>/dev/null || true)
    expected_short_sha=$(cd "$FIXTURE_2" && git rev-parse --short=7 "${release_cut_sha}" 2>/dev/null || true)
    head_manifest_commit=$(cd "$FIXTURE_2" && git show "HEAD:manifest.json" 2>/dev/null | sed -n '/"latest_release"[[:space:]]*:[[:space:]]*{/,/}/p' | grep -E '"commit":' | head -1 | sed -E 's/.*"commit":[[:space:]]*"([^"]+)".*/\1/')

    if [ "$manifest_ver" != "0.13.0" ]; then
        echo "  FAIL: manifest.json version is '$manifest_ver', expected '0.13.0'"
        FAILURES=$((FAILURES + 1))
    fi
    if [ "$manifest_tag" != "v0.13.0" ]; then
        echo "  FAIL: manifest.json latest_release.tag is '$manifest_tag', expected 'v0.13.0'"
        FAILURES=$((FAILURES + 1))
    fi
    if [ "$manifest_commit" != "see-g8s-version-ldflags" ]; then
        echo "  FAIL: tagged manifest.json latest_release.commit is '$manifest_commit', expected 'see-g8s-version-ldflags'"
        FAILURES=$((FAILURES + 1))
    fi
    if [ "$manifest_tag_date" != "$expected_tag_date" ]; then
        echo "  FAIL: tagged manifest.json latest_release.date is '$manifest_tag_date', expected '$expected_tag_date'"
        FAILURES=$((FAILURES + 1))
    fi
    if [ "$head_manifest_commit" != "$expected_short_sha" ]; then
        echo "  FAIL: post-tag HEAD manifest.json latest_release.commit is '$head_manifest_commit', expected '$expected_short_sha'"
        FAILURES=$((FAILURES + 1))
    fi

    # 2c. packaging/windows/g8s.nsi
    nsi_ver=$(grep -oE '"[0-9]+\.[0-9]+\.[0-9]+"' "$FIXTURE_2/packaging/windows/g8s.nsi" | head -1 | tr -d '"')
    if [ "$nsi_ver" != "0.13.0" ]; then
        echo "  FAIL: g8s.nsi literal version is '$nsi_ver', expected '0.13.0'"
        FAILURES=$((FAILURES + 1))
    fi

    # 2d. packaging/windows/g8s.wxs
    wxs_ver=$(grep -oE '"[0-9]+\.[0-9]+\.[0-9]+"' "$FIXTURE_2/packaging/windows/g8s.wxs" | head -1 | tr -d '"')
    if [ "$wxs_ver" != "0.13.0" ]; then
        echo "  FAIL: g8s.wxs literal version is '$wxs_ver', expected '0.13.0'"
        FAILURES=$((FAILURES + 1))
    fi

    # 2e. packaging/chocolatey/tools/chocolateyinstall.ps1
    choco_url=$(grep '$url' "$FIXTURE_2/packaging/chocolatey/tools/chocolateyinstall.ps1" | head -1)
    if ! echo "$choco_url" | grep -q 'download/v0.13.0/'; then
        echo "  FAIL: chocolatey URL missing 'download/v0.13.0/': $choco_url"
        FAILURES=$((FAILURES + 1))
    fi
    if ! echo "$choco_url" | grep -q 'g8s_0.13.0_windows_amd64.zip'; then
        echo "  FAIL: chocolatey URL missing 'g8s_0.13.0_windows_amd64.zip': $choco_url"
        FAILURES=$((FAILURES + 1))
    fi

    # 2f. git tag and commit
    tag_exists=$(cd "$FIXTURE_2" && git rev-parse "refs/tags/v0.13.0" >/dev/null 2>&1 && echo "yes" || echo "no")
    if [ "$tag_exists" != "yes" ]; then
        echo "  FAIL: tag v0.13.0 was not created in git"
        FAILURES=$((FAILURES + 1))
    fi

    if [ -z "$release_cut_sha" ]; then
        echo "  FAIL: could not locate chore: release 0.13.0 commit"
        FAILURES=$((FAILURES + 1))
        release_cut_sha="HEAD"
    fi

    commit_msg_2f=$(cd "$FIXTURE_2" && git log -1 --format=%B "$release_cut_sha")
    want_msg_2f=$(printf 'chore: release 0.13.0\n\nProvenance: F0-direct — automated release cut via tools/release.sh')
    if [ "$commit_msg_2f" != "$want_msg_2f" ]; then
        echo "  FAIL: release commit message mismatch: '$commit_msg_2f'"
        FAILURES=$((FAILURES + 1))
    fi

    head_sha=$(cd "$FIXTURE_2" && git rev-parse HEAD)
    if [ "$head_sha" != "$release_cut_sha" ]; then
        head_msg=$(cd "$FIXTURE_2" && git log -1 --format=%B HEAD)
        want_head_msg=$(printf 'chore(release): record v0.13.0 commit/date in manifest latest_release\n\nProvenance: F0-direct — automated release manifest metadata sync via tools/release.sh')
        if [ "$head_msg" != "$want_head_msg" ]; then
            echo "  FAIL: metadata sync commit message mismatch: '$head_msg'"
            FAILURES=$((FAILURES + 1))
        fi
    fi

    commit_files=$(cd "$FIXTURE_2" && git show --name-only --oneline "$release_cut_sha")
    for expected_file in "cmd/g8s/version.go" "CHANGELOG.md" "manifest.json" "packaging/windows/g8s.nsi" "packaging/windows/g8s.wxs" "packaging/chocolatey/tools/chocolateyinstall.ps1"; do
        if ! echo "$commit_files" | grep -q "$expected_file"; then
            echo "  FAIL: release commit does not stage $expected_file"
            FAILURES=$((FAILURES + 1))
        fi
    done

    # 2g. Run acceptance oracle: tools/ci_version_sync_check.sh (on HEAD and detached tag v0.13.0)
    if [ -f "$FIXTURE_2/tools/ci_version_sync_check.sh" ]; then
        oracle_out=""
        oracle_code=0
        oracle_out=$( (cd "$FIXTURE_2" && bash tools/ci_version_sync_check.sh) 2>&1 ) || oracle_code=$?
        if [ "$oracle_code" -ne 0 ]; then
            echo "  FAIL: ci_version_sync_check.sh failed on HEAD produced by release.sh"
            echo "$oracle_out" | sed 's/^/    /'
            FAILURES=$((FAILURES + 1))
        fi
        tag_oracle_out=""
        tag_oracle_code=0
        tag_oracle_out=$( (cd "$FIXTURE_2" && git checkout -q v0.13.0 && bash tools/ci_version_sync_check.sh; rc=$?; git checkout -q main; exit $rc) 2>&1 ) || tag_oracle_code=$?
        if [ "$tag_oracle_code" -ne 0 ]; then
            echo "  FAIL: ci_version_sync_check.sh failed on detached tag v0.13.0 produced by release.sh"
            echo "$tag_oracle_out" | sed 's/^/    /'
            FAILURES=$((FAILURES + 1))
        fi
    fi

    # 2h. Run packaging-drift check from version-sync.yml
    drift_fail=0
    for f in "$FIXTURE_2/packaging/windows/g8s.nsi" "$FIXTURE_2/packaging/windows/g8s.wxs"; do
        lit=$(grep -oE '"[0-9]+\.[0-9]+\.[0-9]+"' "$f" | head -1 | tr -d '"')
        if [ "$lit" != "0.13.0" ]; then
            drift_fail=1
        fi
    done
    c_ver=$(grep -oE 'download/v[0-9]+\.[0-9]+\.[0-9]+/' "$FIXTURE_2/packaging/chocolatey/tools/chocolateyinstall.ps1" | head -1 | sed 's|download/v||; s|/$||')
    if [ "$c_ver" != "0.13.0" ]; then
        drift_fail=1
    fi
    if [ "$drift_fail" -ne 0 ]; then
        echo "  FAIL: packaging installer version drift check failed"
        FAILURES=$((FAILURES + 1))
    fi

    if [ "$FAILURES" -eq 0 ]; then
        echo "  ok (all files updated, tag manifest placeholder/date + post-tag SHA verified, tags & sync checks clean)"
    fi
fi

# Case 3: Idempotency: running again on already-0.13.0 files changes nothing and exits 0
echo "Testing: (3) Idempotency: running again on already-0.13.0 files changes nothing and exits 0"
FIXTURE_3="$TEST_TMP/fixture_3"
setup_fixture "$FIXTURE_3" "0.13.0"

output_3=""
exit_code_3=0
output_3=$( (cd "$FIXTURE_3" && bash tools/release.sh 0.13.0) 2>&1 ) || exit_code_3=$?

if [ "$exit_code_3" -ne 0 ]; then
    echo "  FAIL: idempotent run returned exit code $exit_code_3"
    echo "$output_3" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    # Check git status - must be completely clean
    dirty_status=$(cd "$FIXTURE_3" && git status --porcelain)
    if [ -n "$dirty_status" ]; then
        echo "  FAIL: working tree is dirty after idempotent run: $dirty_status"
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit 0, working tree clean, no unexpected mutations)"
    fi
fi

# Case 4: Missing packaging files (fixture omits one) -> warns but does not abort, exits 0
echo "Testing: (4) Missing packaging files (omits g8s.nsi) -> script warns, does not abort, exits 0"
FIXTURE_4="$TEST_TMP/fixture_4"
setup_fixture "$FIXTURE_4" "0.12.0" "packaging/windows/g8s.nsi"

output_4=""
exit_code_4=0
output_4=$( (cd "$FIXTURE_4" && bash tools/release.sh 0.13.0) 2>&1 ) || exit_code_4=$?

if [ "$exit_code_4" -ne 0 ]; then
    echo "  FAIL: run with missing packaging file returned exit code $exit_code_4"
    echo "$output_4" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_4" | grep -iq "warn.*g8s\.nsi"; then
    echo "  FAIL: output did not contain loud warning for missing g8s.nsi"
    echo "$output_4" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    # Verify version.go and manifest.json were still bumped
    v4_ver=$(grep 'Version' "$FIXTURE_4/cmd/g8s/version.go" | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
    m4_ver=$(grep -E '^[[:space:]]*"version":' "$FIXTURE_4/manifest.json" | head -1 | sed -E 's/.*"version":[[:space:]]*"([^"]+)".*/\1/')
    if [ "$v4_ver" != "0.13.0" ] || [ "$m4_ver" != "0.13.0" ]; then
        echo "  FAIL: version bump failed when packaging file omitted (version.go: $v4_ver, manifest: $m4_ver)"
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit 0, warning emitted, version bump succeeded)"
    fi
fi

# Case 5: Branch guard — branch != main aborts with branch-guard message, no version bump
echo "Testing: (5) Branch guard: branch != main aborts with branch-guard message, no version bump"
FIXTURE_5="$TEST_TMP/fixture_5"
setup_fixture "$FIXTURE_5" "0.12.0"
(
    cd "$FIXTURE_5"
    git checkout -q -b feat/my-feature
)

output_5=""
exit_code_5=0
output_5=$( (cd "$FIXTURE_5" && bash tools/release.sh 0.13.0) 2>&1 ) || exit_code_5=$?

if [ "$exit_code_5" -eq 0 ]; then
    echo "  FAIL: expected non-zero exit code when branch != main, got 0"
    echo "$output_5" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_5" | grep -iq "run from an up-to-date main"; then
    echo "  FAIL: output missing expected branch guard message ('run from an up-to-date main')"
    echo "$output_5" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_5" | grep -iq "branch"; then
    echo "  FAIL: output missing mention of branch guard"
    echo "$output_5" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    # Verify version.go was NOT bumped
    actual_ver_5=$(grep 'Version' "$FIXTURE_5/cmd/g8s/version.go" | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
    if [ "$actual_ver_5" != "0.12.0" ]; then
        echo "  FAIL: version.go was bumped to '$actual_ver_5', expected unchanged '0.12.0'"
        FAILURES=$((FAILURES + 1))
    elif [ -f "$FIXTURE_5/CHANGELOG.md" ] && grep -q "0.13.0" "$FIXTURE_5/CHANGELOG.md"; then
        echo "  FAIL: CHANGELOG.md was updated despite branch guard abort"
        FAILURES=$((FAILURES + 1))
    elif (cd "$FIXTURE_5" && git rev-parse "refs/tags/v0.13.0" >/dev/null 2>&1); then
        echo "  FAIL: tag v0.13.0 was created despite branch guard abort"
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit $exit_code_5, branch guard aborted, no version bump)"
    fi
fi

# Case 6: Branch guard — local main behind origin aborts with up-to-date message
echo "Testing: (6) Branch guard: local main behind origin aborts with up-to-date message"
FIXTURE_6="$TEST_TMP/fixture_6"
setup_fixture "$FIXTURE_6" "0.12.0"

# Advance origin using a second fixture repo
FIXTURE_6_PUSHER="$TEST_TMP/fixture_6_pusher"
git clone -q "$TEST_TMP/remotes/fixture_6.git" "$FIXTURE_6_PUSHER"
(
    cd "$FIXTURE_6_PUSHER"
    git config user.email "test@example.com"
    git config user.name "Test User"
    echo "marker: remote ahead" > origin_marker.txt
    git add origin_marker.txt
    git commit -q -m "chore: origin advance commit"
    git push -q origin main
)

output_6=""
exit_code_6=0
output_6=$( (cd "$FIXTURE_6" && bash tools/release.sh 0.13.0) 2>&1 ) || exit_code_6=$?

if [ "$exit_code_6" -eq 0 ]; then
    echo "  FAIL: expected non-zero exit code when local main is behind origin, got 0"
    echo "$output_6" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_6" | grep -iq "run from an up-to-date main"; then
    echo "  FAIL: output missing expected up-to-date message ('run from an up-to-date main')"
    echo "$output_6" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    # Verify version.go was NOT bumped
    actual_ver_6=$(grep 'Version' "$FIXTURE_6/cmd/g8s/version.go" | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
    if [ "$actual_ver_6" != "0.12.0" ]; then
        echo "  FAIL: version.go was bumped to '$actual_ver_6', expected unchanged '0.12.0'"
        FAILURES=$((FAILURES + 1))
    elif (cd "$FIXTURE_6" && git rev-parse "refs/tags/v0.13.0" >/dev/null 2>&1); then
        echo "  FAIL: tag v0.13.0 was created despite up-to-date guard abort"
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit $exit_code_6, up-to-date guard aborted, no version bump)"
    fi
fi

# Case 7: Pre-tag gate — present and failing aborts before version bump
echo "Testing: (7) Pre-tag gate: present and failing aborts before version bump"
FIXTURE_7="$TEST_TMP/fixture_7"
setup_fixture "$FIXTURE_7" "0.12.0"

cat > "$FIXTURE_7/tools/pre_tag.sh" << 'EOF'
#!/usr/bin/env bash
echo "pre-tag gate failure: simulated check failure" >&2
exit 1
EOF
chmod +x "$FIXTURE_7/tools/pre_tag.sh"

(
    cd "$FIXTURE_7"
    git add tools/pre_tag.sh
    git commit -q --allow-empty -m "chore: add failing pre_tag.sh"
    git push -q origin main
)

output_7=""
exit_code_7=0
output_7=$( (cd "$FIXTURE_7" && bash tools/release.sh 0.13.0) 2>&1 ) || exit_code_7=$?

if [ "$exit_code_7" -eq 0 ]; then
    echo "  FAIL: expected non-zero exit code when pre_tag.sh fails, got 0"
    echo "$output_7" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_7" | grep -iq "Pre-tag gates failed"; then
    echo "  FAIL: output missing 'Pre-tag gates failed'"
    echo "$output_7" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    # Verify version.go was NOT bumped
    actual_ver_7=$(grep 'Version' "$FIXTURE_7/cmd/g8s/version.go" | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
    if [ "$actual_ver_7" != "0.12.0" ]; then
        echo "  FAIL: version.go was bumped to '$actual_ver_7', expected unchanged '0.12.0'"
        FAILURES=$((FAILURES + 1))
    elif [ -f "$FIXTURE_7/CHANGELOG.md" ] && grep -q "0.13.0" "$FIXTURE_7/CHANGELOG.md"; then
        echo "  FAIL: CHANGELOG.md was updated despite pre-tag gate abort"
        FAILURES=$((FAILURES + 1))
    elif (cd "$FIXTURE_7" && git rev-parse "refs/tags/v0.13.0" >/dev/null 2>&1); then
        echo "  FAIL: tag v0.13.0 was created despite pre-tag gate abort"
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit $exit_code_7, pre-tag gate failure aborted before version bump)"
    fi
fi

# Case 8: Pre-tag gate — missing pre_tag.sh fails closed (D-10 #986)
echo "Testing: (8) Pre-tag gate: missing pre_tag.sh aborts the release (fail-closed, D-10)"
FIXTURE_8="$TEST_TMP/fixture_8"
setup_fixture "$FIXTURE_8" "0.12.0" "" "1"
# Notice: setup_fixture omits tools/pre_tag.sh, so the gate script is missing

output_8=""
exit_code_8=0
output_8=$( (cd "$FIXTURE_8" && bash tools/release.sh 0.13.0) 2>&1 ) || exit_code_8=$?

if [ "$exit_code_8" -eq 0 ]; then
    echo "  FAIL: expected non-zero exit code when pre_tag.sh is missing (fail-closed), got 0"
    echo "$output_8" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_8" | grep -iq "pre_tag\.sh not found"; then
    echo "  FAIL: output missing typed error about missing pre_tag.sh"
    echo "$output_8" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    # Verify version.go was NOT bumped and no tag was created
    actual_ver_8=$(grep 'Version' "$FIXTURE_8/cmd/g8s/version.go" | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
    if [ "$actual_ver_8" != "0.12.0" ]; then
        echo "  FAIL: version.go has '$actual_ver_8', expected unchanged '0.12.0'"
        FAILURES=$((FAILURES + 1))
    elif (cd "$FIXTURE_8" && git rev-parse "refs/tags/v0.13.0" >/dev/null 2>&1); then
        echo "  FAIL: tag v0.13.0 was created despite missing pre_tag.sh abort"
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit $exit_code_8, missing pre_tag.sh aborted before any mutation)"
    fi
fi

# Case 9: Pre-tag gate — present and passing succeeds
echo "Testing: (9) Pre-tag gate: present and passing succeeds and bumps version"
FIXTURE_9="$TEST_TMP/fixture_9"
setup_fixture "$FIXTURE_9" "0.12.0"

cat > "$FIXTURE_9/tools/pre_tag.sh" << 'EOF'
#!/usr/bin/env bash
echo "pre-tag gate: all checks pass"
exit 0
EOF
chmod +x "$FIXTURE_9/tools/pre_tag.sh"

(
    cd "$FIXTURE_9"
    git add tools/pre_tag.sh
    git commit -q --allow-empty -m "chore: add passing pre_tag.sh"
    git push -q origin main
)

output_9=""
exit_code_9=0
output_9=$( (cd "$FIXTURE_9" && bash tools/release.sh 0.13.0) 2>&1 ) || exit_code_9=$?

if [ "$exit_code_9" -ne 0 ]; then
    echo "  FAIL: expected exit code 0 when pre_tag.sh succeeds, got $exit_code_9"
    echo "$output_9" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_9" | grep -iq "Pre-tag gates passed"; then
    echo "  FAIL: output missing 'Pre-tag gates passed'"
    echo "$output_9" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    actual_ver_9=$(grep 'Version' "$FIXTURE_9/cmd/g8s/version.go" | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
    if [ "$actual_ver_9" != "0.13.0" ]; then
        echo "  FAIL: version.go has '$actual_ver_9', expected '0.13.0'"
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit 0, pre-tag gate passed, release succeeded)"
    fi
fi

# Case 10: Dry-run prints would-run gates when pre_tag.sh is present
echo "Testing: (10) Dry-run prints would-run gates when pre_tag.sh is present"
FIXTURE_10="$TEST_TMP/fixture_10"
setup_fixture "$FIXTURE_10" "0.12.0"

cat > "$FIXTURE_10/tools/pre_tag.sh" << 'EOF'
#!/usr/bin/env bash
echo "pre-tag gate: all checks pass"
exit 0
EOF
chmod +x "$FIXTURE_10/tools/pre_tag.sh"

(
    cd "$FIXTURE_10"
    git add tools/pre_tag.sh
    git commit -q --allow-empty -m "chore: add pre_tag.sh"
    git push -q origin main
)

output_10=""
exit_code_10=0
output_10=$( (cd "$FIXTURE_10" && bash tools/release.sh 0.13.0 --dry-run) 2>&1 ) || exit_code_10=$?

if [ "$exit_code_10" -ne 0 ]; then
    echo "  FAIL: expected exit code 0 in dry-run, got $exit_code_10"
    echo "$output_10" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_10" | grep -iq "Would run pre-tag gates"; then
    echo "  FAIL: dry-run output did not mention 'Would run pre-tag gates'"
    echo "$output_10" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
        # Verify files unchanged
        actual_ver_10=$(grep 'Version' "$FIXTURE_10/cmd/g8s/version.go" | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
        if [ "$actual_ver_10" != "0.12.0" ]; then
            echo "  FAIL: dry-run modified version.go to '$actual_ver_10'"
            FAILURES=$((FAILURES + 1))
        else
            echo "  ok (exit 0, dry-run printed would-run gates, files unchanged)"
        fi
    fi

# Case 11: winget/manifest.yaml, chocolatey/g8s.nuspec, and [Unreleased] promotion
echo "Testing: (11) winget/manifest.yaml, chocolatey/g8s.nuspec, and [Unreleased] promotion pass ci_version_sync_check.sh"
FIXTURE_11="$TEST_TMP/fixture_11"
setup_fixture "$FIXTURE_11" "0.12.0"

# Create CHANGELOG.md with [Unreleased] section containing bullets
cat > "$FIXTURE_11/CHANGELOG.md" <<EOF
# Changelog

All notable changes to this project will be documented in this file.

## [Unreleased]

### Added
- New feature A
- New feature B

### Fixed
- Bug fix C

## [0.12.0] - 2026-09-27

### Added
- Initial release notes for 0.12.0
EOF

(
    cd "$FIXTURE_11"
    git add CHANGELOG.md
    git commit -q -m "chore: update CHANGELOG with Unreleased section"
    git push -q origin main
)

output_11=""
exit_code_11=0
output_11=$( (cd "$FIXTURE_11" && bash tools/release.sh 0.13.0) 2>&1 ) || exit_code_11=$?

if [ "$exit_code_11" -ne 0 ]; then
    echo "  FAIL: release run returned exit code $exit_code_11"
    echo "$output_11" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    # Check winget manifest.yaml
    winget_ver=$(grep 'PackageVersion:' "$FIXTURE_11/packaging/winget/manifest.yaml" | sed -E 's/.*PackageVersion:[[:space:]]*//')
    winget_url=$(grep 'InstallerUrl:' "$FIXTURE_11/packaging/winget/manifest.yaml" | sed -E 's/.*InstallerUrl:[[:space:]]*//')
    if [ "$winget_ver" != "0.13.0" ]; then
        echo "  FAIL: winget manifest.yaml PackageVersion is '$winget_ver', expected '0.13.0'"
        FAILURES=$((FAILURES + 1))
    fi
    if ! echo "$winget_url" | grep -q "download/v0.13.0/g8s_0.13.0_windows_amd64.zip"; then
        echo "  FAIL: winget manifest.yaml InstallerUrl not updated: $winget_url"
        FAILURES=$((FAILURES + 1))
    fi
    # Check InstallerType is zip
    if ! grep -q "InstallerType: zip" "$FIXTURE_11/packaging/winget/manifest.yaml"; then
        echo "  FAIL: winget manifest.yaml missing InstallerType: zip"
        FAILURES=$((FAILURES + 1))
    fi

    # Check chocolatey nuspec
    nuspec_ver=$(grep '<version>' "$FIXTURE_11/packaging/chocolatey/g8s.nuspec" | sed -E 's/.*<version>([^<]+)<\/version>.*/\1/')
    if [ "$nuspec_ver" != "0.13.0" ]; then
        echo "  FAIL: chocolatey nuspec version is '$nuspec_ver', expected '0.13.0'"
        FAILURES=$((FAILURES + 1))
    fi

    # Check CHANGELOG.md [Unreleased] promotion
    if ! grep -q "## \[0.13.0\]" "$FIXTURE_11/CHANGELOG.md"; then
        echo "  FAIL: CHANGELOG.md missing 0.13.0 header"
        FAILURES=$((FAILURES + 1))
    fi
    if ! grep -A 10 "## \[0.13.0\]" "$FIXTURE_11/CHANGELOG.md" | grep -q "New feature A"; then
        echo "  FAIL: CHANGELOG.md [Unreleased] bullets not promoted to 0.13.0"
        FAILURES=$((FAILURES + 1))
    fi
    if grep -q -- "- Release 0.13.0" "$FIXTURE_11/CHANGELOG.md"; then
        echo "  FAIL: CHANGELOG.md injected fallback '- Release 0.13.0' despite existing [Unreleased] bullets"
        FAILURES=$((FAILURES + 1))
    fi
    # Verify [Unreleased] section still exists (now empty or with remaining content)
    if ! grep -q "## \[Unreleased\]" "$FIXTURE_11/CHANGELOG.md"; then
        echo "  FAIL: CHANGELOG.md [Unreleased] section removed"
        FAILURES=$((FAILURES + 1))
    fi

    # Run ci_version_sync_check.sh
    if [ -f "$FIXTURE_11/tools/ci_version_sync_check.sh" ]; then
        oracle_out=""
        oracle_code=0
        oracle_out=$( (cd "$FIXTURE_11" && bash tools/ci_version_sync_check.sh) 2>&1 ) || oracle_code=$?
        if [ "$oracle_code" -ne 0 ]; then
            echo "  FAIL: ci_version_sync_check.sh failed on tree with winget/nuspec/Unreleased"
            echo "$oracle_out" | sed 's/^/    /'
            FAILURES=$((FAILURES + 1))
        fi
    fi

    if [ "$FAILURES" -eq 0 ]; then
        echo "  ok (winget/nuspec updated, Unreleased promoted, sync check clean)"
    fi
fi

# Case 12: internal/mcp/server.go defaultServerVersion update and manifest commit sync
echo "Testing: (12) internal/mcp/server.go defaultServerVersion updated to 0.13.0 in tagged commit, manifest latest_release.commit records v0.13.0 SHA, passes ci_version_sync_check.sh"
FIXTURE_12="$TEST_TMP/fixture_12"
setup_fixture "$FIXTURE_12" "0.12.0"

output_12=""
exit_code_12=0
output_12=$( (cd "$FIXTURE_12" && bash tools/release.sh 0.13.0) 2>&1 ) || exit_code_12=$?

if [ "$exit_code_12" -ne 0 ]; then
    echo "  FAIL: release run returned exit code $exit_code_12"
    echo "$output_12" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    # 12a. Verify internal/mcp/server.go defaultServerVersion updated to 0.13.0 in the tagged commit
    server_ver=$(cd "$FIXTURE_12" && git show "v0.13.0:internal/mcp/server.go" 2>/dev/null | grep 'defaultServerVersion' | sed -E 's/.*= "([^"]+)".*/\1/')
    if [ "$server_ver" != "0.13.0" ]; then
        echo "  FAIL: internal/mcp/server.go defaultServerVersion in tagged commit is '$server_ver', expected '0.13.0'"
        FAILURES=$((FAILURES + 1))
    fi

    # 12b. Verify manifest.json latest_release.commit matches v0.13.0 tag commit SHA
    tag_sha=$(cd "$FIXTURE_12" && git rev-parse --short=7 "v0.13.0^{commit}")
    manifest_commit=$(cd "$FIXTURE_12" && git show "HEAD:manifest.json" 2>/dev/null | sed -n '/"latest_release"[[:space:]]*:[[:space:]]*{/,/}/p' | grep -E '"commit":' | head -1 | sed -E 's/.*"commit":[[:space:]]*"([^"]+)".*/\1/')
    if [ "$manifest_commit" != "$tag_sha" ]; then
        echo "  FAIL: manifest.json latest_release.commit is '$manifest_commit', expected tag SHA '$tag_sha'"
        FAILURES=$((FAILURES + 1))
    fi

    # 12c. Verify manifest.json latest_release.date matches tag commit date
    tag_date=$(cd "$FIXTURE_12" && git show -s --format=%cs "v0.13.0^{commit}")
    manifest_date=$(cd "$FIXTURE_12" && git show "HEAD:manifest.json" 2>/dev/null | sed -n '/"latest_release"[[:space:]]*:[[:space:]]*{/,/}/p' | grep -E '"date":' | head -1 | sed -E 's/.*"date":[[:space:]]*"([^"]+)".*/\1/')
    if [ "$manifest_date" != "$tag_date" ]; then
        echo "  FAIL: manifest.json latest_release.date is '$manifest_date', expected tag date '$tag_date'"
        FAILURES=$((FAILURES + 1))
    fi

    # 12d. Run ci_version_sync_check.sh
    if [ -f "$FIXTURE_12/tools/ci_version_sync_check.sh" ]; then
        oracle_out=""
        oracle_code=0
        oracle_out=$( (cd "$FIXTURE_12" && bash tools/ci_version_sync_check.sh) 2>&1 ) || oracle_code=$?
        if [ "$oracle_code" -ne 0 ]; then
            echo "  FAIL: ci_version_sync_check.sh failed on tree with server.go update"
            echo "$oracle_out" | sed 's/^/    /'
            FAILURES=$((FAILURES + 1))
        fi
    fi

    if [ "$FAILURES" -eq 0 ]; then
        echo "  ok (server.go updated in tag, manifest commit/date synced, sync check clean)"
    fi
fi

# Case 13: D-10 — git fetch failure fails closed with a typed error, no mutation
echo "Testing: (13) D-10: git fetch failure aborts fail-closed with typed error, no version bump"
FIXTURE_13="$TEST_TMP/fixture_13"
setup_fixture "$FIXTURE_13" "0.12.0"

# Point origin at a path that cannot be fetched
(
    cd "$FIXTURE_13"
    git remote set-url origin "$TEST_TMP/nonexistent-remote-does-not-exist.git"
)

output_13=""
exit_code_13=0
output_13=$( (cd "$FIXTURE_13" && bash tools/release.sh 0.13.0 --no-push) 2>&1 ) || exit_code_13=$?

if [ "$exit_code_13" -eq 0 ]; then
    echo "  FAIL: expected non-zero exit code when git fetch fails (fail-closed), got 0"
    echo "$output_13" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_13" | grep -iq "Error: git fetch failed"; then
    echo "  FAIL: output missing typed 'Error: git fetch failed' gate message"
    echo "$output_13" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    # Verify version.go was NOT bumped and no tag was created (abort happened at the fetch gate)
    actual_ver_13=$(grep 'Version' "$FIXTURE_13/cmd/g8s/version.go" | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
    if [ "$actual_ver_13" != "0.12.0" ]; then
        echo "  FAIL: version.go has '$actual_ver_13', expected unchanged '0.12.0'"
        FAILURES=$((FAILURES + 1))
    elif (cd "$FIXTURE_13" && git rev-parse "refs/tags/v0.13.0" >/dev/null 2>&1); then
        echo "  FAIL: tag v0.13.0 was created despite fetch-gate abort"
        FAILURES=$((FAILURES + 1))
    elif (cd "$FIXTURE_13" && git status --porcelain | grep -q .); then
        echo "  FAIL: working tree was mutated despite fetch-gate abort"
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit $exit_code_13, fetch failure aborted fail-closed, no mutation)"
    fi
fi

# Case 14: D-10 — --allow-offline deliberately proceeds past the fetch gate
echo "Testing: (14) D-10: --allow-offline proceeds past fetch failure with loud warning, release completes"
FIXTURE_14="$TEST_TMP/fixture_14"
setup_fixture "$FIXTURE_14" "0.12.0"

(
    cd "$FIXTURE_14"
    git remote set-url origin "$TEST_TMP/nonexistent-remote-does-not-exist.git"
)

output_14=""
exit_code_14=0
output_14=$( (cd "$FIXTURE_14" && bash tools/release.sh 0.13.0 --allow-offline --no-push) 2>&1 ) || exit_code_14=$?

if [ "$exit_code_14" -ne 0 ]; then
    echo "  FAIL: expected exit code 0 with --allow-offline, got $exit_code_14"
    echo "$output_14" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! echo "$output_14" | grep -iq "locally cached origin refs (--allow-offline)"; then
    echo "  FAIL: output missing loud --allow-offline warning"
    echo "$output_14" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
else
    actual_ver_14=$(grep 'Version' "$FIXTURE_14/cmd/g8s/version.go" | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
    tag_exists_14=$(cd "$FIXTURE_14" && git rev-parse "refs/tags/v0.13.0" >/dev/null 2>&1 && echo "yes" || echo "no")
    if [ "$actual_ver_14" != "0.13.0" ] || [ "$tag_exists_14" != "yes" ]; then
        echo "  FAIL: --allow-offline run did not complete release (version: $actual_ver_14, tag: $tag_exists_14)"
        FAILURES=$((FAILURES + 1))
    else
        echo "  ok (exit 0, --allow-offline warning emitted, release completed with --no-push)"
    fi
fi

# Case 15: --prepare commits the bump and nothing else
echo "Testing: (15) --prepare bumps files and the site version, creates no tag and pushes nothing"
FIXTURE_15="$TEST_TMP/fixture_15"
setup_fixture "$FIXTURE_15" "0.12.0"
output_15=""
exit_code_15=0
output_15=$( (
    cd "$FIXTURE_15"
    mkdir -p sites/home
    echo '<meta name="g8s:version" content="0.10.0">' > sites/home/index.html
    git add sites && git commit -q -m "site" && git push -q origin main
    git rev-parse origin/main > "$TEST_TMP/remote_15.before"
    git checkout -q -b release/0.13.0
    bash tools/release.sh 0.13.0 --prepare
) 2>&1 ) || exit_code_15=$?
if [ "$exit_code_15" -ne 0 ]; then
    echo "  FAIL: --prepare returned exit code $exit_code_15"
    echo "$output_15" | sed 's/^/    /'
    FAILURES=$((FAILURES + 1))
elif ! (
    cd "$FIXTURE_15"
    git show HEAD:sites/home/index.html | grep -q 'content="0.13.0"' &&
        git show HEAD:cmd/g8s/version.go | grep -q '"0.13.0"' &&
        [ "$(git rev-list --count main..HEAD)" = 1 ] &&
        ! git rev-parse -q --verify refs/tags/v0.13.0 >/dev/null &&
        git fetch -q origin && [ "$(git rev-parse origin/main)" = "$(cat "$TEST_TMP/remote_15.before")" ]
); then
    echo "  FAIL: --prepare must commit once, bump the site and leave tags and origin alone"
    FAILURES=$((FAILURES + 1))
else
    echo "  ok (one commit, no tag, no push)"
fi

# --- summary --------------------------------------------------------------

if [ "$FAILURES" -gt 0 ]; then
    echo ""
    echo "RELEASE TEST SUITE: $FAILURES failure(s)."
    exit 1
fi

echo ""
echo "RELEASE TEST SUITE: all tests passed."
exit 0
