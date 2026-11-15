# Execution Responsibility Split — TG-S2 (FLPATH-5051)

> **Status: DRAFT — not reviewed.** This document is a skeleton for the TG-S2
> spike. Sections marked TODO are unresolved; example rows are illustrative
> placeholders, not findings. Nothing here is a decision until the review
> recorded in §7 is complete.

## 1. Purpose and scope

Determine whether responsibility for ATG execution (the Execute stage and its
supporting lifecycle) should be:

- **Service-owned** — the ATG service itself owns run/stage state, launches
  workers, and handles retries, cancellation, and reconciliation.
- **Provider-owned** — an execution provider (e.g., Tekton Pipelines, or
  custom controllers/Jobs) owns run/stage state and execution mechanics; ATG
  submits work and consumes results.
- **Hybrid** — a split such as a thin ATG intake/reconciliation controller
  that launches and monitors provider runs (e.g., Tekton `PipelineRun`s).

Tekton is a **candidate, not a requirement**. The recommendation must record
whether Tekton is selected, optional, or rejected for the MVP (§6).

### Hard constraints (must hold in every option)

The ATG contract, state, and artifact model must be preserved exactly
(FLPATH-5051 objective). Concretely, from the reviewed architecture:

- `contracts/v1/run-state.schema.json` / `run-event.schema.json`: append-only
  event projection; events valid only when `expected_revision` equals the
  stored revision; journal and snapshot committed atomically; event IDs unique
  per journal and bound to a payload digest; identical replay is a no-op;
  reused ID with a different payload rejected; events on stale revisions
  rejected.
- Checkpoint decisions identify active checkpoint, decision ID, authenticated
  reviewer identity, reviewer role, and authorization reference; replacement
  checkpoints name what they supersede; expiry returns the run to the creating
  stage (docs/architecture/run-state.md).
- `contracts/v1/execution.schema.json`: execution evidence requires subject,
  subject identity, worker, tool, command, command digest, environment,
  timing, artifacts, and limitations.
- Stage-zero separation (docs/architecture/stage-zero.md): platform readiness
  is never customer test evidence; `admission_blocked` is atomic and terminal
  for the run; target preconditions run after admission.
- Human review is durable and resumable, and waiting for review releases
  execution capacity; retries and callbacks are idempotent (FLPATH-5030 DoD).
- Model output, repository content, and generated code are untrusted inputs
  (FLPATH-5048 context).

### Related work

- FLPATH-5018 (AP-S2) — pipeline responsibility split at the A&P level.
  Coordinate; do not duplicate. Its candidate comparison (custom
  resources/controllers vs. Tekton, thin controller launching `PipelineRun`s)
  is the sibling decision for the assessment pipeline.
- FLPATH-5017 (AP-S3) — VEX format decision; relevant only where input
  identities cross the execution boundary.
- FLPATH-5048 (TG-6) — the implementation ticket this spike blocks. Whatever
  split is recommended here is what TG-6 builds.
- FLPATH-5052 (TG-S3) — parallel evidence-ownership spike; consumes the
  execution manifests this split produces.

## 2. Evaluation criteria

Each option must address every row below (FLPATH-5051 acceptance criteria).
Options are evaluated against the constraints in §1, not against convenience
of any single framework.

| # | Concern | Question to answer per option |
|---|---------|-------------------------------|
| 1 | Run/stage state | Who appends run events, enforces `expected_revision` CAS, and owns the journal/snapshot atomic write? |
| 2 | Artifact handoffs | How do versioned artifacts (plan, patch, manifests) move between stages — object store, workspace volume, API? Who records digests? |
| 3 | Retries | Who detects failure, decides retry vs. `retry_requested` event vs. terminal, and enforces idempotency? |
| 4 | Cancellation | Who observes cancellation (terminal for the run) and stops in-flight work? Is stop observable in state? |
| 5 | Stale-input detection | Who detects that an input (subject, patch, plan) was superseded between approval and execution? |
| 6 | Reconciliation | Who periodically compares desired vs. actual state and repairs drift (crashed workers, lost events)? |
| 7 | Cleanup | Who tears down workspaces/workers, and only after artifacts and logs persist (FLPATH-5048)? |
| 8 | Retention | Who enforces artifact/log retention policy and immutable-subject lifetime? Coordinate with TG-S3. |
| 9 | Credentials | How are credentials isolated between base and candidate executions, and from the service itself? |
| 10 | Workspace isolation | How are base/candidate workspaces isolated from each other and from untrusted generated code? |
| 11 | Resource limits | Who enforces CPU/memory/network limits on untrusted execution? |

Cross-cutting (record for each option): operational effort, local-kind
development effort, observability, and blast radius when the owner component
fails.

## 3. Option A — service-owned

The ATG service owns execution end-to-end: it schedules workers (processes,
containers it manages, or Jobs it creates directly), writes all run events,
and performs reconciliation.

- State: TODO
- Artifact handoffs: TODO
- Retries / cancellation: TODO
- Stale-input / reconciliation: TODO
- Cleanup / retention: TODO
- Credentials / workspace isolation / resource limits: TODO
- Supporting components required: TODO
- Trade-offs, limitations, evidence: TODO

## 4. Option B — execution-provider-owned

The provider (Tekton Pipelines or custom controllers/Jobs) owns run/stage
state and execution mechanics. ATG submits an approved unit of work and
consumes results. Note docs/architecture/contract-distribution-and-api.md
already observes that "a Tekton-only implementation can exchange contract
artifacts through an approved workspace/object store and append state through
a worker or job" — this option must be evaluated against that framing, and
against the five triggers the same doc lists for justifying a coordinator API
(human review clients, multiple workers on one run, concurrent CAS writes,
external status/retry/cancel/recovery, central authorization/audit/evidence
publication). The FLPATH-5030 DoD appears to trigger at least: TODO (record
which).

- State: TODO — who translates provider run state into ATG run events without
  breaking replay/revision invariants?
- Artifact handoffs: TODO
- Retries / cancellation: TODO
- Stale-input / reconciliation: TODO — provider reconciliation vs. ATG
  `AssessmentRun`-equivalent state (coordinate with FLPATH-5018).
- Cleanup / retention: TODO
- Credentials / workspace isolation / resource limits: TODO
- Supporting components required: TODO
- Trade-offs, limitations, evidence: TODO

## 5. Option C — hybrid

A thin ATG-side intake/reconciliation controller launches and monitors
provider runs; the provider owns stage execution mechanics. (Mirrors the
FLPATH-5018 candidate shape: thin controller + Tekton `PipelineRun`s.)

- Which responsibilities stay with the service, which move to the provider,
  and where exactly the boundary sits: TODO
- All §2 rows: TODO
- Supporting components required: TODO
- Trade-offs, limitations, evidence: TODO

## 6. Comparison matrix and Tekton verdict

| Concern (§2) | A: service-owned | B: provider-owned | C: hybrid |
|---|---|---|---|
| Run/stage state | TODO | TODO | TODO |
| Artifact handoffs | TODO | TODO | TODO |
| Retries | TODO | TODO | TODO |
| Cancellation | TODO | TODO | TODO |
| Stale-input detection | TODO | TODO | TODO |
| Reconciliation | TODO | TODO | TODO |
| Cleanup | TODO | TODO | TODO |
| Retention | TODO | TODO | TODO |
| Credentials | TODO | TODO | TODO |
| Workspace isolation | TODO | TODO | TODO |
| Resource limits | TODO | TODO | TODO |

**Tekton verdict (required by acceptance criteria):** TODO — selected /
optional / rejected for the MVP, with reasoning.

**Recommendation:** TODO — the selected split, required supporting
components, and implementation follow-up for TG-6 (FLPATH-5048), without
changing ATG contract semantics.

## 7. Review and decision record

- Reviewed by: TODO
- Date: TODO
- Outcome: TODO (draft / reviewed / superseded)

## 8. Reproduction and evidence

Per experiments/README.md and the ticket's evidence requirements, record for
every experiment backing a cell in §3–§5:

| Item | Value |
|---|---|
| Source revision (repo commit) | TODO |
| Candidate versions (Tekton / controllers / kind) | TODO |
| Configuration and manifests | TODO |
| Local reproduction command | TODO |
| Evidence artifacts produced | TODO |
| Limitations | TODO |
| Removal or promotion decision | TODO |

Contract/decision/environment identities needed to reproduce the result:
TODO.
