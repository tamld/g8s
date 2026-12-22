# Release Standard Operating Procedure (SOP)

This document defines the strict, repeatable step-by-step procedure for preparing, validating, and publishing a new release of **g8s**.

---

## 1. Pre-Release Verification Checklist

Before cutting any release tag (`vX.Y.Z`), the release manager (Human or Agent) must verify all gates:

- [ ] **Clean `main` synced with `origin/main`**: `git status` reports working tree clean; local `main` matches `origin/main`.
- [ ] **Full test + `-race` suite**: `CGO_ENABLED=0 go test -v -race ./...` passes 100% on all packages.
- [ ] **Green multi-OS CI**: GitHub Actions workflows `CI`, `Quality`, `Crash-Survival E2E`, and `Windows E2E` on `main` are completely GREEN.
- [ ] **Secret hygiene**: `gitleaks detect` reports 0 secrets in Git history.
- [ ] **OpenSpec parity**: All OpenSpec deltas targeted for this release in `spec/openspec/` are marked `APPLIED` (or `RESERVED` for tombstones).
- [ ] **D-01 Red Cell Pass** (`docs/directives.md`): Independent adversarial surface audit completed across `README.md`, CLI `--help`, and `offer/`; findings triaged before tag.
- [ ] **D-02 Self-Audit probes** (`docs/directives.md`): `g8s eval run --category self-audit` passes and result recorded in release notes.
- [ ] **Local pre-tag checks pass**: `./tools/pre_tag.sh` succeeds locally (version sync, changelog content, Go version parity, remote branch status, and `tools/ci_surface_inventory.sh` all green).

---

## 2. Release Execution Procedure

### Automated Release via `tools/release.sh`

```
┌──────────────────────┐   ┌──────────────────────┐   ┌──────────────────────┐
│ 1. DRY-RUN           │   │ 2. REAL RUN          │   │ 3. POST-TAG SYNC     │
│ ./tools/release.sh   │   │ ./tools/release.sh   │   │ manifest.json amended│
│ <VERSION> --dry-run  │   │ <VERSION>            │   │ with commit SHA/date │
└──────────────────────┘   └──────────────────────┘   └──────────────────────┘
```

### Step 1 — Dry Run (Mandatory First)

```bash
./tools/release.sh <VERSION> --dry-run
```

This prints all intended changes without modifying files:
- Version bump in `cmd/g8s/version.go`
- `CHANGELOG.md` `[Unreleased]` section promotion
- `manifest.json` version and `latest_release.tag`
- Packaging manifests: `packaging/windows/g8s.nsi`, `packaging/windows/g8s.wxs`, `packaging/chocolatey/tools/chocolateyinstall.ps1`, `packaging/winget/manifest.yaml`, `packaging/chocolatey/g8s.nuspec`

### Step 2 — Real Run

```bash
./tools/release.sh <VERSION>
```

The script executes atomically:
1. **Pre-tag gates**: Runs `tools/pre_tag.sh` with `G8S_TARGET_VERSION=<VERSION>` (validates version sync, changelog, Go version, CI status, surface inventory).
2. **Updates version.go**: Bumps `Version` constant in `cmd/g8s/version.go`.
3. **Promotes `CHANGELOG.md`**: Inserts new version header after `## [Unreleased]`, preserving existing notes.
4. **Updates `manifest.json` pre-tag**: Sets `version`, `latest_release.tag` (`v<VERSION>`), `latest_release.date` (today), and `latest_release.commit` (`"see-g8s-version-ldflags"` so tagged release archives never embed a stale prior-release commit SHA while `g8s version --json` ldflags remain the tagged commit SSoT).
5. **Updates packaging manifests**:
   - `packaging/windows/g8s.nsi`: `!define VERSION`
   - `packaging/windows/g8s.wxs`: `<?define Version?>`
   - `packaging/chocolatey/tools/chocolateyinstall.ps1`: Download URL and ZIP filename (template guarded against unreplaced `<from checksums.txt>` placeholder)
   - `packaging/winget/manifest.yaml`: `PackageVersion` and download URL path
   - `packaging/chocolatey/g8s.nuspec`: `<version>` element
6. **Commits**: Stages all modified files, creates commit `chore: release <VERSION>`.
7. **Tags**: Creates annotated tag `v<VERSION>` with message `Release <VERSION>`.
8. **Atomic push**: `git push --atomic origin main v<VERSION>`.
9. **Post-tag manifest amendment**: Updates `manifest.json` `latest_release.commit` (exact 7-char tag commit SHA) and `latest_release.date` (tag commit date) on `main`, commits `chore(release): record v<VERSION> commit/date in manifest latest_release`, pushes to `main`.

### When `main` is protected

`release.sh` pushes `main` directly, which branch protection refuses. Release through a pull request in that case.

1. Create a branch from `origin/main` and run `./tools/release.sh <VERSION> --prepare`. It runs the pre-tag gates and commits the version bump, without a tag or a push.
2. Open the pull request, wait for the required checks, and merge it with `tools/safe_merge.sh`.
3. Tag the merged commit: `git fetch origin && git tag -a v<VERSION> -m "Release <VERSION>" origin/main && git push origin v<VERSION>`.
4. Record the commit in `manifest.json` with a second pull request.

Never tag the commit of the release branch. A squash merge creates a new commit on `main`, so the tag would point outside its history and the release workflow would stop. That happened to 0.27.2.

### Step 3 — GoReleaser (Triggered by Tag Push)

`.github/workflows/release.yml` executes GoReleaser to:
- Cross-compile static binaries for `darwin/arm64`, `darwin/amd64`, `linux/amd64`, `linux/arm64`, `windows/amd64`, `windows/arm64`.
- Generate Linux packages: `.deb`, `.rpm`, `.apk`.
- Generate SHA-256 `checksums.txt` and Sigstore bundle (`cosign`).
- Generate SPDX SBOM via `syft`.
- Update Homebrew tap (`tamld/homebrew-g8s`) and Scoop bucket (`tamld/scoop-bucket`).

---

## 3. Post-Release Smoke Test

Run on a clean machine after assets are published:

```bash
# 1. Version & Build Info
g8s version

# 2. Roles & Permissions Surface
g8s roles
g8s permissions

# 3. Receipt Issuance & Verification
g8s receipt issue --issuer smoke --path "internal/config/*.go" --ttl 300
```

---

## 4. Rollback Procedure

If a release must be reverted, see [`docs/release/ROLLBACK.md`](release/ROLLBACK.md) for the binary revert and tag deletion procedure.

---

## 5. Versioning Policy

`g8s` follows [Semantic Versioning 2.0.0](https://semver.org/). See [`docs/VERSIONING.md`](VERSIONING.md) for milestone gating and pre-release conventions.