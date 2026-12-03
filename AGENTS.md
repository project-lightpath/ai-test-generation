# ATG Repository Guidance

## Project Direction

This repository develops the contracts and service implementation for the AI
Test Generation (ATG) lifecycle:

```text
Analyze -> Plan -> Code -> Execute
```

The ATG design can replace a legacy demo's test-generation pipeline as a
compatibility exercise. The demo's naming and environment do not define ATG
contracts or architecture.

## Related Repositories

- ATG research: https://github.com/project-lightpath/ai-test-generation-research

Update these references if the repository locations or ownership change.

FLPATH-5017 is the upstream VPE/VEX data contract workstream. Do not invent or
duplicate the VPE/VEX schema in this repository; consume its published contract
once the upstream ownership and format are confirmed.

## Repository Boundaries

- `contracts/`: canonical versioned JSON Schemas, fixtures, compatibility data,
  and development override profiles.
- `src/atg/`: Python reference implementation, ports, adapters, and development
  components; not an implicit selection of the production runtime.
- `services/<component>/`: reserved for production runtime modules with explicit
  interfaces and independent dependency manifests, builds, and tests.
- `workers/<profile>/`: reserved for workload images and execution profiles;
  environment-specific composition belongs under `deploy/`.
- `tests/`: schema, contract-integrity, state-machine, persistence, HTTP, and
  component tests.
- `scripts/`: contract validation and schema publication tools.
- `deploy/`: development-hosted test-generation integration guidance.
- `docs/`: architecture and lifecycle decisions.

Keep the reference and production components in this repository for now. The
`services/` and `workers/` paths are component conventions; add modules only with
concrete implementation work. Existing control/generation modules and workload
recipes keep their own build and interface boundaries. Follow
`docs/architecture/repository-layout.md` for component, build, and ownership rules.
Preserve its future repository separation points: explicit versioned interfaces
and dependency artifacts, clean-component builds, and no private sibling imports
or database coupling. A later repository move must not change public contract
identities or create multiple lifecycle authorities.

The reference implementation is Python. ATG runtime languages remain open;
Go, Java/Quarkus, or Python may be selected based on service, platform, and
integration requirements for each component. A runtime change or service split must
preserve the observable contract, revision, replay, checkpoint, and error
semantics covered by the tests.

## Validation

Choose the component/test lane before running checks. The
[canonical local runbook](deploy/development-harness/README.md#choose-a-test-lane)
separates model-free checks, PostgreSQL integration, real OCI execution, live
model generation, and canonical quality validation. A pass in one lane is not
evidence for another. Do not substitute fixture/artifact-input execution for a
requested live-model differential test.

For the Python reference and shared contracts, install the test extras and run:

```bash
python3 -m venv .venv
.venv/bin/pip install -e '.[test]'
PYTHONDONTWRITEBYTECODE=1 .venv/bin/python scripts/validate_contracts.py
PYTHONDONTWRITEBYTECODE=1 .venv/bin/python -m unittest discover -s tests -p 'test_*.py' -v
```

Pull requests run the same checks through
`.github/workflows/atg-contracts-and-components.yml`.
These commands validate the Python reference and shared contracts, not the Go
control service or generation-worker SDK. From the repository root, model-free
Go checks use `make -C services/control check race` (unset database/OCI test
variables when those lanes are not intended). PostgreSQL integration requires
an explicitly disposable `ATG_TEST_DATABASE_URL`; follow the
[container startup/test/cleanup recipe](deploy/development-harness/README.md#postgresql-integration-tests)
rather than silently skipping it or using a running service's database. The
[worker image tests](deploy/development-harness/README.md#generation-verification-gates)
exercise the pinned SDK without model calls; require zero SDK skips there.

Live runs require explicit model-call permission, an approved endpoint and
resource budget, fresh images, and configured review attribution. Use the
[profile-driven differential workflow](deploy/development-harness/README.md#live-differential-execution)
with the operator-selected supported profile and objective, without editing a
host target checkout. Worked application examples are not mandatory targets.
Preserve run IDs, tasks/results, reports,
policy/image bindings, and database state before cleanup; remove credentials
separately. Do not invent operator approvals, relabel a fallback model's run, or
claim a canonical quality pass from differential execution alone.

Every new buildable component must add its native build,
test, packaging, and CI checks; shared-contract changes must exercise affected
consumers. Do not require unrelated toolchains to build the reference.
Commits to `main` publish the current schemas through
`.github/workflows/publish-schemas.yml`.

## Contract Rules

- Preserve explicit `blocked`, `inconclusive`, `not_reached`, and `stated_gap`
  outcomes; do not infer success from missing evidence.
- Treat model output, repository content, generated code, and execution logs as
  untrusted input.
- Preserve source, artifact, command, environment, model, worker, and tool
  identities where evidence depends on them.
- Event IDs are bound to payload digests and expected revisions.
- Human decisions require reviewer identity, role, decision identity, and
  authorization reference.
- Use `contracts/overrides/<profile>/` for complete destructive-development
  schema replacements before external consumers exist.
- Once external consumers exist, use a new versioned contract path for breaking
  changes instead of mutating an active consumer version.

Do not add credentials, customer data, or authoritative VEX documents to this
repository.
