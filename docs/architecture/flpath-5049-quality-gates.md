# FLPATH-5049 Quality Gates

The Go control component is the only authority that evaluates and persists a
quality decision. Generated source, execution results, reports, and analyzer
output are untrusted evidence; none can independently declare a run successful.

## Decision Outcomes

| Outcome | Meaning |
|---|---|
| `fixed_behavior` | Every required deterministic check passes, the approved differential oracle expects a base failure and candidate pass, and the attributable results match. |
| `validated` | Required checks pass for a non-differential/control evaluation. |
| `failed` | Complete, attributable evidence contradicts an approved expected outcome or a required quality check fails. |
| `blocked` | A required authorization, approved input, or prerequisite is absent. |
| `inconclusive` | Evidence is ambiguous, stale, conflicting, unsupported, or unavailable. |
| `stated_gap` | The approved plan explicitly leaves required coverage as a gap; this is never a successful outcome. |

Missing evidence is never treated as a pass. An observed test failure is distinct
from setup, collection, cancellation, and unknown-outcome failures.

## Required Bindings

- The base and candidate task specifications bind the same run revision, pair,
  generation, approved profile, materialized test artifact, and expected test
  inventory. Differential subjects must remain distinct and immutable.
- The baseline for source comparison must be the base-files artifact selected
  by the final verified generation attempt and its ready handoff in the
  approved generation manifest. Inclusion in the artifact inventory is not
  sufficient, even when the baseline bytes match that entry's digest.
- Final execution evidence must match each task and attempt, include confirmed
  termination and cleanup, and bind report artifacts by digest. A retained
  result from a cancelled or otherwise non-comparable task cannot determine
  the oracle. JUnit execution errors and retry or flaky outcomes cannot
  corroborate an expected assertion failure. Each approved expected test must
  be selected, discovered, and executed; skips are reconciled separately and
  cannot support a positive claim.
- The approved plan accounts for every objective as planned, excluded, stated
  gap, or not evaluable. Planned objectives require explicit test associations
  and target evidence; model-authored assertions alone do not establish coverage.
- Source-analysis facts bind the exact materialized test digest, analyzer
  identity/version, and test identity. A required check that the analyzer does
  not support is inconclusive, not successful.
- Generated tests must have meaningful assertions, map to an approved target,
  contain no duplicate test identities or normalized test bodies, and must not
  weaken or remove existing assertions without an approved plan disposition.
- A positive differential result requires an explicit expected failure on the
  base and expected fixed behavior on the candidate for the same approved test
  set. A candidate-only pass, full-suite success, static reachability, or model
  output cannot establish the claim.

## Persistence and Replay

The evaluator is pure: it consumes immutable, digest-validated evidence and
returns a quality artifact. The control repository persists that artifact
atomically with a revision-bound quality event. `evaluated_revision` identifies
the run-state snapshot used; `decision_revision` is a monotonically increasing
quality-decision sequence within the pair, not a run-state revision. The
decision identity binds the canonical input digest and gate/policy version.
Retrieving the same report artifacts in a different order does not change it.
Replaying the same decision is a no-op; reusing its identity with different
payload bytes is a conflict. The resolver checks the current run head before
evaluation. The quality endpoint does not advance run state; any downstream
transition must atomically compare `evaluated_revision` with the authoritative
run head. A stale result remains historical evidence and must not be consumed
as a current decision.

The control API evaluates a persisted pair through
`POST /execution-pairs/{pair_id}/quality`; the request contains expected run,
base-task, and candidate-task revisions, while the server resolves evidence
from trusted stores, including the current authoritative run revision.
`Idempotency-Key` is mandatory. The resulting
`atg.quality` artifact includes the input artifact references and digests. It is
readable through `GET /execution-pairs/{pair_id}/quality/{quality_id}`. The
quality event ledger is separate from task-attempt events and does not transfer
lifecycle authority to an execution provider.

The initial analyzer supports Java/JUnit source in the selected Maven profile.
It recognizes only bounded test annotations and source constructs; generated
tests it cannot parse or map exactly are inconclusive. Additional languages or
constructs require a separately identified analyzer implementation and
conformance fixtures; they cannot be enabled by relaxing the Go decision core.

Failure-register tests cover missing, stale, ambiguous, unsupported, and
conflicting evidence; duplicate and weakened tests; incomplete collection;
unexpected pair identities; and each differential expectation mismatch.
Synthetic replay fixtures are the required proof before live integration.

## Benign Differential Smoke

`scripts/validate_local_quality.py` exercises the authenticated control API
without a live model. Give it the ID of an already persisted canonical pair
for an ordinary behavior regression and the expected authoritative run revision.
The same approved test must fail on the immutable base and pass on the immutable
candidate. The script reads the pair's task revisions and result references,
posts the quality request, requires `fixed_behavior` and all six checks to pass,
and verifies that GET, same-key replay, and fresh-key replay return the same
decision and `decision_revision`. A non-passing decision is not a smoke pass.

This is an API and persistence smoke test, not an execution-evidence producer.
It does not submit or execute tests, create canonical evidence, or convert
single-subject development results into canonical pairs. The operator must
obtain the pair and attributable evidence through a canonical producer or an
authorized canonical import path. If neither is available, the smoke is blocked;
do not manufacture a fixture or seed forged evidence to make it pass. See the
[development harness invocation](../../deploy/development-harness/README.md#benign-differential-quality-smoke).
