# Supervisor policy

A policy file holds the rules that every dispatch must follow. g8s checks them before work starts on `g8s submit`, `resubmit`, `ladder advance`, `autopilot`, `llm-call`, `blind-verify`, `swarm verify`, and the MCP tools `g8s_submit`, `g8s_dispatch` and `g8s_llm_call`.

`swarm verify` checks each verifier once with entrypoint `swarm`, role `verifier` and permission `supplied_text`. The pre-submit hook receives the input JSONL as the prompt. If any verifier is refused, no model calls start.

Measurement commands (`g8s eval`, `g8s providers evaluate` and `g8s providers conformance --live`) are not covered. They call a model to rate it, and need to reach models that the policy does not approve yet.

## Turn it on

| Source | Effect |
| :--- | :--- |
| Setting `policy_file` (`g8s config set policy_file <path>`) | Applies to every g8s process of this user. |
| `G8S_POLICY` | Applies to this process, for example an MCP server. |
| `g8s submit --policy <path>` | Applies to this task. |

All of them apply together. A later source can add rules, and it cannot remove any. A policy file that is missing or malformed, or that has an unknown field, refuses everything.

A policy guards against mistakes and forgotten rules. It is not a boundary against a process that can edit the policy file or the settings.

## File

```json
{
  "version": 1,
  "providers": {
    "codex": {
      "family": "openai",
      "models": ["strong-model"],
      "forbidden_models": ["small-model"],
      "roles": ["implementer"],
      "efforts": ["high", "xhigh"],
      "gates": ["codex:5h:95", "codex:weekly:95"],
      "need": {"implementer": 20}
    },
    "opencode": {"family": "multi", "models": ["review-model"]}
  },
  "read_only_roles": ["verifier"],
  "reviewer_roles": ["verifier"],
  "pre_submit": {"command": ["site-check", "--strict"], "timeout_seconds": 30}
}
```

| Rule in the refusal | Refuses when |
| :--- | :--- |
| `policy-file` | The policy or the settings cannot be read. |
| `unknown-provider` | The provider is missing from the request or from the policy. |
| `forbidden-model` | The model is in `forbidden_models`. |
| `unapproved-model` | `models` is set and does not contain the model. |
| `role` | `roles` is set and does not contain the role. A plain model call has the role `llm-call`. |
| `effort` | `efforts` is set and does not contain the applied effort. |
| `read-only-role` | A role in `read_only_roles` asks for `workspace_write`, even with a receipt. |
| `reviewer` | A role in `reviewer_roles` does not name the author, or author and reviewer share the model or the family. |
| `quota` | An active provider cooldown closes every configured window gate for that provider. After expiry, usage and freshness checks still apply. CommandCode lacks a usage source, so its gate stays closed. See [g8s quota](cli-reference.md#53-g8s-quota). |
| `pre-submit` | The hook exits non-zero, cannot start, or runs too long. |

Model names are compared without a `provider/` prefix and without a `#variant` suffix. `need` is the expected cost of a role, in points of the first gate's window.

The author is what the caller states with `--author-model` and `--author-family` (`author_model` and `author_family` in an MCP payload).

## Hook

The hook is started without a shell. It gets the request as JSON on standard input: `entrypoint`, `provider`, `model`, `role`, `permission`, `effort`, `author_model`, `author_family`, `add_dirs` and `prompt`. Exit code 0 admits the request. Standard error becomes the reason of the refusal.

Use it for rules g8s cannot know, such as "the listed files are committed" or "the prompt names an output schema". It can run twice for one task, when the payload and the request fields disagree.

## Refusal

The command exits 1, with the rule in the envelope:

```json
{"kind": "error", "data": {"refused": {"rule": "forbidden-model", "detail": "..."}}, "error": {"code": "E_POLICY_REFUSED"}}
```

MCP tools return the same `refused` object in the error's `data`.
