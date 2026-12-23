# S0 Human Key Custody Runbook (ADR-0042 TRUST-G2)

**Audience**: the S0 Principal (human operator) provisioning the disjoint Ed25519
key that authorizes Tier-B TCB mutations. **The S0 key NEVER leaves the
operator's control** — it is not a CI secret, not a vault item, not backed up to
any cloud service.

## 1. Why a second key exists

`F0` (coordinator Brain) is an LLM and holds `f0-signing.key` for receipts and
charters. Because frontier LLMs are prompt-injectable, ADR-0042 requires Tier-B
TCB approvals to be signed by a key F0 does NOT hold: the S0 human key
(`internal/signing/s0_keys.go` — `VerifyDisjointS0Key` refuses an S0 key equal
to the F0 key). Deliver-time enforcement: `cmd/g8s/deliver.go` verifies the S0
signature, target paths, artifact/checks digests, TTL and single-use nonce.

## 2. Provision (once per machine)

Run this yourself in a terminal. In Git Bash on Windows, use PowerShell or `winpty`:

```bash
g8s s0 keygen
```

It asks for a passphrase (at least 12 characters) and writes two files to the
state dir (`~/.local/state/g8s/`): `s0-human.key`, encrypted with the passphrase
(PBKDF2-SHA256, AES-256-GCM), and `s0-human.pub`. It refuses to replace either.

The passphrase is the real protection. A coordinator runs under your account and
can read the key file, but cannot sign without the passphrase. Do not type it
into a terminal that an agent controls, and do not store it where an agent can
read it.

This does not protect against a coordinator that replaces the `g8s` or `git`
program under your account, or records your keystrokes. If that matters, sign on
an account or machine the coordinator cannot reach.

Verify disjointness from the F0 key and provisioning state:

```bash
./bin/g8s doctor --json | jq '.data.trust_assurance_status | {s0_key_provisioned, overall_verdict}'
# expect: s0_key_provisioned=true (and overall_verdict advances past the
# s0-key veto reason; other veto reasons may still apply in fast mode)
```

## 3. Custody rules

1. **0600 always**; the state dir is 0700 (enforced fail-closed by
   `internal/pathutil` for receipts/charters; keep the same hygiene for the
   S0 files).
2. **Never** commit, upload, sync, or paste the private key — no `.env`, no
   vault, no CI variable, no chat.
3. **One key per principal per machine-class** is acceptable; a leaked key is
   rotated immediately (§5).
4. The S0 private key is used ONLY to sign Tier-B approval attestations — it
   never signs receipts or charters (those are F0's authority).

## 4. Tier-B approval flow (how an approval reaches `g8s deliver`)

1. The coordinator proposes a TCB change (paths under
   `internal/sandbox|receipt|fsops|verifier`, `diff_firewall.go`,
   `scripts/install.sh`, `.g8s/trust-boundaries.yml`).
2. The operator reviews the concrete diff — approval is granted to an exact
   artifact: target paths + artifact digest + checks digest (all bound in the
   attestation, `internal/harness/trust_root.go:471-483`).
   `g8s deliver <task-id> --s0-request request.json` writes that description and
   delivers nothing.
3. The operator signs it in a terminal:
   `g8s s0 approve --request request.json --approved-by <name> --out approval.json`.
   Run it in the checkout that will receive the delivery. The command takes one
   snapshot of the files, prints its changes against `HEAD`, and signs that snapshot
   after the operator types `approve` and the passphrase. The coordinator then runs
   `g8s deliver <task-id> --s0-approval approval.json`.
4. `deliver` verifies: signature → expiry window → clock skew → exact
   path-set equality → digest equality → **nonce consumed last** (single-use,
   `FileS0NonceStore`).

## 5. Revocation / rotation

There is no server-side revocation list: **revocation = key replacement**.
1. Move `s0-human.key` and `s0-human.pub` out of the state dir, then run
   `g8s s0 keygen` (§2). A key made with the older manual snippet has no
   passphrase; `g8s s0 approve` refuses it, so rotate it the same way.
2. In-flight approvals signed by the old key fail verification immediately at
   the next `deliver` (public-key pinning is per-file, checked at every use).
   In-flight tasks holding only receipts/charters (F0-signed) are unaffected.
3. Delete the old private key file; if compromise is suspected, treat every
   TCB change approved in the last 24h window (attestation TTL) as suspect and
   re-review.

## 6. Failure modes you will see

| Doctor / deliver signal | Meaning | Action |
| --- | --- | --- |
| `s0_key_provisioned=false`, verdict `UNVERIFIED` | no key at `<stateDir>/s0-human.pub` | §2 |
| `CodeTrustRootS0ApprovalRequired` | Tier-B mutation without an approval file | operator signs §4, rerun with `--s0-approval` |
| `CodeTrustRootS0SignatureInvalid` | attestation signed by wrong/rotated key | re-sign with current §2 key |
| `ErrS0KeyMatchesF0Key` | S0 key equals the F0 key (forbidden) | regenerate §2, never copy keys |
| nonce replay rejection | same approval used twice | issue a fresh approval (new nonce) |

Related: ADR-0042 (TRUST-G2), `internal/signing/s0_keys.go`,
`internal/harness/trust_root.go`, `cmd/g8s/deliver.go`.
