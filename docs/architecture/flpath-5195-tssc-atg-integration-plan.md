# FLPATH-5195: ATG on OpenShift and the TSSC unit pipeline

Status: the staged Kubernetes Jobs backend, production controller composition,
container image, and standalone Helm release are implemented. Model-free and
disposable-PostgreSQL lanes pass. Direct production-mode execution on OpenShift
with retained end-to-end evidence remains the demoability gate; TSSC is unchanged.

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
   and does not perform cleanup. The production composition now wires the
   reconciliation loop, staged Jobs provider, PostgreSQL stage/evidence ledgers,
   S3 artifact storage, approved execution catalog, TokenReview and
   SubjectAccessReview, and provisional/final result processing. Model-free and
   disposable-PostgreSQL checks pass; production-mode OpenShift execution remains
   unverified.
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
   disposable bucket-claim credentials, not production identity or execution.
   Prove this lane by submitting directly to ATG, without TSSC. No host-side
   Podman or TSSC workspace dependency belongs in this deployment.

   **Standalone packaging (FLPATH-5054):** The Helm release at
   `deploy/standalone-atg/` installs
   ATG without TSSC or Tekton. Own the controller, Service, namespaced RBAC,
   and service accounts; make the OpenShift Route optional. Reference existing
   PostgreSQL, ODF buckets, separate input and evidence credentials, and TLS
   trust rather than provisioning them by default. The controller creates
   attempt Jobs at runtime; Helm does not template individual attempts or grant
   SCC privileges. Rolling upgrades retain the controller while replacing Pods;
   uninstall does not delete external state. Stop new submissions and drain
   in-flight tasks before uninstalling because the controller and worker service
   accounts are release-managed. Direct production deployment still requires
   cluster configuration and an end-to-end retained-evidence run. Demo GitOps
   may consume a separate release or an existing ATG endpoint.
2. **Replace the legacy unit-generation path.** Map the existing tasks to the
   replacement in the same pipeline. Submit broad unit intent with an
   idempotency key and bind the resolved checkout to an approved ATG profile.
   The current admission path derives source from the server-owned profile;
   fail closed on a repository or revision mismatch rather than substituting a
   different subject. Retain the run, result, and evidence references.
3. **Consume only a verified result.** Check terminal status, manifest and
   patch digests, source identity, and the declared test-only changes before
   applying anything. Emit a nonzero `TESTS_ADDED` only after successful patch
   application. No tests means no rerun or PR; failure or mismatch means no
   partial edits or PR, with diagnostics retained. ATG's final verification
   establishes its result; TSSC's existing Maven rerun checks the actual demo
   workspace before publication. Do not add another equivalent verification
   step or let a downstream rerun substitute for ATG's gate.

## Validation

- **Baseline ATG:** Keep the existing contract, controller, worker, and local
  execution regression lanes. No demo-specific bypass for typed Analyze
  outcomes, review, source binding, or final verification. Preserve both
  single-revision and differential behavior.
- **Standalone OpenShift:** On the fresh cluster, submit an approved run directly
  to ATG and verify execution, evidence, and terminal output. Exercise failure
  and cancellation with attributable observations and cleanup. Verify restart
  reconciliation recovers the existing attempt without duplicate dispatch and
  that evidence remains available after Job cleanup. No demo install should be
  required for this check.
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
