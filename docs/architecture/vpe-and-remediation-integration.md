# VPE and Remediation Integration Requirements

## Purpose

Communicate what AI Test Generation (ATG) needs VPE and Remediation to provide,
and what ATG needs to provide in return. This document records those
requirements, current support, and open decisions. It does not prescribe an
integration workflow or define VEX, policy-decision, or remediation formats.
Those formats are owned upstream and will be consumed once published.

Consumers of this document: the FLPATH-5017 (VEX format and evidence mapping),
FLPATH-5016 (policy decision schema), and FLPATH-5012 (analysis context)
workstreams on the VPE side, and the agentic dependency-remediation workstream
on the other side.

## Inputs and Outputs at a Glance

| Workstream | What ATG needs from the workstream | What ATG needs to provide |
|---|---|---|
| VPE | Versioned VEX statement and evaluated policy decision references, pinned subject identity, resolvable evidence and limitations, and authorized delivery context. | A scoped assessment or evidence-gap disposition, and attributable runtime evidence when execution is authorized and evaluable. ATG does not change VEX or policy records. |
| Remediation | Immutable base and candidate identities, a link to the remediation change, stated intent and expected behavior, and the applicable approval or authorization references. | A run reference, disposition, and retained evidence; a verified test-only patch when available; and a separate quality decision only when canonical evaluation prerequisites are met. Remediation retains ownership of the fix and its merge. |

These are requirements for the information and evidence each team provides,
not claims that the integrations are deployed. The
[local validation](flpath-5183-reviewed-scenarios-plan.md)
exercised reviewed test generation and verified patch output, not VPE policy
evaluation, hosted TSSC patch consumption, or signed differential evidence.

## Who Owns What

- VPE owns vulnerability, applicability, and policy records. ATG consumes
  references to them and adds runtime test evidence; it never rewrites them.
- Remediation owns code and manifest changes. ATG validates those changes as
  differential subjects; it never produces or approves them.
- ATG's product is scoped test evidence and, where the prerequisites are met,
  a quality decision. A differential fix claim is bound to an immutable
  base/candidate pair; neither result is a security conclusion or a fix.

## VPE

### What ATG needs from the VPE work

1. **A published VEX document and statement contract** (FLPATH-5017). ATG needs
   the upstream format, statement identity conventions, status vocabulary, and
   evidence-mapping rules as a published, versioned contract. Today
   `contracts/v1/request.schema.json` carries only a generic `source` reference
   and a generic `policy_decision` reference specifically because this format
   must not be invented here.
2. **A published evaluated-decision contract** (FLPATH-5016). ATG needs a typed,
   content-addressed decision with outcome, obligations, reasons, evaluator
   identity, and validity window. The working name is `VpePolicyDecision`.
   Executable policy bundles are a post-MVP extension; a stable decision is the
   MVP requirement.
3. **Resolvable evidence references.** Applicability, affected-symbol,
   reachability, path-witness, advisory, component/SBOM, and build-context
   references that resolve with issuer, digest, revision, and subject identity,
   through an authorized resolution path (API, event, or store) that is
   documented for ATG's runtime.
4. **Stable subject identity.** Repository, immutable source revision, and
   artifact identity that ATG can bind to execution subjects. The concrete
   implemented slice is the FLPATH-5012 `AnalysisContext` (version 0.1.0):
   profile, prepared context, preparation report, and diagnostic vocabulary.
5. **Limitations propagation.** Upstream certainty, completeness, and analysis
   limitations must travel with the input. ATG reports an evidence gap rather
   than inferring missing facts; the upstream limitations are part of that gap
   analysis.
6. **Delivery, authentication, and tenancy.** How a request reaches ATG
   (platform event, API call, or workflow callback), what authenticates it, and
   which tenant and data classifications apply. This is a joint decision with
   the platform work; ATG fails closed when this is absent.

### How it fits into what we have

- `atg.request` already reserves the attachment points (`source`,
  `policy_decision`, `objective_ids`, `authorization_ref`) without committing to
  upstream shapes.
- The reference driver design (`TestGenerationRequest` with typed
  `VulnerabilityDriverPayload`, `IntakeResult` dispositions
  `accepted | accepted_with_gaps | rejected | unsupported`, and an
  `EvidenceBundle` of references) is specified in the research repository
  (`ai-test-generation-research/epic-technical-guidance.md`) and is the shape
  the input adapter will implement here once the upstream formats publish.
- The [archived Python reference](flpath-5173-reference-retirement-plan.md)
  included a test-only replay adapter for captured `AnalysisContext` 0.1.0
  documents. It is a precedent, not an active VPE adapter in the Go service.
- The Go control service accepts a bounded opaque `context_input` for
  development runs and explicitly records that no VPE policy was evaluated.
  Supplemental context does not establish identity, authorization, or policy.
- Intake semantics are already fixed on the ATG side: unsupported formats and
  versions fail closed; missing optional evidence yields `accepted_with_gaps`;
  missing identity or authorization yields `rejected` or `blocked`.

### What ATG needs to provide to VPE

The reverse direction is expected and should be designed for, not excluded:

- **Runtime observations for prioritization.** ATG outcomes
  (`reproduced`, `not_reached`, `reached_not_reproduced`, `fixed_behavior`,
  `inconclusive`, `stated_gap`) are scoped runtime evidence that may inform
  VPE's confidence, priority, or recommended next action. They must never
  rewrite a VEX statement: non-reproduction is not `not_affected`, and a
  passing fix-pinning test proves only the tested behavior and environments.
  Security conclusions remain with the responsible security authority.
- **Feasibility pre-checks.** VPE may query an Analyze-mode run to learn which
  validation layers are possible for a subject (`static_only`,
  `call_site_testable`, `not_evaluable`, ...) before deciding to dispatch test
  generation, so prioritization does not pay for runs that cannot execute.
- **Coverage and test-gap evidence.** ATG's analysis of existing tests and
  untested paths can inform VPE's investigation routing.

The requirement on this direction is a read-only, reference-based feedback
contract with the same fail-closed and no-rewrite rules. Its concrete format is
an open decision below.

## Remediation

### What ATG needs from Remediation

1. **The fix candidate as an immutable, addressable subject.** A remediation
   output must be presentable to ATG as a pinned candidate revision (commit
   and, where relevant, built artifact identity) against the vulnerable base.
   The remediation workflow's output returns to test validation as a new
   candidate subject; ATG never treats "latest branch" as a subject.
2. **Change metadata for oracle binding.** What the change intends (dependency
   bump, backport, code fix), the advisory or defect it claims to resolve, and
   the affected package or symbols. ATG's differential oracle binds the
   approved plan's expected base-fail/candidate-pass behavior to this intent.
3. **A coordination surface that preserves independence.** Where the fix lives
   (branch, merge request), how ATG references and publishes against it, and
   the guarantee that the fixer is never the sole validator of its own change.
   ATG may publish a test patch or checks against the fix, but remediation owns
   the change and its merge.

Each follow-up candidate is a new pinned subject. Preserve links to the prior
run, approved test set, and remediation change so reviewers can distinguish
validation of the same test set from generation of a different one. The exact
transport for this loop remains an open decision.

### What ATG needs to provide to Remediation

- **Failing tests as pre-fix specifications.** Before a fix exists, ATG can
  generate the regression test that fails on the vulnerable subject; the fix is
  then validated by that same test passing on the candidate, under the
  differential oracle.
- **The quality decision.** `atg.quality` with `fixed_behavior` requires the
  six deterministic checks including `differential-oracle`, which demands an
  expected failure on base and pass on candidate for the same approved test
  set. Remediation and its reviewers can consume this decision and its
  evidence references directly; candidate-only success, full-suite success, or
  static reachability cannot establish it.
- **Execution-pair views and digest-bound evidence.** `atg.execution_pair_view`,
  raw reports, tasks, and result receipts are content-addressed and replayable
  for audit of what was actually run on which subject.
- **Signed differential record (planned).** `atg.signed_differential` defines
  bindings for executions, comparisons, review sign-off, and signature data.
  Signed evidence was not produced in the local smoke; the final envelope and
  publication are still open. Do not treat an unsigned result as an attestation.
- **Test-only publication.** A test patch or PR linked to the remediation
  change, containing only tests and fixtures.

### How it fits into what we have

- Run stages already end in `publish_patch` / `open_pr`; model-generation runs
  are `patch_only` by default, and a legacy PR projection
  (`CHAINS-GIT_URL`, `CHAINS-GIT_COMMIT`, `TESTS_ADDED`, `PR_URL`,
  `EVIDENCE_REF`, `RUN_REF`, `RESULT_ARTIFACT_REF`) exists for pipeline
  compatibility. In patch-only mode `PR_URL` is empty. `TESTS_ADDED` is a
  string count of test files, not test methods, and is `"0"` unless the run
  completed successfully. Use the result reference to verify the patch against
  the pinned source before consumption; retained diagnostics are not a
  publishable result.
- The execution-pair and quality APIs (`POST /execution-pairs`,
  `POST .../quality`, `GET /execution-pairs/{pairID}`) expose the decision
  surface a remediation consumer reads.
- The quality-pair projection maps a completed differential run onto a
  canonical pair without new dispatch, gated on operator approval. A completed
  generation run or a patch is not itself a [quality decision](flpath-5049-quality-gates.md).
- The tssc-validated-pattern demonstrates the convention-level integration
  today: issue-linked remediation and test MRs, evidence comments, and
  orchestrator-driven re-validation of the promoted image with the same
  generated suites. Its issue decision is a coordination precedent, not the
  authoritative VPE or remediation contract. Wiring ATG patch output into
  that unit pipeline is tracked separately in
  [FLPATH-5195](https://redhat.atlassian.net/browse/FLPATH-5195).

## Open Decisions

1. **VPE delivery and reverse-direction format.** How VPE delivers requests and
   how ATG runtime observations are exposed back (event, API record, or
   evidence-store entry), with FLPATH-5017 as the format owner on the VEX side.
2. **AnalysisContext portability.** The 0.1.0 context embeds host-absolute
   workspace paths; durable identity is the provenance repository, revision,
   and fingerprints. A published context contract should make the durable
   identity the interoperable surface.
3. **Publication mode for test output relative to a remediation change.**
   Update the remediation PR, create a linked test-only PR, attach
   artifacts/checks only, or support all three per policy.
4. **The loop-back contract.** How a remediation candidate is submitted as a
   new ATG run and linked to the prior decision and test set, so validation
   history stays attributable across fix iterations.
5. **Signed-evidence finalization.** Moving `atg.signed_differential` from the
   provisional signature object to the reserved DSSE/in-toto envelope.

## Invariants

These hold regardless of which open decision is taken:

- Consume references to authoritative records; never duplicate or silently
  reinterpret them.
- Fail closed on missing, stale, ambiguous, or unauthorized input; report the
  gap rather than improvising.
- Preserve explicit outcomes (`blocked`, `inconclusive`, `not_reached`,
  `stated_gap`); never infer success from missing evidence.
- Runtime non-reproduction never becomes `not_affected`; a fix claim requires
  the differential oracle's expected base failure and candidate pass.
- ATG modifies no production code or dependency manifests; remediation owns
  changes and is never the sole validator of its own change.
