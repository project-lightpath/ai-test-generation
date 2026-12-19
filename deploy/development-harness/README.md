# Test-Generation Development Harness

The legacy demo supplies temporary development/execution-host material, not the
source of ATG test contracts or architecture. The ATG implementation replaces
the demo's existing test-generation pipeline and generation task. The available
playground does not select Tekton as the ATG worker provider or make that
environment an integration prerequisite.

The development harness keeps the local execution lane available without
Tekton, VPE/VEX, or a cluster. A disposable standalone Kubernetes/OpenShift lab
deployment is also available. A synthetic execution pair passed end to end on
OpenShift, including restart recovery. Neither lane makes VPE/VEX a prerequisite. Do not replace or mutate
the live TSSC pipeline until its integration target and environment are aligned
and approved.

## Choose a Test Lane

This is the canonical local runbook for users and AI agents. Run commands from
the repository root unless explicitly stated otherwise. Do not substitute a
simulator, fixture, or supplied test artifact for a requested live-model run.

For the standalone demo, start with the [one-shot wrapper](#standalone-atg-demo-with-admission).
Use the [step-by-step smoke test](#live-control-service-smoke-test) when you want
to manage the stack yourself or resume observation of an existing run. The
[script index](../../scripts/README.md) explains the tools and shows sanitized
example output.

| Lane | Entry Point | What It Establishes |
| --- | --- | --- |
| Shared contracts | [Contract checks](../../tests/README.md#local-contract-validation) | Versioned schemas and fixtures, not Go service integration |
| Go component checks | `env -u ATG_TEST_DATABASE_URL -u ATG_TEST_LOCALWORKER_OCI make -C services/control check race` | Model-free components; database and real OCI tests are not established |
| PostgreSQL integration | [Disposable database recipe](#postgresql-integration-tests) | Persistence, claims, HTTP decisions, and replay with test adapters; no model calls |
| Standalone OpenShift lab | [OpenShift one-shot verifier](#standalone-openshift-verification) | Authenticated execution smoke, or opt-in full live generation against a configured lab deployment |
| Generation-worker SDK tests | [Image and SDK checks](#generation-verification-gates) | Pinned SDK/protocol behavior against mocks, not provider availability |
| Artifact-input execution | [Standalone execution](#standalone-local-execution) | Supplied tests executed in real workers; no model generation |
| Live differential execution | [One-shot CreditCheck demo](#standalone-atg-demo-with-admission) or [step-by-step differential workflow](#live-differential-execution) | Fresh Analyze/Plan/Code plus real pinned-source execution and verified reports |
| Canonical quality decision | [Quality smoke](#benign-differential-quality-smoke) | Six quality checks, persisted decision, and replay over approved evidence |

The existing OpenShift smoke exercises approved execution artifacts and does not
call a model. It is infrastructure evidence, not an ATG functionality demo or
parity proof. The demo gate is a fresh, real request that performs Analyze, Plan,
Code, configured review, differential execution, test-only patch publication,
and evidence retention without injected checkpoints or pre-generated outputs.
Keep it separate from the deferred TSSC consumer change.

For a local preflight of the standalone catalog, use the published, digest-pinned
offline Maven fixture image and a **new** bundle directory under `results/`:

```bash
ATG_TEST_MAVEN_FIXTURE_IMAGE='<registry>/<offline-maven-fixture>@sha256:<digest>' \
  ATG_TEST_CONTAINER_ENGINE=podman \
  ATG_TEST_SMOKE_BUNDLE="$PWD/results/standalone-spring-smoke-$(date -u +%Y%m%dT%H%M%SZ)" \
  make -C services/control test
```

`TestSpringSmokeCatalogOffline` verifies the pinned Spring source, materializes
one synthetic test, and runs it offline. The retained bundle contains the raw
catalog, API request, content-addressed inputs, and the local JUnit report. The
24-hour catalog is for a disposable smoke environment only; its reviewer fields
are fixture metadata, not human approval. This test does not exercise OpenShift
admission, storage or the controller's scheduler.

### Standalone OpenShift Verification

After OpenShift login, run the wrapper from the repository root. Select the
exact kubeconfig context, namespace, and Service. `--dry-run` makes no cluster
requests and does not require credentials.

```bash
python3 scripts/deploy_test_atg_ocp.py --context "$ATG_OCP_CONTEXT" \
  --namespace "$ATG_OCP_NAMESPACE" --service "$ATG_OCP_SERVICE" \
  --fixture-bundle "$ATG_SMOKE_BUNDLE" --caller-service-account smoke-caller
```

Fixture mode expects the bundle above to have been seeded into the configured
artifact bucket and catalog ConfigMap. Bind the caller to the namespaced
execution client Role. For an operator-prepared namespace and backing services,
add `--values /path/to/approved-atg-values.yaml` to install/update the
[execution-only chart](../README.md#standalone-atg-lab) before submitting. The
wrapper retains the submission and pair state under `results/` and checks one
completed attempt and a final result reference per subject. It does not download
the result bodies, provision PostgreSQL/RGW, or tear down the ATG deployment. A timeout
ends verification, not the server-side run.

For live calls, the chart can deploy the generation path against the namespace's
existing PostgreSQL-compatible and S3-compatible services. It does not provision
those dependencies. Prepare a ConfigMap containing `profile.json` and
`policy.json`, a caller-token Secret, a model-credential Secret, and a values file
with `testGeneration.enabled=true`, explicit `testGeneration.allowModelCalls=true`,
digest-pinned generation/Maven images, attributed caller/admission/reviewer
identities, and restricted model/Maven egress. The optional
`profile-approval.json` is required only when the selected local profile has an
approved differential quality projection. Keep credentials out of the values
file and repository. The generation worker mounts the model credential directly;
the controller does not read it.

The wrapper installs or updates ATG with `--values`, then uses the same live
verifier as the local one-shot. Start with `creditcheck` when configured
automatic review is supported; otherwise select the first supported scenario
that is. Use a scenario-matched profile, policy, and worker configuration.
Different scenarios may require reconfiguring the disposable ATG deployment;
the API currently admits one configured profile at a time.

```bash
ATG_DEVELOPMENT_BEARER_TOKEN="$(<"$ATG_LIVE_DIR/control-token")" \
  python3 scripts/deploy_test_atg_ocp.py --context "$ATG_OCP_CONTEXT" \
    --namespace "$ATG_OCP_NAMESPACE" --service "$ATG_OCP_SERVICE" \
    --values "$ATG_LIVE_DIR/atg-values.yaml" \
    --scenario creditcheck --allow-model-calls
```

`ATG_LIVE_DIR` is private and temporary; keep the model credential only in the
referenced Secret. The wrapper refuses an execution-only deployment before
submitting a run and never falls back to fixture mode or a local controller. It
does not provision PostgreSQL/S3, change review policy, or tear down the ATG
deployment. Retain the run evidence before destroying the disposable ATG
namespace. Live execution still requires a recorded approval covering the
endpoint/model, budget, and scope; see the local active-development approval
context before asking for or initiating a run.

Requirements differ by lane. Go checks use the toolchain declared in
`services/control/go.mod`; standalone contract checks use a separate virtualenv. Real
workers require rootless Linux Podman with cgroup v2 (a running Linux Podman VM
on macOS), not merely an installed Docker CLI. `podman info` must succeed first.
Live runs additionally require approved provider access and explicit permission
to send the public source context and consume model resources. The GitLab/CVE
setup below is optional: the public-source examples do not need it, Tekton,
a cluster, host Maven, or a local target-app checkout. Application repositories,
immutable revisions, test inventories, and framework details belong in profiles
and their adapters, not shared controller logic or mandatory agent instructions.

## Development Demo Inputs

Select an execution profile that pins the target application and its revision
or pair of revisions. Submit a reviewed `objective` for observable application
behavior. The operator can supply an already selected scenario or canned CVE
reference in an optional `context_input` JSON file via `--context-input` on a
new live-model submission. The file is bounded to 64 KiB. The objective works
without it; repository discovery still uses the pinned app profile. The CLI's
`--profile` selects the expected profile for verification, not the server's
target. Configure the same profile on the server before submission.

This is general development input. ATG does not resolve the CVE label, evaluate
VPE policy, or infer affectedness from it. A canned input does not make the
model result canned: [live generation](#live-control-service-smoke-test) still
requires separate approval and generates fresh output. [Artifact-input
execution](#standalone-local-execution) instead runs an already supplied test.
Retain the request, profile, approvals, and results, and report that no VPE
policy was evaluated. Neither lane by itself produces a VEX determination or
proves remediation.

## PostgreSQL Integration Tests

`make test-integration` fails if `ATG_TEST_DATABASE_URL` is missing; ordinary Go
tests can skip database cases. Use a new disposable database, never the database
of a running development service. This Bash subshell requires Go, Podman, and
OpenSSL, chooses an unused loopback port, waits for readiness, runs the same
profile/asset-backed checks as CI, and removes only its own container:

```bash
(
  set -euo pipefail
  unset ATG_TEST_LOCALWORKER_OCI
  ATG_TEST_DB="atg-integration-$(openssl rand -hex 6)"
  db_password="$(openssl rand -hex 24)"
  POSTGRES_PASSWORD="$db_password" podman run --detach --rm --name "$ATG_TEST_DB" \
    --publish 127.0.0.1::5432 \
    --env POSTGRES_USER=atg --env POSTGRES_DB=atg \
    --env POSTGRES_PASSWORD docker.io/library/postgres:17.6-alpine
  trap 'podman stop "$ATG_TEST_DB" >/dev/null' EXIT
  for attempt in {1..30}; do
    if podman exec "$ATG_TEST_DB" pg_isready -h 127.0.0.1 -U atg -d atg; then break; fi
    sleep 1
  done
  podman exec "$ATG_TEST_DB" pg_isready -h 127.0.0.1 -U atg -d atg
  mapping="$(podman port "$ATG_TEST_DB" 5432/tcp)"
  export ATG_TEST_DATABASE_URL="postgres://atg:${db_password}@127.0.0.1:${mapping##*:}/atg?sslmode=disable"
  unset db_password
  export ATG_TEST_LOCALWORKER_PROFILE="$PWD/workers/java17-maven/profile.json"
  export ATG_TEST_REPOSITORY_ASSETS="$PWD"
  make -C services/control fmt test-integration vet
)
```

The password is generated for this disposable database, not a model credential. These
tests use isolated schemas and test-only adapters; they do not call a model or
establish that generated tests execute against the target application. No
persistent service volumes are needed for this lane.

## Standalone Local Execution

`deploy/development-harness/setup-local.sh` prepares the complete local
environment in one command: postgres and GitLab via `compose.yaml`
(loopback-only ports, named volumes), the Maven and generation worker images,
and GitLab seeding with the differential pair subjects. The fix candidate
commit is reproduced deterministically, so the pinned
`profile-unit-pair-cve-online.json` candidate digest stays valid across fresh
environments. The script is idempotent; it requires a podman machine with at
least 8 GiB RAM and `podman-compose`. Set `ATG_SKIP_SEED=1` to skip seeding.
The manual steps below remain the reference for each piece.

The default `artifact_input` path in `local-development` mode is execution-only:
real PostgreSQL admission/claims, pinned source checkout, a supplied test-only
artifact, isolated Maven package/focused/verify operations, retained reports and
patch-only completion. It does **not** implement live Analyze/Plan/Code or need
the cluster. Supplying a test artifact is explicit, not a fake model result.
For opt-in generation with a real model, use the
[live control-service smoke test](#live-control-service-smoke-test).

Pull requests run this slice in CI (`.github/workflows/atg-control.yml`): the
`service-e2e` job starts the control service in artifact-input mode against the
unit-online profile and drives `scripts/validate_local_execution.py` as a
black-box client, so the composition level (drive loop, durable operations,
real worker containers, patch publication) is exercised on every change.
The `localworker-oci` job runs the real-container readiness, online baseline,
protocol, admission, and cancellation tests under rootless Podman; the
`generation-worker-image` job builds the digest-pinned-base generation image
and runs the full worker suite including the pinned-SDK mock-transport tests;
and `harness-lint` checks this harness's script and compose syntax. Live model
calls remain excluded from CI.

Run commands from the repository root. Build the shared Java 17 worker locally:

```bash
podman build --pull=missing -t localhost/atg-java17-maven-v3:local \
  -f workers/java17-maven/Containerfile workers/java17-maven
make -C services/control build
```

One recipe, dependency base and entrypoint serve local and eventual Tekton
execution. There is no local-specific image variant. No login/push is necessary;
an approved development registry is only an available destination if remote
distribution is later needed — its identity is environment-specific and is
provided in an ignored local configuration file, never in tracked files.
Public base-image pulls are not publishing.
Only the rootless Linux Podman engine adapter is implemented at present; on
macOS this uses its Linux VM. Readiness probes actual cgroup/UID/image behavior
and the offline profile's nested network namespace capability.

Use an existing dedicated PostgreSQL 17 instance, or run the following in a
separate foreground process with a persistent volume and matching locally chosen
credentials. Do not reset a database used by a running service:

```bash
: "${ATG_LOCAL_DB_PASSWORD:?Set a local-only database password; a hex string avoids URL escaping}"
podman run --name atg-local-development-postgres \
  --memory=256m --cpus=0.5 --pids-limit=128 \
  -p 127.0.0.1:55432:5432 \
  -v atg-local-development-postgres-data:/var/lib/postgresql/data \
  -e POSTGRES_USER=atg -e POSTGRES_DB=atg \
  -e POSTGRES_PASSWORD="$ATG_LOCAL_DB_PASSWORD" postgres:17.6
```

Configure and launch the service, reusing the same database password:

```bash
export ATG_MODE=local-development
export ATG_LISTEN_ADDR=127.0.0.1:18080
export ATG_DATABASE_URL="postgres://atg:${ATG_LOCAL_DB_PASSWORD:?}@127.0.0.1:55432/atg?sslmode=disable"
export ATG_ARTIFACT_ROOT="$PWD/.local/artifacts"
export ATG_LOCAL_PROFILE="$PWD/workers/java17-maven/profile-unit.json"
export ATG_LOCAL_ENGINE=podman
export ATG_LOCAL_IMAGE=localhost/atg-java17-maven-v3:local
export ATG_DEVELOPMENT_BEARER_TOKEN="$(openssl rand -hex 24)"
services/control/bin/atg-control
```

Reviews are manual by default. Set
`ATG_GENERATION_REVIEW_GATE_MODE=automatic` to let the service decide
checkpoints itself: automatic decisions carry full attribution and a
`decision_mode: automatic` audit marker, and approve only structurally
validated stage output. Automatic mode requires model generation mode.

The default `profile-unit.json` runs target tests offline after dependency
preparation. For approved local development runs that need test egress, select
`workers/java17-maven/profile-unit-online.json`; its distinct profile digest
records that tests can reach public endpoints. This mode does not restrict
egress to an allowlist and should only be used with reviewed, bounded tests.

For differential execution, select
`workers/java17-maven/profile-unit-pair-online.json` (v1.0.7). It pins an
immutable base/candidate commit pair; focused and verify phases execute one
isolated container per subject and retain both outcomes plus a
`differential_observed` flag in a pair document. Phase success binds to the
candidate subject, so a base-failure/candidate-pass is recorded as a successful
differential observation rather than a repair trigger. The shipped candidate is
an older upstream revision used to validate the machinery, not a fix; point it
at the fixed revision for CVE validation runs.

The **canned CVE artifact-input pair** (CVE-2022-40152, Woodstox DTD parsing)
uses a local GitLab mirror so no real remote is touched. The checked-in pair
profile is execution-only as shipped: it does not select a generation adapter.
This is not the default live-model smoke profile.

1. The local GitLab runs as the `atg-gitlab` podman container (GitLab CE,
   published on `127.0.0.1:8090`, volumes `atg-gitlab-*`, root password from
   `GITLAB_ROOT_PASSWORD`). The application was imported into
   `development/spring-boot-example-application`: branch `main` holds the
   fixless base (Woodstox 6.0.3, in the advisory's affected range; it resolves
   at compile scope so it is the runtime StAX provider for the statement import
   path), and branch `fix-candidate` holds commit
   `518440bd30e5a2b5760861e7709e83963461fe8f`, a one-line `pom.xml` bump of
   `woodstox-core` to 6.4.0. Worker containers reach the instance as
   `http://host.containers.internal:8090` (verified).
2. Select `workers/java17-maven/profile-unit-pair-cve-online.json` (v1.0.8). It
   pins the local GitLab remote and both immutable subjects; the profile digest
   binds the remote, commits, and execution rules. v1.0.8 accepts
   credential-free HTTPS remotes (a real fork) or host-local HTTP remotes
   (`host.containers.internal`, `localhost`, `127.0.0.1`) only.
   `profile-unit-pair-cve-online.json.example` is the template for the GitHub
   fork variant; recreate the fix commit there and record your own SHA.
3. Keep supplied-artifact results labeled as execution evidence, not live
   generation evidence. `differential_observed: true` alone is not fix
   validation. Verify the exact accepted tests, immutable subject bindings,
   and raw outcomes against the authorized case's oracle. Infrastructure
   failures, missing reports, and a version bump alone do not prove a fix.

The podman machine was resized to 8 GiB to host GitLab alongside the Maven
workloads. GitLab's local-only exposure is bound to loopback; its credentials
are development conveniences, not production controls.

Use the same development bearer token in a separate validation process; do not
put it in committed configuration. `/health/ready` reports `status` and dependency
`checks`; HTTP 200 with `status: ready` means configured dependencies are ready,
not that a model was called, tests passed, or production is ready. Inspect the
persisted run request for input/completion mode and policy identity rather than
expecting mode fields in health responses. Missing prerequisites fail closed. Default and
`offline-simulation` modes retain their separate behavior; the production
execution-pair routes remain unconfigured.

The opt-in client uploads
`local-spring-test-artifact.json`, a new test of the actual application's
lowercase XML deposit behavior, and independently verifies retained patches,
XML inventories and hashes over authenticated HTTP:

```bash
python3 scripts/validate_local_execution.py --output .local/local-validation.json
python3 scripts/validate_local_execution.py --cancel-after-baseline-start \
  --timeout-seconds 120 --output .local/local-cancellation.json
```

Each output path must be new. `--run-id <id>` verifies/observes an existing run
without submitting another one; keep its original artifact/profile inputs.
Missing, skipped, failed, unexpected or duplicate tests cannot count as success.
The cancellation scenario requires partial evidence from a real active worker,
not merely cancellation of an empty queue entry.

The MVP unit profiles (`ssc-java17-maven` version `1.0.6`) fix current upstream
source `83b6f931c08071133678284548ff19b13f6f8db0` and select only the seven
`StatementImportServiceTest` unit-test IDs for baseline. Maven receives the exact
`class#method` selectors. Focused and final phases select only declared generated
method IDs plus that baseline inventory. `profile-unit.json` uses `offline` mode:
source and Maven
dependency/plugin resolution, including the pinned Surefire provider, use the
bounded worker's development egress, then tests run with Maven offline in a
loopback-only nested network namespace; readiness fails closed if the namespace
is unavailable. `profile-unit-online.json` is the explicit development-only
variant with a different digest and allows test egress; it does not meet the
no-egress MVP boundary. The current offline profile does not
enable loopback sockets. The rootless OCI readiness probe and pinned seven-method
target baseline pass in offline mode. Each operation uses a fresh checkout and
Maven cache, no credentials, a nonroot UID, read-only root, 3Gi memory/2 CPU/256 PID limits, a
1536MiB workspace tmpfs, 64MiB temporary tmpfs, 512MiB file-size limit, and
bounded command/retention deadlines. Neither mode claims an enforced allowlist or
Artifactory integration for preparation egress. Image identity and the exact
loaded profile are bound in a retained dispatch artifact.
Collected evidence is only accepted after the worker container terminates and
the collected exit marker is validated against the worker runtime's actual
exit code (enforced at seal time and re-checked on reconciliation), so a
workload writing a forged success marker cannot produce an accepted result.
Residual limitation: the workload shares the worker's single UID in this
development sandbox, so a genuinely-passing workload could still tamper with
report file contents in its own checkout; full content isolation is a
production execution-provider requirement, not a property of this harness.
The version `1.0.2` profile retains the historical broad 125-test package suite
and is not an MVP unit-only profile.
Generation context is discovered from the pinned repository, not listed as
source-file paths in the model policy or run request. The v1.0.6 execution
profile selects Java production sources, conventionally named unit-test sources,
and build metadata under explicit file-count and byte budgets. Analyze/Plan then
choose relevant files from that immutable, digest-bound context. Requests may
also carry an optional bounded opaque `context_input` (for example, user-supplied
context); it is preserved and presented as untrusted supplemental data, without
interpreting path references or claiming VPE schema validation. Repository
discovery still runs when this field is absent or present. VPE contract mapping
and reference validation remain pending FLPATH-5017 and its integration work.
Local image IDs are not represented as published registry digests or production
profile approvals. Further application profiles require explicit adapter/policy
work, not caller-supplied commands or an automatic fallback to host Maven.

The controller writes operation intent before dispatch, reconciles deterministic
worker identities after restart, and refuses replacement when an acknowledged
worker disappears. Cancellation retains partial evidence before recording
confirmed termination. Patch publication durably records its provisional
manifest before cleanup, so a restart after cleanup can finalize from retained
data. A new image creates a different profile binding; existing in-flight runs
require their original image/profile, not a silent toolchain change.

Actual ARM64 validation on 2026-11-23 passed **121 baseline / 1 focused / 122 final**
tests. The API/controller was killed during the baseline and restarted; the
same OCI baseline worker completed, without a replacement. A second run was
cancelled during Maven and retained partial evidence plus confirmed termination.
The client verified 65 artifacts for the successful run. Local validation
summaries live in an ignored local directory; these are not production-durable
or published evidence. The earlier cluster probe below remains separate evidence.

## Live Control-Service Smoke Test

This is the step-by-step path for an operator-managed stack. For the same
standalone scenario with automated deployment and cleanup, use the
[one-shot wrapper](#standalone-atg-demo-with-admission).

This opt-in smoke test sends the pinned public application context to the
configured model and runs generated Java tests. It runs through the real
control service and PostgreSQL, not the generation worker directly. It requires
rootless Podman, Go, Python 3, OpenSSL, and an approved model endpoint and key.
It does not need GitLab or Tekton. The default example is single-subject; the
[differential workflow](#live-differential-execution) selects a supported profile's
immutable base/candidate pair. CI runs artifact-input and mock model tests without real
credentials. Do not start the optional GitLab stack for this smoke test.

Run from the repository root. Build the [Maven image and control binary](#standalone-local-execution)
and the [pinned Pydantic AI image](#generation-verification-gates) first, or
reuse those local tags only if they were built from the code being tested. A tag
alone is not evidence of freshness. Run the adapter-aware image probe below and
retain resolved image IDs; a stale image can omit `output_adapter_id` and fail
service startup. Do not stop another user's service to reclaim a port. The
commands below use service port 18081 and database port 55434; check that both
are free, or consistently replace them in all terminals.

**1. Prepare a disposable run.** Keep temporary credentials outside the checkout
in a private directory. Start from the repo root in Bash with shell tracing off.
Load the provider key from your approved secret store, or paste it at the hidden
prompt below, not into a command. Copy the nonsecret policy template and replace its
placeholder endpoint and model with the approved values. For EnMaaS, use the
approved OpenAI-compatible `/v1` endpoint and exact served model ID. The
controller does not read Kilo settings or expand Kilo credential references.

```bash
set -euo pipefail
set +x
umask 077
export ATG_LIVE_DIR="$(mktemp -d /tmp/atg-live.XXXXXXXX)"
export ATG_LIVE_DB="atg-live-postgres-$(openssl rand -hex 6)"
printf 'Run directory: %s\nDatabase container: %s\n' "$ATG_LIVE_DIR" "$ATG_LIVE_DB"
cp workers/generation/policy-pydantic.example.json "$ATG_LIVE_DIR/policy.json"
python3 - "$ATG_LIVE_DIR/policy.json" "${ATG_LOCAL_MODEL_CONFIG:-.atg-model.local.json}" <<'PY'
import json
from pathlib import Path
import sys

path = Path(sys.argv[1])
policy = json.loads(path.read_text())
model = json.loads(Path(sys.argv[2]).read_text())
if not isinstance(model, dict) or not {"endpoint", "name"} <= model.keys() or model.keys() - {
    "endpoint", "name", "service_tier", "reasoning_effort"
}:
    raise SystemExit("Expected a nonsecret local model config; see scripts/README.md")
policy["model"].update(model)
policy["limits"].update(timeout_seconds=600, max_requests=1, max_output_tokens=32768)
path.write_text(json.dumps(policy, indent=2) + "\n")
PY

# Use the key for the endpoint selected in the local config.
IFS= read -r -s -p 'Approved API key for the configured model endpoint: ' model_key
printf '\n' >&2
: "${model_key:?A provider key is required}"
printf '%s' "$model_key" > "$ATG_LIVE_DIR/model-key"
unset model_key
openssl rand -hex 24 > "$ATG_LIVE_DIR/control-token"
openssl rand -hex 24 > "$ATG_LIVE_DIR/database-password"

POSTGRES_PASSWORD="$(<"$ATG_LIVE_DIR/database-password")" \
  podman run --detach --rm --name "$ATG_LIVE_DB" \
  -p 127.0.0.1:55434:5432 -e POSTGRES_USER=atg -e POSTGRES_DB=atg \
  -e POSTGRES_PASSWORD docker.io/library/postgres:17.6
for attempt in {1..30}; do
  if podman exec "$ATG_LIVE_DB" pg_isready -h 127.0.0.1 -U atg -d atg; then break; fi
  sleep 1
done
podman exec "$ATG_LIVE_DB" pg_isready -h 127.0.0.1 -U atg -d atg
```

If PostgreSQL is still starting, repeat `pg_isready` before launching. The
database password above is only for this disposable loopback instance. The
model key is written as a private file (`0600`) for the generation worker.
The separately generated control bearer token authenticates local API calls;
it is not the model key or the disposable database password. Never put keys
or tokens in command arguments, shell history, policy JSON, screenshots,
logs, or tracked files. Only pass the control token to the client.

The temporary policy uses the endpoint and model from your
[local model config](../../scripts/README.md#local-model-config), with
`pydantic_ai`, one request per phase, 32,768 maximum output tokens, and a
600-second phase timeout. The config must not contain credentials.
The template's 262,144-byte context/output limits remain unchanged. The worker
currently permits at most 32,768 output tokens. Do not silently change budgets,
enable additional requests, or assume another endpoint has the same usage terms.
Neither the repository template nor an ignored local policy is changed by this
example. Model access/availability must be reconfirmed for each environment.

In an earlier investigation, GLM 5.3 answered short requests, but full Analyze
requests returned upstream HTTP 504.
Catalog visibility is not proof that a long request will finish. If an authorized
fallback is needed, first retain the failed run; stop the control process, select
the new exact model ID in the temporary policy, and restart. Submit a **new run**
with a fresh idempotency key. Never mutate or relabel a failed run's model, reuse
its output as a new model result, or restart ambiguous work as an implicit retry.

**2. Start the service in the same terminal.** The online workload profile
permits public egress. Use it only for reviewed, bounded development cases.
The settings below use explicitly attributed *automatic* Analyze, Plan, and Code gates
for this disposable smoke test; they do not represent human approval. Leave
the mode `manual` for a human-reviewed run, and use the review API below.

```bash
export ATG_MODE=local-development ATG_LISTEN_ADDR=127.0.0.1:18081
export ATG_DATABASE_URL="postgresql://atg:$(<"$ATG_LIVE_DIR/database-password")@127.0.0.1:55434/atg?sslmode=disable"
export ATG_ARTIFACT_ROOT="$ATG_LIVE_DIR/artifacts"
export ATG_LOCAL_PROFILE="$PWD/${ATG_SMOKE_PROFILE:-workers/java17-maven/profile-unit-online.json}"
export ATG_LOCAL_ENGINE=podman ATG_LOCAL_IMAGE=localhost/atg-java17-maven-v3:local
export ATG_DEVELOPMENT_BEARER_TOKEN="$(<"$ATG_LIVE_DIR/control-token")"
export ATG_LOCAL_INPUT_MODE=model_generation ATG_ALLOW_MODEL_CALLS=true
export ATG_GENERATION_POLICY="$ATG_LIVE_DIR/policy.json"
export ATG_GENERATION_IMAGE=localhost/atg-generation-pydantic-v8:local
export ATG_GENERATION_CREDENTIAL_FILE="$ATG_LIVE_DIR/model-key"
export ATG_GENERATION_MAX_ATTEMPTS=1 ATG_GENERATION_REVIEW_GATE_MODE=automatic
export ATG_DEVELOPMENT_REVIEWER_ID=local-validation-service ATG_DEVELOPMENT_REVIEWER_ROLE=reviewer
export ATG_DEVELOPMENT_REVIEW_AUTHORIZATION_REF=local-development-validation
services/control/bin/atg-control
```

**3. Submit and verify from a second terminal.** Run from the repository root
and set `ATG_LIVE_DIR` to the printed directory from step 1. The client uses
only the control bearer token, never the provider key. The default objective
requests an ordinary Java unit test, not a vulnerability reproduction.

```bash
curl --fail --silent --show-error http://127.0.0.1:18081/health/ready
ATG_DEVELOPMENT_BEARER_TOKEN="$(<"$ATG_LIVE_DIR/control-token")" \
  python3 scripts/validate_local_execution.py --live-model \
    --url http://127.0.0.1:18081 \
    --profile workers/java17-maven/profile-unit-online.json \
    --output "$ATG_LIVE_DIR/summary.json"
```

A passing smoke run reaches `completed` / `done` and verifies one accepted
attempt with Analyze, Plan, Code, all three review decisions, materialization,
baseline/focused/final Maven reports,
artifact digests, cleanup confirmation, and an exact patch with no PR. The
client prints the run ID as soon as it is accepted. To resume observation
after a timeout, rerun with `--run-id <run-id>` and a fresh output filename;
this does not submit another model run. A failed or inconclusive run is not a
pass. Inspect its authenticated run status, operations, and retained evidence
before retrying. This one smoke test does not establish model quality across
repositories or validate the differential quality gate.

**4. Retain evidence, then clean up.** Follow
[evidence retention and troubleshooting](#evidence-retention-and-troubleshooting)
before stopping the database. A summary is not a replacement for retained
reports, tasks, operation receipts, or run state. The retention step removes
temporary credentials before moving the evidence into Git-ignored `results/`.

### Credential-Free Generation CI

The `generation-e2e` PR job starts a disposable HTTPS model fixture and uses
the real Go controller, PostgreSQL, and both worker images. It checks retained
readiness and admission, all three automatic approvals, and execution of the
exact accepted JUnit test. The fixture uses synthetic credentials and does not
contact a model provider. The pinned application and its Maven dependencies
still require network access. This complements the artifact-input E2E and is
not evidence of live model behavior.

To run the same check locally, build the controller and both default-tagged
worker images as above, then run `python3 -B -m tests.component.run_generation_e2e`
from the repository root. Results are retained under `results/ci-generation/`.

### Standalone ATG Demo With Admission

Analyze's numbered lines and file IDs count against the rendered context
budget, so an inventory that fit before numbering may now exceed the limit.

Use this lane as the first FLPATH-5173 end-to-end gate, before integrating
with SSC/Tekton or another demo host. Reuse the existing demo target profile
and reviewed scenario. The Go control service, PostgreSQL, artifact store,
and containers run locally; the generation worker calls only the approved
model endpoint. Profile-approved source and dependency fetches may still
need network access. No Python reference controller or VPE/VEX is required.

**One-command deployment and verification.** From the repository root:

```bash
python3 scripts/deploy_test_atg.py --dry-run
ATG_GENERATION_REVIEW_GATE_MODE=automatic \
  python3 scripts/deploy_test_atg.py --scenario creditcheck --allow-model-calls
```

The wrapper builds the controller and images, probes the generation worker,
starts disposable PostgreSQL and the loopback controller, and runs the same
verifier as the step-by-step instructions below. It accepts a private
`--credential-file` outside the checkout, uses `OPENAI_API_KEY` for direct
OpenAI or `ENMAAS_API_KEY` for EnMaaS if already loaded from a secret store,
or prompts without echo. It never needs a key for
`--dry-run`. Use `--help` for the model, image, port, and timeout options. Use
`--skip-build` only with a binary and images built from the intended revision;
it still configures and deploys a fresh stack.

To test an **already running** canonical-admission service, select the scenario
that matches its configured profile and load its bearer token from your private
token file. For example:

```bash
ATG_DEVELOPMENT_BEARER_TOKEN="$(<"$ATG_LIVE_DIR/control-token")" \
  python3 scripts/deploy_test_atg.py --test-only --scenario creditcheck --allow-model-calls
```

`--test-only` submits a new run for the selected scenario and keeps the verifier summary,
logs, and API run/operation records. It doesn't change the running service's
profile, provider, or review mode and doesn't stop it or export its database.
Use `--port` to match the existing service. Woodstox and
`application-test-gap` submissions require the service to be in manual review
mode; a mismatch is rejected before dispatch.
Use the step-by-step instructions below to observe an existing run.

CreditCheck defaults to `automatic` review; these approvals are not human
sign-off. `--scenario woodstox-inventory` and
`--scenario application-test-gap` require `manual` review. For either scenario
in manual mode, set `ATG_DEVELOPMENT_REVIEWER_ID`,
`ATG_DEVELOPMENT_REVIEWER_ROLE`, and `ATG_DEVELOPMENT_REVIEW_AUTHORIZATION_REF`.
The accepted reviewer roles are `developer` and `reviewer`.
The wrapper prints the local URL and temporary token file for your review
terminal. The verifier timeout includes time spent waiting for reviews and
checking the final evidence. It does not cancel the run.

The terminal shows the run ID, current state, and the checkpoint awaiting
review. See the [sanitized example output](../../scripts/README.md#example-demo-output).
The final `PASS` means the verifier checked the evidence, not just
that the run reached `completed`. For CreditCheck, a base assertion failure
is the expected outcome, not a demo failure. The terminal lists verified test
outcomes by subject. The results directory contains `summary.json` and the
full `verifier.log`. Retention or cleanup errors are reported separately and
still cause a nonzero exit.
The verdict also lists the recorded approvals, recovered protocol retries,
pinned commits, and patch digest. These are provenance references, not a
signed attestation. Final verification reruns the baseline and accepted tests;
local patch finalization retains the patch and evidence without pushing a
branch or opening a merge request.

Add `--verbose` for a terminal walkthrough: setup timing, the reviewed
objective and configured source pins, recorded approvals, and the approved
Plan's base/candidate expectations when available. The final verdict pairs
those expectations with verified execution and lists the accepted test paths
and IDs. Progress is polled, so approval observations may arrive together or
after execution has started. This mode does not stream raw worker logs or
provider responses.
On failure, the wrapper explains recognized diagnostics, including structured
output rejection, provider HTTP 502, and ambiguous worker status. It retains
the original diagnostic and does not infer a cause for unrecognized failures.
It lists failed or unresolved operations and, for a stack it
started, saves a bounded worker state snapshot in `worker-diagnostics.json`
before removing the workers. This is a later observation, not the original
failed response; it excludes raw wrapper output, container logs, and secrets.
For the original status observation, check `controller.log`: the controller
records the response class, captured stdout byte count, and exec exit status,
without recording the response text. These warnings can appear even if a
subsequent observation of the same worker succeeds.
For execution evidence retention failures, `controller.log` identifies the
phase, subject, and failing step (collect command, archive or exit-record
validation, evidence encoding, artifact write, write receipt, or read-back).
The collect command's exit status
and captured stdout byte count are separate from the test exit code. Raw
archive data and command stderr are not printed in this warning. A retention
failure still leaves the execution outcome unknown; it does not rerun tests.

For model-route comparisons, follow `generation:analyze`, `generation:plan`,
or `generation:code` in `operations.json` to `result.artifact_ref`, then
follow that evidence document's `result_ref`. The generation result contains
the configured model, endpoint, and tier, plus an optional `provider_requests`
array in request order. Each entry records the UTC start, HTTP-client elapsed
milliseconds, request-body byte count, HTTP status or transport outcome, and
one bounded provider correlation ID and its header name if supplied. A
recognized provider error code, numeric `Retry-After` in seconds, and
returned processing tier are recorded when available. `outcomes.json` in
owned-stack results separates these HTTP observations, generation phase
status, reported execution outcomes, and whether demo verification passed.
Two entries show that a
second request was attempted, even if neither returned usable output. The
stage diagnostic and usage counters are separate; missing usage is unknown.
No prompt, response body, authorization header, or reasoning text is recorded
in this telemetry. Client elapsed time does not separate provider queueing
from inference. Share only the necessary correlation ID, time, route, and
status with the provider; do not share an unreviewed evidence bundle.
If the wrapper's disposable PostgreSQL container fails to become ready, the
wrapper saves up to 40 log lines (at most 16 KiB) in `postgres-startup.log`
before removing it. Look under the reported results path. Logs
are not printed to the terminal, and `--test-only` never collects container
logs from an existing stack.

The wrapper retains evidence under `results/<scenario>/<start-epoch-ms>/` on
success or failure, even if setup fails before a run ID is issued. A numeric
suffix prevents overwriting an existing report with the same timestamp. The
terminal prints the UTC start time, controller run ID, and total elapsed time
through evidence retention and cleanup (including any build and setup time).
`summary.json` and
`run.json` keep that ID when available. In fresh-stack modes, the wrapper removes
temporary keys and stops the disposable stack on exit, including on verifier
timeout. A timeout may leave the retained run in a nonterminal state; the
wrapper is not a resume service. If the database export fails, it leaves the
database running and prints its name so you can recover it.

**Step-by-step deployment.** Use this path to keep the stack running across
verifier invocations or to observe an existing run.

Complete the image builds, probes, and disposable setup in step 1 above. Then
select the CreditCheck profile and configure admission in the service terminal
before starting step 2. If using a different supported target, substitute its
profile and reviewed objective together.

```bash
export ATG_SMOKE_PROFILE=workers/java17-maven/profile-quality-credit-check-online.json
export ATG_LOCAL_ADMISSION_REQUESTER_ID=local-demo-service
export ATG_LOCAL_ADMISSION_TENANT_ID=local-demo
export ATG_LOCAL_ADMISSION_AUTHORIZATION_REF=local-development-validation
```

Start the service with the rest of step 2. In a second terminal, set `ATG_LIVE_DIR`
to the private directory printed in step 1 and run the following **instead of**
the step 3 command. It uses the same profile and objective as the verified
CreditCheck run. The endpoint and model still need operator approval; setup
and credential entry should stay off camera.

```bash
: "${ATG_LIVE_DIR:?Set the private directory printed in step 1}"
ATG_DEMO_PROFILE=workers/java17-maven/profile-quality-credit-check-online.json
ATG_DEMO_OBJECTIVE_FILE=deploy/development-harness/creditcheck-objective.json
curl --fail --silent --show-error http://127.0.0.1:18081/health/ready
ATG_DEVELOPMENT_BEARER_TOKEN="$(<"$ATG_LIVE_DIR/control-token")" \
  python3 scripts/validate_local_execution.py --live-model \
    --url http://127.0.0.1:18081 --profile "$ATG_DEMO_PROFILE" \
    --canonical-objective "$ATG_DEMO_OBJECTIVE_FILE" \
    --output "$ATG_LIVE_DIR/admission-demo-summary.json"
```

For other scenarios, use the [supported objective shape](../../services/control/README.md#local-canonical-admission)
and include any per-subject expected outcomes in `statement`, which is passed
to the worker. An optional canned scenario label in `--context-input` does not
authorize work.

A pass requires admitted status, the same retained admission through
completion, and the generation, review, and execution evidence described
above. On the current Go controller, `admission-demo-summary.json` also
includes `admission.readiness`, the platform observation used for admission.
Its `readiness_id` matches `admission.result.platform_readiness_id`. A separate
`GET /readiness` reports a new observation, not the one used for this run.

To resume observation, pass `--run-id` and the same
`--canonical-objective`, omit `--context-input`, and use a fresh output file.
Retain the submitted objective, any context file, and the admission documents
alongside the normal evidence. Use the model-free Go admission tests for the
blocked case. Historical live execution runs that did not exercise this
admission path do not count as a pass. Follow step 4 above to retain evidence
before stopping the service and disposable database.

**Read the progress output.** `status` and `stage` tell you where the run is.
`revision` identifies the durable version of that run's state. It is not a
progress percentage, a model-call count, a Git commit, or a Plan revision
(which identifies a version of the Plan under review). Polling shows snapshots
and may skip revisions even though the journal retains every transition.

In the verified CreditCheck example, revision 1 recorded admission, 2 resolved
source, 3 completed baseline, and 4 started generation. Revisions 5-10 recorded
the three checkpoints and their decisions (two revisions per gate). Revision
11 completed generation, 12 completed focused tests, 13 completed final
verification, and 14 published the patch-only result. These numbers describe
one run, not a pass criterion. Look for `completed` / `done` and a passing
verifier: the same accepted test fails by assertion on the pinned base and
passes on the pinned candidate.

**Run with human review.** In step 2, set
`ATG_GENERATION_REVIEW_GATE_MODE=manual` instead of `automatic`, and configure
the reviewer identity, role, and authorization reference for the authorized
human reviewer rather than using the example's automatic reviewer attribution.

1. Run `scripts/validate_local_execution.py` with the standalone demo command
   above. It submits the run, prints its ID, and waits for completion. It does
   not prompt for or submit reviews.
2. When it reports `waiting_review`, copy the run ID and leave the script
   watching. In a separate terminal, use the development bearer token to fetch
   `GET /test-generation-runs/{runID}` and inspect the checkpoint's artifact.
   Submit the [review API request](#generation-verification-gates) against that
   exact run revision, checkpoint, and artifact. Repeat for each review gate.
3. If the verification script times out while awaiting input, resume with
   `--run-id`, the same profile and `--canonical-objective`, and a fresh
   `--output` path. The timeout does not cancel the run or require a new one.

Before Execute, use [`return_to_plan`](../../services/control/README.md#reviews-and-artifacts)
to give feedback on the current approved Plan. Its successor needs fresh
approval. Run revisions let you add human input without editing stored state
or interrupting a worker. If the service rejects a stale review, fetch and
review the current state again rather than resubmitting with only a bumped
revision.

**Record a walkthrough without a new model call.** Use macOS screen recording
(`Shift-Command-5`) or OBS to capture one terminal. Show the submitted objective,
then the saved run timeline and reviewed summary. Finish with the differential
result: the same generated test failed by assertion on the pinned base and
passed on the pinned candidate. Label the footage as a replay of a completed
live run, not a new submission. Use selected, reviewed fields only; do not
record credential setup, shell history, model payloads, or a database dump.

### Woodstox Inventory Scenario

Use this standalone scenario to verify that ATG can carry an ordinary objective
and a canned CVE reference through admission, generation, review, and execution.
The oracle is a single-revision test of Woodstox runtime dependency metadata,
not a vulnerability reproduction or a base/candidate comparison. A pass does
not establish affectedness, exploitability, or remediation.

Follow [Standalone ATG Demo With Admission](#standalone-atg-demo-with-admission)
for setup and admission identity. Before starting the service, set
`ATG_SMOKE_PROFILE=workers/java17-maven/profile-unit-online.json` instead of the
CreditCheck pair. In the submission terminal, use the same profile and replace
the CreditCheck submission with:

```bash
: "${ATG_LIVE_DIR:?Set the private directory printed in step 1}"
ATG_DEVELOPMENT_BEARER_TOKEN="$(<"$ATG_LIVE_DIR/control-token")" \
  python3 scripts/validate_local_execution.py --live-model \
    --url http://127.0.0.1:18081 --profile workers/java17-maven/profile-unit-online.json \
    --canonical-objective deploy/development-harness/woodstox-inventory-objective.json \
    --context-input deploy/development-harness/woodstox-inventory-context.json \
    --require-review-mode manual \
    --output "$ATG_LIVE_DIR/woodstox-inventory-summary.json"
```

Retain the first outcome even if it fails. In addition to the verifier result,
review the accepted test against the objective: it must read actual dependency
metadata, not simply assert a hard-coded value. Use manual review for an
explicit human check before execution. This scenario does not use or change the
separate [canned CVE artifact-input pair](#standalone-local-execution).

### Live Differential Execution

The workflow is profile-driven. Select a supported execution profile and a
reviewed objective for the application under test; no particular application or
service method is required by the shared lifecycle. Immutable base/candidate
revisions are necessary to attribute results, not a reason to couple the
controller to the application. Currently these local commands compose the
Java/JUnit adapter and Maven worker; this is not a claim that arbitrary languages
or frameworks already work without their own adapter/profile implementation.

Before step 2 in the service terminal, select the repository-relative profile:

```bash
: "${ATG_DIFFERENTIAL_PROFILE:?Set a supported repository-relative differential profile path}"
export ATG_SMOKE_PROFILE="$ATG_DIFFERENTIAL_PROFILE"
```

That profile must declare the intended immutable subjects and be compatible with
the configured worker/adapter. In the client terminal, set the same
`ATG_DIFFERENTIAL_PROFILE` and a reviewed `ATG_DIFFERENTIAL_OBJECTIVE`, plus
`ATG_LIVE_DIR` from setup, then submit:

```bash
: "${ATG_DIFFERENTIAL_PROFILE:?Set the same profile used by the service}"
: "${ATG_DIFFERENTIAL_OBJECTIVE:?Set the reviewed test objective and per-subject expectations}"
export ATG_DEVELOPMENT_BEARER_TOKEN="$(<"$ATG_LIVE_DIR/control-token")"
python3 scripts/validate_local_execution.py --live-model \
  --url http://127.0.0.1:18081 --profile "$ATG_DIFFERENTIAL_PROFILE" \
  --objective "$ATG_DIFFERENTIAL_OBJECTIVE" \
  --timeout-seconds 1800 --output "$ATG_LIVE_DIR/differential-summary.json"
```

Verify the same accepted test artifact against both subjects using the approved
Plan's test IDs and outcomes, baseline inventory, source identities, and raw
reports. For a fix-regression scenario, require an assertion failure on base and
pass on candidate, not an infrastructure failure or mere completion. Other
scenarios must retain their own explicit oracle; do not silently impose the
worked example's class names, test counts, revisions, or expectations. Use the
separate quality gate when a canonical quality decision is required.

See [development demo inputs](#development-demo-inputs) for the distinction
between an optional canned CVE reference and an authoritative security finding.
The worked example below verifies ordinary application behavior, not the canned
CVE scenario.

### CreditCheck Differential Use Case

This is an **optional worked example** of the workflow above and a historical
validation record, not the required target or an ATG contract. Its repository,
commits, method names, and baseline inventory are application-profile data.

Use the same setup above, but export
`ATG_SMOKE_PROFILE=workers/java17-maven/profile-quality-credit-check-online.json`
in the service terminal **before step 2**. That step derives `ATG_LOCAL_PROFILE`
from this selection. In the client terminal, use that same profile:

```bash
export ATG_DEVELOPMENT_BEARER_TOKEN="$(<"$ATG_LIVE_DIR/control-token")"
python3 scripts/validate_local_execution.py --live-model \
  --url http://127.0.0.1:18081 \
  --profile workers/java17-maven/profile-quality-credit-check-online.json \
  --objective 'Add only one JUnit 5 test method named encodesCustomerQueryBeforeCallingBureau for CreditCheckService#performCreditCheck. Use customer Grace Hopper and grace@example.com; assert both values are URL encoded in the bureau query. Use existing tests as the style guide. Do not change production code, dependencies, or any other test. The Plan must explicitly predict this test fails on the pinned base and passes on the pinned candidate.' \
  --timeout-seconds 1800 --output "$ATG_LIVE_DIR/differential-summary.json"
```

This profile pins public source from
`https://github.com/lzspangler/spring-boot-example-application`: base
`01a18a1b40e151ffcc1d7bef86bf335f87999750` and candidate
`83b6f931c08071133678284548ff19b13f6f8db0`. Workers use fresh isolated checkouts;
do not patch a host application checkout, change pinned commits, or weaken the
declared oracle to obtain a pass. The approved Plan must bind test IDs, target
symbols, and explicit per-subject outcomes. Generated source is untrusted; the
automatic smoke gate is not human approval or authorization for arbitrary code.

On 2026-12-03, the then-configured EnMaaS DeepSeek model completed run
`testgen-run-2db2fb7b022600be6f0d66405eba6b40`: seven baseline tests passed, the
one generated test failed by assertion on base and passed on candidate in
focused execution, and final verification ran eight tests per subject with only
that expected base failure. The black-box client verified 39 digest-bound
artifacts. Counts are a recorded example, not permission to overlook missing,
skipped, unexpected, duplicate, infrastructure-failed, or non-discriminating
tests in a later run. Inspect actual generated IDs and raw XML against that
run's approved oracle. Exit zero or `completed` alone is insufficient.

This establishes differential **execution**, not the six-check canonical quality
decision. Run the [quality smoke](#benign-differential-quality-smoke) separately
when genuine operator approval and complete evidence are available. It need not
dispatch or generate another test.

### Evidence Retention and Troubleshooting

Keep the printed run ID even when the client exits nonzero or times out.
`--run-id` with the original profile, `--live-model`, and a fresh output path
resumes observation without creating another run. It requires the same retained
database and artifact store; neither exists merely because a summary survived.
For failed runs, inspect the authenticated
`GET /test-generation-runs/{runID}` and `/operations` endpoints and follow their
artifact references via `GET /artifacts/{digest}` while the service is available.
Do not enable shell tracing or put bearer tokens into saved command transcripts.

Retain run/operation/review state, phase tasks and result receipts, raw reports,
patch and manifest, policy, ATG Git revision plus any uncommitted diff, and both
resolved worker image IDs. The artifact store contains digest-addressed bytes;
preserve the whole store rather than only a generated Java file. Output schemas
and prompt versions matter when replaying an SDK failure. Keep evidence private,
inspect it before sharing, and never archive the model key or control token.
Do not retain raw provider reasoning or introduce unredacted SDK logging.

After collecting HTTP evidence, stop the foreground control service with Ctrl-C.
From the repository root in the terminal containing `ATG_LIVE_DB` and
`ATG_LIVE_DIR`, set `ATG_RUN_ID` to the ID printed by the client and
`ATG_SCENARIO` to a short label such as `creditcheck` or `woodstox-inventory`.
Save the database before removing its container, then move the evidence to
`results/<scenario>/<run-id>/`. If a stack was reused across attempts, retain
all of its evidence together under the final run ID.

```bash
set -euo pipefail
set +x
umask 077
: "${ATG_RUN_ID:?Set the run ID printed by the client}"
: "${ATG_SCENARIO:?Set the scenario label}"
[[ "$ATG_RUN_ID" =~ ^testgen-run-[0-9a-f]{32}$ ]]
[[ "$ATG_SCENARIO" =~ ^[a-z0-9][a-z0-9-]*$ ]]
result_dir="results/$ATG_SCENARIO/$ATG_RUN_ID"
git check-ignore -q -- "$result_dir"
test ! -e "$result_dir"
podman image inspect --format '{{.Id}}' localhost/atg-java17-maven-v3:local \
  > "$ATG_LIVE_DIR/maven-image-id.txt"
podman image inspect --format '{{.Id}}' localhost/atg-generation-pydantic-v8:local \
  > "$ATG_LIVE_DIR/generation-image-id.txt"
git rev-parse HEAD > "$ATG_LIVE_DIR/atg-revision.txt"
git diff --binary HEAD > "$ATG_LIVE_DIR/atg-worktree.diff"
podman exec "$ATG_LIVE_DB" pg_dump -U atg -d atg --file /tmp/atg-run-state.sql
podman cp "$ATG_LIVE_DB:/tmp/atg-run-state.sql" "$ATG_LIVE_DIR/database.sql"
# Stop here and fix retention if any command above fails.
podman stop "$ATG_LIVE_DB"
rm -f "$ATG_LIVE_DIR/model-key" "$ATG_LIVE_DIR/control-token" "$ATG_LIVE_DIR/database-password"
unset ATG_DEVELOPMENT_BEARER_TOKEN ATG_GENERATION_CREDENTIAL_FILE ATG_DATABASE_URL
```

Review the remaining files for credentials before moving them. If setup stopped
before a run ID was issued, skip this retention sequence: stop any database
container you started, remove the `model-key`, `control-token`, and
`database-password` files from the temporary run directory, and unset any
exported bearer token and database URL.

```bash
mkdir -p "results/$ATG_SCENARIO"
mv "$ATG_LIVE_DIR" "$result_dir"
unset ATG_LIVE_DIR ATG_LIVE_DB
printf 'Results: %s\n' "$result_dir"
```

These image-ID commands assume tags have not been rebuilt since startup. The
dispatch bindings and operation evidence are authoritative for the actual run;
do not substitute a newer image when restoring or investigating it. The diff
does not contain untracked source files; record any such build inputs separately
after checking for secrets. Clear any bearer token exported in other terminals.
Git ignore rules prevent ordinary staging, not disclosure: don't force-add or
share unreviewed results, which can contain source, model outputs, and database
state. Keep evidence on storage appropriate for its retention needs.

| Observation | Meaning and Next Step |
| --- | --- |
| Service startup rejects worker identity or adapter | Rebuild from current source; probe with `ATG_GENERATION_ADAPTER=java-junit-v1` and check the matching `output_adapter_id`. A short probe does not authorize model calls. |
| HTTP 503 readiness | Inspect dependency `checks`, database readiness, and configured paths/ports. Do not submit against another process merely because its port responds. |
| `ModelServerError:http_504` | Upstream inference timed out; catalog and short requests can still work. Retain the task and timing, then use an explicitly authorized fresh retry/fallback. |
| `harness_failed:output_token_limit` or `incomplete_tool_call` | Output was truncated, not a test failure. Review the cap and scope; do not count a partial response as generated tests. |
| `harness_failed:schema_validation`, `invalid_json`, `no_output`, `unknown_tool`, `content_filter`, or `invalid_provider_response` | Safe SDK failure category, not proof of a gateway outage. Inspect tasks/receipts; do not bypass validation or enable raw response logging. |
| `harness_failed:unexpected_model_behavior` or an older `UnexpectedModelBehavior` | Exact cause was not classified. A historical class-only diagnostic cannot establish that the provider, prompt, or schema caused it. |
| `waiting_review` | A manual gate awaits an attributed, revision-bound decision. It is not a hung request; never fabricate human approval to advance it. |
| `outcome_unknown` | Reconcile the original operation and receipt; do not blindly dispatch replacement work. |

The controller owns retry authorization. A failed model phase is not a Maven
failure, and a rerun is not a pass until evidence verification finishes. Probes
report `live_integration: not_verified` intentionally: their own SDK/readiness
check is model-free, even after a separate live run succeeds.

## Generation Verification Gates

Go owns the Analyze/Plan/Code operations and review checkpoints and uses a
replaceable bounded worker protocol. A local Pydantic image is built and
passes its isolated worker probe. Image tests alone are **not a live generation
validation**; use the [control-service smoke test](#live-control-service-smoke-test)
to exercise the composed live flow.

Model mode requires both `ATG_LOCAL_INPUT_MODE=model_generation` and
`ATG_ALLOW_MODEL_CALLS=true`, plus a policy, prebuilt local image, private key
file and reviewer attribution. Defaults remain artifact-input with no model
calls. `workers/generation/` examples contain invalid placeholder endpoints and
must not be mistaken for working configuration. Full settings are documented in
the [control module](../../services/control/README.md#staged-generation-gate).

With permitted dependencies configured, create accepts an objective:

```json
{"objective":"Add a focused regression test for the specified repository behavior."}
```

The server owns source/profile, model/harness selection, context and budgets.
GET status exposes `waiting_review` checkpoints after Analyze, Plan, and Code
(`checkpoint.stage` is `analysis`, `plan`, or `code`). An
authenticated review at `/test-generation-runs/{runID}/reviews`
supplies the exact observed revision and artifact, for example:

```json
{
  "expected_revision": 5,
  "decision_id": "unique-human-decision-id",
  "checkpoint_id": "<checkpoint id from status>",
  "stage": "plan",
  "artifact_ref": "<exact checkpoint artifact digest>",
  "action": "approve",
  "rationale": "Reviewed the source evidence and proposed test behavior."
}
```

`expected_revision` is the observed run revision, not a fixed sequence or the
Plan revision. Re-read the current checkpoint if it conflicts. Reviewer identity,
role, and authorization reference are configured server-side. Code approval
additionally supplies independently confirmed `expected_test_ids`; neither
suggested IDs nor a model's approval claim authorizes execution. No SCM
publication is enabled.

One generation recipe serves both local and eventual Tekton use. It has no
default Python base; the local Pydantic build used the digest-pinned official
Python 3.12 slim Bookworm index below. The Pydantic dependency lock is hashed and
the strict root build context includes only declared module/entrypoint inputs.
No image was published.

```bash
podman build --pull=missing \
  --build-arg PYTHON_BASE=docker.io/library/python@sha256:935c3c5b12357a7e10caa9c1e6ca5692344d97cf229832ef584be2cec9fc03df \
  --build-arg HARNESS=pydantic_ai \
  -t localhost/atg-generation-pydantic-v8:local \
  -f workers/generation/Containerfile .
podman run --rm --env ATG_GENERATION_ADAPTER=java-junit-v1 \
  --entrypoint python localhost/atg-generation-pydantic-v8:local \
  -m atg_generation_worker probe
podman run --rm --entrypoint python localhost/atg-generation-pydantic-v8:local -m pip check
podman image inspect --format '{{.Id}}' localhost/atg-generation-pydantic-v8:local
```

The probe must report `output_adapter_id: java-junit-v1` and the expected pinned
Pydantic harness version. Omitting `ATG_GENERATION_ADAPTER` fails closed. The
control service selects it from the execution profile's `generation_adapter`;
set it explicitly for standalone probe invocations. `--pull=missing` permits
fetching the pinned public base; use `--pull=never` only after that digest is
present locally. Neither command publishes an image.

Run SDK-free tests locally, then require **zero SDK skips** in the image test:

```bash
PYTHONDONTWRITEBYTECODE=1 python3 -m unittest discover \
  -s services/generation-worker/tests -p 'test_*.py' -v
podman run --rm --network none --read-only \
  --volume "$PWD:/repo:ro" \
  --env PYTHONPATH=/repo/services/generation-worker/src \
  --env PYTHONDONTWRITEBYTECODE=1 \
  --entrypoint python localhost/atg-generation-pydantic-v8:local \
  -m unittest discover -s /repo/services/generation-worker/tests -p 'test_*.py' -v
```

The image's SDK imports, a network-disabled OpenAI-compatible mock request,
dependency consistency, and isolated rootless OCI probe pass. A bounded live
Pydantic AI run has also completed Analyze, Plan, Code, attributable review,
materialization, focused Maven execution, and final verification using the
repository-discovery context mode. It added one ordinary unit test; it did not
exercise the CVE or any resource-exhaustion input. The online execution profile
allows test egress, so generated code must still be reviewed before execution.
Aider stays blocked until its request/token and shell/tool controls can be
verified. One successful workflow validates integration plumbing, not model
quality across repositories or security scenarios.

## Current Playground

As of 2026-11-17, a temporary demo fork was available locally for experiments. It is
temporary; its location and availability are expected to change. Keep machine
paths and access details in ignored local context, never in build dependencies,
canonical contracts, fixtures, or committed credentials.

The inspected temporary fork was clean at
`79cd122f776b6f85e14f5dd52ffc2318cd44e348`. The earlier demo baseline was
`80615e380cac6fcfba8c4b92b882686d855e4fef`. These are source-inspection snapshots,
not evidence of live deployment health or proof that either snapshot is an
approved execution profile. Reinspect and record the new source/configuration
identity when using a replacement playground; do not depend on these snapshots
at service startup.

The fork adds `cluster/` operation helpers and a unit-generation CPU-request
adjustment; the inspected core task/pipeline/image flow retains the demo design.
Its action helper launches the existing demo-compatible generator, not a
conformant ATG controller/worker flow. Historical cluster notes are observations,
not current readiness evidence.

## First Supported Application Profile

FLPATH-5048 will first exercise profile-driven execution against the sample
application, `lzspangler/spring-boot-example-application` (Java 17/Spring Boot),
independently of where the temporary demo fork is checked out or deployed. This
is a first-class development/integration target, not a demo-specific controller
path.
The upstream Java 21/Quarkus target becomes a separate portability/coverage
milestone; retain both profiles once implemented.

The demo imports the application into GitLab and commonly selects moving `main`.
Resolve and pin the actual application commit and dependency states; the
playground infrastructure SHA is not the application SHA. VPE's checked-in
analysis profile names upstream commit
`01a18a1b40e151ffcc1d7bef86bf335f87999750`; equality with the imported application
was confirmed on 2026-11-18. By 2026-11-20 the re-seeded GitLab main had advanced
to `83b6f931...`, so the initial profile remains pinned independently of that
branch. The [runtime evidence](../../docs/architecture/flpath-5048-runtime.md#bounded-baseline-validation-2026-11-20)
now includes actual execution of the initial pin. Preparation metadata and this
baseline probe are not an approved ATG execution profile.

Implement and authorize a versioned execution profile with pinned tool/image and
dependency identities, commands, focused test selection, application setup/reset,
reports, execution limits, credential/network policy and artifact requirements.
Keep Spring health endpoints and Maven report paths behind profile/framework
adapters, not controller lifecycle or provider logic. Each run binds the
profile ID, version, and SHA-256 digest from server configuration; callers cannot
select or alter the profile. The development API remains disabled until that
immutable identity is configured. No concrete profile is created or approved
merely by this document.

Start with focused baseline tests and independent same-subject controls, then an
explicit immutable candidate and characterized comparison. Same-subject controls
prove execution relationships, not remediation. The demo's optional synthetic artifact
seed may publish identical bytes under a "fixed" version label; coordinates alone
cannot establish a behavioral fix. Quarkus coverage must later reuse the same
controller lifecycle/retry/recovery logic, though its profile/adapters may differ.

## Reuse From Demo Environment

The replacement may reuse the harness infrastructure:

- OpenShift Pipelines/Tekton and its workspace/PVC provisioning.
- Git repository access and Maven settings/artifact repository configuration.
- Approved AI endpoint configuration and credential references.
- Worker image recipes and separate SCM publication credentials where approved;
  current recipes are not proof of adequate untrusted-code isolation.

These are deployment concerns. They do not define ATG request, run-state,
review, evidence, or outcome contracts.

## Inspected Reuse Boundaries

Paths in this table are relative to the inspected demo checkout.
Use them as implementation references; do not import the checkout at runtime.

| Element | Useful implementation material | Required ATG change or limitation |
|---|---|---|
| `pipelines/tasks/git-clone.yaml` | Checkout/ref handling, resolved commit result, workspace and credential bindings | Require and verify immutable subject identities; support for a SHA is not enforcement of one |
| `pipelines/tasks/maven.yaml` and `pipelines/pipelines/agentic-test-generation*.yaml` | Explicit Maven execution, direct Failsafe goals, pipeline task ordering | Record actual focused test IDs/counts/reports, not exit status alone; require approved toolchain/command profiles |
| `pipelines/tasks/ai-generate-tests*.yaml` | Agent invocation, scratch-copy workflow, bounded generation attempts, test copy-back | Separate agent task execution from repository workloads and their credentials; do not copy a combined credential-bearing shell task into production |
| `pipelines/tasks/deploy-app-under-test.yaml`, `reset-app-under-test.yaml`, and `cleanup-app-under-test.yaml` | Run-derived application resources, service/readiness outputs, reset and teardown primitives | Keep Spring/actuator/in-memory-state behavior in profile/adapters; verify reset and cleanup; best-effort teardown is not a success guarantee |
| `pipelines/images/` | Build/agent image recipes and writable-home patterns | Pin and approve images/toolchains for the first Spring profile; Java 17 execution is not evidence of Java 21/Quarkus coverage |
| Temporary fork's `cluster/` helpers | Local inspection and manual PipelineRun submission helpers | Playground operations only; not a durable task/attempt ledger, retry scheduler, or provider reconciliation contract |

The observed flow uses one checkout, copies it into agent scratch, copies accepted
changes back, and reruns Maven in the shared checkout. It does not materialize the
same approved tests independently against immutable base and candidate subjects.
Model credentials/Maven settings remain accessible in the generation step that
runs repository code. Test verification primarily trusts command exit status,
and there is no ATG report/log durability acknowledgement before cleanup. These
are known limits of the compatibility baseline. Development-only credentials are
permitted for the initial proof; credential isolation and production hardening
are not prerequisites for it.

## Current Modularity-Proof Flow

The first replacement path should preserve the demo's purpose while separating
the modules being demonstrated:

```text
Demo trigger/request
  -> Go control component
  -> generation worker adapter (existing demo agent behavior, replaceable)
  -> generated patch/test artifacts
  -> Go-controlled execution dispatch
  -> Tekton test worker using the Java 17/Spring profile
  -> demo evidence and pipeline compatibility result projection
```

The existing demo agent may be reused behind a generation-worker boundary; merely
wrapping the old combined Task is not the proof. Maven test execution must be a
separate profile-driven worker, and controller lifecycle/results must not depend
on host-specific Task or PipelineRun objects. Preserve legacy result fields
where needed (`TESTS_ADDED`, `PR_URL`, `RUN_REF`, `EVIDENCE_REF`) without making
them the canonical ATG result model. Keep the Python reference out of the runtime
composition.

This development run demonstrates generation/test integration and modular
handoffs only. It does not require VPE/VEX, Analyze/Plan durable approval,
base/candidate differential execution, production credential isolation, or MVP
sign-off evidence, and it must not claim those outcomes. Record the exact source,
commands, selected tests, worker/profile identities, and available test reports
so the proof can be reproduced and compared with the original demo behavior.

The compatibility target is the original standalone unit-generation path, not
the separate functional or integration pipelines:

```text
clone pinned source
  -> optional signature verification
  -> baseline Maven package
  -> generation worker (scratch copy; bounded generate/verify attempts)
  -> copy only changed src/test files to the shared workspace
  -> Maven verify when TESTS_ADDED is nonzero
  -> tests-only PR/MR when TESTS_ADDED is nonzero
```

The generation worker's per-candidate check is Maven `test` with a Surefire
selector for changed test classes; the later pipeline check is a separate Maven
`verify`. Preserve that distinction rather than replacing both with an
unqualified command.

The 2026-11-20 cluster's `agentic-test-generation-unit` pipeline instead uses
`test` for its later rerun. The flow above describes the intended compatibility
target, not a claim that the current deployed pipeline already matches it.

The original Pipeline results are `CHAINS-GIT_URL`, `CHAINS-GIT_COMMIT`,
`TESTS_ADDED`, and `PR_URL`. `TESTS_ADDED` is the count of changed test files,
not their path list; `PR_URL` is empty when no PR/MR is created. The generation
Task separately returns `ATTEMPTS` and `LAST_ERROR`; clone metadata also includes
the resolved commit identity. A replacement may add `RUN_REF`, `EVIDENCE_REF`,
and `terminal_status`, but those are ATG compatibility extensions, not original
pipeline results. Canonical ATG manifests remain authoritative for paths,
digests, test evidence, and lifecycle status.

## Later MVP Flow

The later conformant MVP entrypoint implements the full ATG lifecycle rather
than treating the compatibility projection as its public result model:

```text
request/admission
  -> Analyze -> durable Plan review
  -> Code -> durable generated-change review
  -> independent base/candidate Execute
  -> quality/differential gates
  -> provenance/evidence publication
```

The existing demo slash-command trigger and pipeline name can be retained only
as a deployment migration mechanism. The resulting run must emit the ATG v1
contracts, not `TESTS_ADDED`, `ATTEMPTS`, or `PR_URL` as its public result
model.

## Migration Boundary

For the current development proof, the Tekton adapter accepts the Go control
component's task/attempt intent and runs separate generation or test workers
behind stable provider interfaces. It returns attributable observations and
artifact references; it must not absorb controller lifecycle/retry authority.
Existing Maven/artifact and SCM infrastructure may be reused through the demo adapter.
The old generator task is a generation-worker implementation candidate, not the
entire replacement path. Production/MVP migration still requires the later full
ATG contracts and evidence gates.

The FLPATH-5051 spike contributes responsibility/provider decision evidence, not
production code. It is reviewed and accepted: Option C uses controller-owned
lifecycle/reconciliation with Kubernetes Jobs for individual attempts. This does
not prove a live Job backend; retain the required isolation, recovery, and evidence
gates during implementation.

## Tekton Portability Boundary

**What runs today:** the deployed ATG backend is managed Kubernetes Jobs
(`internal/provider/kubeengine`) — the controller creates, observes, seals,
and TTL-reclaims each worker Job. All retained validation evidence used this
backend. The TSSC demo's own Tekton pipelines orchestrate its side (clone →
package → ATG consumer → re-run → open-pr) but call ATG over HTTP; ATG's
workers are never Tekton TaskRuns.

**The Tekton provider** (`internal/provider/tekton`) is the portability track:
a renderer, namespaced API client, and TaskRun-result persistence tested
against deterministic fakes — not selected by the production executable.
A FLPATH-5195 decision records Tekton for new OpenShift provider work on
that separate track. The boundary notes below remain design input; implement
the equivalent checks for any future backend, Kubernetes Jobs or Tekton:

- The controller supplies an authorized task/attempt intent, immutable
  specification digest, stable submission token, and approved profile reference.
  The adapter maps these to pinned TaskRun/PipelineRun resources, workspace and
  service-account bindings, timeouts, and results; Tekton API objects stay outside
  the canonical lifecycle model.
- Test duplicate submission and create-response loss using deterministic resource
  identity and persisted attempt mapping. Reconcile existing resources only after
  checking task/attempt/specification identity and recording the resource UID;
  a matching label or name alone is not sufficient authority to adopt a job.
- Normalize provider observations without converting a successful PipelineRun
  into proof that the expected tests executed. Missing/pruned resources do not
  prove a job never ran. Cancellation requested is distinct from confirmed
  workload termination, and cleanup may include resources beyond the run object.
- Model required artifact durability separately from Tekton results and logs.
  Provider pruning/TTL/finally behavior must not discard required evidence before
  acknowledgement. Record platform-native retries within controller policy.
- Begin with a stateful provider simulator for controller tests, then pinned
  resource-rendering/API fixtures for the adapter. Exercise create conflicts,
  authorization rejection, pending/unschedulable work, interrupted status/watch,
  stale/duplicate observations, timeout, cancellation, and cleanup failure.

The Go control module now contains a provisional `tekton.dev/v1` TaskRun/PipelineRun
renderer, identity-bound observation normalizer, and a provider adapter tested
against deterministic API fakes and status fixtures. This is not a cluster API
client or production provider selection. These tests do not establish live RBAC,
admission behavior, workspace/credential isolation, egress/resource enforcement,
actual cancellation/teardown, or artifact survival after pruning. Those require
integration on a recorded platform/profile. The same provider conformance contract
must remain usable by a non-Tekton adapter.

## Bounded Spring Baseline Probe

`spring-profile-validation.yaml` is an explicitly launched development Pod, not
an execution profile, production worker, or Go-provider integration. It checks
out the pinned application with a digest-pinned Git image, then uses the
digest-pinned Java 17/Maven image for clean package, focused test, verify, and a
resolved dependency inventory. It makes no model calls, pushes, or PRs and mounts
no Secrets or API token. This probe resolves from public Maven Central; it does
not validate the demo's credential-bearing Artifactory settings.

The 2026-11-20 run passed 121 tests in package, 7 focused tests, and the same 121
tests in verify, with no failures, errors, or skips. The full inventories, timing,
worker identity, failed probe attempts, and retained archive digest are recorded
in the [runtime evidence](../../docs/architecture/flpath-5048-runtime.md#bounded-baseline-validation-2026-11-20).

The Pod requests only 25m CPU because the development workers were almost fully
reserved despite low measured utilization. This is a scheduling workaround, not
production sizing. The Maven container still has a 2-core/4Gi limit, a 2Gi memory
request, a 4-GiB ephemeral-storage limit, and a 900-second overall deadline. No
existing workloads are resized by the manifest. Review the manifest and cluster
capacity before launching it elsewhere; it does not enforce egress/PID policy.
The observed run was admitted with the existing `artifactory-scc` and `default`
service account. Its fixed UID/fsGroup must be reviewed for another namespace's
SCC policy; this manifest does not grant permissions or prove restricted-SCC
compatibility.

After authenticating and checking development-cluster health, use an explicit
context/namespace and a new archive destination:

```sh
set -euo pipefail
umask 077
: "${ATG_KUBE_CONTEXT:?Set the development cluster context}"
: "${ATG_NAMESPACE:?Set the development namespace}"
: "${ATG_EVIDENCE_ARCHIVE:?Set a new local evidence archive path}"
test ! -e "$ATG_EVIDENCE_ARCHIVE"
POD="$(oc --context="$ATG_KUBE_CONTEXT" -n "$ATG_NAMESPACE" create -f deploy/development-harness/spring-profile-validation.yaml -o name)"
oc --context="$ATG_KUBE_CONTEXT" -n "$ATG_NAMESPACE" wait --for=condition=Initialized "$POD" --timeout=90s
oc --context="$ATG_KUBE_CONTEXT" -n "$ATG_NAMESPACE" wait --for=condition=Ready "$POD" --timeout=780s
oc --context="$ATG_KUBE_CONTEXT" -n "$ATG_NAMESPACE" exec "$POD" -c maven -- tar -C /workspace -cf - evidence > "$ATG_EVIDENCE_ARCHIVE"
```

Readiness means evidence is collectible, **not that validation passed**. Retain
the Pod UID, resolved image IDs, and effective resource/security settings too.
Check the archive's digest, every phase exit code, nonempty XML report inventories,
test IDs/counts and outcomes before acknowledging collection. Missing reports or
timed-out commands are not passing tests. Keep phase directories separate: the
focused reports must not include stale full-suite XML. These tests include eight
integration classes under Surefire and must not be described as unit-only.

Only after verified retention, release the collector barrier. For a successful
run, confirm termination and delete only the recorded Pod:

```sh
oc --context="$ATG_KUBE_CONTEXT" -n "$ATG_NAMESPACE" exec "$POD" -c maven -- /bin/sh -c 'printf "collected\n" > /workspace/release'
oc --context="$ATG_KUBE_CONTEXT" -n "$ATG_NAMESPACE" wait --for=jsonpath='{.status.phase}'=Succeeded "$POD" --timeout=60s
oc --context="$ATG_KUBE_CONTEXT" -n "$ATG_NAMESPACE" delete "$POD" --wait=true --timeout=30s
```

For failures, preserve the failed or `not_reached` outcomes and confirm failed
termination instead; do not reinterpret them as success to perform cleanup.
The overall deadline includes collection. A hung collector is bounded, but the
ephemeral workspace can disappear without a retained archive. Local retention
does not satisfy production-durable artifact publication or profile approval.

## Offline Test-Generation Simulator

With Go 1.26.2 and module dependencies available locally, run the simulator from
the Go module directory without a database, repository checkout, Maven, Tekton,
or a cluster:

```bash
cd services/control
go run ./cmd/atg-testgen-sim -scenario success
go run ./cmd/atg-testgen-sim -scenario retry
go run ./cmd/atg-testgen-sim -scenario no-changes
go run ./cmd/atg-testgen-sim -scenario unknown-outcome
```

The embedded `internal/testgensim/offline-profile.json` is synthetic metadata,
not an executable Maven profile. The simulator hashes those exact embedded bytes
and binds that digest to the simulated run. Deterministic in-memory workers return
scripted outcomes to the real Go coordinator; Maven phase names are labels only,
and the repository and change-request URLs use the reserved `example.invalid`
domain. The simulator process makes no network or subprocess calls. Go's initial
toolchain/module bootstrap is separate and must already be satisfied for a fully
air-gapped build. All report evidence and results are synthetic and must not be
treated as test, build, source, or provider evidence. This exercises
orchestration and retry semantics only; it does not validate a real application
profile or worker.

The same simulator can be exposed through the Go control HTTP server in an
explicit loopback-only mode:

```bash
cd services/control
ATG_MODE=offline-simulation go run ./cmd/atg-control
```

Submit one of `success`, `retry`, `no-changes`, or `unknown-outcome` to
`POST http://127.0.0.1:8080/development/simulations/test-generation` with a JSON
body such as `{"scenario":"retry"}`. The endpoint returns the same synthetic
report as the CLI. This mode binds only to an IPv4 or IPv6 loopback IP address;
it does not configure run persistence, authentication, execution-provider
dispatch, or production readiness. `/health/ready` and execution routes remain
unavailable. The default control-service mode does not expose the simulator.

## Benign Differential Quality Smoke

Start the Go control service in `local-development` mode using the setup above.
The canonical pair lookup and quality routes are available in both input modes;
the quality smoke itself requires no model credential. Supply an already persisted canonical pair for an ordinary
behavior regression (for example, a reviewed test of blank display-name
handling), with an approved base-fail/candidate-pass expectation and complete
attributable execution evidence. Export the service's
`ATG_DEVELOPMENT_BEARER_TOKEN` in the client shell and supply the authoritative
run revision that the approved pair is bound to:

```bash
python3 scripts/validate_local_quality.py --url http://127.0.0.1:18081 \
  --pair-id "$ATG_QUALITY_PAIR_ID" \
  --expected-run-revision "$ATG_QUALITY_RUN_REVISION"
```

The loopback-only client makes at most five HTTP requests, with no polling,
model calls, or execution dispatch. It reads the canonical pair, submits its
task revisions to the quality gate, and requires
`fixed_behavior` with all six checks passing. It reads the persisted decision
and verifies that requests with the same and a fresh idempotency key both
return that decision without changing its revision. Only then does it print a
JSON summary. HTTP errors (including stale revisions or unavailable routes),
non-passing decisions, and replay mismatches exit nonzero.

For a completed differential model run, the service can project its retained
evidence into canonical terminal records without dispatching another worker.
Configure `ATG_LOCAL_QUALITY_PROFILE_APPROVAL` with the path to an operator-
approved JSON file containing `decision_id`, `reviewer` (identity, role and
authorization reference), and `approved_profile_digest`. The digest must be
the service's logged `profile_digest`, which binds the profile to the exact
local worker image, not just the hash of the profile file. Use an approved
HTTPS source with a known benign base-fail/candidate-pass case. Rebuild the
worker images so they retain the source tree evidence and propose explicit
`test_ids`, `target_symbols`, and concrete subject expectations for review.

Set this environment variable **before starting the service**. If approval is
obtained after execution, stop and restart the service with the same database,
artifact root, source profile, model policy, and worker image bindings, plus the
approval setting. Keep the original run ID; do not generate another test just
to project it. The approval must come from an authorized operator: neither an
AI agent nor the automatic development review gate may invent reviewer identity,
authorization, or a profile-approval decision. Without that approval, report
"differential execution verified; canonical quality decision not verified" and
retain the evidence instead of claiming `fixed_behavior`.

```bash
python3 scripts/validate_local_quality.py --url http://127.0.0.1:18081 \
  --run-id "$ATG_COMPLETED_DIFFERENTIAL_RUN_ID"
```

Projection requires a completed run, confirmed cleanup, reviewed mappings,
the exact approved test artifact, and focused observations of both subjects.
It refuses single-subject, incomplete, or ambiguous evidence. The canonical
Code approval records the original reviewed test-artifact digest; it does not
claim approval of the later manifest or authorize another execution.
The Go PostgreSQL HTTP integration test uses canonical fixture records. An
unseeded `fixed_behavior` result is a separate validation requirement.
