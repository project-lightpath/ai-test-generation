# ATG Scripts

Run these commands from the repository root. This is a tool index; the linked
runbooks own setup, credentials, approval, and cleanup procedures.

| Tool | Use it for | Instructions |
| --- | --- | --- |
| [`deploy_test_atg.py`](deploy_test_atg.py) | Run the standalone demo. Builds and starts a disposable stack by default; `--skip-build` reuses builds, and `--test-only` submits to a matching service you already started. | [One-shot demo](../deploy/development-harness/README.md#standalone-atg-demo-with-admission) |
| [`validate_local_execution.py`](validate_local_execution.py) | Submit to an existing service or observe a run by ID, then verify execution evidence. It does not deploy the stack. | [Step-by-step smoke test](../deploy/development-harness/README.md#live-control-service-smoke-test) or [artifact-input execution](../deploy/development-harness/README.md#standalone-local-execution) |
| [`probe_atg_generation.py`](probe_atg_generation.py) | Check an approved provider with synthetic input, or replay just Analyze, Plan, or Code. It does not deploy ATG or execute generated tests. | [Single-Phase Iteration](#single-phase-iteration) |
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
| `creditcheck-bounded` | [Same pinned pair](../workers/java17-maven/profile-quality-credit-check-online.json), [regression objective](../deploy/development-harness/creditcheck-bounded-objective.json) | Asks for one to three tests without prescribing names or a mocking technique. At least one should distinguish the revisions; supporting checks may pass on both. This is a reviewed behavior objective, not an Analyze discovery evaluation. |
| `application-test-gap` | [Profile](../workers/java17-maven/profile-unit-online.json), [objective](../deploy/development-harness/application-test-gap-objective.json) | Open-ended Analyze discovery across the configured production/test roots, followed by manual Plan/Code review and single-revision execution. No target function or differential is preselected. Manual review is required. |
| `tssc-unit-coverage` | [Profile](../workers/java17-maven/profile-unit-online.json), [objective](../deploy/development-harness/tssc-unit-coverage-objective.json) | Broad unit coverage with a new-test-files-only instruction. Retained as the original TSSC-shaped guardrail scenario. Manual review is required. |
| `tssc-unit-additive` | [Profile](../workers/java17-maven/profile-unit-online.json), [objective](../deploy/development-harness/tssc-unit-additive-objective.json) | Broad, deterministic unit coverage that preserves production code and existing checks. Analyze identifies behavior; Plan chooses placement under the worker's new-path constraint. Manual review is required. |
| `woodstox-inventory` | [Profile](../workers/java17-maven/profile-unit-online.json), [objective](../deploy/development-harness/woodstox-inventory-objective.json), [context](../deploy/development-harness/woodstox-inventory-context.json) | Check dependency metadata on one pinned revision. The CVE reference is context only, not a request to reproduce the vulnerability. Manual review is required. |

| Input | What it controls |
| --- | --- |
| `--allow-model-calls` | Authorizes sending public source context from the pinned target, the objective, and any supporting context to the configured model endpoint. Required when submitting a run, including `--test-only`; not needed for `--dry-run`. |
| `ATG_GENERATION_REVIEW_GATE_MODE` | Sets `automatic` or `manual` review for a service the wrapper starts. Automatic approvals are recorded, but are not human sign-off. In `--test-only`, the existing service controls review mode. |
| `--skip-build` / `--test-only` | `--skip-build` reuses local binaries and images but starts a fresh stack. `--test-only` uses an existing loopback service configured for the selected scenario and does not change or stop it. |
| `--model-id` / `--model-endpoint` | Override `ATG_MODEL_ID` and `ATG_MODEL_ENDPOINT`, which override the local config. In `--test-only`, the running service controls model selection. |
| Provider key / local API bearer | The provider key authenticates model calls. Use `--credential-file`, `OPENAI_API_KEY` for direct OpenAI, `ENMAAS_API_KEY` for EnMaaS, or the hidden prompt. The local bearer authenticates requests to ATG and is supplied separately for `--test-only`. Follow the [runbook](../deploy/development-harness/README.md#standalone-atg-demo-with-admission) for credential handling and manual review. |

Use `python3 scripts/deploy_test_atg.py --help` for the full option list.

For a fresh stack, `ATG_GENERATION_MAX_ATTEMPTS` defaults to `1`. Set it to
`2` to allow a new generation attempt after a recorded focused execution
failure. Repair reruns Analyze, Plan, and Code with feedback and fresh reviews;
it does not retry provider failures. The verdict reports the accepted attempt.

For a fresh stack, `--retry-gateway-errors` authorizes one extra model request
per phase, only after an explicit HTTP 502 or 504. Both requests share the
same phase deadline. Without this flag, the wrapper budgets one request.

## Local Model Config

For local defaults, use the Git-ignored `.atg-model.local.json` at the repository
root. Use `--model-config <path>` to select a different nonsecret JSON file for
the wrapper. For example, the file shape is:

```json
{
  "endpoint": "https://model.example.invalid/v1",
  "name": "approved-model-id"
}
```

Optional `service_tier: "flex"` and `reasoning_effort: "none"` fields are
passed through to the pinned Chat Completions SDK. They are not inferred from
the model name and do not carry over if an override changes the endpoint or ID.
There is no automatic fallback to another processing tier. Keep API keys out
of the config. A fresh live run needs a configured endpoint and model; a dry
run can show that they are unset without starting anything.

## Single-Phase Iteration

Build the generation worker once using the [runbook](../deploy/development-harness/README.md#live-control-service-smoke-test).
Use the same freshly built image for each provider so the SDK and output
schema stay fixed. These commands make live model calls. Provide an explicit
[nonsecret model config](#local-model-config) for each route; inherited model
endpoint and ID overrides are ignored. Credentials come from the matching
provider's environment variable or a hidden prompt.

```bash
: "${APPROVED_MODEL_CONFIG:?Set the approved model config path}"
# Check HTTPS, model routing, and the actual structured Analyze output contract.
python3 scripts/probe_atg_generation.py --model-config "$APPROVED_MODEL_CONFIG" \
  --allow-model-calls --results "results/phase-probe/probe-$(date +%s)"

# Replay the exact retained Analyze inputs with a different approved route.
: "${ATG_RUN_BUNDLE:?Set the retained run directory}"
python3 scripts/probe_atg_generation.py --model-config "$APPROVED_MODEL_CONFIG" \
  --allow-model-calls --bundle "$ATG_RUN_BUNDLE" --phase analyze \
  --results "results/phase-probe/analyze-$(date +%s)"
```

The synthetic probe uses one short input and a 60-second budget. A replay keeps
the original objective, source, context, prior outputs, and limits, but uses
a new probe identity and the selected model config. Use `--phase plan` or
`--phase code` to reuse the upstream inputs that phase originally received.
If several retained operations match, select one with `--operation-key` from
`operations.json`. Review the original input before authorizing it for a
different endpoint; replay sends that content to the selected provider.

Compare `summary.json` for HTTP status, client latency, and generation status.
`result.json` holds the unreviewed output for inspection. A completed probe
means the worker accepted the output schema and phase constraints; it is not
a claim that the output is correct. A phase replay does not create or amend a
controller run, record approvals, run Maven, or publish a patch. Reserve the
one-shot demo for verifying the full lifecycle and generated test behavior.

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
Accepted generation attempt: 1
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

The expected base assertion failure is part of the pass. Each progress line
shows the current stage, not the event that advanced the revision. For example,
revision 11 records generation completion and moves the run to focused testing;
revision 12 records focused completion and moves it to final verification.
Polling may skip stored states. Automatic approvals are not
human sign-off. Follow `Results:` for `summary.json`, the generated patch,
and raw reports; see [evidence lookup](../AGENTS.md#investigating-local-runs)
for digest resolution and failures. Use `--verbose` to add the objective,
recorded checkpoint decisions, and accepted test identity to the walkthrough.
