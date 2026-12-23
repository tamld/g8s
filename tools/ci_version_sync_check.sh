#!/usr/bin/env bash
#
# ci_version_sync_check.sh — Verify VERSION constant, CHANGELOG, and git tag are in sync
#
# This script validates:
# 1. VERSION in cmd/g8s/version.go matches latest git tag (or is a valid prerelease)
# 2. CHANGELOG.md has an entry for the current VERSION
# 3. manifest.json version and latest_release.tag match version.go and latest git tag
# 4. No uncommitted changes to version-related files without version bump

set -euo pipefail

ROOT_DIR=""
COMPARE_ONLY=false
V1=""
V2=""

while [ $# -gt 0 ]; do
    case "$1" in
        --root)
            if [ $# -lt 2 ]; then
                echo "ERROR: --root requires a directory path" >&2
                exit 2
            fi
            ROOT_DIR="$2"
            shift 2
            ;;
        --compare)
            if [ $# -lt 3 ]; then
                echo "ERROR: --compare requires two version strings" >&2
                exit 2
            fi
            COMPARE_ONLY=true
            V1="$2"
            V2="$3"
            shift 3
            ;;
        -h|--help)
            echo "Usage: $0 [--root <dir>] [--compare <v1> <v2>]"
            exit 0
            ;;
        -*)
            echo "ERROR: unknown argument: $1" >&2
            exit 2
            ;;
        *)
            break
            ;;
    esac
done

# Compare versions using bash (no python3 dependency)
# Returns: 0 if equal, 1 if v1 > v2, -1 if v1 < v2
compare_versions() {
    local v1="$1" v2="$2"
    
    # Strip 'v' prefix
    v1="${v1#v}"
    v2="${v2#v}"
    
    local v1_core="$v1"
    local v1_pre=""
    if [[ "$v1" == *-* ]]; then
        v1_core="${v1%%-*}"
        v1_pre="${v1#*-}"
    fi

    local v2_core="$v2"
    local v2_pre=""
    if [[ "$v2" == *-* ]]; then
        v2_core="${v2%%-*}"
        v2_pre="${v2#*-}"
    fi

    # Split core version by .
    IFS='.' read -ra v1_parts <<< "$v1_core"
    IFS='.' read -ra v2_parts <<< "$v2_core"
    
    local v1_major="${v1_parts[0]:-0}"
    local v1_minor="${v1_parts[1]:-0}"
    local v1_patch="${v1_parts[2]:-0}"
    
    local v2_major="${v2_parts[0]:-0}"
    local v2_minor="${v2_parts[1]:-0}"
    local v2_patch="${v2_parts[2]:-0}"
    
    # Compare core version
    if [ "$v1_major" -gt "$v2_major" ]; then echo 1; return; fi
    if [ "$v1_major" -lt "$v2_major" ]; then echo -1; return; fi
    if [ "$v1_minor" -gt "$v2_minor" ]; then echo 1; return; fi
    if [ "$v1_minor" -lt "$v2_minor" ]; then echo -1; return; fi
    if [ "$v1_patch" -gt "$v2_patch" ]; then echo 1; return; fi
    if [ "$v1_patch" -lt "$v2_patch" ]; then echo -1; return; fi
    
    # Same core version - release is newer than prerelease
    if [ -z "$v1_pre" ] && [ -n "$v2_pre" ]; then echo 1; return; fi
    if [ -n "$v1_pre" ] && [ -z "$v2_pre" ]; then echo -1; return; fi
    if [ -z "$v1_pre" ] && [ -z "$v2_pre" ]; then echo 0; return; fi

    # Both have prerelease - compare segments numerically when digits
    IFS='.' read -ra v1_pre_parts <<< "$v1_pre"
    IFS='.' read -ra v2_pre_parts <<< "$v2_pre"

    local len1=${#v1_pre_parts[@]}
    local len2=${#v2_pre_parts[@]}
    local max_len=$len1
    if [ "$len2" -gt "$max_len" ]; then max_len=$len2; fi

    for ((i=0; i<max_len; i++)); do
        local id1="${v1_pre_parts[i]:-}"
        local id2="${v2_pre_parts[i]:-}"

        if [ -z "$id1" ] && [ -n "$id2" ]; then echo -1; return; fi
        if [ -n "$id1" ] && [ -z "$id2" ]; then echo 1; return; fi

        if [ "$id1" = "$id2" ]; then
            continue
        fi

        # Numeric segment comparison (e.g. 10 > 9)
        if [[ "$id1" =~ ^[0-9]+$ ]] && [[ "$id2" =~ ^[0-9]+$ ]]; then
            if [ "$id1" -gt "$id2" ]; then echo 1; return; fi
            if [ "$id1" -lt "$id2" ]; then echo -1; return; fi
        elif [[ "$id1" =~ ^[0-9]+$ ]]; then
            echo -1; return
        elif [[ "$id2" =~ ^[0-9]+$ ]]; then
            echo 1; return
        else
            # Check for identical prefix followed by digits (e.g. rc10 vs rc9)
            local pfx1="${id1%%[0-9]*}"
            local pfx2="${id2%%[0-9]*}"
            local sfx1="${id1#$pfx1}"
            local sfx2="${id2#$pfx2}"
            if [ "$pfx1" = "$pfx2" ] && [[ "$sfx1" =~ ^[0-9]+$ ]] && [[ "$sfx2" =~ ^[0-9]+$ ]]; then
                if [ "$sfx1" -gt "$sfx2" ]; then echo 1; return; fi
                if [ "$sfx1" -lt "$sfx2" ]; then echo -1; return; fi
            else
                if [ "$id1" \> "$id2" ]; then echo 1; return; fi
                if [ "$id1" \< "$id2" ]; then echo -1; return; fi
            fi
        fi
    done

    echo 0
}

if [ "$COMPARE_ONLY" = true ]; then
    compare_versions "$V1" "$V2"
    exit 0
fi

if [ -n "$ROOT_DIR" ]; then
    REPO_ROOT="$ROOT_DIR"
else
    REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fi
cd "$REPO_ROOT"

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
BOLD='\033[1m'
NC='\033[0m'

pass() { echo "  [PASS] $1"; }
warn() { echo "  [WARN] $1"; }
fail() {
    echo "  [FAIL] $1"
    exit 1
}

# Extract VERSION from cmd/g8s/version.go
VERSION_GO=$(grep 'Version' cmd/g8s/version.go | head -1 | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
if [ -z "$VERSION_GO" ]; then
    fail "Could not extract VERSION from cmd/g8s/version.go"
fi

# Get latest git tag (excluding test-tag)
LATEST_TAG=$(git tag -l 'v*' | grep -v 'test-tag' | sort -V | tail -1 | sed 's/^v//')
if [ -z "$LATEST_TAG" ]; then
    LATEST_TAG="0.0.0"
fi

CMP=$(compare_versions "$VERSION_GO" "$LATEST_TAG")

if [ "$CMP" -eq 0 ]; then
    pass "VERSION ($VERSION_GO) matches latest git tag (v$LATEST_TAG)"
elif [ "$CMP" -gt 0 ]; then
    warn "VERSION ($VERSION_GO) is ahead of latest git tag (v$LATEST_TAG) - prerelease or unreleased"
else
    fail "VERSION ($VERSION_GO) is behind latest git tag (v$LATEST_TAG). Bump version before pushing."
fi

# Check CHANGELOG has entry for VERSION_GO
if grep -q "## \[$VERSION_GO\]" CHANGELOG.md; then
    pass "CHANGELOG.md has entry for version $VERSION_GO"
else
    fail "CHANGELOG.md missing entry for version $VERSION_GO. Add release notes before pushing."
fi

# Check manifest.json version and latest_release.tag
if [ ! -f "manifest.json" ]; then
    fail "manifest.json not found"
fi

if command -v jq >/dev/null 2>&1; then
    MANIFEST_VERSION=$(jq -r '.version // empty' manifest.json)
    MANIFEST_TAG=$(jq -r '.latest_release.tag // empty' manifest.json)
    MANIFEST_COMMIT=$(jq -r '.latest_release.commit // empty' manifest.json)
    MANIFEST_DATE=$(jq -r '.latest_release.date // empty' manifest.json)
else
    MANIFEST_VERSION=$(grep -E '^[[:space:]]*"version":' manifest.json | head -1 | sed -E 's/.*"version":[[:space:]]*"([^"]+)".*/\1/')
    MANIFEST_TAG=$(sed -n '/"latest_release"[[:space:]]*:[[:space:]]*{/,/}/p' manifest.json | grep -E '"tag":' | head -1 | sed -E 's/.*"tag":[[:space:]]*"([^"]+)".*/\1/')
    MANIFEST_COMMIT=$(sed -n '/"latest_release"[[:space:]]*:[[:space:]]*{/,/}/p' manifest.json | grep -E '"commit":' | head -1 | sed -E 's/.*"commit":[[:space:]]*"([^"]+)".*/\1/')
    MANIFEST_DATE=$(sed -n '/"latest_release"[[:space:]]*:[[:space:]]*{/,/}/p' manifest.json | grep -E '"date":' | head -1 | sed -E 's/.*"date":[[:space:]]*"([^"]+)".*/\1/')
fi

if [ -z "$MANIFEST_VERSION" ]; then
    fail "Could not extract version from manifest.json"
fi

if [ -z "$MANIFEST_TAG" ]; then
    fail "Could not extract latest_release.tag from manifest.json"
fi

if [ "$MANIFEST_VERSION" != "$VERSION_GO" ]; then
    fail "manifest.json version mismatch: field 'version' ($MANIFEST_VERSION) does not match cmd/g8s/version.go ($VERSION_GO)"
fi

# A release prepared through a pull request names its tag before the tag exists,
# because the tag must point at the merged commit (docs/RELEASE_SOP.md). Only the
# exact state release.sh --prepare writes is accepted.
PREPARED=false
if [ "$CMP" -gt 0 ] && [ "$MANIFEST_TAG" = "v$VERSION_GO" ] && [ "$MANIFEST_COMMIT" = "see-g8s-version-ldflags" ] &&
    [[ "$MANIFEST_DATE" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}$ ]]; then
    PREPARED=true
fi

if [ "$PREPARED" = false ] && [ "$MANIFEST_TAG" != "v$LATEST_TAG" ]; then
    fail "manifest.json latest_release.tag mismatch: field 'latest_release.tag' ($MANIFEST_TAG) does not match latest git tag (v$LATEST_TAG)"
fi

TAG_COMMIT=$(git rev-list -n1 "v$LATEST_TAG" 2>/dev/null || true)
TAG_DATE=$(git show -s --format=%cs "v$LATEST_TAG^{commit}" 2>/dev/null || true)
HEAD_COMMIT=$(git rev-parse HEAD 2>/dev/null || true)
if [ "$PREPARED" = true ]; then
    warn "release v$VERSION_GO is prepared but not tagged; tag the merged commit on main"
elif [ -z "$TAG_COMMIT" ] || [ -z "$TAG_DATE" ]; then
    warn "tag v$LATEST_TAG not resolvable in this checkout (shallow?)"
else
    TAG_COMMIT_SHORT="${TAG_COMMIT:0:7}"
    if [ -z "$MANIFEST_COMMIT" ]; then
        fail "Could not extract latest_release.commit from manifest.json"
    fi
    if [ "$MANIFEST_COMMIT" = "see-g8s-version-ldflags" ]; then
        if [ -n "$HEAD_COMMIT" ] && [ "$HEAD_COMMIT" = "$TAG_COMMIT" ]; then
            pass "manifest.json latest_release.commit ($MANIFEST_COMMIT) valid on tagged commit $TAG_COMMIT_SHORT"
        else
            fail "manifest.json latest_release.commit ($MANIFEST_COMMIT) must be updated to $TAG_COMMIT_SHORT on post-tag commits"
        fi
    elif [ "$MANIFEST_COMMIT" != "$TAG_COMMIT_SHORT" ]; then
        fail "manifest.json latest_release.commit mismatch: field 'latest_release.commit' ($MANIFEST_COMMIT) does not match v$LATEST_TAG commit ($TAG_COMMIT_SHORT)"
    else
        pass "manifest.json latest_release.commit ($MANIFEST_COMMIT) matches v$LATEST_TAG commit ($TAG_COMMIT_SHORT)"
    fi

    if [ -z "$MANIFEST_DATE" ]; then
        fail "Could not extract latest_release.date from manifest.json"
    fi
    if [ "$MANIFEST_DATE" != "$TAG_DATE" ]; then
        fail "manifest.json latest_release.date mismatch: field 'latest_release.date' ($MANIFEST_DATE) does not match v$LATEST_TAG date ($TAG_DATE)"
    fi
    pass "manifest.json latest_release.date ($MANIFEST_DATE) matches v$LATEST_TAG date ($TAG_DATE)"
fi

pass "manifest.json version ($MANIFEST_VERSION) and latest_release.tag ($MANIFEST_TAG) match codebase and git tag"

# Check for uncommitted changes to version-related files
VERSION_FILES=("cmd/g8s/version.go" "CHANGELOG.md" "manifest.json")
for f in "${VERSION_FILES[@]}"; do
    if git diff --name-only | grep -q "^$f$"; then
        warn "Uncommitted changes to $f - ensure version bump is intentional"
    fi
done

# Check if VERSION_GO follows semver
if [[ ! "$VERSION_GO" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?$ ]]; then
    fail "VERSION ($VERSION_GO) does not follow semantic versioning (MAJOR.MINOR.PATCH[-PRERELEASE])"
fi

# Check packaging installer templates match VERSION_GO
for f in packaging/windows/g8s.nsi packaging/windows/g8s.wxs; do
    if [ -f "$f" ]; then
        LITERALS=$(grep -oE '"[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?"' "$f" | tr -d '"' || true)
        LIT_COUNT=$(printf '%s\n' "$LITERALS" | awk 'NF > 0 {c++} END {print c+0}')
        if [ "$LIT_COUNT" -lt 1 ]; then
            fail "Installer template version drift in $f: no semver literal found"
        fi
        while IFS= read -r lit; do
            [ -z "$lit" ] && continue
            if [ "$lit" != "$VERSION_GO" ]; then
                fail "Installer template version drift in $f: template=$lit, canonical=$VERSION_GO"
            fi
        done <<< "$LITERALS"
    fi
done
EXPECTED_ZIP_URL="https://github.com/tamld/g8s/releases/download/v${VERSION_GO}/g8s_${VERSION_GO}_windows_amd64.zip"
EXPECTED_ZIP_URL_ARM64="https://github.com/tamld/g8s/releases/download/v${VERSION_GO}/g8s_${VERSION_GO}_windows_arm64.zip"
if [ -f "packaging/winget/manifest.yaml" ]; then
    WINGET_ACTIVE=$(sed -E 's/^[[:space:]]*#.*$//; s/[[:space:]]+#.*$//' packaging/winget/manifest.yaml | awk 'NF > 0')
    WINGET_PV_CI_COUNT=$(printf '%s\n' "$WINGET_ACTIVE" | grep -ciE '^[[:space:]]*PackageVersion[[:space:]]*:' || true)
    WINGET_VERS=$(printf '%s\n' "$WINGET_ACTIVE" | sed -nE 's/^PackageVersion:[[:space:]]*([^"'"'"'[:space:]]+)[[:space:]]*$/\1/p')
    WINGET_VER_COUNT=$(printf '%s\n' "$WINGET_VERS" | awk 'NF > 0 {c++} END {print c+0}')
    if [ "$WINGET_PV_CI_COUNT" -ne 1 ] || [ "$WINGET_VER_COUNT" -ne 1 ] || [ "$WINGET_VERS" != "$VERSION_GO" ]; then
        fail "Winget PackageVersion drift in packaging/winget/manifest.yaml: package=$WINGET_VERS (count=$WINGET_PV_CI_COUNT), canonical=$VERSION_GO"
    fi
    if printf '%s\n' "$WINGET_ACTIVE" | grep -qE '[{}\[\]|>&*`\\!]'; then
        fail "Winget InstallerUrl drift in packaging/winget/manifest.yaml: forbidden flow/anchor/multiline/escape YAML syntax"
    fi
    WINGET_VALIDATION=$(awk -v exp_x64="$EXPECTED_ZIP_URL" -v exp_arm64="$EXPECTED_ZIP_URL_ARM64" '
        function check_item() {
            if (!inst_items) return
            if (!cur_has_url) { print "installer entry missing InstallerUrl"; exit 1 }
            if (cur_arch == "x64" && cur_url != exp_x64) { print "x64 url=" cur_url ", expected=" exp_x64; exit 1 }
            if (cur_arch == "arm64" && cur_url != exp_arm64) { print "arm64 url=" cur_url ", expected=" exp_arm64; exit 1 }
            if (cur_arch == "" && cur_url != exp_x64 && cur_url != exp_arm64) { print "url=" cur_url ", expected=" exp_x64; exit 1 }
        }
        BEGIN {
            in_inst = 0; inst_items = 0; url_items = 0; cur_arch = ""; cur_url = ""; cur_has_url = 0
        }
        /^Installers:[[:space:]]*$/ {
            if (seen_installers++) { print "duplicate Installers key"; exit 1 }
            in_inst = 1; next
        }
        /^[A-Za-z]+:[[:space:]]*[^[:space:]].*$/ {
            if (in_inst) { print "top-level key after Installers block: " $0; exit 1 }
            key = $0; sub(/:.*/, "", key); lkey = tolower(key)
            if (seen_top[lkey]++) { print "duplicate top-level key: " key; exit 1 }
            if (key !~ /^(PackageIdentifier|PackageVersion|PackageLocale|Publisher|PackageName|License|ShortDescription)$/) {
                print "unexpected top-level Winget key: " key; exit 1
            }
            next
        }
        in_inst && /^  - [A-Za-z0-9]+:[[:space:]]*[^[:space:]].*$/ {
            check_item()
            inst_items++; cur_arch = ""; cur_url = ""; cur_has_url = 0
            delete seen_item
            line = $0; sub(/^  - /, "", line)
            key = line; sub(/:.*/, "", key); val = line; sub(/^[^:]+:[[:space:]]*/, "", val); sub(/[[:space:]]*$/, "", val)
            seen_item[tolower(key)] = 1
            if (key == "Architecture") {
                if (val != "x64" && val != "arm64") { print "unsupported Architecture: " val; exit 1 }
                cur_arch = val
            } else if (key == "InstallerType") {
                if (val != "zip") { print "unsupported InstallerType: " val; exit 1 }
            } else if (key == "InstallerUrl") {
                cur_url = val; cur_has_url = 1; url_items++
            } else {
                print "unexpected installer item start key: " key; exit 1
            }
            next
        }
        in_inst && /^    [A-Za-z0-9]+:[[:space:]]*[^[:space:]].*$/ {
            if (inst_items == 0) { print "indented installer field before list item"; exit 1 }
            line = $0; sub(/^    /, "", line)
            key = line; sub(/:.*/, "", key); val = line; sub(/^[^:]+:[[:space:]]*/, "", val); sub(/[[:space:]]*$/, "", val)
            if (seen_item[tolower(key)]++) { print "duplicate installer field: " key; exit 1 }
            if (key == "Architecture") {
                if (val != "x64" && val != "arm64") { print "unsupported Architecture: " val; exit 1 }
                cur_arch = val
            } else if (key == "InstallerType") {
                if (val != "zip") { print "unsupported InstallerType: " val; exit 1 }
            } else if (key == "InstallerUrl") {
                cur_url = val; cur_has_url = 1; url_items++
            } else if (key == "InstallerSha256") {
                if (val != "<from checksums.txt>" && val !~ /^[0-9a-fA-F]{64}$/) { print "invalid InstallerSha256: " val; exit 1 }
            } else {
                print "unexpected installer key: " key; exit 1
            }
            next
        }
        { print "unrecognized Winget YAML line: " $0; exit 1 }
        END {
            if (!seen_installers || inst_items < 1 || url_items != inst_items) {
                print "missing or incomplete Installers entries"
                exit 1
            }
            check_item()
        }
    ' <<< "$WINGET_ACTIVE" 2>&1) || fail "Winget InstallerUrl drift in packaging/winget/manifest.yaml: $WINGET_VALIDATION"
fi
if [ -f "packaging/chocolatey/g8s.nuspec" ]; then
    if grep -qiE '<!DOCTYPE|<!ENTITY|<!\[CDATA\[|&#' packaging/chocolatey/g8s.nuspec; then
        fail "Chocolatey nuspec version drift in packaging/chocolatey/g8s.nuspec: forbidden XML entity/CDATA/charref construct"
    fi
    NUSPEC_CLEAN=$(awk '
        BEGIN { in_c = 0 }
        {
            line = $0
            while (1) {
                if (in_c) {
                    idx = index(line, "-->")
                    if (idx == 0) { line = ""; break }
                    line = substr(line, idx + 3)
                    in_c = 0
                } else {
                    idx = index(line, "<!--")
                    if (idx == 0) { break }
                    rest = substr(line, idx + 4)
                    end_idx = index(rest, "-->")
                    if (end_idx > 0) {
                        line = substr(line, 1, idx - 1) substr(rest, end_idx + 3)
                    } else {
                        line = substr(line, 1, idx - 1)
                        in_c = 1
                        break
                    }
                }
            }
            print line
        }
    ' packaging/chocolatey/g8s.nuspec)
    NUSPEC_OPEN_CI=$(printf '%s\n' "$NUSPEC_CLEAN" | grep -oiE '<version[[:space:]>]' | wc -l | tr -d '[:space:]')
    NUSPEC_VERS=$(printf '%s\n' "$NUSPEC_CLEAN" | grep -oE '<version>[^<]+</version>' | sed -E 's|<version>([^<]+)</version>|\1|' || true)
    NUSPEC_VER_COUNT=$(printf '%s\n' "$NUSPEC_VERS" | awk 'NF > 0 {c++} END {print c+0}')
    if [ "$NUSPEC_OPEN_CI" -ne 1 ] || [ "$NUSPEC_VER_COUNT" -ne 1 ] || [ "$NUSPEC_VERS" != "$VERSION_GO" ]; then
        fail "Chocolatey nuspec version drift in packaging/chocolatey/g8s.nuspec: nuspec=$NUSPEC_VERS (count=$NUSPEC_OPEN_CI), canonical=$VERSION_GO"
    fi
fi
if [ -f "packaging/chocolatey/tools/chocolateyinstall.ps1" ]; then
    CHOCO_BOM="$(printf '\357\273\277')"
    CHOCO_ACTIVE=$(sed "1s/^${CHOCO_BOM}//" packaging/chocolatey/tools/chocolateyinstall.ps1 | awk '
        BEGIN { in_blk = 0 }
        {
            line = $0
            while (1) {
                if (in_blk) {
                    idx = index(line, "#>")
                    if (idx == 0) { line = ""; break }
                    line = substr(line, idx + 2)
                    in_blk = 0
                } else {
                    idx = index(line, "<#")
                    if (idx == 0) { break }
                    rest = substr(line, idx + 2)
                    end_idx = index(rest, "#>")
                    if (end_idx > 0) {
                        line = substr(line, 1, idx - 1) substr(rest, end_idx + 2)
                    } else {
                        line = substr(line, 1, idx - 1)
                        in_blk = 1
                        break
                    }
                }
            }
            if (line !~ /^[[:space:]]*#/ && line ~ /[^[:space:]]/) print line
        }
        END {
            if (in_blk) { print "__UNCLOSED_BLOCK_COMMENT__" }
        }
    ')
    if printf '%s\n' "$CHOCO_ACTIVE" | grep -qiE '\.msi([^a-zA-Z0-9]|$)|fileType[[:space:]]*=[[:space:]]*['"'"'"]MSI['"'"'"]|Install-ChocolateyPackage([^a-zA-Z0-9]|$)'; then
        fail "Chocolatey installer script references unsupported .msi asset (expected GoReleaser .zip)"
    fi
    if printf '%s\n' "$CHOCO_ACTIVE" | grep -qE '[;`]'; then
        fail "Chocolatey download URL drift in packaging/chocolatey/tools/chocolateyinstall.ps1: semicolons and backtick escapes are forbidden"
    fi
    CHOCO_VALIDATION=$(awk -v exp_url="$EXPECTED_ZIP_URL" '
        BEGIN {
            in_args = 0; in_guard = 0; seen_url = 0; seen_args = 0; seen_args_close = 0; seen_bind_url = 0; seen_install = 0; seen_guard = 0; seen_guard_throw = 0
        }
        seen_install { print "statement after Install-ChocolateyZipPackage: " $0; exit 1 }
        /^\$toolsDir[[:space:]]*=[[:space:]]*"\$\(Split-Path -Parent \$MyInvocation\.MyCommand\.Definition\)"[[:space:]]*$/ {
            if (in_args || in_guard || seen_tools++) { print "duplicate or misplaced $toolsDir"; exit 1 }
            next
        }
        /^\$url[[:space:]]*=[[:space:]]*'"'"'[^'"'"'\$]+'"'"'[[:space:]]*$/ {
            if (in_args || in_guard || seen_url++) { print "duplicate or misplaced $url assignment"; exit 1 }
            val = $0; sub(/^\$url[[:space:]]*=[[:space:]]*'"'"'/, "", val); sub(/'"'"'[[:space:]]*$/, "", val)
            if (val != exp_url) { print "url=" val ", expected=" exp_url; exit 1 }
            next
        }
        /^\$checksum[[:space:]]*=[[:space:]]*'"'"'(<from checksums\.txt>|[0-9a-fA-F]{64})'"'"'[[:space:]]*$/ {
            if (in_args || in_guard || seen_csum++) { print "duplicate or misplaced $checksum"; exit 1 }
            next
        }
        !in_args && !in_guard && /^if[[:space:]]*\(\$checksum[[:space:]]+-eq[[:space:]]+'"'"'<from checksums\.txt>'"'"'\)[[:space:]]*\{[[:space:]]*$/ {
            if (!seen_csum || seen_args || seen_guard++) { print "invalid or misplaced checksum placeholder guard"; exit 1 }
            in_guard = 1; next
        }
        in_guard && /^[[:space:]]+throw[[:space:]]+'"'"'[^'"'"']*'"'"'[[:space:]]*$/ {
            if (seen_guard_throw++) { print "duplicate throw in placeholder guard"; exit 1 }
            next
        }
        in_guard && /^\}[[:space:]]*$/ {
            if (!seen_guard_throw) { print "empty checksum placeholder guard"; exit 1 }
            in_guard = 0; next
        }
        /^\$packageArgs[[:space:]]*=[[:space:]]*@\{[[:space:]]*$/ {
            if (in_args || in_guard || !seen_url || seen_args++) { print "invalid $packageArgs block start"; exit 1 }
            in_args = 1; next
        }
        in_args && /^[[:space:]]+packageName[[:space:]]*=[[:space:]]*'"'"'g8s'"'"'[[:space:]]*$/ {
            if (seen_pkg++) { print "duplicate packageName"; exit 1 }
            next
        }
        in_args && /^[[:space:]]+unzipLocation[[:space:]]*=[[:space:]]*\$toolsDir[[:space:]]*$/ {
            if (seen_unzip++) { print "duplicate unzipLocation"; exit 1 }
            next
        }
        in_args && /^[[:space:]]+url[[:space:]]*=[[:space:]]*\$url[[:space:]]*$/ {
            if (seen_bind_url++) { print "duplicate packageArgs url binding"; exit 1 }
            next
        }
        in_args && /^[[:space:]]+checksum[[:space:]]*=[[:space:]]*\$checksum[[:space:]]*$/ {
            if (seen_bind_csum++) { print "duplicate packageArgs checksum binding"; exit 1 }
            next
        }
        in_args && /^[[:space:]]+checksumType[[:space:]]*=[[:space:]]*'"'"'sha256'"'"'[[:space:]]*$/ {
            if (seen_bind_ctype++) { print "duplicate packageArgs checksumType"; exit 1 }
            next
        }
        in_args && /^\}[[:space:]]*$/ {
            in_args = 0; seen_args_close = 1; next
        }
        !in_args && !in_guard && /^Install-ChocolateyZipPackage[[:space:]]+@packageArgs[[:space:]]*$/ {
            if (!seen_args_close || !seen_bind_url) { print "Install-ChocolateyZipPackage invoked before valid $packageArgs"; exit 1 }
            seen_install = 1; next
        }
        { print "non-canonical PowerShell statement: " $0; exit 1 }
        END {
            if (in_args || in_guard || !seen_url || !seen_args || !seen_args_close || !seen_bind_url || !seen_install) {
                print "incomplete Chocolatey zip installer template"
                exit 1
            }
        }
    ' <<< "$CHOCO_ACTIVE" 2>&1) || fail "Chocolatey download URL drift in packaging/chocolatey/tools/chocolateyinstall.ps1: $CHOCO_VALIDATION"
fi
pass "Packaging templates match codebase version ($VERSION_GO)"

# Check SBOM release tooling parity (.goreleaser.yaml sboms: <-> .github/workflows/release.yml syft)
if [ -f ".goreleaser.yaml" ] && [ -f ".github/workflows/release.yml" ]; then
    if grep -qE '^[[:space:]]*sboms:' .goreleaser.yaml; then
        if ! grep -qi 'syft' .github/workflows/release.yml; then
            fail ".goreleaser.yaml configures sboms:, but .github/workflows/release.yml does not install syft"
        fi
        pass "Release workflow SBOM dependency (syft) matches .goreleaser.yaml"
    fi
fi

pass "Version sync check passed"

exit 0