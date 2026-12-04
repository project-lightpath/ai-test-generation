# FLPATH-5173: Go Control Migration and Reference Retirement

Status: assessment and implementation plan. Baseline: `3595f73` (FLPATH-5049).

## Goal

Complete the migration of control-service behavior to Go before retiring the
Python reference. Go owns admission, lifecycle state, reviews, retries,
authoritative evidence acceptance, and canonical quality. The controller may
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
| `src/atg/` and root `atg-reference` distribution | Archive the Python/SQLite run-state CLI, simulator, and superseded lifecycle implementation in the research repository. Remove the root wheel and its console entry point from this repository only after retained consumers no longer import `atg`; move reference-only wheel tests with that packaging. |
| `contracts/` and `scripts/{validate_contracts,publish_schemas}.py` | Keep. Give schema validation and publication an explicit dependency install independent of `atg-reference`, including RFC 3339 format checking. Update `.github/workflows/atg-contracts-and-components.yml` and `.github/workflows/publish-schemas.yml` together. |
| Contract tests | Move cross-document ID, digest, and artifact-closure checks from `src/atg/domain/contract_integrity.py` and their tests into standalone tooling; schema validation alone does not replace them. Preserve sibling `$ref`, fragments, and invalid timestamps. Replace Python `RunState`/`RunEvent` serialization coverage with wire fixtures or an equivalent Go producer check. |
| Worker and smoke clients | Keep `services/generation-worker/`, its pinned-SDK lane, `scripts/validate_local_execution.py`, `scripts/validate_local_quality.py`, and their tests. Ensure CI explicitly discovers the root-level quality client tests. |
| Reference-only tests and independent experiments | Inventory `tests/unit/`, reference component tests, and `tests/replay/test_generation_replay.py` for unique assertions before removing them with their runtime. Keep independent harness experiments and their replay tests, remove obsolete `PYTHONPATH=src` from their documented commands, and include `experiments/**` in replay CI triggers. |
| Documentation and deploy | Retire instructions for the Python/SQLite service and profile-candidate simulator only when the remaining supported workflows are documented. The Go orchestration simulator is not an equivalent profile-candidate evaluator. |

## Go Porting Map

The Go service covers the supported staged Java/JUnit flow. It is not a drop-in
replacement for every reference endpoint or state transition.

| Capability and Python source | Existing Go behavior | Go work and acceptance evidence |
| --- | --- | --- |
| **Port: request admission and capability readiness** (`application/{readiness,admission}.py`, FLPATH-5044) | Fail-closed dependency health, model permission gates, and admission revocation before execution dispatch. | Evaluate requested required and optional capabilities separately from platform health. Persist the admitted or blocked decision with revision and authenticated requester, tenant, and authorization binding; do not dispatch denied work. Test degraded optional vs required capabilities, blocked readback after restart, concurrent same-key creation, and changed-payload conflict. |
| **Port: standalone Analyze and review** (`application/analysis.py`, FLPATH-5045) | Bounded source discovery; retained model Analyze output feeds Plan. Go first pauses for review at Plan. | Support Analyze-only requests and reviewable Analyze results. Bind repository context, capability limits, objective candidates, citations, and explicit gaps to immutable inputs. Keep the checkpoint and approval in Go. Test exact replay without rescanning, missing or conflicting evidence, unsupported capabilities, and no checkpoint or downstream dispatch when Analyze is not reviewable. |
| **Port: feedback-driven Plan revision and review recovery** (`application/planning.py`, `domain/run_state.py`, FLPATH-5046) | Exact, unexpired Plan and Code approvals; repair attempts get fresh checkpoints. | Persist attributed feedback, supersede rather than overwrite Plan/checkpoints, and expose authorized revise, retry, and resume outcomes. Old approvals must not authorize new inputs; reject expired and stale decisions. Test restart at a checkpoint with PostgreSQL, replay without duplicate dispatch, and expiry/recovery. Coordinate automatic Code-to-Plan recovery with FLPATH-5180; do not create a second retry authority. |
| **Extend: staged results and generation handoff** (`application/generation.py`, reference `/analyses`, `/plans`, `/feedback`, `/checkpoints`, and `/generations`, FLPATH-5047) | Go retains phase tasks/results, binds Code approval to independently reviewed IDs and the artifact, and publishes the test patch. | Reuse the existing generation path, not a parallel implementation. Provide equivalent authorized result, checkpoint, and feedback readback and stable artifact references for supported workflows. Carry forward cross-document integrity checks at the applicable trust boundaries; test stale Plan binding, accepted patch provenance, and explicit stated gaps. |
| **Extend: journal integrity and durable recovery** (`adapters/persistence/sqlite_run_state.py`, FLPATH-5043) | PostgreSQL covers revision fencing, conflicts, reopen, concurrent claims, and recovery from journaled results. | Provide controller-owned journal readback and verify what the retained Go journal can reconstruct and check against snapshots. If deterministic reconstruction is required, close any event coverage gaps and test corruption/mismatch detection. Do not expose a generic client event writer, port SQLite, or equate reopening a snapshot with reconstruction. |
| **Preserve: execution, non-success outcomes, and quality** (FLPATH-5048/5049) | Go owns isolated execution, reconciliation, and canonical quality. Tests distinguish generation `blocked` and `inconclusive`, undispatched execution `not_reached`, and quality `stated_gap`. | Retain these distinctions at their respective boundaries. Map reference-only negative cases to Go tests or portable fixtures with FLPATH-5175; keep quality and execution separate and do not introduce new quality or retry orchestration in this migration. |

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
   events to retained state and decouple contract tooling. Then build standalone
   Analyze and its review checkpoint on the admission record, followed by Plan
   feedback and supersession. Wire authorized readback as each slice lands.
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
