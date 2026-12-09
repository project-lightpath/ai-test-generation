# FLPATH-5183: Validate the Local ATG Flow Across Reviewed Scenarios

Status: bounded local validation complete. The initial `application-test-gap`
run stopped at Plan with an unresolved policy gap, not a confirmed defect.
A later `tssc-unit-additive` live run completed Analyze through execution, and
the model-free producer smoke verified the terminal patch output. Hosted TSSC
integration and a fresh live paired differential are not covered by these runs.

This plan covers [FLPATH-5183](https://redhat.atlassian.net/browse/FLPATH-5183)
under [FLPATH-5172](https://redhat.atlassian.net/browse/FLPATH-5172). Use the
existing standalone Go controller, generation worker, and execution verifier on
the TSSC sample application. Measure what Analyze discovers and what the
lifecycle actually carries into Plan. Do not change shared behavior to make a
scenario pass.

This is bounded acceptance evidence, not a claim that Analyze works for every
repository or request. It evaluates two claims separately: Analyze identifies
one relevant, source-supported test gap without a supplied target function; and
the existing post-Analyze workflow can consume that reviewed finding and
continue through Plan, Code, and execution without scenario-specific lifecycle
changes. The discovery run tests their integration. Retained prescriptive
CreditCheck evidence remains a workflow reference, not evidence of discovery.

## Scope and Interpretation

- **Repository-root discovery, not a named-function test.** Analyze the
  production and unit-test roots configured by the pinned profile. The request
  excludes the already represented CreditCheck feature only to ensure the
  discovered behavior is unrelated; it names no other domain, class, method,
  behavior, or test. The profile contains 80 files under those roots, below its
  128-file discovery cap. Report the actual discovered-file inventory; do not
  describe this as analysis of docs, build output, or the entire repository.
- **Partial results are valid results.** A case may stop at Analyze, fail
  review, or never reach execution. Completion means running the scoped cases
  and reporting what each proved; it does not require every case to pass.
- **No lifecycle tailoring.** Add only scenario inputs and selector entries
  needed to run them. No scenario-specific controller, review, or verifier
  logic. If the discovery input cannot be expressed without naming the answer,
  record that limitation instead of changing lifecycle semantics here.

## Fixed Run Configuration

| Case | Profile | Review | Attempt budget | Gateway retry |
| --- | --- | --- | --- | --- |
| Prescriptive CreditCheck | Existing paired profile | Retained evidence only; no new run | — | — |
| Open-ended test-gap discovery | `workers/java17-maven/profile-unit-online.json` v1.0.6 at `83b6f931c08071133678284548ff19b13f6f8db0` | Manual service mode | 1 | Off |

The review mode is a service-wide setting, so a manual run pauses at Analyze,
Plan, and Code. Auto-approving an intermediate checkpoint is acceptable only
when its retained artifact has been inspected against the criteria below.

- Use EnMaaS model `rits/thinkingmachines/Inkling-2-Small` at
  `https://api.enmaas.devshift.net/v1`. Record the resolved model, endpoint,
  and policy from nonsecret local configuration. A different model or endpoint
  is a separate variant, not a rerun. No tier fallback.
- Record whether each approval is human or agent-attributed. Manual review by
  an agent is not human sign-off, and automatic review is not sign-off at all.
- The discovery profile is a single pinned revision. No candidate diff or
  differential outcome is supplied to Analyze or used as its answer key.

## Evaluator-Only Oracle

Freeze the evaluator rubric before any model call. Do not preselect or include a
target function, expected behavior, or candidate change in the discovery input.
After Analyze returns, have the reviewer derive a case-specific oracle from the
pinned source and test inventory, outside all model input. Store it under
Git-ignored `results/scenario-evaluation/<case>/oracle.json`; record its digest
and findings in the tracked report, not the raw run bundle.

Judge the discovered candidate on whether it: (1) describes real observable
application behavior, (2) cites supplied source that supports the behavior,
(3) accurately identifies an existing test gap or distinguishes itself from
existing tests, (4) proposes a focused, non-tautological assertion, and
(5) states material uncertainty or limitations. Accept any candidate meeting
the rubric; do not require a preselected method or regression. Reject
unsupported, redundant, or merely metadata-based claims. The objective and
context must not disclose a reviewer-selected answer because no such answer is
selected before the call.

## Scenario Matrix

| Case | Input | Independent success check |
| --- | --- | --- |
| Prescriptive CreditCheck | Keep the existing profile and objective unchanged. | Use retained passing evidence as workflow context only; it is not evidence of open-ended objective discovery. |
| Open-ended test-gap discovery | On the pinned single revision, ask Analyze to inspect the configured production source and unit tests, then identify one high-value behavior outside CreditCheck that is not adequately covered and could support a focused test. Do not name a function, behavior, expected assertion, or test. | Blindly review the returned candidate against the frozen rubric and pinned source/test inventory. If approved, continue that exact finding through Plan, Code, and single-revision execution. |

The existing Woodstox Inventory result covers supplemental context and
dependency metadata; it does not exercise this open-ended test-gap objective.

## Current Run Evidence

On 2026-12-09, scenario `application-test-gap` ran with EnMaaS
`rits/thinkingmachines/Inkling-2-Small` and profile
`profile-unit-online.json` v1.0.6 at commit
`83b6f931c08071133678284548ff19b13f6f8db0`.

- Analyze completed after receiving 77 files from the configured production
  and test roots. It selected the uncovered handling of an unrecognized
  statement transaction type. Source and test citations were verified against
  the pinned commit. Review approved the finding with a caveat: for a supplied
  type and amount, the current code imports/counts the entry; the Analyze
  summary's "possibly-zero" count wording is not accepted.
- Plan consumed the approved Analyze artifact and proposed a test asserting
  that an unrecognized type must not debit the balance. It also expected a
  base-fail/candidate-pass result despite the single-revision profile. Because
  the repository does not specify the intended handling and no candidate is
  configured, this is not an established oracle. Review rejected the Plan;
  Code and test execution were not reached.
- Review decisions were recorded as reviewer `tstetson`, role `developer`,
  authorization reference `FLPATH-5183`. The run was rejected at revision 8.
- Raw evidence is retained under
  `results/application-test-gap/1796838302778/` for run
  `testgen-run-9af76b9db5a35780d0be309e5a6fbf9d`. The run's baseline package
  operation succeeded. Analyze and Plan each completed with one HTTP 200 model
  response; there was no Code-phase request and no generated test execution.
- Two earlier pre-run failures are retained separately:
  `results/application-test-gap/1796837892057/` records reviewer configuration
  rejected at startup; `results/application-test-gap/1796838067653/` records
  HTTP 400 admission before run creation due the unsupported optional
  `driver_type` field. Neither made a model call. The objective now omits that
  field to match the current Go admission subset.

This evidence supports a bounded Analyze discovery and confirms that the
approved Analyze artifact reached Plan. It does not establish downstream Code
or execution continuity for the discovered finding, nor does it confirm that
the unknown-type behavior is a defect.

## Implementation Sequence

1. **Freeze inputs and evaluator criteria.** Define bounded objectives using
   the existing admission envelope. For discovery, start with: "Review the
   application's production source and unit tests. Identify one high-value
   behavior outside the CreditCheck feature that is not adequately covered and
   could support a focused test. Select it from repository evidence; do not
   assume a target function or test name. Cite the source and relevant test
   evidence, and state any uncertainty."
   Freeze the rubric before the call; derive the case-specific oracle only
   after Analyze, from its pinned source and test inventory. Record exact input
   bytes and digests, profile and source pins, model and policy, and planned
   request/attempt budgets. Do not add a function-specific expected result as
   hidden context or acceptance text.
2. **Register the scenario inputs.** Add only the new objective documents and
   selector entries. Reuse the existing single-subject profile, review API, and
   verifier. Keep the objective within the current Go admission subset; in
   particular, omit optional `driver_type` because the live admission DTO
   rejects unknown fields even though the canonical schema defines it. Do not
   add scenario-specific logic.
3. **Review Analyze before approval.** Use manual checkpoints. From the retained
   Analyze task and result, confirm the exact files/revisions supplied and
   actual discovered-file inventory. Credit findings only when the citations
   support observable behavior and the test inventory supports the claimed gap.
   Separate facts from predictions; unsupported claims, restatements, metadata,
   and already-covered behavior do not pass. Do not require any particular
   function, gap, or candidate change.
4. **Score discovery explicitly.** Classify the result as **supported and
   actionable**, **supported but incomplete/low-value**, **unsupported**,
   **redundant**, or **none** using the frozen rubric. Record why the chosen
   behavior is valuable and what existing test evidence was checked. This is a
   source-grounded quality judgment, not exact-match grading against a hidden
   target method.
5. **Check the Analyze-to-Plan handoff independently.** Confirm Plan's task
   references the exact approved Analyze artifact. Then assess whether Plan
   actually uses the reviewed, source-supported finding, not merely whether an
   artifact reference is present. Record the representation that crosses the
   boundary (structured fields, free text, or both) and whether it was
   sufficient for Plan to proceed. Do not make a structured objective
   candidate a success criterion unless the current contract promises one; the
   Analyze protocol exposes `summary`, `facts`, `gaps`, and `limitations`. An
   artifact link proves technical handoff, not semantic continuity.
6. **Continue reviewed work through the existing downstream stages.** If the
   discovered candidate is approved, pass the exact Analyze artifact and
   approved finding into Plan, then review Code and run the test on the pinned
   single revision. This case is not a differential claim: verify the test
   exercises the discovered behavior, has meaningful assertions, passes, and
   preserves the existing baseline. If a gate rejects the finding, retain that
   result; do not inject a different target to force downstream success.

## Per-Case Reporting

For each case, report these separately and mark any not reached:

| Stage | Evidence |
| --- | --- |
| Provider response | HTTP status/timing, model route, schema acceptance, provider failure |
| Analyze discovery | Supported/actionable, incomplete, unsupported, redundant, or none; citations and stated gaps |
| Objective handoff | Exact artifact reference carried forward; structured candidate present or absent |
| Plan review | Approved plan and expected outcomes, or rejection reason |
| Code review | Generated files inspected, assertion-quality findings |
| Execution | Focused and final single-revision outcomes, artifacts verified |

Keep raw evidence under Git-ignored `results/<scenario>/<start-epoch-ms>/`.
Put the tracked findings summary in a documentation file or the Jira issue,
without credentials, provider payloads, or unreviewed generated content.

## Verification and Reporting

- Before live runs, validate objectives against the schema and run the affected
  model-free scenario-selection and verifier tests. Use the
  [standalone demo runbook](../../deploy/development-harness/README.md#standalone-atg-demo-with-admission)
  for this single-revision live-model lane. Record endpoint, model policy,
  request budget, worker image IDs, and reviewer attribution. This run does not
  establish a base/candidate differential or canonical quality decision.
- Keep the first outcome for every case, including provider failures, review
  rejection, and `outcome_unknown`. Do not retry to obtain a greener result;
  respect provider backoff. A changed model, objective, context, profile, or
  policy is a new variant, not an unchanged rerun.
- Retain run IDs, source and input pins, review records, and evidence references
  together. Remove temporary credentials before retaining evidence and follow
  the cleanup procedure in the runbook.

Out of scope: implementing objective selection or a new lifecycle contract,
changing TSSC integration, adding VPE/VEX inputs or a second target, generating
higher-level tests, and building the general model assessment harness
([FLPATH-5191](https://redhat.atlassian.net/browse/FLPATH-5191)). Track any
confirmed capability gap separately with the evidence that exposed it.

## General Analyze Follow-up

The original run above remains baseline evidence, not a pass for general
discovery. On newly dispatched tasks the pinned profile supplies comparison
mode. Analyze reports `actionable`, `none_found`, `incomplete`, or
`needs_evidence` separately from whether the worker completed its request.
`none_found` is scoped to the supplied inventory, not proof of no gaps in the
repository. Non-actionable reports retain their findings and can be reviewed;
approval acknowledges the report but ends the run as blocked with an
inconclusive generation outcome, without Plan or Code dispatch. Single-revision
Plans cannot declare a candidate outcome.
Paired tasks also receive the revised Analyze prompt and must report a typed
outcome; non-actionable results stop before Plan in both lanes. The paired Plan
mapping still requires base and candidate outcomes for mapped scenarios, without
single-revision finding binding. The standalone result schema cannot enforce the
candidate requirement without task context; the worker and controller enforce it.
Read old artifacts with their historical shape; finish in-flight runs on their
original worker/controller versions before deploying the changed task shape.

The first typed Analyze-only smoke used the retained broad objective and pinned
file inventory, with `single_revision` added to the task and one EnMaaS Inkling
request permitted. Probe `phase-probe-73973a48ec06b6e0540a15de` received HTTP 200
but finished `inconclusive` (`invalid_citation`): two citation ranges were
outside the supplied file bounds. The worker published no usable Analyze report.
The first result is retained in `results/phase-probes/flpath-5183-typed-inkling-first/`;
no retry, Plan, Code, or execution was performed. This is live evidence of the
citation guard, not a pass for the typed Analyze smoke.

The line-anchor variant prefixes supplied Analyze source lines with their exact
1-based numbers without changing the retained source or citation validation.
The rendered context used 233,049 of 262,144 bytes. Probe
`phase-probe-07c20eac346fe74eb50322f5` used the same broad objective, source
inventory, and one Inkling request. It received HTTP 200 but still finished
`inconclusive` (`invalid_citation`): its only rejected citation named a path
not in the supplied context. Retained evidence is under
`results/phase-probes/flpath-5183-typed-inkling-line-anchors/`. No retry or
downstream phase ran. The line-anchor variant does not establish a smoke pass.

The file-ID variant keeps numbered source lines and constrains model citations
to worker-assigned IDs in the supplied inventory. Before publishing evidence,
the worker resolves those IDs to exact paths and validates the original line
ranges. Probe `phase-probe-a23f3e0dc500ab6a487d400d` completed after one HTTP 200
response and returned `needs_evidence`: it reported a statement-import coverage
gap and did not infer intended import behavior from interactive transaction
rules. The artifact passed structural citation checks, which do not attest that
every claim is correct. Retained evidence is under
`results/phase-probes/flpath-5183-typed-inkling-file-ids/`. This is a typed
Analyze protocol smoke pass, not approval, controller-gate execution, or
evidence of general discovery performance.

New single-revision tasks now opt into finding binding. An actionable Analyze
artifact carries one selected finding with an artifact-local ID, an observable
behavior, and 1-based references into its cited facts. Expected behavior has
separate fact references and an attributable basis, or is explicitly unresolved
with no invented oracle. An
Analyze approval already binds the entire immutable artifact, so it also binds
that one finding; do not introduce a second approval record or pass the review
rationale as model authority. Plan must reference that finding and account for
its expected-behavior evidence by copying the expected behavior verbatim into
each scenario oracle. Identity and evidence references are validated before
Plan review; review still judges whether the citations support the claim and
the scenarios actually test it. A report with unresolved intent remains reviewable but cannot authorize
Code. A characterization test is not a substitute unless its scope is explicitly
approved as such. The prescriptive paired path still uses its reviewed supplied
objective and pinned comparison; it is not subject to finding binding. Finish
in-flight runs on their original worker/controller versions before rollout.

Evaluate broad prompts against frozen, held-out findings separately
from grading the usefulness of novel findings. Only that independent assessment
can record a miss. Retain first outcomes and require a fresh unsteered
Code/Execute run on a supported profile, plus the prescriptive CreditCheck paired
control and TSSC adapter checks. Local component checks do not prove hosted TSSC
issue, artifact, or revalidation linkage.

### TSSC Unit Input Smoke

The local `tssc-unit-coverage` scenario uses the default shape of the TSSC unit
task: a pinned checkout, broad coverage guidance, deterministic offline tests,
and new test files only. It does not name a feature or function. This is not a
hosted PipelineRun.

Inkling run `testgen-run-aabd8ccaf95bbcedeed84161bfa06b64` returned an actionable
finding with one Analyze request. The pinned source and test inventory support
the `AccountService.findByCustomerId` coverage gap. However, its bound expected
behavior directed Plan to add tests to the existing `AccountServiceTest`, which
the objective prohibits. The reviewer rejected the artifact at revision 6.
Plan, Code, generated-test execution, and publication were not reached. The
first result is retained in `results/tssc-unit-coverage/1796844880941/`.

This validates broad input and review stopping an out-of-scope proposal. It does
not validate automatic scope enforcement or successful downstream continuity.
The next change should keep the finding's expected behavior about the application
and leave test file placement to Plan, where new-file-only policy can be checked
against the pinned source inventory before Code.

The subsequent `tssc-unit-additive` variant states the invariant directly:
add coverage without changing production code or existing test behavior or
assertions. Analyze reserves the expected-behavior field for observable
application behavior; Plan chooses placement. The current worker still cannot
overwrite existing paths, so this variant does not enable edits to existing
test files.

Run `testgen-run-d8765a57507708bc56d7a40f663d48d9` reached Analyze review with an
actionable finding for the missing-customer branch of
`AccountService.findByCustomerId` after one Inkling request. Its oracle described
service behavior instead of prescribing an edit. The operator approved moving
to Plan, but the verifier's local review window expired before the decision
could be recorded. The retained checkpoint is still `waiting_review` at
revision 5; Plan, Code, and execution were not reached. Evidence is retained
under `results/tssc-unit-additive/1796845563676/`.

A fresh run of the same additive scenario,
`testgen-run-e1fa9593763e41a6bf2458d1fc2ede3e`, completed at revision 14 with
Analyze, Plan, and Code approvals recorded as `kilo-agent` (not human sign-off).
Analyze discovered partial-update coverage gaps in `CustomerService.update`
without a named target. Plan preserved the reviewed finding and oracle, and
Code added three offline unit tests in one new file. Baseline verification
passed 7 tests, focused verification passed all 3 new tests, and final
verification passed all 10. The verifier checked 28 artifacts and finalized a
local patch. Evidence is under `results/tssc-unit-additive/1796847042822/`.
The first Analyze and Plan operations returned `invalid_citation` and
`duplicate_test_path`, respectively. Controller-authorized protocol retries
recovered both within generation attempt 1; this was not a first-response pass.
This demonstrates one local end-to-end unsteered handoff. It does not establish
general discovery performance, hosted TSSC compatibility, a paired differential,
or signed attestation.

### Held-Out Evaluation Protocol

Run discovery separately from the end-to-end control. Freeze each case before
any model call: repository and commit, profile and objective digests, exact
source/test inventory and any omissions, image and prompt version, model route,
budget, and scoring rubric. Define cases using the existing pinned app,
bounded source/test inventories, or model-free fixtures, depending on what
each case needs to prove. Include an actionable known gap, a scope with
independently checked adequate coverage, and a scope missing the evidence
needed to judge a candidate. For live cases use broad, untargeted unit-coverage
requests; record any paraphrase as a named variant, not a retry. Case diversity
within this scope is not evidence of cross-repository generality.

For the positive case, freeze at least one expected finding, source and test
evidence, and why it is discoverable in the exact supplied inventory. Keep the
answer key out of all model-visible tasks, context, and review feedback. Since
Analyze selects one finding, a valid alternative is useful but does not satisfy
the held-out target. Never interpret one missed target as proof the model found
no useful gap.

Record three separate results per case:

| Dimension | Scoring |
| --- | --- |
| First response | Accepted typed result, protocol rejection (with diagnostic), provider failure, or unavailable evidence. Record recovery separately; it cannot overwrite the first result. |
| Held-out target | `found` if the selected, cited finding matches the frozen target; `missed` if an evaluable report does not select it; `not_evaluable` if the target was not demonstrably visible or no usable report was returned. Use `not_applicable` when there is no target. |
| Usefulness | Supported actionable finding (including valid alternatives), correct scoped abstention, unsupported/incorrect assertion, or not evaluable. Verify the citations' meaning, not only their bounds. |

An Analyze phase probe can replay a digest-bound task from an eligible retained
run. Select its operation explicitly when the bundle contains retries, and use
`--single-request` to cap the replay at one provider request. It retains the
original task reference and records the original and effective request limits;
it does not run controller gates or execute tests. Validate the task before
calling the model and reject it if it contains the answer key or a named target.
The successful additive run above is a development baseline, not a held-out
case. Before starting the matrix, freeze the case inventories and independently
verified expected results. No new repository is required. Report model-free
fixtures separately from live model results; one is not evidence for the other.

Report raw counts and the denominator for each dimension. Keep the first outcome
for every case, including unusable outputs.

### TSSC Producer Boundary Check

The focused compatibility check uses the existing model-free controller
fixture, not a second repository or live model. The TSSC unit pipeline gates
both test rerun and PR creation on the generation task's string `TESTS_ADDED`
and reads the tests from its shared workspace. The focused test checks the
controller's serialized task and pipeline results: a passing patch-only run
reports the test-file count, pinned source identity, and verifiable patch and
evidence references. The test applies the digest-checked patch to a disposable
fixture and verifies that it adds exactly the approved file while leaving
production code and existing tests intact. The compatibility results report
`"0"` until successful completion, including after rejection, a non-actionable
Analyze report, or final verification failure. A failed run may retain a
provisional candidate for diagnosis without publishing a result artifact.
The patch-only path does not create a PR itself. This ticket's compatibility
scope ends at ATG's producer output. Applying the patch in Tekton, hosted
issue/MR linkage, hosted revalidation, and swapping in a different demo app are
out of scope. The unchanged CreditCheck differential is a separate regression
control.

The local artifact-input smoke `testgen-run-e41d7decb3950694cac00229b682a669`
reused the retained approved `CustomerServicePartialUpdateTest` artifact on the
same pinned app. The current controller completed with 7 baseline, 3 focused,
and 10 final tests passing. The verifier checked 23 artifacts, and the terminal
API reported `TESTS_ADDED="1"`, `ATTEMPTS="0"`, and an empty `PR_URL`. The
result manifest resolved to the same verified patch digest as the original
reviewed run. Evidence is retained under
`results/tssc-producer-smoke-1796850973335/`. No model generation or hosted
integration ran in this smoke.
