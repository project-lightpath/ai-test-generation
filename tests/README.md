# Tests

## Test Layers

- `contract/`: schemas and ports using mocks and simulators.
- `component/`: standalone local demo verifier tests.
- `replay/`: recorded model, provider, and execution behavior.
- `integration/`: real approved endpoint, execution, evidence, and SCM paths.
- `differential/`: immutable base/candidate and environment comparisons.
- `evaluation/`: golden references and failure-register regression cases.

A passing mock or replay test does not prove platform integration. A platform failure must not be converted into a behavior pass.

These directories contain shared-contract and standalone tooling tests;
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

Contract validation needs only `requirements-contracts.txt`. This does not install Go dependencies
or the generation worker's pinned SDK:

```bash
python3 -m venv .venv
.venv/bin/pip install -r requirements-contracts.txt
PYTHONDONTWRITEBYTECODE=1 .venv/bin/python scripts/validate_contracts.py
PYTHONDONTWRITEBYTECODE=1 .venv/bin/python -m unittest discover -s tests/contract -p 'test_*.py' -v
```

The suite checks JSON Schema examples, invalid fixtures, and cross-document
integrity. Go owns controller lifecycle and PostgreSQL replay checks. CI also
runs both standalone demo verification clients and the experiment replay tests.

Pull requests run the same validation through
`.github/workflows/atg-contracts-and-components.yml`.
Schema publication is intentionally separate and only deploys from `main`.
