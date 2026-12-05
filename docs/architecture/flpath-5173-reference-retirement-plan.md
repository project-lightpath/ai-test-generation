# FLPATH-5173: Go Control Migration and Reference Retirement

Status: implementation in progress; journal reconstruction, expiry recovery, the Python archive, the trusted admission boundary, and the independent canonical Plan/Feedback API and store are complete. Standalone Analyze and source retirement remain open. Baseline: `3595f73` (FLPATH-5049).

## Goal

Complete the migration of control-service behavior to Go before retiring the
Python reference. Go owns lifecycle state, reviews, authorized retries,
authoritative evidence acceptance, and canonical quality for supported flows.
The canonical request admission mapping and trusted requester/tenant identity
remain explicit boundaries, not Go capabilities to assume. The controller may
delegate model calls, repository analysis, materialization, and execution to
workers or adapters; delegation does not move lifecycle authority. Keep the
active Python generation worker, pinned SDK tests, smoke
clients, contract tooling, and useful fixtures. Do not split Git repositories,
change public contract identities, or add new orchestration in this ticket.

## Retirement Rule

For each candidate, record its callers, the observable behavior it covers, and
the replacement test or explicit retention decision. A similarly named Go test
is not sufficient if it exercises a different contract or trust boundary. Move
useful portable fixtures to their owning lane; remove tests of private reference
mechanics only after verifying they do not carry unique behavior coverage.

## Dependency Inventory

| Area | Disposition and prerequisite |
| --- | --- |
| `src/atg/` and root `atg-reference` distribution | Archived the reference package and reference-only test subset in `ai-test-generation-research/archive/python-reference/` at research commit `be9d866` (source commit `2990b16`). Remaining direct consumers include the root wheel/import CI step, reference-only test suites, and Python/SQLite CLI documentation. Keep the implementation copy, wheel, entry point, and remaining tests until Analyze parity and all retained consumers are covered. |
| `contracts/` and `scripts/{validate_contracts,publish_schemas}.py` | Keep. Contract validation/publication now install `requirements-contracts.txt` independently of `atg-reference`, including RFC 3339 format checking. The isolated wheel-build/install check remains explicit compatibility coverage until the reference package is retired. |
| Contract tests | Cross-document ID, digest, and artifact-closure checks are in standalone `scripts/contract_integrity.py`, invoked by `scripts/validate_contracts.py`; focused tests no longer import `atg`. The duplicate `src/atg/domain/contract_integrity.py` module and package re-export are retired, and reference Analyze tests exercise the standalone checker. Preserve sibling `$ref`, fragments, and invalid timestamps. Replace Python `RunState`/`RunEvent` serialization coverage with wire fixtures or an equivalent Go producer check. |
| Worker and smoke clients | Keep `services/generation-worker/`, its pinned-SDK lane, `scripts/validate_local_execution.py`, `scripts/validate_local_quality.py`, and their tests. Ensure CI explicitly discovers the root-level quality client tests. |
| Reference-only tests and independent experiments | Inventory `tests/unit/`, reference component tests, and `tests/replay/test_generation_replay.py` for unique assertions before removing them with their runtime. Keep independent harness experiments and their replay tests, remove obsolete `PYTHONPATH=src` from their documented commands, and include `experiments/**` in replay CI triggers. |
| Documentation and deploy | Retire instructions for the Python/SQLite service and profile-candidate simulator only when the remaining supported workflows are documented. The Go orchestration simulator is not an equivalent profile-candidate evaluator. |

## Go Porting Map

The Go service covers the supported staged Java/JUnit flow. It is not a drop-in
replacement for every reference endpoint or state transition.

| Capability and Python source | Existing Go behavior | Go work and acceptance evidence |
| --- | --- | --- |
| **Port: request admission and capability readiness** (`application/{readiness,admission}.py`, FLPATH-5044) | Go startup/readiness checks validate configured dependencies and execution request creation queues work. The separate canonical admission API persists tenant-scoped, revisioned outcomes with trusted identity and source-authority checks; it is non-dispatching and does not create a claimable generation run. | Keep admission separate from process health and local execution dispatch until source mapping is authoritative and a claim-side fence exists. Preserve identity mismatch, unavailable required checks, blocked readback, concurrent same-key replay, and changed-payload conflict coverage. |
| **Port: standalone Analyze and review** (`application/analysis.py`, FLPATH-5045) | Go runs Analyze inside the staged generation flow and feeds its retained output to Plan. Go supports Plan and Code reviews; it has no Analyze-only request, separately reviewable Analyze result, or canonical `atg.analysis` bundle. | Support Analyze-only requests and reviewable Analyze results. Bind repository context, capability limits, objective candidates, citations, and explicit gaps to immutable inputs. Keep the checkpoint and approval in Go. Test exact replay without rescanning, missing or conflicting evidence, unsupported capabilities, and no checkpoint or downstream dispatch when Analyze is not reviewable. |
| **Port: feedback-driven Plan revision and review recovery** (`application/planning.py`, `domain/run_state.py`, FLPATH-5046) | Go binds exact, unexpired Plan and Code approvals. Failed-execution repair creates fresh phase keys and requires fresh reviews; unknown completed Plan reconciliation recovers a Plan checkpoint without model resubmission. Expired checkpoints now have a durable event that returns the run to the claimable stage. The independent canonical planning component persists tenant-scoped `atg.plan` records, provenance, attributed review decisions, and feedback-bound supersession behind an injected approved-analysis authority; it is not connected to local generation dispatch. | Preserve the standalone PostgreSQL/API flow and its replay, concurrency, and contract checks. Feedback remains narrow: persist human feedback, supersede the predecessor Plan/checkpoint, and create a content-preserving draft successor with a fresh review checkpoint. Planner reinterpretation and dispatcher integration remain separate work. Coordinate automatic Code-to-Plan recovery with FLPATH-5180; do not create a second retry authority. |
| **Extend: staged results and generation handoff** (`application/generation.py`, reference `/analyses`, `/plans`, `/feedback`, `/checkpoints`, and `/generations`, FLPATH-5047) | Go retains phase tasks/results, binds Code approval to independently reviewed IDs and the artifact, and publishes the test patch. | Reuse the existing generation path, not a parallel implementation. Provide equivalent authorized result, checkpoint, and feedback readback and stable artifact references for supported workflows. Carry forward cross-document integrity checks at the applicable trust boundaries; test stale Plan binding, accepted patch provenance, and explicit stated gaps. |
| **Extend: journal integrity and durable recovery** (`adapters/persistence/sqlite_run_state.py`, FLPATH-5043) | PostgreSQL now has a controller-owned `RebuildTestGenerationRun` read that verifies event digests/revisions, replays lifecycle events, and compares the result with the snapshot in a repeatable-read transaction. Unit and integration tests cover replay, restart, payload corruption, and snapshot divergence. No generic event writer or public raw-payload route was added. | Keep reconstruction bound to the controller/store boundary. Expand event coverage only when required; do not expose a generic client event writer, port SQLite, or equate reopening a snapshot with reconstruction. |
| **Preserve: execution, non-success outcomes, and quality** (FLPATH-5048/5049) | Go owns isolated execution, reconciliation, and canonical quality. Tests distinguish generation `blocked` and `inconclusive`, undispatched execution `not_reached`, and quality `stated_gap`. | Retain these distinctions at their respective boundaries. Map reference-only negative cases to Go tests or portable fixtures with FLPATH-5175; keep quality and execution separate and do not introduce new quality or retry orchestration in this migration. |

### Admission Boundary

The reference admission API accepts canonical `atg.request` documents, while
the current Go local-development API accepts a narrower request that is bound
to server-configured repository, revision, and profile data. There is no
approved mapping from the canonical source/repository/objective inputs into
that execution request. The development bearer token also does not establish
a requester and tenant principal. Do not bridge these APIs by trusting body
`requested_by`, `tenant_id`, or `authorization_ref` values, or by inventing a
VPE/VEX schema. A separate Go admission endpoint now persists tenant-scoped,
idempotent admission outcomes using an injected trusted principal/tenant
resolver and source-authority adapter. Unresolved required source checks block;
admission does not enqueue work. Connecting that record to the local dispatcher
still requires a confirmed source mapping and a claim-side admission fence.
Keep capability readiness distinct from process-level health.

### Canonical Plan Boundary

The independent Go planning API accepts only a draft Plan whose run is admitted
and whose analysis artifact, subject, revision, objectives, provenance, and
approved review checkpoint match an injected analysis authority. It persists
immutable Plan artifact bytes separately from mutable lifecycle state. Human
review decisions use server-authenticated reviewer identity, role, and
authorization reference. Feedback is accepted only for the exact approved Plan
checkpoint and artifact digest; one transaction records feedback and events,
supersedes the predecessor, and creates a draft successor plus pending review
checkpoint. The successor links `supersedes` and `feedback_refs` but preserves
the Plan's substantive steps, matching the archived implementation's current
behavior. This API remains independently registrable and must not be wired to
the local generation dispatcher or treated as Analyze parity.

Map the old HTTP routes and consumers to the Go surface before choosing endpoint
names. Preserve supported observable semantics and versioned documents; do not
assume the development server's exact routes or caller-provided trust assertions
must be reproduced. Confirm requirements against the original ticket acceptance
criteria; a missing Go implementation is not evidence that a capability is
obsolete. Any decision to drop a previously documented behavior needs explicit
scope agreement and a documentation update. Keep upstream VPE/VEX integration
out of this migration.

## Research Archive and Cutover

Proposed destination: `ai-test-generation-research/archive/python-reference/`.
This is an isolated historical snapshot, not a supported service, an active
implementation, or a dependency of the Go control service. The research README
currently describes a documentation-only repository; confirm placement with
its maintainers and update its index to describe the archive's exception.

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
3. Port admission and the durable Go record first. In parallel, map journal
   events to retained state and decouple contract tooling. The canonical
   admission and independent Plan/Feedback API slices are implemented. Build
   standalone Analyze and its review checkpoint on the admission record, then
   connect the approved-analysis port when Analyze has an authoritative
   persisted result. Wire authorized readback as each slice lands.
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
