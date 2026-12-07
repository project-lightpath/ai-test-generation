# FLPATH-5173: Go Control Migration and Reference Retirement

Status: functional retirement audit in progress. Journal reconstruction, expiry recovery, contract-tooling decoupling, Python archive, Analyze review, and in-run Plan feedback are implemented. The supported staged Go flow has live Java/JUnit evidence, and an opt-in non-VPE local admission slice is covered by model-free HTTP and PostgreSQL tests. The audit ports Python-first design behavior into the existing Go lifecycle, not its development routes. Broader admission parity, phase-artifact normalization, and run-state integration remain open. Baseline: `3595f73` (FLPATH-5049).

## Goal

Complete the migration of design-required control behavior to Go before retiring
the Python reference, and make the staged generation service, execution task
ledger, and quality decisions conform to one logical lifecycle authority. The
Python routes and local persistence are reference/development test surfaces;
their route layout is not itself a production requirement. Preserve canonical
contract and lifecycle semantics where required by the design, and implement
them through the existing control lifecycle rather than parallel authorities.
The canonical request admission mapping and trusted requester/tenant identity
remain explicit boundaries, not Go capabilities to assume. The controller may
delegate model calls, repository analysis, materialization, and execution to
workers or adapters; delegation does not move lifecycle authority. Keep the
active Python generation worker, pinned SDK tests, smoke clients, contract
tooling, and useful fixtures. Do not split Git repositories, change public
contract identities, or add a separate orchestration layer; close parity gaps
inside the existing controller and run authority.

## Retirement Rule

For each candidate, record its callers, the design behavior it covers, and the
replacement test or explicit retention decision. A Python route is not a
production requirement solely because it made a reference behavior easy to test.
A similarly named Go test is not sufficient if it exercises a different
contract or trust boundary. Move useful portable fixtures to their owning lane;
remove tests of private reference mechanics only after verifying they do not
carry unique design coverage.

## Ticket Cutover

The commit history shows the implementation boundary more clearly than the
eventual language boundary:

| Ticket | First implementation | Retirement implication |
| --- | --- | --- |
| FLPATH-5043 | Contracts and durable run state in Python | Compare the canonical state/event semantics with Go projections; do not equate Python SQLite or HTTP mechanics with the production store/API. |
| FLPATH-5044 through FLPATH-5047 | Python-first admission, Analyze, Plan/review, and bounded Code generation | These are the primary functional-parity audit. Port design-required behavior into the existing Go controller lifecycle. |
| FLPATH-5048 | Go execution runtime, task/attempt ledger, provider boundary, and differential execution | These capabilities were added after the reference and are not expected to exist in Python. Keep them in Go; reconcile their run-state transitions with the canonical lifecycle. |
| FLPATH-5049 | Go quality evaluator, provenance-bound decisions, and quality API | This is also Go-only. Python generation gates are not a substitute for the differential quality evaluator; do not port the evaluator back to Python. |

This inventory uses the repository's FLPATH ticket history. The exact one-to-one
mapping of every ticket to a TG number is not asserted here.

## Dependency Inventory

| Area | Disposition and prerequisite |
| --- | --- |
| `src/atg/` and root `atg-reference` distribution | Archived the reference package and reference-only test subset in `ai-test-generation-research/archive/python-reference/` at research commit `be9d866` (source commit `2990b16`). Remaining direct consumers include the root wheel/import CI step, reference-only test suites, and Python/SQLite CLI documentation. Keep the implementation copy, wheel, entry point, and remaining tests until Analyze parity and all retained consumers are covered. |
| `contracts/` and `scripts/{validate_contracts,publish_schemas}.py` | Keep. Contract validation/publication now install `requirements-contracts.txt` independently of `atg-reference`, including RFC 3339 format checking. The isolated wheel-build/install check remains explicit compatibility coverage until the reference package is retired. |
| Contract tests | Cross-document ID, digest, and artifact-closure checks are in standalone `scripts/contract_integrity.py`, invoked by `scripts/validate_contracts.py`; focused tests no longer import `atg`. The duplicate `src/atg/domain/contract_integrity.py` module and package re-export are retired, and reference Analyze tests exercise the standalone checker. Preserve sibling `$ref`, fragments, and invalid timestamps. Replace Python `RunState`/`RunEvent` serialization coverage with wire fixtures or an equivalent Go producer check. |
| Worker and smoke clients | Keep `services/generation-worker/`, its pinned-SDK lane, `scripts/validate_local_execution.py`, `scripts/validate_local_quality.py`, and their tests. CI explicitly runs both smoke-client suites without `PYTHONPATH=src` before the reference wheel check. |
| Reference-only tests and independent experiments | Inventory `tests/unit/`, reference component tests, and `tests/replay/test_generation_replay.py` for unique assertions before removing them with their runtime. Keep independent harness experiments and their replay tests, remove obsolete `PYTHONPATH=src` from their documented commands, and include `experiments/**` in replay CI triggers. |
| Documentation and deploy | Retire instructions for the Python/SQLite service and profile-candidate simulator only when the remaining supported workflows are documented. The Go orchestration simulator is not an equivalent profile-candidate evaluator. |

## Go Porting Map

The Go service covers the supported staged Java/JUnit flow. It is not a drop-in
replacement for every reference endpoint or state transition.

| Capability and Python source | Existing Go behavior | Go work and acceptance evidence |
| --- | --- | --- |
| **Port: request admission and capability readiness** (`application/{readiness,admission}.py`, FLPATH-5044) | Go startup/readiness checks validate configured dependencies. The opt-in local Go slice binds a non-VPE submission, canonical objective, pinned repository/profile, and configured bearer principal into `atg.request`. It commits the admission result and any blocked terminal at revision one in the existing journal. | HTTP tests cover spoofed identity, admitted/blocked intake, and replay. PostgreSQL tests cover restart, zero claims or downstream operations for a denied run, and replay after an admitted run advances. Keep the Python reference until remaining readiness/capability parity, failure-register behavior, and any other unique acceptance coverage is replaced or explicitly retained. Production principal and policy adapters remain separate. |
| **Port: Analyze and review** (`application/analysis.py`, FLPATH-5045) | Go runs Analyze as a durable model phase and persists a distinct review checkpoint bound to its immutable worker stage-result artifact, attempt, run revision, and expiry. Plan waits for attributed approval; restart reuses the completed Analyze operation. Go does not yet produce the canonical `atg.analysis` manifest/evidence/provenance bundle. | Python tests cover admitted-input binding, bounded evidence, blocked/inconclusive outcomes, exact replay, and the analysis bundle/checkpoint. Go tests cover no Plan before approval, exact binding, expiry, rejection, and restart reuse. Map request/objective/source identity before normalizing to `analysis.schema.json`; do not synthesize missing upstream identity or VPE/VEX fields. |
| **Port: Plan and review** (`application/planning.py`, FLPATH-5046) | Go runs Plan after approved Analyze and binds the Plan review to its exact worker stage-result artifact/checkpoint. The quality adapter later stores a projected `atg.plan` artifact, but it is not the artifact reviewed at the staged Plan checkpoint. | Python requires the approved Analyze artifact/checkpoint and creates a Plan review checkpoint. Keep one run authority; map objective dispositions/provenance and decide how the staged artifact becomes the canonical `plan.schema.json` record. The separate Python `/plans` path is not a production API requirement. |
| **Extend: Plan feedback and rework** (`application/feedback.py`, `domain/run_state.py`, FLPATH-5046) | Go accepts `return_to_plan` through the existing run-review API while still in generation. The journal binds feedback to the approved Plan revision, artifact, checkpoint, actor, and expected run revision; it retains the predecessor, increments Plan revision, and requires fresh Plan approval before Code. Feedback is rejected after Execute begins because candidate invalidation is not modeled. | Python feedback is accepted only against an approved Plan and creates a superseding draft/checkpoint. Go ports that behavior into the existing run journal and operation keys, but the current reviewed Plan is a worker stage result rather than a persisted canonical `atg.plan`. Generic return targets and post-execution returns remain separate state-model work, not standalone Plan APIs. |
| **Port: Code generation and handoff** (`application/generation.py`, FLPATH-5047) | Go has bounded stage protocol retries, retained Analyze/Plan/Code operations, approved path/artifact checks, independent test inventory, and materialization handoff. | Compare the Python bounded repair, provenance, path allowlist, and exact artifact/handoff invariants against Go tests. Python generation itself does not execute the candidate; Go's later execution worker remains the execution authority. |
| **Conform: canonical run-state projection** (`domain/run_state.py`, FLPATH-5043) | Go `testgenflow.Run` is its own persisted projection with `waiting_review`; execution-pair/task and quality records are separately durable. The Go structures do not yet project the full canonical `atg.run_state` and `atg.run_event` lifecycle through one run authority. | Map or evolve the existing controller projection to cover canonical statuses/events with payload-digest replay, expected-revision checks, checkpoint supersession/expiry, and atomic event/snapshot updates. Keep the execution task ledger as child work state; it must not become a second run-transition writer. |
| **Conform: reviewer outcomes** (`run-event.schema.json`, FLPATH-5043/5046) | The staged review endpoint accepts `approve` and `reject`. Canonical review decisions also distinguish `blocked` and `stated_gap`; worker/run outcomes with those names do not substitute for attributed reviewer decisions. | Preserve the designed decision vocabulary in the same checkpoint/event authority. Do not infer reviewer decisions from worker status or missing evidence. |
| **Extend: journal integrity and durable recovery** (`adapters/persistence/sqlite_run_state.py`, FLPATH-5043) | PostgreSQL now has a controller-owned `RebuildTestGenerationRun` read that verifies event digests/revisions, replays lifecycle events, and compares the result with the snapshot in a repeatable-read transaction. Unit and integration tests cover replay, restart, payload corruption, and snapshot divergence. No generic event writer or public raw-payload route was added. | Keep reconstruction bound to the controller/store boundary. Expand event coverage only when required; do not expose a generic client event writer, port SQLite, or equate reopening a snapshot with reconstruction. |
| **Preserve: execution and quality** (FLPATH-5048/5049) | Go owns the provider-backed task/attempt ledger, isolated execution, reconciliation, and provenance-bound quality evaluator. These are Go-only additions; Python has a non-dispatching profile simulator and generation validation gates, not execution or differential-quality services. | Retain these capabilities in Go. Keep explicit `blocked`, `inconclusive`, `not_reached`, and `stated_gap` outcomes. Integrate execution and quality decisions with canonical run state without making Python a second implementation. |
| **Integrate: execution and quality run-state gates** (`run-state.md`, FLPATH-5048/5049) | Go execution-pair/task state and quality decisions are durable, but do not currently create/advance canonical `execution_review` and `quality_review` checkpoints in the same run projection. Python defines the statuses/checkpoint kinds but has no trusted execution/quality workflow. | Add a single-writer bridge from accepted execution and quality decisions into the canonical run event/projection, with run-head revision checks. Do not treat separate durable pair/quality records as proof of run-state integration. |

### Single Lifecycle Authority

The staged generation service owns Analyze/Plan/Code operations and their
current review/recovery projection. The execution task ledger and quality
decisions are durable Go capabilities but are not yet projected through the
canonical run-state checkpoints. Do not add a second admission or Plan revision
journal merely to mirror Python HTTP test routes. Canonical admission is a
pre-work boundary. The opt-in local mode maps the authenticated bearer to a
configured service principal, not a production tenant authority. Do not trust
request-body `requested_by`, `tenant_id`, or `authorization_ref`, and do not
invent the upstream VPE/VEX schema.

The local Go demo already accepts a reviewed objective for an operator-selected,
immutable application profile, with optional untrusted scenario context such as
a canned CVE reference. This is profile-bound development intake, not canonical
admission or VPE policy evaluation. VPE/VEX is one source integration; FLPATH-5017
does not block driver-neutral admission, artifact normalization, or run-state work.
The separately configured admission mode proves the canonical binding with a
non-VPE fixture at the same run boundary. Do not invent a VPE identity or infer
policy or applicability from a CVE reference.

Before SSC/Tekton or any other demo integration, pass the
[standalone local ATG demo](../../deploy/development-harness/README.md#standalone-atg-demo-with-admission)
with the existing target and reviewed scenario. A fresh run must exercise
admission, Analyze, Plan, Code, and Execute through Go with a real, explicitly
approved model call and retained evidence. Keep the denied path model-free.
The active Python generation worker is not the reference controller being
retired. The demo does not replace the per-capability retirement checks below.

On 2026-12-07 the standalone Go service completed the existing Spring Boot
CreditCheck differential scenario with EnMaaS DeepSeek. Run
`testgen-run-27cc65760caf35a213065a6383afa4f6` retained non-VPE admission and
attributed automatic Analyze, Plan, and Code approvals. Baseline passed all
seven tests on the base. The same generated test failed by assertion on base
and passed on candidate; final verification ran eight tests on each subject.
The smoke client verified 39 digest-bound artifacts on read-only observation
after correcting its baseline receipt check. No SSC/Tekton integration, human
review, or canonical quality decision is claimed by this run.

A fresh follow-up from the root README's instructions passed on its first
submission as `testgen-run-c1f45476599abcd434a841725ec80cad`. The documented
command verified the same differential outcomes and 39 digest-bound artifacts
without changing the profile, objective, or verifier for the follow-up.

Plan feedback now revises the existing run through its event/revision/checkpoint
authority during generation. It binds to the reviewed Plan artifact and creates
a fresh review for the successor; it does not create a parallel Plan lifecycle
or event sequence. Returns to other phases and feedback after execution begins
remain unsupported. Standalone Analyze/Plan routes are not implied by the Python
reference's test harness.

Map the old HTTP routes and consumers to the Go surface before choosing endpoint
names. Preserve supported observable semantics and versioned documents; do not
assume the development server's exact routes or caller-provided trust assertions
must be reproduced. Confirm requirements against the original ticket acceptance
criteria; a missing Go implementation is not evidence that a capability is
obsolete. Any decision to drop a previously documented behavior needs explicit
scope agreement and a documentation update. Keep upstream VPE/VEX integration
out of this migration.

## Research Archive and Cutover

The archive is at `ai-test-generation-research/archive/python-reference/` in
local research commit `be9d866`. It is a historical snapshot, not a supported
service, active implementation, or Go dependency. Confirm the archive commit is
available from the research repository before removing the reference here.

1. Select and record the exact source commit and an inventory of copied paths.
   Preserve the reference source, packaging, reference-only tests, simulator,
   and the tracked fixtures and historical contract assets required for its
   model-free tests. Keep those schema copies frozen to the source commit.
   The implementation repository remains authoritative for live contracts and
   publishing. Do not move the active worker, smoke clients, or shared tooling.
2. Include provenance, applicable license and notices, dependency and local test
   instructions, and known baseline failures. Use only reviewed, tracked source
   inputs; exclude credentials, local databases, virtual environments, run
   artifacts, and non-public data. Do not add a deployment target or a root CI
   dependency in the research repository.
3. Verify the archive installs and runs its documented model-free reference
   checks from a clean checkout without access to the implementation checkout.
   Record the archive commit and any baseline failures; a runnable archive is
   not proof of Go parity.
4. Remove each superseded unit from the implementation repo only after its
   required Go behavior passes acceptance tests, retained consumers are rewired,
   and the archive is available at a durable commit in the research repository.
   Record the archive link in the implementation repo. If the archive or a
   required Go port is not ready, keep the affected reference files in place.

## Implementation Order

1. Establish a baseline on the current branch. Record known failures and skips
   by lane rather than treating the full reference suite as the only gate.
2. Isolate retained consumers from retired imports and packaging. Add an
   independent install path for retained tooling if needed, without requiring
   the broader contract release work in FLPATH-5176 to close.
3. Keep the existing staged Go lifecycle as the sole run authority. In parallel,
   map required canonical admission and feedback semantics to that authority;
   do not port reference route topology or add parallel event stores. Resolve
   remaining readiness and admission checks beyond the proven non-VPE local
   slice. Consume the published VPE/VEX contract separately.
   Reuse the existing Go generation, execution, and quality paths; coordinate
   shared gate changes with FLPATH-5175.
4. Prepare the research archive in parallel from the recorded source revision.
   After its verification and each unit's Go parity and caller checks, remove
   the archived implementation, private tests, CLI/build entry points, and
   obsolete CI paths together. Update agent guidance, runbooks, packaging, and
   CI. Keep contract publishing functional throughout.
5. Verify from a clean environment that no retained command depends on a cached
   editable install or a removed Python service. Report what was retained, what
   was replaced, and which consumers still block removal. The exit condition
   is no supported control-service flow requiring the Python runtime, not an
   absence of Python from the repository.

## Verification

Use the [local runbook](../../deploy/development-harness/README.md#choose-a-test-lane)
to select lanes. Run contract validation plus contract consumers, model-free Go
checks with race detection, disposable PostgreSQL integration, generation-worker
tests with the pinned SDK and zero SDK skips, and the standalone smoke-client
tests. Verify independently that retained Python tooling works without installing
an `atg-reference` runtime package. Repeat a real OCI lane if worker packaging,
profiles, or runtime composition changes. Live model and canonical quality smoke
are separate lanes: run only when warranted and explicitly authorized, and do not
count fixture replay as live evidence.
