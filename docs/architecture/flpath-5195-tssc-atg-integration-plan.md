# FLPATH-5195: ATG on OpenShift and the TSSC unit pipeline

Status: standalone execution and restart recovery passed on OpenShift with a
synthetic Spring pair. The deployed profile executes already-approved artifacts;
it does not yet meet the standalone ATG acceptance gate below. TSSC is unchanged.

## Fresh Demo Observations

The read-only inspection on 2026-12-10 confirmed that the live Tekton Tasks
and Pipelines were Synced/Healthy at `85fcb85`; trigger and Tekton configuration
Applications were Synced/Healthy at `8e2b6d3`. The deployed unit issue trigger
passes repository, branch, and issue context, provisions a per-run source PVC,
and binds Maven settings separately. The pipeline's optional `git-auth`
workspace is not bound by that trigger.

The live task sequence is clone, optional commit verification, Maven package,
legacy unit generation, Maven rerun, and issue-linked PR. The generator is
the replacement seam indicated by the live spec: it mutates the shared source
workspace and emits `TESTS_ADDED`, which gates both the rerun and PR tasks. The
replacement must preserve those workspace and result semantics and retain ATG
run and evidence references. Use the resolved clone commit for source binding,
not the trigger's branch name.

## Observed Baseline Unit Run (2026-12-11)

The blocking review item — no retained unit-generation-to-PR trace — is closed.
One legacy run was captured end to end on the fresh 14-vCPU redeploy of
`ocp-edge94`, through the real issue-comment path (Note Hook to the
`agentic-issue-commands` EventListener) on issue 7 of
`development/spring-boot-example-application`:

* PipelineRun `agentic-test-generation-unit-issue-vkwjq`: trigger-resolved
  params are `git-url`, `git-host`, `base-branch=main`, `scm-provider`,
  `subdirectory=source`, `scm-secret-name`, `issue-iid`; workspaces are a
  per-run `volumeClaimTemplate` source PVC plus a separate `maven-settings`
  Secret. Full spec retained.
* All five tasks Succeeded: clone → package → `ai-generate-tests-unit` →
  `re-run-tests` → `open-pr`.
* Result propagation, as the replacement must reproduce: clone surfaces
  `commit=8d08ccfff213d3046e3ad7e78e0bd4d43b800c6a` (plus `short-commit`,
  `commit-timestamp`, and CHAINS `CHAINS-GIT_*` results); the generator emits
  `ATTEMPTS=2`, `LAST_ERROR=""`, and `TESTS_ADDED=4`; `open-pr` emits
  `PR_URL`. Maven rerun carries no results.
* PR gating observed live: MR 1 (`ai-tests/generated-1797018584` → `main`,
  "Add AI-generated unit tests") was created and left open for review.
* Artifacts:
  `project-lightpath/atg-baseline/edge94-v2/` (PipelineRun and five TaskRun
  YAMLs, `PR_URL.txt`) and the first-capture
  `project-lightpath/atg-baseline/` (earlier run spec plus the full legacy
  agent transcript, including the litellm provider-routing failure that the
  deployed runtime now fixes).
* Operational notes for the replacement: the trigger passes the branch name
  and nothing pins the source until clone's `commit` result — the ATG
  submission must bind that result, and the agent step is LLM-bound with a
  deliberately minimal CPU request. Tekton Results GC deletes completed task
  pods within minutes; capture step logs at task completion, not after the
  run (the v2 generator transcript was lost this way; the v1 transcript
  covers the same legacy agent).

The demo the trace came from renders one root `field-content` Application at
`testetson22/tssc-validated-pattern` revision `flpath-5195-tssc-atg-integration`
(`846e566`), with every Tekton Application on that same revision, so the
captured lineage matches the deployed Tasks and Pipelines exactly.

## Direction

ATG is an independently deployable OpenShift capability. The existing
`tssc-validated-pattern` demo is its first integration use case, not a runtime
dependency or the definition of its public contracts. Replace the demo's legacy
unit-test generation path in place; do not add a parallel pipeline or a separate
Podman host for the demo. Keep the standalone ATG development flow supported.

## Ownership

| Owner | Responsibility |
| --- | --- |
| ATG controller | Admit the request against an authorized profile and immutable source; own Analyze, Plan, Code, and Execute, review and retry decisions, reconciliation, and the verified result. |
| OpenShift worker runtime | Run individual ATG-authorized attempts as isolated workloads and report attributable observations. Plain Kubernetes Jobs are the MVP primitive selected under FLPATH-5051. |
| TSSC unit pipeline | Keep the existing trigger, checkout, and issue context. Replace the legacy generator with ATG submission and result consumption. Verify and apply the test-only patch; retain the rerun and issue-linked PR gates. |

The [FLPATH-5051 spike](../../experiments/providers/execution-responsibility-split.md#6-comparison-matrix-and-tekton-verdict)
records the decision: the ATG controller launches `batch/v1` Jobs directly.
Tekton remains optional for ATG and stays in use for the demo pipeline. The Jobs
experiment measured less control-plane churn than Tekton for equivalent
no-op work; it did not validate a live ATG Job launcher. Under this split, the
TSSC PipelineRun calls the ATG API but does not dispatch ATG workers. A direct
ATG client uses the same API without TSSC or Tekton.

## Implementation Sequence

**Standalone ATG acceptance gate:** Every supported local one-shot scenario
must work on OpenShift from a fresh request. Run each scenario against both
deployments with the same verifier and require the same capabilities, review
behavior, outcomes, and evidence guarantees. Start with `creditcheck` if it
supports attributed automatic review; otherwise start with another supported
scenario that does. The first passing scenario is a milestone, not parity.

The run must exercise the real ATG flow: admission, Analyze, Plan, Code,
configured review, execution, verified test-only patch publication, and retained
evidence, including quality evaluation wherever the local scenario supports it.
No fake workers or model responses, injected checkpoints, pre-seeded run state,
or substitution of pre-generated artifacts for generation. Fixtures and model-free
checks remain useful during development but do not count as parity evidence.
Keep the local Podman path working. Backend mechanics may differ; externally
observable behavior must not. Prove parity without TSSC before switching the
TSSC consumer.

**Bring your own infrastructure:** ATG must be deployable against existing
PostgreSQL-compatible and S3-compatible services, with operator-supplied
configuration and credentials. The one-shot may target an existing ATG deployment
or deploy ATG against those dependencies; it must not require provisioning the
dependencies or using a specific vendor. Disposable infrastructure is a validation
convenience, not a production prerequisite or a parity requirement.

**Replacement seam confirmed:** Replace `ai-generate-tests-unit` in place. Keep
the existing trigger parameters, workspace split, clone `commit` result,
`TESTS_ADDED` contract, Maven rerun, and issue-linked PR flow. The replacement
task must emit and retain ATG run/result/evidence references alongside the
verified patch. The baseline trace above records the legacy behavior this must
preserve; it does not gate standalone ATG deployment work.

1. **Define the in-cluster ATG lane.** Implement the Jobs-based split from
   [FLPATH-5051](https://redhat.atlassian.net/browse/FLPATH-5051) and coordinate
   deployable packaging with [FLPATH-5054](https://redhat.atlassian.net/browse/FLPATH-5054).
   Define the Job launcher and reconciliation path alongside
   controller deployment, durable state and artifacts, worker images, and
   least-privilege service identities. Give each authorized attempt a stable
   identity and an isolated workspace. Set deadlines, resource requests and
   limits, and `backoffLimit: 0` so ATG owns retries. Verify termination on
   cancellation and retain digest-bound evidence before allowing Job cleanup;
   Job success alone is not an ATG result. Submit digest-bound references to
   exact task-spec and approved-profile artifacts; publish task-spec bytes only
   after admission and use workload identity rather than putting payloads or
   credentials in Job metadata. The Job bootstrap must use the bounded attempt
   input loader before source checkout. The loader checks refs against its
   configured store, verifies bytes and profile binding, and never follows the
   dispatched URI as a network endpoint. The `atg-worker-inputs` command and
   its dedicated verifier image verify input acquisition and emit a receipt;
   they neither execute the attempt nor provide evidence of test execution.
   The execution bootstrap can hand a fresh pinned Git checkout to the approved
   test materializer. This lane requires `git-commit` and `source-tree` identities
   with full lowercase object IDs, empty versions, and SHA-256 digests of the ID
   text. It rechecks the commit, tree, and clean workspace before writing tests.
   Workspace preparation composes input verification, checkout, and test staging
   with read-only artifact access, and discards a checkout if staging fails.
   The worker CLI exposes this as `-prepare-workspace` in a Git-capable runtime,
   with the execution image digest supplied by the launcher. It emits a local
   workspace handoff, not an execution result. The standalone Job renderer
   packages this stage with a Git-capable image and an attempt-exclusive PVC.
   A disposable OpenShift smoke test on `ocp-edge94` staged the pinned Spring
   fixture under `restricted-v2` with read-only Ceph RGW credentials. A separate
   Pod verified the pinned commit and exact approved test bytes on the PVC
   after the preparation Job was removed. No Maven commands ran.
   The verifier image stays verification-only. The command runner requires a
   separate execution policy and must not receive acquisition credentials;
   standard Kubernetes NetworkPolicy is Pod-scoped, not container-scoped.
   The offline Maven renderer now binds the preparation handoff to the dispatch,
   mounts prepared inputs read-only, and returns a Job-specific deny-all network
   policy that must be installed before launch in an isolated namespace. It does
   not launch Jobs or collect results. The JUnit acceptance helper requires the
   expected tests to execute and pass with a zero Maven exit. The fixture image
   seeds its Maven cache using the pinned Spring demo and copies only that cache
   into the runtime image. `make -C services/control test-offline-maven-fixture`
   checks the exact seven-test baseline with networking disabled, without using
   the demo's Maven Secret. `make -C services/control test-kind-maven` runs the
   rendered Job with a fixture-staged checkout, reads the exact JUnit inventory
   using a read-only results Pod, and recovers Job-bound fixture evidence after
   cleanup. The Kubernetes adapter validates the recorded Job UID, dispatch,
   successful Pod, image, and results claim before reading JUnit, and verifies
   storage readback before returning the evidence reference. The report reader
   uses a credential-free Pod with a read-only results mount, rejects symlinks
   and oversized reports, and removes its own Pod by UID. Kind exercises that
   reader with a local evidence store; it checks policy creation, not CNI
   enforcement. The Maven checkpoint records the verified evidence reference
   on the completed attempt in PostgreSQL and can recover it from the artifact
    store without the Job. The checkpoint is not a provisional or final result
    and does not perform cleanup. The current cluster runtime wires the
   reconciliation loop, staged Jobs provider, PostgreSQL stage/evidence ledgers,
    S3 artifact storage, approved execution catalog, TokenReview and
    SubjectAccessReview, and provisional/final result processing. Model-free and
    disposable-PostgreSQL checks pass. The OpenShift result is recorded below.
   The offline verifier Job launcher uses a deterministic name and checks the
   persisted UID on recovery. Job completion means `awaiting_receipt`, not
   verified input acquisition or successful test execution. The receipt collector
   checks the successful verifier container's termination message against the
   dispatch and requires a Pod owned by the recorded Job UID. The launcher and
   collector share a namespace-scoped Kubernetes client. The model-free Kind
   one-shot (`make -C services/control test-kind-verifier`) verifies same-UID
   recovery, receipt collection over real Kubernetes APIs, and corrupt-input
   rejection with disposable SeaweedFS. The verifier can retain accepted receipts
   in a controller-writable artifact store and recover them using the original
   dispatch and recorded Job UID. The Kind one-shot also checks that cleanup
   uses the retained receipt, removes the successful Job and Pod, and allows
   recovery from S3 without relaunching. OpenShift preflight on `ocp-edge94`
   confirmed verifier startup under `restricted-v2` and conditional writes over
   TLS against ODF Ceph RGW. A separate disposable-bucket probe confirmed that
    a worker identity granted only `GetObject` on the fixture input could read
    it but could not overwrite it or write evidence. The opt-in OpenShift RGW
   smoke test combines these checks in a valid verifier Job: it verifies
   admission under `restricted-v2`, receipt retention before Job and Pod removal,
    and recovery from RGW without relaunching. This validates the verifier with
    disposable bucket-claim credentials, not the full lab generation identity
    or execution flow.
   The smoke test submitted directly to ATG, without TSSC. No host-side
   Podman or TSSC workspace dependency belongs in this deployment.

   **Standalone lab packaging (FLPATH-5054):** The Helm chart at
   `deploy/standalone-atg/` installs
   ATG without TSSC or Tekton. Own the controller, Service, namespaced RBAC,
   and service accounts; make the OpenShift Route optional. Reference existing
   PostgreSQL, ODF buckets, separate input and evidence credentials, and TLS
   trust rather than provisioning them by default. The controller creates
    attempt Jobs at runtime; Helm does not template individual attempts or grant
    SCC privileges. The ATG namespace can be destroyed and recreated without
    deleting external state. Retain evidence before teardown and stop in-flight
    tasks before removing the controller. Demo GitOps may consume a separate
    lab deployment or an existing ATG endpoint.
2. **Wire ATG generation before switching TSSC.** The current standalone lab
   deployment exposes catalog-backed execution pairs by default, not a
   generation API for a new checkout. Wire the existing Analyze/Plan/Code
   lifecycle and verified patch-only publication into an opt-in lab profile for
   the approved TSSC repository. Bind the requested commit to a server-approved profile and
   TSSC repository. Bind the requested commit to a server-approved profile and
   prove ATG can acquire that exact source; reject a repository or revision
   mismatch. Do not use the synthetic smoke catalog or fixture review metadata
   as admission for a demo request. Make review policy explicit: automated
   approvals only where authorized for the demo profile, with decision identity
   and attribution preserved. Prove the direct generation-to-patch flow before
   routing the live issue trigger to it.
3. **Replace `ai-generate-tests-unit` in place.** Preserve the trigger, clone
   `commit` result, source PVC, Maven settings and issue context. Give the task
   a least-privilege caller identity and a trusted ATG endpoint. Submit broad
   unit-test intent with the resolved commit, approved profile, and an
   idempotency key stable across retries of the same submission. Use bounded
   polling for the durable run and retain run, result, and evidence references.
   ATG owns review and execution retries; Tekton does not launch ATG workers.
4. **Verify and apply only the published patch.** Require a terminal usable
   result. Check manifest and patch digests, source identity against the clone,
   and declared test-only paths before touching the workspace. Apply without
   leaving partial edits on rejection. Emit `TESTS_ADDED` as a string count of
   distinct added test files only after successful application, otherwise `"0"`.
   Treat a successful no-tests response separately from failure, timeout,
   unknown outcome, or mismatch: neither opens a PR, but failures retain
   diagnostics. Preserve the existing Maven rerun and issue-linked PR gate;
   the rerun verifies the demo workspace, not ATG's publication decision.
5. **Validate and cut over at a pinned revision.** Run the stubbed Tekton
   cases below first, then use the existing issue-comment trigger against the
   approved Spring demo and standalone ATG endpoint. Retain PipelineRun and
   TaskRun identities, ATG references, test results, and PR URL before GC.
   Keep the last known-good TSSC revision available for rollback; rollback
   changes the consumer, not ATG's durable run and evidence state.

## Standalone OpenShift Result (2026-12-15)

On `ocp-edge94`, direct API pair `demo-pair` (`demo-run`) used a pinned public
Spring checkout and a synthetic same-subject test. Both tasks reached
`completed` at revision 7 with one attempt each. The controller recovered the
original Maven Jobs across rollouts, published digest-verified JUnit and final
result artifacts, and removed the attempt Jobs, PVCs, and NetworkPolicies.
The lab deployment used disposable PostgreSQL and Ceph RGW. Evidence is retained
locally under `results/standalone-spring-smoke-small-20261215/` (Git-ignored).
This proves execution and recovery of approved artifacts, not live generation,
canonical quality evaluation, or TSSC consumer behavior.

## OpenShift Lab Demo Path

The first demo must be a fresh real test-generation request, not the synthetic
execution catalog smoke above. `creditcheck` is first if its configured review
policy supports attributed automatic review; otherwise use the first supported
scenario that does. The current supported scenarios and objective/review modes
are defined by `scripts/deploy_test_atg.py`.

The worker adapter checkpoint `8811f62` preserves the local OCI protocol over
Kubernetes Jobs: Jobs remain suspended until explicit `start`, cancellation
deletes the bound active Job, per-worker egress is checked against overlapping
namespace NetworkPolicies, and generation credentials are mounted only into
generation worker Pods. The readiness probe validates the mounted file without
printing it or calling the model. Worker-side collection redacts the mounted
credential before evidence reaches the controller. The standalone chart now has an
execution-only default and an opt-in generation configuration. The existing
test-generation application is composed with separate Kubernetes generation and
Maven worker adapters, durable PostgreSQL/S3 services, attributed caller,
admission and review identities, and optional profile-bound quality projection.
Model-free Go checks, worker-image probe/SDK tests, credential-redaction checks,
and both chart profiles render locally. The amd64 controller, Maven worker,
and Pydantic generation images build locally; the worker images pass their
profile-limited probes and the pinned-SDK suite, with worker-side credential
redaction verified. The amd64 images are now published in the existing public
Quay repository under fresh lab tags:

- Controller (`flpath-5195-lab-control-fd87e4c-amd64`): `quay.io/rh-ee-tstetson/atg-control@sha256:f0cb196157496922af4942dd03dae51743fa2adbea665964d3ede94b44ae19a4` (CRI-O PID profile enforcement, worker-pool node selection, admission guard)
- Maven worker (`flpath-5195-lab-maven-fd87e4c-amd64`): `quay.io/rh-ee-tstetson/atg-control@sha256:dcd384549bfb2d79214f4303ca92fc541a4f17153d2342c440f6b8effc0eb115`
- Pydantic generation worker (`flpath-5195-lab-generation-fd87e4c-amd64`): `quay.io/rh-ee-tstetson/atg-control@sha256:8487be11be4f84b38c98b4e154c8fe927ee135681e7cc04feea8f6d0953235b4`

The images have not yet been deployed or verified on OpenShift. The first real
generation run has not occurred.

Generation-enabled Helm attempts exposed and fixed two startup gates: the
optional quality-approval ConfigMap item is now conditionally rendered, and Job
unsuspend retries API resource-version conflicts. The cluster's existing worker
requests left insufficient CPU for the profile's 2-CPU Maven probe; a separate
500m Maven/250m generation scheduler request now preserves the profile's 2/1
CPU limits. The next install scheduled the worker probes but they exited with
`BackoffLimitExceeded`. The failure is now identified: the Maven and generation
probes require `pids.max` of 256 and 128 respectively, while the OpenShift
container reports `max`. The Job builder cannot set this through the standard
Pod API, and the worker namespace has no custom `KubeletConfig` or
`ContainerRuntimeConfig`. Kubernetes' kubelet PID limit is node-configured and
Pod-wide, so it cannot provide the two distinct profile limits. The earlier
CRI-O annotation experiment was not a valid support check: it used JSON instead
of CRI-O's `key=value` syntax and omitted the workload activation annotation.
CRI-O 1.33.8 supports per-container `pids.max` through an experimental,
allowlisted workload annotation. The committed lab path now makes that choice
explicit in kubeengine, derives the annotation and probe expectation from the
exact profile limit, pins Jobs to the configured worker pool, and renders a
cluster-wide admission policy that permits only the two configured worker
service accounts, exact limits, container name, namespace, and node selector.

`deploy/standalone-atg/openshift-lab/worker-pids.yaml` defines a custom pool that
inherits worker MachineConfigs and installs the CRI-O workload drop-in. The
planned pool targets only worker 1; worker 0 (NooBaa primary) and worker 2
(stateful lab and platform services) remain in the default pool. The
server-side drain dry-run for worker 1 passed, and the custom pool caps updates
at one node. Apply the chart first with the controller scaled to zero so its
admission guard is active before any annotated Job can be created. Then label
only worker 1 with `node-role.kubernetes.io/atg-worker=""` and apply the lab
MachineConfig/MachineConfigPool; wait for the node to return Ready and the
custom pool to report Updated before enabling the controller. The manifest and
admission policy passed OpenShift server-side dry-run, but have not been
applied. For rollback, scale the controller to zero, remove the custom node
label, wait for the worker to return to the default pool and become Ready, then
delete the empty custom pool and MachineConfig. Remove the retained admission
policy and binding only after the CRI-O drop-in is gone. No scenario request was
submitted.

This CRI-O mechanism is an experimental OpenShift-lab adapter, not a claim that
Kubernetes provides a portable per-container PID resource. Do not weaken either
profile limit. After the scoped worker pool is configured, verify visible
`pids.max` values of exactly 256 and 128 before submitting the approved fresh
`creditcheck` run. Failed Helm attempts were atomically rolled back.

The first lab run uses existing PostgreSQL-compatible and S3-compatible
services. ATG may be redeployed freely; it must not provision or own those
dependencies. The generation config supplies the scenario profile, policy,
caller and model Secrets, attributed admission/review identities, digest-pinned
workers, and separate restricted execution/model egress. Different supported
scenarios may require replacing the single active profile configuration and
redeploying the disposable ATG service.

Before a live request, consult the Git-ignored local approval record at
`.kilo/local-context.md`. It records the active-development approval for EnMaaS
DeepSeek Flash, the endpoint/model, and the generation policy's hard per-phase
request/token/time limits. Reuse that scope for the supported FLPATH-5195
scenarios without asking again. Do not exceed the limits, fall back to another
provider, or parallelize scenario calls. Request new approval only for a
different endpoint/model, higher budget, or work outside the recorded scope.
Once the generation-enabled lab is configured, use
`scripts/deploy_test_atg_ocp.py --allow-model-calls --scenario creditcheck`
against a freshly deployed generation-enabled lab and retain the complete run
bundle before tearing down ATG. This is a demo gate, not TSSC cutover or full
scenario-matrix parity.

## Validation

- **Baseline ATG:** Keep the existing contract, controller, worker, and local
  execution regression lanes. No demo-specific bypass for typed Analyze
  outcomes, review, source binding, or final verification. Preserve both
  single-revision and differential behavior.
- **Standalone OpenShift:** The direct successful pair and restart recovery
  passed. Still exercise failure and cancellation with attributable
  observations and cleanup. For the TSSC generation gate, prove a new direct
  request can produce a verified patch without installing the demo.
- **TSSC consumer:** Use the existing focused Tekton test setup with stubbed
  ATG responses for usable patch, no tests, and failure or mismatch. Assert no
  partial changes, Maven rerun before PR on success, and preservation of the
  issue reference. Then deploy the demo at a known revision and verify the
  replacement on the approved target using the real in-cluster ATG service.

[FLPATH-5195](https://redhat.atlassian.net/browse/FLPATH-5195) owns the focused
demo replacement and its boundary tests. Track reusable OpenShift deployment
and provider work separately where needed; do not fold final-demo GitOps,
VPE/VEX, other test levels, or arbitrary target support into the unit-pipeline
ticket.
