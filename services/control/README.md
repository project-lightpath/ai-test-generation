# ATG Control Service

Initial production control component for FLPATH-5048. This module is intentionally
standalone from the Python reference and builds with Go 1.26.2 or newer.

```bash
make check
make race
```

`make package` creates local binary archives. `make control-image` cross-builds a
static Linux controller and packages it as a non-root `scratch` image using the
repository's digest-pinned certificate layer. Set `CONTROL_ARCH` and
`CONTAINER_ENGINE` for the target cluster and build engine.

The default executable exposes liveness and fail-closed production execution
routes. Default-mode readiness remains blocked until its production dependencies
are initialized; configuration strings alone do not make a backend ready.
Explicit loopback-only development modes are separate: `offline-simulation`
performs no external work, while `local-development` uses real PostgreSQL,
development FileStore artifacts, and isolated local OCI workers. Local readiness
does not claim production readiness or live generation.

Run locally with `go run ./cmd/atg-control`. `GET /health/live` reports process
liveness; `GET /health/ready` returns 503 while any required runtime dependency
is unavailable. `ATG_MODE=production` composes PostgreSQL, S3, the approved
execution catalog, Kubernetes Jobs, TokenReview/SubjectAccessReview access
control, and the durable execution reconciler. It requires in-cluster
credentials and the complete fail-closed configuration described by the
[standalone Helm release](../../deploy/README.md#standalone-atg-lab). Quality
evaluation remains optional and unavailable in this execution profile. The
controller does not execute repository commands in its own process.

The `internal/provider` package defines the normalized provider boundary, and
`internal/store/postgres` contains the durable ledger/migration implementation.
The HTTP component defines `POST /execution-pairs`, `GET /execution-pairs/{id}`,
`GET /executions/{id}`, and revision-checked `POST /execution-pairs/{id}/cancel`.
Creation accepts run/generation/profile/selection references only; the pinned
catalog resolves them to matching approved task specifications. Kubernetes
TokenReview authenticates caller tokens and SubjectAccessReview authorizes each
operation; authorization decisions are durably audited in PostgreSQL.
PostgreSQL integration tests
run when `ATG_TEST_DATABASE_URL` is set. Run all database-backed control flows,
including the HTTP quality decision/persistence/replay path, with
`ATG_TEST_DATABASE_URL=<disposable PostgreSQL URL> make test-integration`; the
target fails instead of silently skipping when the variable is unset. The
[disposable PostgreSQL recipe](../../deploy/development-harness/README.md#postgresql-integration-tests)
includes startup, readiness, CI profile/asset settings, and cleanup. The quality
flow uses test-only authorization and evidence adapters and seeds terminal task
records, so it verifies the API and durable decision boundary without claiming
a production quality adapter. `internal/testkit` contains only deterministic
development/test substitutes; the production executable does not import or
select them.

**Execution backends.** Three distinct roles exist and must not be conflated:

- **Managed workers (deployed backend):** the controller directly creates
  and manages Kubernetes Jobs for both the Maven execution worker and the
  model-call generation worker (`internal/provider/kubeengine`). The
  controller owns the full lifecycle — suspend, start, observe, collect,
  seal, reclaim — with admission binding, receipt gates, and a finished-Job
  TTL. All retained validation evidence (including both MR runs) used this
  backend.
- **Tekton provider (portability track):** `internal/provider/tekton` holds
  a renderer, namespaced API client, and TaskRun-result persistence, tested
  against deterministic API fakes. It is not selected by the production
  executable; a future backend selection would wire it behind the same
  provider contract.
- **TSSC pipelines (consumer side):** the demo's own Tekton pipelines
  orchestrate clone → package → ATG submission → re-run → open-pr. The ATG
  consumer runs inside a Tekton TaskRun on the TSSC cluster and talks to
  ATG over HTTP; ATG's workers are never Tekton TaskRuns.

Kubernetes Jobs are the selected worker primitive. See
[`flpath-5048-runtime.md`](../../docs/architecture/flpath-5048-runtime.md)
for the selected control boundary and
[`repository-layout.md`](../../docs/architecture/repository-layout.md#provisional-phase-runtime-boundaries)
for phase-language and harness guidance.

`internal/materialization` reconstructs the approved generated-test files only
after checking the patch, materialized-file, base-file, subject, and path
identities; it rejects symlinks and non-regular targets, and verifies exact
preimages before atomic writes. `internal/artifact.FileStore` is a durable local
content-addressed development adapter, not the production S3-compatible store.
Materialization requires an independent workspace-attestor port; the test echo
adapter is not production source attestation. `internal/report` accepts only the
profile-selected `application/xml` report format and bounded JUnit XML, preserving
failed, skipped, missing, and unexpected test identities without asserting pass.
`execution.DecodeBoundProfile` strictly decodes profile bytes against the task's
artifact and approval digests but does not authenticate the reviewer or execute
profile commands; those require the approved authorization and worker adapters.
Provider submissions carry URI/digest/media-type/size references for the exact
task-spec bytes and approved profile. The controller publishes task-spec bytes
after admission and blocks if the returned reference differs from the deterministic
reference used by reconciliation. `internal/artifact.S3Store` implements both
artifact interfaces with a pre-provisioned bucket and an AWS SDK client supplied
by the caller. The endpoint must enforce conditional `PutObject` (`If-None-Match:
*`). The adapter checks existing bytes before accepting a repeated publication
and checks SHA-256 on bounded reads. Production loads the AWS credential chain
with EC2 metadata disabled, supports a separately mounted S3 CA bundle, and
checks PostgreSQL, the bucket, and the Kubernetes API during readiness.
`internal/evidence.Publisher` verifies stored evidence bytes, records a provisional
result before cleanup, then publishes and records a final result only after cleanup
and termination are known. The PostgreSQL ledger binds both deliveries to their
attempt and expected task revision, retaining earlier attempts' evidence across
retries without overwriting the current task's result. Migration
`0002_attempt_results.sql` backfills existing deliveries and recorded termination
proof; the initial migration remains unchanged. `execution-result.schema.json`
describes operational
evidence and does not claim test pass; no application-specific commands or worker
platform are selected by these framework-neutral components.

## S3 Artifact Integration

**OpenShift workspace preparation.** Build the Git-capable preparation image
with `make -C services/control worker-prepare-image`; use `WORKER_INPUTS_ARCH`
to select the cluster architecture. The standalone `atg-control
render-preparation-job` command reads one authorized dispatch envelope on stdin
and emits a `batch/v1` Job as JSON. It does not contact Kubernetes or submit a Job.

```bash
services/control/bin/atg-control render-preparation-job < dispatch.json > preparation-job.json
```

Set `ATG_PREPARE_IMAGE` and `ATG_EXECUTION_IMAGE` to digest-pinned image
references. Set `ATG_PREPARE_SERVICE_ACCOUNT`, `ATG_PREPARE_WORKSPACE_CLAIM`,
`ATG_PREPARE_CREDENTIALS_SECRET`, `ATG_WORKER_S3_ENDPOINT`,
`ATG_WORKER_S3_BUCKET`, and `AWS_REGION`. For the OpenShift deployment, set
`ATG_PREPARE_REQUIRED_SCC=restricted-v2` and reference the RGW trust ConfigMap
through `ATG_PREPARE_CA_CONFIGMAP` as required. The Secret must be read-only in
RGW and grant reads of the approved task, profile, and materialization artifacts.
Use a fresh attempt-exclusive PVC writable by the admitted worker UID, and
enforce acquisition egress to the approved Git and S3 endpoints before
submitting the rendered Job. The renderer does not provision these resources.

This Job only prepares a workspace and emits `workspace_prepared`. It does not
run Maven. A later execution stage needs its own network policy and must not
receive the preparation Secret or ServiceAccount privileges. Do not use a
shared writable PVC between different attempts.

`make package` also builds `dist/atg-worker-inputs.tar.gz`. The
`atg-worker-inputs` executable accepts a dispatch envelope on stdin or via
`-request <file>`, with at most 16 KiB of JSON. The verifier Job launcher in
`internal/provider/kubejob` uses `-request-json` to pass the same envelope
without needing a shared volume. Only references and attempt identity belong
in the envelope. The command uses
`ATG_WORKER_S3_ENDPOINT`, `ATG_WORKER_S3_BUCKET`, and the AWS SDK region and
credential chain (EC2 instance metadata is disabled). The endpoint must be
HTTPS except for literal loopback development endpoints. The command emits an
`inputs_verified` receipt only after both objects are verified. This receipt is
not an execution result. The executable neither checks out source nor runs
profile commands. `make worker-inputs-image` packages it in a dedicated non-root
Linux image (Podman by default; set `CONTAINER_ENGINE=docker` to use Docker).
The verifier image does not include Maven and is not a substitute for the
execution worker image.

`kubejob.NewClient` binds Job submission, observation, and Pod receipt lookup
to an explicit API connection and a single namespace. The production Role
grants the Job, Pod (create/get/list/delete and exec), Pod/log, PVC, and
NetworkPolicy operations used by staged execution: pods/exec backs receipt
streaming, and pods create/delete backs the Maven report reader pod that
`OpenMavenReport` launches and removes during completion processing.
Cleanup requests foreground deletion by recorded UID only after evidence is
durably retained; a successful cleanup request does not itself confirm removal.
On OpenShift, `restricted-v2` is pinned on worker Pods but the chart does not
grant SCC privileges. The production chart wires this client; the model-free
Kind one-shot remains a separate verification gate:

```bash
make -C services/control test-kind-verifier
```

Requires Kind and a running Podman VM (or `CONTAINER_ENGINE=docker`). The test
creates and removes its own cluster with a temporary kubeconfig, loads images
locally, and provisions SeaweedFS over HTTPS with disposable credentials. It
checks same-UID recovery, receipt retention in S3, Job and Pod removal, recovery
after cleanup, and rejection of corrupt and missing inputs. It uses disposable
storage credentials and does not validate OpenShift workload identity, access
separation, ODF, or test execution.

The opt-in OpenShift RGW smoke test uses the cluster's
`ocs-storagecluster-ceph-rgw` provisioner. It needs permission to create a
disposable namespace, bucket claims, and the namespaced verifier resources,
and to read the resulting ObjectBucket metadata. Use an approved OpenShift
context and an already-published, digest-pinned verifier image. Start a
loopback port-forward to the RGW service's HTTPS port for host-side S3 calls;
the verifier Pod connects directly to the service. From the repository root:

```bash
ATG_TEST_REPOSITORY_ASSETS="$PWD" \
ATG_TEST_OCP_API_SERVER="$EXPECTED_API_SERVER" \
ATG_TEST_OCP_CONTEXT="$APPROVED_CONTEXT" \
ATG_TEST_RGW_FORWARD_ADDRESS="$LOOPBACK_FORWARD_ADDRESS" \
ATG_TEST_WORKER_INPUTS_IMAGE="$PINNED_VERIFIER_IMAGE" \
go -C services/control test -count=1 -v ./cmd/atg-worker-inputs -run '^TestWorkerInputsOpenShiftRGW$'
```

The smoke test creates separate input, worker, and evidence bucket-claim
identities, grants the worker read access only to the two fixtures, and checks
that worker writes to inputs and evidence are denied. It requires
`restricted-v2`, validates receipt retention and recovery after Job cleanup,
and removes the disposable namespace and claims. The logged evidence digest is
for the fixture run; its evidence bucket is removed with the test resources.

CI runs the S3 adapter and worker-command composition tests against a disposable
endpoint, exercising both the native executable and the read-only verifier image.
Run the same lane locally from the repository root using the following recipe.
It does not test Kubernetes dispatch or deployment identity:

```bash
(
  set -euo pipefail
  export ATG_TEST_WORKER_INPUTS_IMAGE=localhost/atg-worker-inputs:local
  export ATG_TEST_CONTAINER_ENGINE=podman
  make -C services/control worker-inputs-image WORKER_INPUTS_IMAGE="$ATG_TEST_WORKER_INPUTS_IMAGE"
  name="atg-s3-test-$(openssl rand -hex 6)"
  ATG_TEST_S3_ACCESS_KEY="atg-$(openssl rand -hex 8)"
  ATG_TEST_S3_SECRET_KEY="$(openssl rand -hex 24)"
  export ATG_TEST_S3_ACCESS_KEY ATG_TEST_S3_SECRET_KEY
  AWS_ACCESS_KEY_ID="$ATG_TEST_S3_ACCESS_KEY" AWS_SECRET_ACCESS_KEY="$ATG_TEST_S3_SECRET_KEY" \
    podman run --detach --rm --name "$name" --publish 127.0.0.1::8333 \
      --env AWS_ACCESS_KEY_ID --env AWS_SECRET_ACCESS_KEY \
      docker.io/chrislusf/seaweedfs:4.00 server -s3 -ip.bind=0.0.0.0 -volume.max=16 -master.volumeSizeLimitMB=64
  trap 'podman stop "$name" >/dev/null' EXIT
  export ATG_TEST_S3_GATEWAY_CONTAINER="$name"
  mapping="$(podman port "$name" 8333/tcp)"
  export ATG_TEST_S3_ENDPOINT="http://127.0.0.1:${mapping##*:}"
  for ((attempt=0; attempt<30; attempt++)); do
    if curl --silent --output /dev/null --max-time 2 "$ATG_TEST_S3_ENDPOINT/"; then break; fi
    sleep 1
  done
  curl --silent --show-error --output /dev/null --max-time 2 "$ATG_TEST_S3_ENDPOINT/"
  make -C services/control test-s3-integration
  # Optional model-free preparation test. Needs HTTPS egress to the pinned public Git fixture.
  make -C services/control worker-prepare-image test-prepare-container
)
```

## Real Local Execution

The validated default `local-development` mode runs an **execution-only,
artifact-input, patch-only** flow. It does not create approvals, model results,
pushes, or PRs. The Java 17 worker/profile live in `workers/java17-maven/`.
The additional staged-generation path below is opt-in and default-closed.
Separate live smoke runs have validated it; they do not change the default or
make an arbitrary endpoint/profile ready.

Required settings are `ATG_DATABASE_URL`, `ATG_ARTIFACT_ROOT`,
`ATG_LOCAL_PROFILE`, and `ATG_DEVELOPMENT_BEARER_TOKEN` (at least 24 characters).
`ATG_LOCAL_ENGINE` defaults to `podman`; `ATG_LOCAL_IMAGE` defaults to
`localhost/atg-java17-maven-v3:local`. `ATG_LISTEN_ADDR` must contain a literal
loopback IP. The current local adapter requires a rootless Linux Podman runtime
with cgroup v2; macOS requires its Linux VM. Docker can build/run the same image
recipe, but is not yet a supported control-service engine adapter.

The service resolves the image once to an immutable **local image ID**, stores a
profile/image binding artifact, and uses that artifact's digest for admission
and dispatch. A tag change does not silently rebind a running service; restarting
with a different image produces a different profile binding. This is not a
published registry digest or production profile approval.
Existing runs remain readable, but cancellation against an inactive profile
returns `run_profile_not_active`; restart with the original profile/image binding
to reconcile or cancel its in-flight work.

The authenticated test-generation endpoints are:

- `POST /test-artifacts`: validate and retain a bounded JSON artifact
  containing new test files and independently supplied test identities; the
  selected execution adapter owns language- and framework-specific validation.
- `POST /test-generation-runs`: admit a run with
  `input_artifact_digest` and an `Idempotency-Key`; source/profile are server-owned.
- `GET /test-generation-runs/{runID}`: persisted status and result
  references, including explicit execution-only mode.
- `GET /test-generation-runs/{runID}/operations`: durable nonsecret
  operation identities, states, and retained-result references.
- `POST /test-generation-runs/{runID}/cancel`: revision-checked
  cancellation with `expected_revision` and `Idempotency-Key`.
- `POST /test-generation-runs/{runID}/reconcile`: revision-checked
  recovery of a verified, completed Plan receipt after an unknown completion
  acknowledgement; this endpoint never starts or resubmits a model worker.
- `GET /artifacts/{digest}`: bounded, digest-verified artifact bytes.

`internal/application` drives configured patch-only runs using fenced PostgreSQL
claims and a write-ahead operation journal. The same application logic is used
for local development; `cmd/atg-control/local.go` only composes it with local
PostgreSQL, artifact storage, and worker dependencies. Worker names derive from
durable operation keys. Restart reconciles existing workers; missing workers
after an ambiguous submission produce `outcome_unknown`, not an automatic
replacement.
The explicit Plan-recovery path is narrower: it requires a stopped worker with a
valid completed receipt bound to the original operation input before reopening
the human review checkpoint. A supplied artifact is never recorded as a model
attempt.

Each source/execution operation has a fresh bounded tmpfs checkout/cache, nonroot
UID, read-only root, dropped capabilities, CPU/memory/PID/file-size/deadline
limits, and no model/SCM/database credentials or host/socket mounts. The explicit
development network policy permits public egress; it is not an enforced
allowlist. Maven resolves only through public Central with controlled settings.
This is a development sandbox, not proof of adversarial-code containment.

The controller retains a provisional result manifest before cleanup and a final
manifest only after confirmed cleanup. Reports must contain selected test IDs
with positive counts and no missing, unexpected, or skipped tests. Ordinary
execution requires passing tests; differential execution must match the approved
per-subject oracle, including an expected assertion failure on base and pass on
candidate. Infrastructure failure is not an expected behavior failure, and exit
zero alone is insufficient. Cancellation retains partial evidence and
confirms termination before the cancelled event. State and artifacts must remain
available across controller restarts; do not delete their persistent directories
or run database-resetting tests against the service's database.

See the [local run instructions](../../deploy/development-harness/README.md#standalone-local-execution)
for build/start/validation commands. `scripts/validate_local_execution.py` is a
key-free-with-respect-to-models, opt-in HTTP acceptance client, not a service
dependency. Native unit tests remain model-free; PostgreSQL and OCI integration
tests require their explicit test configuration.

## Staged Generation Gate

For the repeatable live run, follow the
[control-service smoke test](../../deploy/development-harness/README.md#live-control-service-smoke-test).
It covers provider credential setup, local service startup, black-box
verification, and cleanup. The Go tests and pinned-SDK mock tests do not require
live credentials.

`ATG_LOCAL_INPUT_MODE=model_generation` selects controller-owned Analyze/Plan/Code
handoffs. `ATG_ALLOW_MODEL_CALLS=true` is also required. The permission check
precedes dependency probes, artifact creation, credential access, or database
startup; merely selecting the mode or installing an SDK does not authorize calls.

`services/generation-worker/` is an independent bounded Python worker, not a
lifecycle controller or a dependency on the Python reference services. The
shared protocol delegates phase-output validation and response schemas to the
selected adapter. The existing `contracts/v1/generation-stage-{task,result}`
codec is Java/JUnit-specific and remains unchanged for its existing consumers;
new codecs must use their own versioned contracts. `workers/generation/Containerfile`
builds the worker; the execution profile selects its `generation_adapter`
(currently `java-junit-v1`). Standalone probes require
`ATG_GENERATION_ADAPTER=java-junit-v1`; the service passes it from the profile.
The root `.dockerignore` sends
only the required build inputs, excluding local state, credentials, Git history
and virtualenvs.

After separately permitted setup, model mode requires:

- `ATG_GENERATION_POLICY`: nonsecret policy selecting the HTTPS OpenAI-compatible
  endpoint/model, harness, and bounded request/token/output limits. Source context
  is discovered according to the execution profile, not model-policy file paths.
- `ATG_GENERATION_IMAGE`: an existing local image, frozen into the policy binding.
  Readiness does not pull images or call the model.
- `ATG_GENERATION_CREDENTIAL_FILE`: a private bounded regular nonsymlink key file.
  The key is admitted separately into worker tmpfs, never task JSON, command
  arguments, container metadata, prompts, artifacts, or the Maven environment.
- `ATG_DEVELOPMENT_REVIEWER_ID`, `ATG_DEVELOPMENT_REVIEWER_ROLE` (`developer` or
  `reviewer`), and `ATG_DEVELOPMENT_REVIEW_AUTHORIZATION_REF`: actual configured
  attribution; no actor or role is accepted from model output or the review body.
- Optional `ATG_GENERATION_MAX_ATTEMPTS` (default 2, maximum 6) and
  `ATG_GENERATION_REVIEW_TTL` (default `1h`, range `1m` through `24h`).

Create accepts `objective` and optional bounded JSON `context_input` as
untrusted supplemental data. The operator-selected profile controls source
discovery and pins the application; callers do not select repositories, source
paths, models, or commands. VPE/VEX is not required, and a caller-supplied CVE
reference is neither a policy decision nor evidence of applicability.
Each phase has a durable identity and retained inputs/outputs. The run pauses as
`waiting_review` after Analyze, Plan, and Code; `checkpoint.stage` distinguishes
the phase. Completed phases are reused after review or restart; review metadata
cannot mutate their input hashes or become model context. No later phase/test is
dispatched before its checkpoint approval.

### Local Canonical Admission

To exercise stage-zero admission in model-generation mode, configure all of
`ATG_LOCAL_ADMISSION_REQUESTER_ID`, `ATG_LOCAL_ADMISSION_TENANT_ID`, and
`ATG_LOCAL_ADMISSION_AUTHORIZATION_REF`. These bind the single development bearer
credential to an operator-configured service principal. They do not establish
production authentication, individual human identity, or authorization across
tenants. This opt-in replaces the objective-text submission path on that service
instance; with the settings unset, the existing demo API is unchanged.

Use the same authenticated `POST /test-generation-runs` and `Idempotency-Key`:

```json
{
  "canonical_objective": {
    "contract": "atg.objective",
    "version": "1.0",
    "objective_id": "demo-account-display",
    "statement": "Verify ordinary account display formatting.",
    "kind": "behavior",
    "priority": "medium",
    "acceptance": ["The account label follows the documented display format."],
    "evidence_refs": []
  },
  "requested_capabilities": ["local-test-generation"]
}
```

The server derives the `atg.request` from the submitted objective, optional
`context_input`, pinned profile, and authenticated service principal; callers
do not supply identity, repository, or policy claims. `run.admission` retains
the request, objective, admission result, and a terminal record on denial.
The result digest binds the exact retained request JSON. The operational
idempotency digest also binds runtime options. An unsupported capability
records `blocked` at revision one rather than scheduling work; check the run
and admission status even on HTTP `201`. Same-key replay returns the existing
run and its original admission record. No VPE/VEX policy is evaluated.

`GET /readiness` reports the current platform checks as `atg.platform_readiness`.
Unlike `/health/ready`, its HTTP `200` means evaluation succeeded, not that
the platform is ready. Inspect the document's `status` and `checks`. New
canonical admissions retain their own observation in `run.admission.readiness`.
A required failure or degradation affecting a requested capability blocks
dispatch. Exact replay returns the original decision without probing again;
after fixing a failed prerequisite, use a new idempotency key to try again.
If the run store itself is unavailable, the API returns `503` rather than
claiming that a blocked run was recorded. Readiness does not call the model.

This slice covers local capability and readiness checks and a bounded objective subset (no
pre-existing evidence references). It does not admit arbitrary `atg.request`
documents or replace production identity, policy, or capability adapters.

### Reviews and Artifacts

The staged path includes a distinct `analysis` review checkpoint between Analyze
and Plan, bound to the retained immutable worker stage-result artifact. Plan
feedback can return to Plan while the run remains in generation; returns to
other phases and feedback after execution begins remain unimplemented. These
transitions belong in this same run lifecycle, not standalone `/analyses` or
`/plans` services. The internal projection still uses generic `waiting_review`;
full `atg.run_state` status and execution/quality checkpoint integration remain
separate conformance work. Stage artifacts are currently
`generation-stage-result` documents, not normalized canonical
`atg.analysis`/`atg.plan` records; source/objective mapping must be resolved
before claiming full contract parity.

`POST /test-generation-runs/{runID}/reviews` accepts
`expected_revision`, `checkpoint_id`, `stage` (`analysis`, `plan`, or `code`),
`artifact_ref`, and a stage-appropriate decision. `approve`/`reject` require a
`decision_id` and rationale; Code approval also requires independently supplied
`expected_test_ids`. `return_to_plan` instead requires a feedback ID, Plan
revision, and reason. Its request body limit is 256 KiB. It is accepted only for
the exact current approved Plan and checkpoint. It appends feedback to the run
journal, supersedes pending Code review, and creates a new Plan operation and
checkpoint; old artifacts and decisions remain immutable. The successor Plan
must be approved before Code can run again. Decisions are payload-bound and
replayable; expired/stale/cross-policy/wrong-artifact decisions conflict.
Expired checkpoints can be cancelled, not silently approved.

Rejection and explicit model `blocked`/`inconclusive` outcomes stop later work.
When focused execution records a failure and the attempt budget allows it, Go
can start a fresh Analyze, Plan, and Code attempt with new phase keys and reviews.
Repair uses the retained prior candidate and bounded failure feedback, including
command-log excerpts from both subjects in a differential run when available.
Oversized optional logs are omitted. The original failure stays in the run
history and the verifier checks it separately from the accepted attempt.

This is distinct from a bounded retry within a generation phase. Go alone
authorizes new generation attempts; `outcome_unknown` does not authorize repair.
Cancellation and final cleanup reconcile both worker roles without starting
replacement work based on a missing or ambiguous observation.

Pydantic AI 2.68.0 is installed from the Python 3.12 hash lock in the local
generation image. SDK imports, network-disabled mock requests, `pip check`, and
the isolated worker probe can be checked without enabling real model calls.
The [canonical runbook](../../deploy/development-harness/README.md#choose-a-test-lane)
separates those checks from live generation, differential execution, and quality
validation. Its [profile-driven differential workflow](../../deploy/development-harness/README.md#live-differential-execution)
keeps application selection in the profile and objective, not the controller.
An optional [worked example](../../deploy/development-harness/README.md#creditcheck-differential-use-case)
records a successful 2026-12-03 EnMaaS DeepSeek run using a temporary 32,768-token
policy, with an assertion failure on pinned base and pass on candidate. This is
development integration evidence, not a general model-quality or availability
guarantee. Endpoint access, budgets, review mode, and permission remain explicit
per-run configuration. The probe's `live_integration: not_verified` describes the
model-free probe, not the outcome of a separately verified live run.

Retain tasks/results, raw reports, policy/image identities, and database state
before removing a failed run's database. See
[troubleshooting and retention](../../deploy/development-harness/README.md#evidence-retention-and-troubleshooting)
for safe failure categories and cleanup order. Do not infer the cause of an old
class-only `UnexpectedModelBehavior` diagnostic or enable raw provider logging.

**Live Aider remains blocked** because its hard request/token and shell/tool
controls are unverified. Its package branch does not bypass the worker's live
block, and readiness rejects unsupported/co-installed harness configurations.
