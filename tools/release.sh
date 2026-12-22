#!/usr/bin/env bash
#
# release.sh — Automated release script for g8s
#
# Usage:
#   ./tools/release.sh patch|minor|major [--dry-run]
#   ./tools/release.sh 0.11.0 [--dry-run]
#
# This script:
# 1. Bumps version in cmd/g8s/version.go
# 2. Updates CHANGELOG.md with new version header (if not present)
# 3. Creates git commit
# 4. Creates git tag
# 5. Pushes to origin (unless --dry-run)

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_ROOT"

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
BLUE='\033[0;34m'
BOLD='\033[1m'
NC='\033[0m'

usage() {
    cat <<EOF
Usage: $0 <patch|minor|major|VERSION> [--dry-run] [--no-push]

Bumps version, updates CHANGELOG, creates tag, and pushes to origin.

Arguments:
  patch     Increment patch version (0.10.0 -> 0.10.1)
  minor     Increment minor version (0.10.0 -> 0.11.0)
  major     Increment major version (0.10.0 -> 1.0.0)
  VERSION   Explicit version (e.g., 0.11.0, 1.0.0-rc.1)

Options:
  --dry-run        Show what would be done without making changes
  --no-push        Commit and tag locally but do not push to origin
  --prepare        Commit the version bump only: no tag, no push. For a protected main,
                   where the release commit lands through a pull request
  --allow-offline  Deliberately skip the fail-closed origin fetch (offline release
                   prep). Default is fail-closed: a failed `git fetch` aborts the
                   release because the staleness check would degrade to advisory.
  --help           Show this help

Examples:
  $0 patch
  $0 minor
  $0 0.11.0
  $0 1.0.0-rc.1 --dry-run
EOF
}

DRY_RUN=0
PREPARE=0
NO_PUSH="${NO_PUSH:-${G8S_RELEASE_NO_PUSH:-0}}"
ALLOW_OFFLINE="${ALLOW_OFFLINE:-${G8S_RELEASE_ALLOW_OFFLINE:-0}}"
VERSION_ARG=""

# Parse arguments
while [[ $# -gt 0 ]]; do
    case "$1" in
        --help|-h)
            usage
            exit 0
            ;;
        --dry-run)
            DRY_RUN=1
            shift
            ;;
        --no-push|--skip-push)
            NO_PUSH=1
            shift
            ;;
        --prepare)
            PREPARE=1
            shift
            ;;
        --allow-offline)
            ALLOW_OFFLINE=1
            shift
            ;;
        *)
            if [ -z "$VERSION_ARG" ]; then
                VERSION_ARG="$1"
            else
                echo -e "${RED}Error: Unexpected argument: $1${NC}" >&2
                usage
                exit 1
            fi
            shift
            ;;
    esac
done

if [ -z "$VERSION_ARG" ]; then
    usage
    exit 1
fi

# Get current version from cmd/g8s/version.go
CURRENT_VERSION=$(grep -E '^[[:space:]]*Version[[:space:]]*=' cmd/g8s/version.go | head -1 | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
if [ -z "$CURRENT_VERSION" ]; then
    CURRENT_VERSION=$(grep 'Version' cmd/g8s/version.go | head -1 | sed -E 's/.*=[[:space:]]*"([^"]+)".*/\1/')
fi
if [ -z "$CURRENT_VERSION" ]; then
    echo -e "${RED}Error: Could not extract current version${NC}" >&2
    exit 1
fi

# Parse current version
IFS='.' read -r CUR_MAJOR CUR_MINOR CUR_PATCH <<< "${CURRENT_VERSION%%-*}"
CUR_PATCH="${CUR_PATCH%%-*}"

# Calculate new version
if [[ "$VERSION_ARG" =~ ^(patch|minor|major)$ ]]; then
    case "$VERSION_ARG" in
        patch)
            NEW_VERSION="${CUR_MAJOR}.${CUR_MINOR}.$((CUR_PATCH + 1))"
            ;;
        minor)
            NEW_VERSION="${CUR_MAJOR}.$((CUR_MINOR + 1)).0"
            ;;
        major)
            NEW_VERSION="$((CUR_MAJOR + 1)).0.0"
            ;;
    esac
else
    # Explicit version
    if [[ ! "$VERSION_ARG" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?$ ]]; then
        echo -e "${RED}Error: Invalid version format: $VERSION_ARG${NC}" >&2
        echo "Expected: MAJOR.MINOR.PATCH[-PRERELEASE]" >&2
        exit 1
    fi
    NEW_VERSION="$VERSION_ARG"
fi

echo -e "${BLUE}Current version: ${CURRENT_VERSION}${NC}"
echo -e "${BLUE}New version:     ${NEW_VERSION}${NC}"

if [ "$DRY_RUN" -eq 1 ]; then
    echo -e "${YELLOW}DRY RUN - no changes will be made${NC}"
fi

# Branch guard: refuse unless on main and up to date with origin
CURRENT_BRANCH=$(git branch --show-current 2>/dev/null || true)
if [ "$PREPARE" -eq 1 ]; then
    if [ -z "$CURRENT_BRANCH" ] || [ "$CURRENT_BRANCH" = "main" ]; then
        echo -e "${RED}Error: --prepare commits to a release branch. Create one from an up-to-date main first.${NC}" >&2
        exit 1
    fi
elif [ "$CURRENT_BRANCH" != "main" ]; then
    echo -e "${RED}Error: Branch guard: release must be cut from 'main' (currently on '${CURRENT_BRANCH:-detached HEAD}'). Please run from an up-to-date main.${NC}" >&2
    exit 1
fi

# D-10 (#986): the fetch refreshes origin refs so the staleness check below is
# meaningful. A failed fetch used to degrade that check to advisory-only; it is
# now fail-closed unless the operator deliberately opts out via --allow-offline.
FETCH_OK=0
if git fetch -q origin 2>/dev/null || git fetch -q origin main 2>/dev/null; then
    FETCH_OK=1
fi
if [ "$FETCH_OK" -eq 0 ]; then
    if [ "$ALLOW_OFFLINE" -eq 1 ]; then
        echo -e "${YELLOW}Warning: git fetch failed (offline) — continuing with locally cached origin refs (--allow-offline)...${NC}" >&2
    else
        echo -e "${RED}Error: git fetch failed. Refusing to cut a release whose staleness check would degrade to advisory-only.${NC}" >&2
        echo "Fix network/auth and retry, or pass --allow-offline (or set G8S_RELEASE_ALLOW_OFFLINE=1) to deliberately cut from locally cached origin refs." >&2
        exit 1
    fi
fi

if git rev-parse --verify -q origin/main >/dev/null 2>&1; then
    LOCAL_MAIN=$(git rev-parse main 2>/dev/null || true)
    if [ "$PREPARE" -eq 1 ]; then
        LOCAL_MAIN=$(git rev-parse HEAD) # the release branch must start at origin/main
    fi
    REMOTE_MAIN=$(git rev-parse origin/main 2>/dev/null || true)
    if [ "$LOCAL_MAIN" != "$REMOTE_MAIN" ]; then
        echo -e "${RED}Error: Local main is not up-to-date with origin/main. Please run from an up-to-date main.${NC}" >&2
        exit 1
    fi
fi

# Check for uncommitted tracked changes (excluding release-managed files; preserve untracked local scratch)
RELEASE_FILE_PATTERNS="cmd/g8s/version\.go|CHANGELOG\.md|manifest\.json|internal/mcp/server\.go|packaging/windows/g8s\.nsi|packaging/windows/g8s\.wxs|packaging/chocolatey/tools/chocolateyinstall\.ps1|packaging/winget/manifest\.yaml|packaging/chocolatey/g8s\.nuspec|sites/home/(index|gate-room)\.html"
UNCOMMITTED=$(git status --porcelain -uno | grep -v -E "^(M|M | M) (${RELEASE_FILE_PATTERNS})$" || true)
if [ -n "$UNCOMMITTED" ] && [ "$DRY_RUN" -eq 0 ]; then
    echo -e "${RED}Error: Uncommitted changes detected. Commit or stash first.${NC}" >&2
    git status --short
    exit 1
fi

# Pre-tag validation gates
if [ -f "tools/pre_tag.sh" ]; then
    if [ "$DRY_RUN" -eq 1 ]; then
        echo -e "${YELLOW}Would run pre-tag gates: bash tools/pre_tag.sh${NC}"
    else
        echo -e "${BLUE}Running pre-tag gates (tools/pre_tag.sh)...${NC}"
        if ! G8S_RELEASE_PREPARE="$PREPARE" G8S_TARGET_VERSION="$NEW_VERSION" bash tools/pre_tag.sh; then
            echo -e "${RED}Error: Pre-tag gates failed. Aborting release.${NC}" >&2
            exit 1
        fi
        echo -e "${GREEN}✓ Pre-tag gates passed${NC}"
    fi
else
    # D-10 (#986): pre-tag gates are a release gate — a missing gate script must
    # fail closed, not silently skip validation.
    echo -e "${RED}Error: tools/pre_tag.sh not found — pre-tag gates cannot run. Aborting release (fail-closed).${NC}" >&2
    exit 1
fi

# Update version.go
if [ "$DRY_RUN" -eq 1 ]; then
    echo -e "${YELLOW}Would update cmd/g8s/version.go: Version = \"${NEW_VERSION}\"${NC}"
else
    sed -i.bak -E "s/^([[:space:]]*Version[[:space:]]*=[[:space:]]*\")[^\"]+(\".*)$/\1${NEW_VERSION}\2/" cmd/g8s/version.go
    rm -f cmd/g8s/version.go.bak
    echo -e "${GREEN}✓ Updated cmd/g8s/version.go${NC}"
fi

# Update CHANGELOG.md - promote [Unreleased] section to new version
DATE=$(date +%Y-%m-%d)
CHANGELOG_HEADER="## [${NEW_VERSION}] - ${DATE}"
if grep -q "^## \[${NEW_VERSION}\]" CHANGELOG.md; then
    echo -e "${YELLOW}CHANGELOG.md already has entry for ${NEW_VERSION}${NC}"
else
    if [ "$DRY_RUN" -eq 1 ]; then
        echo -e "${YELLOW}Would promote CHANGELOG.md [Unreleased] to ${NEW_VERSION}:${NC}"
        echo -e "  ${CHANGELOG_HEADER}"
    else
        if grep -q '^## \[Unreleased\]' CHANGELOG.md; then
            has_unreleased_bullets=$(awk '
                /^## \[Unreleased\]/ { in_unrel=1; next }
                in_unrel && /^## \[/ { exit }
                in_unrel && /^[-*] / { found=1; exit }
                END { print (found ? 1 : 0) }
            ' CHANGELOG.md)
            awk -v hdr="${CHANGELOG_HEADER}" -v ver="${NEW_VERSION}" -v has_b="${has_unreleased_bullets}" '
                /^## \[Unreleased\]/ && !done_ins {
                    print $0
                    print ""
                    print hdr
                    if (has_b == 0) {
                        print ""
                        print "### Added"
                        print ""
                        print "- Release " ver
                    }
                    done_ins=1
                    next
                }
                { print $0 }
            ' CHANGELOG.md > CHANGELOG.md.tmp && mv CHANGELOG.md.tmp CHANGELOG.md
        else
            awk -v hdr="${CHANGELOG_HEADER}" -v ver="${NEW_VERSION}" '
                NR == 3 {
                    print $0
                    print ""
                    print hdr
                    print ""
                    print "### Added"
                    print ""
                    print "- Release " ver
                    next
                }
                { print $0 }
            ' CHANGELOG.md > CHANGELOG.md.tmp && mv CHANGELOG.md.tmp CHANGELOG.md
        fi
        echo -e "${GREEN}✓ Promoted CHANGELOG.md [Unreleased] to ${NEW_VERSION}${NC}"
    fi
fi

# Update internal/mcp/server.go (defaultServerVersion constant)
if [ -f "internal/mcp/server.go" ]; then
    if [ "$DRY_RUN" -eq 1 ]; then
        echo -e "${YELLOW}Would update internal/mcp/server.go: defaultServerVersion = \"${NEW_VERSION}\"${NC}"
    else
        awk -v ver="${NEW_VERSION}" '/^const defaultServerVersion = / { sub(/"[^"]+"/, "\"" ver "\""); print; next } { print }' internal/mcp/server.go > internal/mcp/server.go.tmp && mv internal/mcp/server.go.tmp internal/mcp/server.go
        echo -e "${GREEN}✓ Updated internal/mcp/server.go${NC}"
    fi
else
    echo -e "${YELLOW}Warning: internal/mcp/server.go not found, skipping server version update${NC}" >&2
fi

# Update manifest.json before tagging: version, latest_release.tag,
# latest_release.date (today), and latest_release.commit="see-g8s-version-ldflags"
# so tagged release archives do not ship a stale prior-release commit SHA (#939).
if [ -f "manifest.json" ]; then
    RELEASE_DATE_NOW="$(date +%Y-%m-%d)"
    if [ "$DRY_RUN" -eq 1 ]; then
        echo -e "${YELLOW}Would update manifest.json: version = \"${NEW_VERSION}\", latest_release.tag = \"v${NEW_VERSION}\", latest_release.date = \"${RELEASE_DATE_NOW}\", latest_release.commit = \"see-g8s-version-ldflags\"${NC}"
    else
        sed -i.bak -E "s/^([[:space:]]*\"version\":[[:space:]]*\")[^\"]+(\".*)$/\1${NEW_VERSION}\2/" manifest.json
        sed -i.bak -E "/\"latest_release\"[[:space:]]*:/,/\}/ s/^([[:space:]]*\"tag\":[[:space:]]*\")v?[^\"]+(\".*)$/\1v${NEW_VERSION}\2/" manifest.json
        sed -i.bak -E "/\"latest_release\"[[:space:]]*:/,/\}/ s/^([[:space:]]*\"commit\":[[:space:]]*\")[^\"]+(\".*)$/\1see-g8s-version-ldflags\2/" manifest.json
        sed -i.bak -E "/\"latest_release\"[[:space:]]*:/,/\}/ s/^([[:space:]]*\"date\":[[:space:]]*\")[^\"]+(\".*)$/\1${RELEASE_DATE_NOW}\2/" manifest.json
        rm -f manifest.json.bak
        echo -e "${GREEN}✓ Updated manifest.json${NC}"
    fi
else
    echo -e "${YELLOW}Warning: manifest.json not found, skipping manifest update${NC}" >&2
fi

# The site advertises the latest release; its deployment stops when they differ.
for page in sites/home/index.html sites/home/gate-room.html; do
    [ -f "$page" ] || continue
    if [ "$DRY_RUN" -eq 1 ]; then
        echo -e "${YELLOW}Would update ${page}: g8s:version = \"${NEW_VERSION}\"${NC}"
    else
        sed -i.bak -E "s/(<meta name=\"g8s:version\" content=\")[^\"]+/\1${NEW_VERSION}/" "$page"
        rm -f "${page}.bak"
        echo -e "${GREEN}✓ Updated ${page}${NC}"
    fi
done

# Update packaging templates (best-effort: warn loudly if missing, do not abort)
if [ -f "packaging/windows/g8s.nsi" ]; then
    if [ "$DRY_RUN" -eq 1 ]; then
        echo -e "${YELLOW}Would update packaging/windows/g8s.nsi: VERSION = \"${NEW_VERSION}\"${NC}"
    else
        sed -i.bak -E "s/^([[:space:]]*!define[[:space:]]+VERSION[[:space:]]+\")[^\"]+(\".*)$/\1${NEW_VERSION}\2/" packaging/windows/g8s.nsi
        rm -f packaging/windows/g8s.nsi.bak
        echo -e "${GREEN}✓ Updated packaging/windows/g8s.nsi${NC}"
    fi
else
    echo -e "${YELLOW}Warning: packaging/windows/g8s.nsi not found, skipping packaging template update${NC}" >&2
fi

if [ -f "packaging/windows/g8s.wxs" ]; then
    if [ "$DRY_RUN" -eq 1 ]; then
        echo -e "${YELLOW}Would update packaging/windows/g8s.wxs: Version = \"${NEW_VERSION}\"${NC}"
    else
        sed -i.bak -E "s/^([[:space:]]*<\?define[[:space:]]+Version[[:space:]]*=[[:space:]]*\")[^\"]+(\".*)$/\1${NEW_VERSION}\2/" packaging/windows/g8s.wxs
        rm -f packaging/windows/g8s.wxs.bak
        echo -e "${GREEN}✓ Updated packaging/windows/g8s.wxs${NC}"
    fi
else
    echo -e "${YELLOW}Warning: packaging/windows/g8s.wxs not found, skipping packaging template update${NC}" >&2
fi

if [ -f "packaging/chocolatey/tools/chocolateyinstall.ps1" ]; then
    if [ "$DRY_RUN" -eq 1 ]; then
        echo -e "${YELLOW}Would update packaging/chocolatey/tools/chocolateyinstall.ps1: download URL -> v${NEW_VERSION}${NC}"
    else
        sed -i.bak -E \
            -e "s|(/download/)v[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?/|\1v${NEW_VERSION}/|g" \
            -e "s|(/g8s_)v?[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?_|\1${NEW_VERSION}_|g" \
            packaging/chocolatey/tools/chocolateyinstall.ps1
        rm -f packaging/chocolatey/tools/chocolateyinstall.ps1.bak
        echo -e "${GREEN}✓ Updated packaging/chocolatey/tools/chocolateyinstall.ps1${NC}"
    fi
else
    echo -e "${YELLOW}Warning: packaging/chocolatey/tools/chocolateyinstall.ps1 not found, skipping chocolatey script update${NC}" >&2
fi

# Update winget manifest.yaml
if [ -f "packaging/winget/manifest.yaml" ]; then
    if [ "$DRY_RUN" -eq 1 ]; then
        echo -e "${YELLOW}Would update packaging/winget/manifest.yaml: PackageVersion and download URL${NC}"
    else
        sed -i.bak -E "s/^([[:space:]]*PackageVersion:[[:space:]]*)[^\"]+/\1${NEW_VERSION}/" packaging/winget/manifest.yaml
        sed -i.bak -E "s|(/download/)v[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?/g8s_[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?_windows_|\1v${NEW_VERSION}/g8s_${NEW_VERSION}_windows_|g" packaging/winget/manifest.yaml
        rm -f packaging/winget/manifest.yaml.bak
        echo -e "${GREEN}✓ Updated packaging/winget/manifest.yaml${NC}"
    fi
else
    echo -e "${YELLOW}Warning: packaging/winget/manifest.yaml not found, skipping winget manifest update${NC}" >&2
fi

# Update chocolatey nuspec
if [ -f "packaging/chocolatey/g8s.nuspec" ]; then
    if [ "$DRY_RUN" -eq 1 ]; then
        echo -e "${YELLOW}Would update packaging/chocolatey/g8s.nuspec: version element${NC}"
    else
        sed -i.bak -E "s|(<version>)[^<]+(</version>)|\1${NEW_VERSION}\2|" packaging/chocolatey/g8s.nuspec
        rm -f packaging/chocolatey/g8s.nuspec.bak
        echo -e "${GREEN}✓ Updated packaging/chocolatey/g8s.nuspec${NC}"
    fi
else
    echo -e "${YELLOW}Warning: packaging/chocolatey/g8s.nuspec not found, skipping nuspec update${NC}" >&2
fi

# Build list of release files to stage
STAGE_FILES=("cmd/g8s/version.go")
if [ -f "CHANGELOG.md" ]; then
    STAGE_FILES+=("CHANGELOG.md")
fi
if [ -f "manifest.json" ]; then
    STAGE_FILES+=("manifest.json")
fi
if [ -f "internal/mcp/server.go" ]; then
    STAGE_FILES+=("internal/mcp/server.go")
fi
for pkg_file in "packaging/windows/g8s.nsi" "packaging/windows/g8s.wxs" "packaging/chocolatey/tools/chocolateyinstall.ps1" "packaging/winget/manifest.yaml" "packaging/chocolatey/g8s.nuspec" "sites/home/index.html" "sites/home/gate-room.html"; do
    if [ -f "$pkg_file" ]; then
        STAGE_FILES+=("$pkg_file")
    fi
done

if [ "$DRY_RUN" -eq 1 ]; then
    echo -e "${YELLOW}Would run: git add ${STAGE_FILES[*]}${NC}"
    echo -e "${YELLOW}Would run: git commit -m \"chore: release ${NEW_VERSION}\"${NC}"
    echo -e "${YELLOW}Would run: git tag -a v${NEW_VERSION} -m \"Release ${NEW_VERSION}\"${NC}"
    echo -e "${YELLOW}Would amend manifest.json with tag commit/date${NC}"
    echo -e "${YELLOW}Would run: git push --atomic origin main v${NEW_VERSION}${NC}"
    exit 0
fi

# Commit changes
git add "${STAGE_FILES[@]}"

if git diff --cached --quiet; then
    echo -e "${YELLOW}No changes to commit (already at version ${NEW_VERSION})${NC}"
else
    git commit -m "chore: release ${NEW_VERSION}" -m "Provenance: F0-direct — automated release cut via tools/release.sh"
fi

if [ "$PREPARE" -eq 1 ]; then
    echo -e "${GREEN}✓ Release ${NEW_VERSION} prepared. Merge this commit through a pull request, then tag the merged commit on main.${NC}"
    exit 0
fi

# Create tag
if git rev-parse "refs/tags/v${NEW_VERSION}" >/dev/null 2>&1; then
    echo -e "${YELLOW}Tag v${NEW_VERSION} already exists${NC}"
else
    git tag -a "v${NEW_VERSION}" -m "Release ${NEW_VERSION}"
fi

# Release-metadata amendment: latest_release.commit/date now have their
# final values (the tag exists), so a follow-up commit records them.
# The sync checker compares manifest.commit against the TAG's commit —
# not HEAD — so this amendment keeps both green.
if [ -f "manifest.json" ]; then
    RELEASE_SHA=$(git rev-parse --short=7 "v${NEW_VERSION}^{commit}")
    RELEASE_DATE=$(git show -s --format=%cs "v${NEW_VERSION}^{commit}")
    sed -i.bak -E "/\"latest_release\"[[:space:]]*:/,/\}/ s/^([[:space:]]*\"commit\":[[:space:]]*\")[^\"]+(\".*)$/\1${RELEASE_SHA}\2/" manifest.json
    sed -i.bak -E "/\"latest_release\"[[:space:]]*:/,/\}/ s/^([[:space:]]*\"date\":[[:space:]]*\")[^\"]+(\".*)$/\1${RELEASE_DATE}\2/" manifest.json
    rm -f manifest.json.bak
    git add manifest.json
    if ! git diff --staged --quiet; then
        git commit -m "chore(release): record v${NEW_VERSION} commit/date in manifest latest_release" -m "Provenance: F0-direct — automated release manifest metadata sync via tools/release.sh"
    fi
fi

# Push
if [ "$NO_PUSH" -eq 1 ]; then
    echo -e "${YELLOW}Skipping push (--no-push)${NC}"
else
    echo -e "${BLUE}Pushing to origin...${NC}"
    git push --atomic origin main "v${NEW_VERSION}"
fi

echo -e "${GREEN}✓ Release ${NEW_VERSION} created and pushed!${NC}"
