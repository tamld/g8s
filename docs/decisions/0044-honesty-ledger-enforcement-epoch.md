# ADR-0044: Enforcement epoch for the honesty ledger

Status: Accepted (operator-delegated, #926)  
Date: 2026-12-23

## Context

[ADR-0039](0039-dogfooding-honesty-ledger.md) allows at most 30% unclassified
landings over the last 200 commits. The weekly job has failed since 2026-11-16.
On 2026-12-23 the gap is 39.52% (66 of 167), and 59 of those 66 landings
date from four days: 2026-11-08, 2026-11-21, 2026-11-27 and 2026-11-28. ADR-0039 forbids retro-tagging, so nothing done today can lower
that number; it only shrinks as old commits leave the window. A gate that no
current action can turn green stops being read, and it hides new violations.

## Decision

1. The landing that adds this file is the enforcement epoch. The budget applies
   to landings after it.
2. The budget is tighter than before: 10% instead of 30%, with a denominator of
   `max(n, 20)`. Enforcement starts with the first landing. Two unclassified
   landings are tolerated in a young epoch; the third fails the job.
3. The gap since the ADR-0039 convention is still published in every report. It
   is labelled as not enforced. No commit is retro-tagged.
4. Deleting or re-adding this file does not move the epoch.

## Consequences

This changes a failing gate, so it is stated plainly: the 39.52% gap was not
repaired. It is recorded here and remains visible in the weekly report. What
changes is that a new untagged landing is now detected within the same week,
at a third of the former tolerance.
