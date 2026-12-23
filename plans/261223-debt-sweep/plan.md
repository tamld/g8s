# Debt sweep, December 2026

Status: code landed and released in 0.28.0 and 0.29.0; two owner actions are open (#975, #1018). Goal: no open issue or pull request without a landed fix or a named owner action.

**Session type**: T2 (execution)

## Rules

- One concern per pull request. `internal/worker/` never shares a pull request with `cmd/g8s/` or `internal/orchestrator/`.
- A fix needs a test that fails without it. A Windows-only defect is also reproduced on Windows.
- Work written by an external worker is reviewed by reading the diff and by running the tests outside the worker sandbox.

## Work packages

| Package | Issue | Scope |
|---|---|---|
| Dependencies | - | One consolidated update instead of eight Dependabot pull requests |
| Provider file resolution | #1075 | One precedence for every command |
| Empty output | #1067 | Exit 0 without output is a failure; provider exit code in the result |
| Worktree rollback | #1068 | A failed `git worktree add` leaves nothing behind |
| Diff firewall noise | #1071 | Ignored-only writes reported separately; isolation failure uniform |
| Effort mapping | #1069 | Codex, CommandCode, OpenCode and custom templates; honest `effort_applied` |
| Honest `reflex verify` | #1072 | Local checks before Jev; `not_assessed` instead of a default pass |
| Self-describing mesh | #1089 | `list`, `describe`, `renew`; schema-backed errors; lease up to 900 s |
| Dogfood gate | #926 | Repair the notifier; budget measured from an explicit epoch |
| Quota gates | #1070 | Fresh quota as a dispatch precondition |
| Outcome ledger | #1073 | Outcome per task, usable for routing |
| Context pack | #1076 | Bounded context for a worker packet |
| Streaming `llm-call` | #1090 | Streaming and TLS issuer policy |
| Swarm verification | #1091 | One item per call, any-flag |
| Submit policy | #1092 | Declarative policy for CLI and MCP |
| Deploy environment | #1018 | Environment gate in the workflow; moving the secret is an owner action |
| Trust root custody | #975, #1116 | `g8s s0 keygen` and `approve`; provisioning is an owner action |
| Test isolation | #1120 | Tests leave the operator's state alone |

## Closeout

Update the changelog and roadmap, release, then run the released binary on a real host.

Done on 2026-12-23: the released 0.28.0 binary ran a contained task on a real Windows host. That run found the early
agent list, and the full local test run found the state leak. Both are fixed after 0.28.0.
