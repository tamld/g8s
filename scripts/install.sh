#!/usr/bin/env bash
# ==============================================================================
# g8s (The Gatekeepers) Standalone Cross-Platform Installer
#
# Usage:
#   curl -fsSL https://raw.githubusercontent.com/tamld/g8s/main/scripts/install.sh | bash
#   curl -fsSL https://raw.githubusercontent.com/tamld/g8s/main/scripts/install.sh | G8S_VERIFY_SIGNATURE=1 bash
#
# Flags:
#   --verify-signature  Enforce fail-closed Cosign/GitHub attestation verification (same as G8S_VERIFY_SIGNATURE=1)
#
# Environment Overrides:
#   G8S_VERSION           - Release version to install (e.g., v0.25.0; default: latest release)
#   G8S_INSTALL_DIR       - Directory to install binary (default: ~/.local/bin or /usr/local/bin)
#   G8S_VERIFY_SIGNATURE  - Set to 1 to require Cosign Sigstore or GitHub artifact attestation verification
# ==============================================================================

set -euo pipefail

REPO="tamld/g8s"
GITHUB_URL="https://github.com/${REPO}"

# Colors
RED='\033[0;31m'
GREEN='\033[0;32m'
BLUE='\033[0;34m'
YELLOW='\033[1;33m'
NC='\033[0m'

info() {
    printf "${BLUE}==>${NC} %s\n" "$1"
}

success() {
    printf "${GREEN}==>${NC} %s\n" "$1"
}

warn() {
    printf "${YELLOW}==>${NC} %s\n" "$1"
}

error() {
    printf "${RED}Error:${NC} %s\n" "$1" >&2
    exit 1
}

# Typed fail-closed error (issue #1023 / audit M-04): artifact-set integrity
# failures exit with a stable E_INSTALL_* code so callers and CI can match the
# failure class instead of parsing prose.
fail_typed() {
    local code="$1"
    shift
    printf "${RED}Error:${NC} [%s] %s\n" "$code" "$*" >&2
    exit 1
}

resolve_release_asset_id() {
    local version="$1"
    local filename="$2"
    local release_json asset_id

    release_json="$(curl -fsSL -H "Accept: application/vnd.github+json" \
        "https://api.github.com/repos/${REPO}/releases/tags/${version}")" || return 1

    asset_id="$(printf '%s' "$release_json" | python3 -c '
import json, sys

name = sys.argv[1]
data = json.load(sys.stdin)
for asset in data.get("assets", []):
    if asset.get("name") == name:
        print(asset["id"])
        sys.exit(0)
sys.exit(1)
' "$filename")" || return 1

    printf '%s' "$asset_id"
}

# Download a release asset: GitHub web URL first, GitHub API asset endpoint on failure (#838).
fetch_asset() {
    local version="$1"
    local filename="$2"
    local dest="$3"
    local fail_message="$4"
    local web_url asset_id api_url

    web_url="${GITHUB_URL}/releases/download/${version}/${filename}"
    if curl -fsSL "$web_url" -o "$dest"; then
        return 0
    fi

    asset_id="$(resolve_release_asset_id "$version" "$filename")" || {
        error "$fail_message"
    }
    api_url="https://api.github.com/repos/${REPO}/releases/assets/${asset_id}"
    if ! curl -fsSL -H "Accept: application/octet-stream" "$api_url" -o "$dest"; then
        error "$fail_message"
    fi
}

# 1. Detect OS
detect_os() {
    local os
    os="$(uname -s | tr '[:upper:]' '[:lower:]')"
    case "$os" in
        darwin) echo "darwin" ;;
        linux) echo "linux" ;;
        *) error "Unsupported operating system: $os (g8s supports darwin and linux; for Windows, download release zip)" ;;
    esac
}

# 2. Detect Architecture
detect_arch() {
    local arch
    arch="$(uname -m)"
    case "$arch" in
        x86_64|amd64) echo "amd64" ;;
        arm64|aarch64) echo "arm64" ;;
        *) error "Unsupported architecture: $arch" ;;
    esac
}

# 3. Detect latest version if not set (fail-closed on lookup failure — #937)
get_latest_version() {
    if [ -n "${G8S_VERSION:-}" ]; then
        echo "${G8S_VERSION}"
        return
    fi
    local latest
    # The web address redirects to .../releases/tag/<version>. The API allows few anonymous calls per
    # IP address, so on a shared network it can answer 403. It is only the second choice.
    latest="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "${GITHUB_URL}/releases/latest" 2>/dev/null || true)"
    case "$latest" in
        "${GITHUB_URL}/releases/tag/v"*) latest="${latest##*/}" ;;
        *) latest="$(curl -fsSL -H "Accept: application/vnd.github+json" "https://api.github.com/repos/${REPO}/releases/latest" | grep '"tag_name":' | sed -E 's/.*"([^"]+)".*/\1/' || true)" ;;
    esac
    if [ -z "$latest" ]; then
        error "Failed to determine latest release version from GitHub; set G8S_VERSION=vX.Y.Z explicitly"
    fi
    echo "$latest"
}

resolve_asset_name() {
    local os="$1"
    local arch="$2"
    local clean_version="$3"
    if [ "$os" = "darwin" ]; then
        echo "g8s_${clean_version}_darwin_all.tar.gz"
    else
        echo "g8s_${clean_version}_${os}_${arch}.tar.gz"
    fi
}

verify_release_signature() {
    local version="$1"
    local tmp_dir="$2"
    local asset_name="$3"

    if [ "${G8S_VERIFY_SIGNATURE:-0}" != "1" ]; then
        return 0
    fi

    if command -v cosign >/dev/null 2>&1; then
        local bundle_url="${GITHUB_URL}/releases/download/${version}/checksums.txt.sigstore.json"
        fetch_asset "$version" "checksums.txt.sigstore.json" "${tmp_dir}/checksums.txt.sigstore.json" \
            "Failed to download ${bundle_url}; refusing unverified signature under G8S_VERIFY_SIGNATURE=1"
        info "Verifying Sigstore Cosign bundle for checksums.txt..."
        cosign verify-blob \
            --bundle "${tmp_dir}/checksums.txt.sigstore.json" \
            --certificate-identity-regexp "^https://github\\.com/${REPO}/\\.github/workflows/release\\.yml@refs/tags/${version}$" \
            --certificate-oidc-issuer "https://token.actions.githubusercontent.com" \
            "${tmp_dir}/checksums.txt" || error "Sigstore Cosign signature verification failed for ${version}"
        return 0
    fi

    if command -v gh >/dev/null 2>&1; then
        info "Verifying GitHub artifact attestation for ${asset_name}..."
        gh attestation verify "${tmp_dir}/${asset_name}" -R "${REPO}" --owner "${REPO%%/*}" \
            || error "GitHub artifact attestation verification failed for ${asset_name}"
        return 0
    fi

    error "G8S_VERIFY_SIGNATURE=1 requires either cosign or gh CLI to verify release signatures"
}

# Assert the FULL required artifact set for the detected platform arrived
# intact before anything is unpacked or installed (issue #1023 / audit M-04).
# A truncated or partially-uploaded release (empty checksums.txt, missing
# archive, hash drift) must fail closed here instead of silently installing
# a broken subset.
assert_required_artifacts() {
    local tmp_dir="$1"
    local asset_name="$2"

    # (a) checksums.txt present and non-empty
    if [ ! -s "${tmp_dir}/checksums.txt" ]; then
        fail_typed "E_INSTALL_MISSING_ARTIFACT" \
            "required release artifact 'checksums.txt' missing or empty; refusing partial installation"
    fi

    # (b) platform archive present and non-empty
    if [ ! -s "${tmp_dir}/${asset_name}" ]; then
        fail_typed "E_INSTALL_MISSING_ARTIFACT" \
            "required release artifact '${asset_name}' missing or empty; refusing partial installation"
    fi

    # (c) archive sha256 matches its checksums.txt entry (fail-closed on a
    # missing entry, a missing hasher, or hash drift)
    info "Verifying SHA-256 checksum..."
    (
        cd "$tmp_dir"
        if ! grep -qE "[[:space:]]${asset_name}\$" checksums.txt; then
            fail_typed "E_INSTALL_MISSING_ARTIFACT" \
                "required release artifact '${asset_name}' not listed in checksums.txt; refusing partial installation"
        fi
        if command -v sha256sum >/dev/null 2>&1; then
            grep -E "[[:space:]]${asset_name}\$" checksums.txt | sha256sum -c - >/dev/null 2>&1 \
                || fail_typed "E_INSTALL_CHECKSUM_MISMATCH" \
                    "SHA-256 checksum verification failed for ${asset_name}; release artifact is corrupt or truncated"
        elif command -v shasum >/dev/null 2>&1; then
            grep -E "[[:space:]]${asset_name}\$" checksums.txt | shasum -a 256 -c - >/dev/null 2>&1 \
                || fail_typed "E_INSTALL_CHECKSUM_MISMATCH" \
                    "SHA-256 checksum verification failed for ${asset_name}; release artifact is corrupt or truncated"
        else
            fail_typed "E_INSTALL_NO_HASHER" \
                "Neither sha256sum nor shasum is installed; cannot verify binary integrity"
        fi
    )
}

# Assert the binary inside the release archive survived extraction intact and
# is executable, as the last gate before it is moved into the install dir
# (issue #1023 / audit M-04).
assert_extracted_binary() {
    local tmp_dir="$1"
    if [ ! -f "${tmp_dir}/g8s" ] || [ ! -s "${tmp_dir}/g8s" ]; then
        fail_typed "E_INSTALL_MISSING_ARTIFACT" \
            "Binary 'g8s' not found or empty inside downloaded package; refusing partial installation"
    fi
    if [ ! -x "${tmp_dir}/g8s" ]; then
        fail_typed "E_INSTALL_BINARY_NOT_EXECUTABLE" \
            "Binary 'g8s' inside downloaded package is not executable; archive is corrupt or mispackaged"
    fi
}

main() {
    while [ $# -gt 0 ]; do
        case "$1" in
            --verify-signature)
                export G8S_VERIFY_SIGNATURE=1
                shift
                ;;
            -h|--help)
                echo "Usage: install.sh [--verify-signature]"
                exit 0
                ;;
            *)
                error "Unknown argument: $1"
                ;;
        esac
    done

    info "Installing g8s (The Gatekeepers)..."

    local os arch version
    os="$(detect_os)"
    arch="$(detect_arch)"
    version="$(get_latest_version)"

    info "Detected platform: ${os}/${arch} (Version: ${version})"

    # Clean version tag without leading v for tarball name
    local clean_version="${version#v}"
    local asset_name
    asset_name="$(resolve_asset_name "$os" "$arch" "$clean_version")"
    local download_url="${GITHUB_URL}/releases/download/${version}/${asset_name}"
    local checksum_url="${GITHUB_URL}/releases/download/${version}/checksums.txt"

    # Temporary directory. Not local: the exit trap runs after main has returned.
    tmp_dir="$(mktemp -d)"
    trap 'rm -rf "$tmp_dir"' EXIT

    info "Downloading ${asset_name}..."
    fetch_asset "$version" "$asset_name" "${tmp_dir}/${asset_name}" \
        "[E_INSTALL_MISSING_ARTIFACT] Failed to download ${download_url}; required release artifact absent; refusing partial installation"

    # Verify Checksum (Fail-Closed Supply Chain Enforcement - Issue #639)
    fetch_asset "$version" "checksums.txt" "${tmp_dir}/checksums.txt" \
        "[E_INSTALL_MISSING_ARTIFACT] Failed to download ${checksum_url}; refusing unverified binary installation"

    # Assert the FULL required artifact set for this platform arrived intact
    # before anything is unpacked or installed (issue #1023 / audit M-04):
    # checksums.txt + archive present and non-empty, sha256 matching.
    assert_required_artifacts "$tmp_dir" "$asset_name"
    verify_release_signature "$version" "$tmp_dir" "$asset_name"

    # Unpack binary
    info "Unpacking binary..."
    tar -xzf "${tmp_dir}/${asset_name}" -C "$tmp_dir"

    # Last integrity gate before install (issue #1023 / audit M-04): the
    # binary inside the archive must exist, be non-empty and executable.
    assert_extracted_binary "$tmp_dir"

    # Determine install destination
    local install_dir
    if [ -n "${G8S_INSTALL_DIR:-}" ]; then
        install_dir="${G8S_INSTALL_DIR}"
    elif [ "$(id -u)" -eq 0 ]; then
        install_dir="/usr/local/bin"
    else
        install_dir="${HOME}/.local/bin"
    fi

    mkdir -p "$install_dir"
    chmod 755 "${tmp_dir}/g8s"
    mv "${tmp_dir}/g8s" "${install_dir}/g8s"

    success "g8s installed successfully to ${install_dir}/g8s"

    # Check PATH
    if [[ ":$PATH:" != *":${install_dir}:"* ]]; then
        echo ""
        warn "${install_dir} is not in your current PATH."
        echo "Add it to your shell configuration profile:"
        echo ""
        echo "  export PATH=\"${install_dir}:\$PATH\""
        echo ""
    fi

    # Run doctor check
    if command -v "${install_dir}/g8s" >/dev/null 2>&1; then
        "${install_dir}/g8s" version
    fi
}

# BASH_SOURCE is empty when the script is piped into bash, which is the documented way to run it.
if [[ "${BASH_SOURCE[0]:-$0}" == "${0}" ]]; then
    main "$@"
fi
