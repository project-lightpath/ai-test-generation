# VPE and Remediation Integration Requirements

## Purpose

Communicate what AI Test Generation (ATG) needs VPE and Remediation to provide,
and what ATG needs to provide in return. This document records those
requirements, required staged handoff behavior, current support, and open
decisions. It does not select an orchestration transport or define VEX,
policy-decision, or remediation formats. Those formats are owned upstream and
will be consumed once published.

Consumers of this document: the FLPATH-5017 (VEX format and evidence mapping),
FLPATH-5016 (policy decision schema), and FLPATH-5012 (analysis context)
workstreams on the VPE side, and the agentic dependency-remediation workstream
on the other side.

## Inputs and Outputs at a Glance

| Workstream | What ATG needs from the workstream | What ATG needs to provide |
|---|---|---|
| VPE | Versioned VEX statement and evaluated policy decision references, pinned subject identity, resolvable evidence and limitations, and authorized delivery context. | A scoped assessment or evidence-gap disposition, and attributable runtime evidence when execution is authorized and evaluable. ATG does not change VEX or policy records. |
| Remediation | The pinned base at intake, then an immutable candidate identity on return; a link to the remediation change, stated intent and expected behavior, and applicable approval or authorization references. | A run reference, disposition, and retained evidence; a verified test-only patch when available; and a separate quality decision only when canonical evaluation prerequisites are met. Remediation retains ownership of the fix and its merge. |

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

### Staged Base-to-Candidate Validation

Differential validation may span separate external steps: VPE triggers ATG,
ATG validates the vulnerable base, remediation produces a fix, and ATG then
validates the returned candidate. The base and candidate are not necessarily
known at the same time. Treat this as a durable, resumable handoff, not as one
request that must contain both subjects up front.

#### Stage Outputs and Final Evidence

The table describes expected evidence, using current contract names where
defined; it does not claim that the external handoff is implemented.

| Stage | Principal outputs | Code produced/owned |
|---|---|---|
| VPE intake | Authoritative VEX/policy-decision and evidence references, pinned base/source identity, authorization, and limitations. Upstream owns those records and formats. | None. |
| Analyze | [`atg.analysis`](../../contracts/v1/analysis.schema.json): findings/objective candidates, evidence references, capabilities, assumptions, gaps, and limitations. | None. |
| Plan | [`atg.plan`](../../contracts/v1/plan.schema.json): scenarios, approved test IDs/paths, oracle and expected base/candidate outcomes, coverage, feasibility, and constraints. | None. |
| Code | [`generation-stage-result`](../../contracts/v1/generation-stage-result.schema.json), [`atg.generation`](../../contracts/v1/generation.schema.json), test-only patch (`text/x-diff`), and materialized tests artifact with digests, changed paths, checks, and model/tool/worker provenance. | ATG first produces **test-only source code** here. After base evidence is retained, its reviewed artifact is provided to Remediation as the pre-fix specification. It is not the product fix. |
| Base Execute | [`atg.execution_result`](../../contracts/v1/execution-result.schema.json): pinned subject/profile/worker/environment, commands and phases, test IDs/outcomes, report/evidence references, cleanup status, and any failure classification. | None. |
| Remediation | Immutable remediation change/candidate commit and relevant built-artifact identity, linked to the handoff. | Remediation produces and owns the **product fix**. |
| Candidate Execute / Evaluate | Candidate [`atg.execution_result`](../../contracts/v1/execution-result.schema.json); [`atg.provenance`](../../contracts/v1/provenance.schema.json) linking identities/artifacts; when canonical evaluation is enabled and authorized, [`atg.quality`](../../contracts/v1/quality.schema.json); and, if signing/publication is configured, [`atg.signed_differential`](../../contracts/v1/signed-differential.schema.json). | None. |

Test source is first provided in the Code phase. After controller validation and
required review, the same approved test artifact is executed on the base; its
reference and attributable base evidence are then part of the remediation
handoff. That handoff is a pre-fix specification, not proof that the fix works.
Remediation supplies the product fix between base and candidate execution. In
the current patch-only flow, the publishable ATG test patch is exposed only after
that run's execution verification and publication; the staged flow needs an
explicit continuation to execute the returned candidate before final evaluation.
For a successful differential, the final ATG evidence links the test-only patch,
base and candidate execution results, provenance, and (when enabled) quality
decision; it is not just the test source file. The remediation candidate/fix
remains a separate immutable input. A signed differential schema exists, but
signing and external publication are not currently implied by completion of the
other stages.

The required lifecycle semantics are:

1. **Bind the VPE intake.** ATG retains the authoritative VPE input references,
   pinned vulnerable base identity, authorization, and correlation identity.
   VPE identifiers are references, not substitutes for the source and artifact
   identities ATG must verify.
2. **Freeze the test and oracle before base execution.** ATG performs its
   approved analysis, planning, and test-generation/review steps. Before
   execution, it binds the approved expected base-fail/candidate-pass behavior,
   exact regression-test artifact and digest, execution profile, and base
   subject to the run. Later remediation cannot change this test set or oracle.
3. **Validate the base before remediation.** Run the approved test artifact
   against the immutable base and retain the task, attempt, command, worker,
   environment, report, and result evidence. Handoff is allowed only when the
   run completed with attributable evidence and the test-level outcome matches
   the approved expected base failure. A worker/infrastructure failure,
   timeout, incomplete report, `outcome_unknown`, or missing evidence is not a
   reproduced regression and must not trigger a fix claim. If the base passes
   unexpectedly, the test is non-discriminating and the flow must report that
   outcome rather than hand it to remediation as a confirmed failure.
4. **Persist and deliver a remediation handoff.** Before an external callback or
   queue message is sent, ATG durably records a continuation reference bound to
   the originating run/revision, base execution evidence, approved test and
   profile digests, oracle, and VPE/remediation correlation references. The
   external delivery may be repeated; the same handoff must replay idempotently.
   The handoff is a pause point, not a successful differential result or a
   reviewer decision.
5. **Return a pinned candidate.** Remediation returns an immutable candidate
   commit and, where relevant, built-artifact identity, plus the remediation
   change reference and the handoff it answers. Each fix iteration is a new
   pinned candidate. A mutable branch name or "latest" reference is insufficient.
6. **Continue with the same test.** ATG verifies that the handoff is still
   active and that the candidate return is authorized and correlated. It runs
   the exact same approved test artifact and profile against the candidate;
   remediation cannot replace the test set, profile, base evidence, or expected
   oracle while returning a fix. Reuse the retained base execution only when its
   identity and evidence still satisfy the approved quality policy; do not
   silently rerun or substitute it.
7. **Close or iterate with attributable outcomes.** `fixed_behavior` requires
   the expected base failure and candidate pass for the same test set. An
   attributable candidate test failure can be returned as evidence for another
   remediation iteration, with a new pinned candidate and preserved history.
   An infrastructure failure or incomplete candidate result is blocked or
   inconclusive, not a remediation verdict or a successful differential.

The continuation must survive ATG and orchestrator restarts. It must bind the
prior run, approved test/profile/oracle, base task/attempt/result references,
remediation change, and returned candidate with revision checks and idempotent
replay. Whether ATG resumes the same run or creates a linked follow-up run is
open; either choice must preserve that lineage and must not re-execute the base
merely because remediation was external.

This is a lifecycle requirement, not a published request or event schema. It
does not define VPE/VEX fields owned by FLPATH-5017 or prescribe which system
transports the handoff.

#### Optional OCI Artifact Distribution

Where the TSSC deployment's Artifactory is configured for OCI artifacts, ATG
may publish a bounded context bundle there for the external remediation step to
retrieve. The bundle may contain selected payloads or references to retained
artifacts: VPE correlation/input references, pinned base identity, approved
analysis/plan artifacts, the generation manifest and test-patch/materialization
references, profile and oracle digests, base result/report references, and
continuation identity. Include only data authorized for that consumer; never
bundle credentials or publish an unbounded repository snapshot by default.

The OCI manifest digest is an immutable distribution reference, not a replacement
for ATG's durable lifecycle state. PostgreSQL remains authoritative for the
continuation and revision; the S3-compatible artifact store remains the current
canonical artifact store. Persist the continuation and publication intent before
publishing, make publication/replay idempotent, verify the published manifest by
digest, and record the confirmed OCI reference against the continuation before
notifying remediation. Keep the handoff pending if its required registry
publication has not completed. A mutable tag alone is not sufficient identity.
Remediation may return a candidate by immutable source/artifact digest and may
use the same registry channel, but it must reference the handoff it answers.

Registry publication is optional per deployment. If a particular Artifactory
repository cannot provide the needed OCI-artifact capability or consumer access,
the deployment can use another approved transport without changing the
handoff's lineage, digest, or replay requirements. The OCI payload media type,
reference representation, authorization method, and retention policy remain
open; this does not define a new ATG artifact contract.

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
- **The staged handoff is not implemented by those APIs.** The current
  [pair request contract](../../contracts/v1/execution-pair-request.schema.json)
  references a selection, while the resolved `PairInput`
  requires both base and candidate task specifications when the pair is
  created. It cannot persist a base-only result, pause for external remediation,
  then attach a returned candidate to continue that pair. A separate versioned
  continuation contract and its run/checkpoint integration are still required;
  the full-pair API remains useful when both immutable subjects are already
  known. The underlying [pair input](../../services/control/internal/execution/repository.go)
  is the current implementation boundary, not a published external handoff
  format.
- **Generation v1 also assumes both subjects exist at Code time.** The current
  [`atg.generation` contract](../../contracts/v1/generation.schema.json)
  requires base and candidate identities plus two subject materializations. A
  VPE-triggered Code phase that runs before Remediation has produced the
  candidate therefore needs an explicit staged representation; do not populate
  a guessed candidate or treat the base as both subjects.
- **Artifactory is not wired as an artifact backend.** The current production
  artifact implementation is S3-compatible storage. OCI publication to the
  TSSC Artifactory is an optional distribution adapter described above, not a
  current context-transfer path or a second lifecycle authority.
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
4. **The staged handoff and loop-back contract.** How ATG durably pauses after
   base validation, delivers and replays the remediation handoff, then accepts a
   pinned candidate and continues without losing or silently rerunning the base
   evidence. Decide whether this resumes the same run or creates a linked
   follow-up run, and how each remediation iteration links to the prior
   decision, test set, and candidate. Artifactory OCI publication is an
   available optional transport; its versioned payload, auth, and retention
   profile are not yet selected.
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
