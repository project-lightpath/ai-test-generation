# ATG Scripts

Run these commands from the repository root. This is a tool index; the linked
runbooks own setup, credentials, approval, and cleanup procedures.

| Tool | Use it for | Instructions |
| --- | --- | --- |
| [`deploy_test_atg.py`](deploy_test_atg.py) | Run the standalone demo. Builds and starts a disposable stack by default; `--skip-build` reuses builds, and `--test-only` submits to a matching service you already started. | [One-shot demo](../deploy/development-harness/README.md#standalone-atg-demo-with-admission) |
| [`validate_local_execution.py`](validate_local_execution.py) | Submit to an existing service or observe a run by ID, then verify execution evidence. It does not deploy the stack. | [Step-by-step smoke test](../deploy/development-harness/README.md#live-control-service-smoke-test) or [artifact-input execution](../deploy/development-harness/README.md#standalone-local-execution) |
| [`validate_local_quality.py`](validate_local_quality.py) | Evaluate the separate canonical quality gate over approved evidence. Passing differential execution alone does not establish a quality decision. | [Quality smoke](../deploy/development-harness/README.md#benign-differential-quality-smoke) |
| [`validate_contracts.py`](validate_contracts.py) | Check versioned schemas, fixtures, and cross-document integrity without starting a service. | [Local contract validation](../tests/README.md#local-contract-validation) |
| [`publish_schemas.py`](publish_schemas.py) | Build the schema publication bundle in an output directory. The script itself does not deploy it. | [Schema publication workflow](../.github/workflows/publish-schemas.yml) |

`contract_integrity.py` is a shared validation helper, not an operator command.
The [GitLab-backed setup script](../deploy/development-harness/README.md#standalone-local-execution)
under `deploy/` is not required by the one-shot demo.

## One-Shot Demo Inputs

`--scenario` selects a checked-in bundle. The **profile** pins the target
revision or revision pair and defines how tests run. The **objective** says
what behavior to test. Optional **context** supplies supporting information
to the model; it does not authorize work or change the execution profile.

| Scenario | Checked-in inputs | What it verifies |
| --- | --- | --- |
| `creditcheck` (default) | [Profile](../workers/java17-maven/profile-quality-credit-check-online.json), [objective](../deploy/development-harness/creditcheck-objective.json) | The same generated test should fail by assertion on the pinned base and pass on the candidate. Review defaults to automatic. |
| `woodstox-inventory` | [Profile](../workers/java17-maven/profile-unit-online.json), [objective](../deploy/development-harness/woodstox-inventory-objective.json), [context](../deploy/development-harness/woodstox-inventory-context.json) | Check dependency metadata on one pinned revision. The CVE reference is context only, not a request to reproduce the vulnerability. Manual review is required. |

| Input | What it controls |
| --- | --- |
| `--allow-model-calls` | Authorizes sending public source context from the pinned target, the objective, and any supporting context to the configured model endpoint. Required when submitting a run, including `--test-only`; not needed for `--dry-run`. |
| `ATG_GENERATION_REVIEW_GATE_MODE` | Sets `automatic` or `manual` review for a service the wrapper starts. Automatic approvals are recorded, but are not human sign-off. In `--test-only`, the existing service controls review mode. |
| `--skip-build` / `--test-only` | `--skip-build` reuses local binaries and images but starts a fresh stack. `--test-only` uses an existing loopback service configured for the selected scenario and does not change or stop it. |
| `--model-id` / `--model-endpoint` | Override `ATG_MODEL_ID` and `ATG_MODEL_ENDPOINT` for a fresh stack. The default is Muse Spark on EnMaaS. In `--test-only`, the running service controls model selection. |
| Provider key / local API bearer | The provider key authenticates model calls (`--credential-file`, `ENMAAS_API_KEY`, or the hidden prompt). The local bearer authenticates requests to ATG and is supplied separately when using `--test-only`. Follow the [runbook](../deploy/development-harness/README.md#standalone-atg-demo-with-admission) for credential handling and manual review. |

Use `python3 scripts/deploy_test_atg.py --help` for the full option list.

## Example Demo Output

Preview the configuration without starting anything:

```bash
python3 scripts/deploy_test_atg.py --scenario creditcheck --dry-run
```

The following is an abbreviated, sanitized example of a successful CreditCheck
run, not a new validation result. Angle brackets replace configuration, local
paths, and evidence identifiers. The real command prints concrete values.

```text
Scenario: creditcheck; review: automatic; profile: profile-quality-credit-check-online.json; controller: <loopback-address>
Model: <model-id> at <approved-model-endpoint>; build local images
Run: <run-id>
  queued | source | run revision 1
  running | focused_test | run revision 11
  running | rerun baseline and accepted tests | run revision 12
  running | finalize local patch and evidence | run revision 13
  completed | done | run revision 14
PASS: demo verification succeeded
Scenario: creditcheck; run: <run-id>; review: automatic
Started: <UTC-start-time>
Admission: admitted; platform readiness: ready
Approvals: Analyze (automatic, <reviewer>), Plan (automatic, <reviewer>), Code (automatic, <reviewer>); recovered protocol retries: none
Baseline: base: 7 passed
Focused tests: base: 0 passed, 1 failed by assertion as expected; candidate: 1 passed
Final verification: base: 7 passed, 1 failed by assertion as expected; candidate: 8 passed
Artifacts: 39 verified; result sha256:<manifest-digest>
Pinned commits: base: <base-commit>; candidate: <candidate-commit>
Patch: sha256:<patch-digest>; signed attestation: not produced
Results: <checkout>/results/creditcheck/<start-epoch-ms>
Total elapsed: <seconds> s
```

The expected base assertion failure is part of the pass. Revisions identify
stored run states; polling may skip numbers. Automatic approvals are not
human sign-off. Follow `Results:` for `summary.json`, the generated patch,
and raw reports; see [evidence lookup](../AGENTS.md#investigating-local-runs)
for digest resolution and failures. Use `--verbose` to add the objective,
recorded checkpoint decisions, and accepted test identity to the walkthrough.
