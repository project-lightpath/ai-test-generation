# Tests

## Test Layers

- `unit/`: fast domain and application behavior.
- `contract/`: schemas and ports using mocks and simulators.
- `component/`: adapter behavior using local services or containers.
- `replay/`: recorded model, provider, and execution behavior.
- `integration/`: real approved endpoint, execution, evidence, and SCM paths.
- `differential/`: immutable base/candidate and environment comparisons.
- `evaluation/`: golden references and failure-register regression cases.

A passing mock or replay test does not prove platform integration. A platform failure must not be converted into a behavior pass.

These directories describe the Python reference/shared-contract test layers;
the Go control and generation-worker components have independent tests. Use the
[canonical local runbook](../deploy/development-harness/README.md#choose-a-test-lane)
to select a lane. It includes a complete
[disposable PostgreSQL integration recipe](../deploy/development-harness/README.md#postgresql-integration-tests),
[pinned-SDK image tests](../deploy/development-harness/README.md#generation-verification-gates),
and the [profile-driven live differential workflow](../deploy/development-harness/README.md#live-differential-execution).
Live model calls are not required for ordinary component or database tests and
are not run by CI. Differential execution and the six-check canonical quality
decision are separate validation steps.

## Local Contract Validation

The Python reference uses its own dependency manifest; contract validation needs
the optional `jsonschema` test dependency. This does not install Go dependencies
or the generation worker's pinned SDK:

```bash
python3 -m venv .venv
.venv/bin/pip install -e '.[test]'
PYTHONDONTWRITEBYTECODE=1 .venv/bin/python scripts/validate_contracts.py
PYTHONDONTWRITEBYTECODE=1 .venv/bin/python -m unittest discover -s tests -p 'test_*.py'
```

The CI workflow runs the same suite by layer:

```bash
PYTHONDONTWRITEBYTECODE=1 PYTHONPATH=src .venv/bin/python -m unittest discover -s tests/unit -p 'test_*.py' -v
PYTHONDONTWRITEBYTECODE=1 PYTHONPATH=src .venv/bin/python -m unittest discover -s tests/contract -p 'test_*.py' -v
PYTHONDONTWRITEBYTECODE=1 PYTHONPATH=src .venv/bin/python -m unittest discover -s tests/component -p 'test_*.py' -v
```

The test suite checks real JSON Schema examples and invalid fixtures, then
exercises run-state idempotency, stale-event rejection, checkpoint
supersession/expiry, retry recovery, SQLite replay, and the HTTP component
boundary.

Pull requests run the same validation through
`.github/workflows/atg-contracts-and-components.yml`.
Schema publication is intentionally separate and only deploys from `main`.
