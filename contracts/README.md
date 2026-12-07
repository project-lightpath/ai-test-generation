# Contracts

Own versioned schemas and compatibility rules for ATG requests, policy decisions,
objectives, plans, checkpoints, generation, execution, quality, provenance, and
signed evidence.

## Version 1

The canonical, framework-neutral JSON Schemas live in `v1/`. Every document has a
stable `contract` discriminator and an explicit `version` so a stored artifact can
be interpreted without relying on the producer's deployment. Shared identities,
digests, source references, artifacts, limitations, and outcome taxonomy are defined
in `v1/common.schema.json`.

The lifecycle is represented by:

- `request`, `platform-readiness`, `run-admission`, `preflight`, `objective`, `plan`, and `checkpoint` for stage-zero admission and review. Platform readiness is service-level; run admission is request-level.
- `feedback`, `generation`, `execution`, `execution-profile`,
  `execution-task-spec`, `execution-task`, `execution-attempt`,
  `provider-observation`, and `quality` for Analyze -> Plan -> Code -> Execute.
- `provenance` and `signed-differential` for reproducible, owner-reviewable evidence.
- `run-state` and `run-event` for durable, idempotent workflow state transitions.
- `compatibility` for recording schema migration results instead of guessing compatibility.

The state-machine invariants and persistence boundary are documented in
`docs/architecture/run-state.md`. The reference examples in `examples/` and
negative fixtures in `invalid/` are validated with the optional JSON Schema
test dependency.

Individual schema validation is supplemented by cross-document integrity
checks in `scripts/contract_integrity.py`, run by `scripts/validate_contracts.py`
with dependencies from `requirements-contracts.txt`. These checks ensure that
plans, generations, executions, quality results, provenance, and signed
differentials belong to the same run and resolve their referenced IDs.

Execution profiles are trusted, versioned application/toolchain policies; they
are not approvals. Immutable task specifications bind a subject, approved
generation artifacts, profile artifact and approval, expected tests, and retry
policy. Durable task/attempt records express operational state, while provider
observations remain reports for controller reconciliation, not accepted test
outcomes. These schemas define payloads only; transactional claims, cross-document
digest/approval checks, and artifact durability are enforced by the controller.

The HTTP boundary, schema publication, and signed-differential options are
documented in `docs/architecture/contract-distribution-and-api.md`.

VEX and VPE policy inputs remain intentionally deferred until their upstream
formats, ownership, and authentication/delivery contracts are confirmed. The
request contract requires a generic source reference and makes the policy
decision reference optional. A non-VPE source does not need a placeholder VPE
request or policy decision. This does not waive admission's authorization checks
or any policy required for the selected input and environment.

## Rules

- Keep contracts provider- and framework-neutral.
- Preserve source identity and normalization provenance.
- Add compatibility tests for every schema change.
- Use `examples/` for small valid documents and `compatibility/` for migration tests.
- Do not place credentials, customer data, or unapproved authoritative VEX documents in fixtures.
- Treat `blocked`, `inconclusive`, `not_reached`, and `stated_gap` as explicit outcomes; never infer a pass from missing evidence.
- A preflight with a failed or unrun required check is `blocked`, not `ready` or `admitted`.
- HTTP admission retries use the `Idempotency-Key` header; transport retry metadata is not part of the canonical `atg.request` document.
- Treat model output, repository content, generated code, and execution logs as untrusted data.

## Integration

Service domain and adapter code consume contracts through `src/atg/ports/`. Contract changes require review from every affected workstream.
