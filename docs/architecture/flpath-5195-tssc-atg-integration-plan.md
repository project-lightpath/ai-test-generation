# FLPATH-5195: ATG on OpenShift and the TSSC unit pipeline

Status: A direct-Job `creditcheck` run completed against the source URL and
revision baked into ATG's profile. This is **not valid validation of the TSSC
demo target**: those independently pinned inputs can drift from the application
TSSC actually checks out. TSSC uses local GitLab, while the ATG profile points
to a different GitHub repository and commit. The opt-in consumer is implemented
and applied, and a comment-triggered PipelineRun validated the full handoff
(see the GitLab end-to-end validation checkpoint below). The earlier source
binding gate is closed; the TSSC-target CVE differential is follow-on work.
ATG's admitted source and execution to the actual TSSC checkout, not merely to
make independently configured pins agree. Tekton provider work is partial
portability work, not a prerequisite for this first TSSC demo; it is not
composed into production.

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
Podman host for the demo. Keep the local Podman one-shot and lightweight Kind
validation required and Tekton-free.

## Ownership

| Owner | Responsibility |
| --- | --- |
| ATG controller | Admit the request against an authorized profile and immutable source; own Analyze, Plan, Code, and Execute, review and retry decisions, reconciliation, and the verified result. |
| OpenShift Pipelines | Run ATG-authorized worker attempts as isolated TaskRuns using versioned Tasks. Manage task Pods, workspace bindings, and execution status; report observations, not ATG decisions. |
| TSSC unit pipeline | Keep the existing trigger, checkout, and issue context. Replace the legacy generator with ATG submission and result consumption. Verify and apply the test-only patch; retain the rerun and issue-linked PR gates. |

**OpenShift backend decision (2026-12-16):** Use Tekton for new OpenShift provider
work, reusing checkout and task execution patterns from the TSSC blueprints
without depending on the TSSC deployment or sharing its workspace. This
supersedes the direct-Job choice for the OpenShift demo in the
[FLPATH-5051 spike](../../experiments/providers/execution-responsibility-split.md#6-comparison-matrix-and-tekton-verdict).
**Scope reconciliation (2026-12-18):** the
[repository layout](repository-layout.md) and FLPATH-5048 statements that
Kubernetes Jobs are the selected OpenShift primitive remain true for the
deployed backend: the direct-Job composition (`kubejob`/`kubeengine`) is what
the standalone service and the TSSC demo run, and all retained validation
evidence (including both MR runs) used it. This Tekton decision governs new
provider work on the portability track only; it did not change the deployed
backend, and the direct-Job path remains the reference for Kind and the lab.
The spike measured lower control-plane churn for equivalent no-op Jobs, not the
operational cost of maintaining a Job orchestration layer. Tekton adds an
operator dependency and more runtime objects; on TSSC-aligned clusters it reuses
an existing operational stack. Keep native Jobs for Kind and as the existing
OpenShift reference, not as an automatic fallback for an in-flight attempt.
A direct ATG client uses the same API without TSSC. The TSSC PipelineRun calls
that API; only ATG dispatches its worker TaskRuns.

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
Keep the local Podman and Kind paths working. Backend mechanics may differ;
externally observable behavior must not. Prove parity without TSSC before
switching the TSSC consumer.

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

1. **Establish the Tekton lane before changing the TSSC consumer.** First run a
   model-free checkout of the exact pinned `creditcheck` commit from
   `https://github.com/lzspangler/spring-boot-example-application` using the
    existing TSSC Tekton checkout pattern. Verify DNS, HTTPS, and the resolved
    commit under the intended ATG service identity, SCC, and egress constraints.
    Historical TSSC GitLab checkout is a baseline, not proof of GitHub reachability
    under ATG's policies. Do not treat wider egress as a passing control.
    **Gate passed 2026-12-16:** TaskRun
    `atg-creditcheck-checkout-20261216g` (UID
    `df67eb1e-f703-4729-acc2-bdb3b6baf9e4`) fetched
    `https://github.com/lzspangler/spring-boot-example-application.git` and
    reported commit `01a18a1b40e151ffcc1d7bef86bf335f87999750`. Its Pod ran as
    `atg-demo-run2-maven-worker` under `restricted-v2`, selected
    `ocp-edge94-worker-1` via the `atg-worker` node selector, and carried the
    expected `pids.max=256` annotations on `prepare`, `place-scripts`, and
    `step-checkout`. The temporary egress policy allowed only DNS to
    `172.30.0.10:53` and `openshift-dns` endpoints on port 5353, plus HTTPS to
    the resolved GitHub address `20.217.135.5/32`.

    The gate exposed two Tekton-specific constraints. Tekton v1 prunes arbitrary
    `spec.podTemplate.annotations`; CRI-O PID annotations must be placed on
    TaskRun metadata, which Tekton copies to the generated Pod; the offline
    TaskRun renderer now emits these annotations and pins the node selector while
    disabling service-account token mounting. DNS policy must allow both the DNS
    Service port 53 and translated DNS Pod endpoint port 5353.
    The opt-in chart admission branch now validates Tekton-controller-created
    TaskRun Pods with the same worker service account, node selector, restricted
    container shape, and exact profile PID limits while preserving native Job
    checks. A server-side dry-run confirmed that a non-worker Pod cannot spoof
    the labels used to select per-run egress. The hardened policy was then
    revalidated by TaskRun `atg-creditcheck-rendered-smoke-20261216h` (UID
    `3dcf5997-6138-4cf8-9a07-919d88970642`), which fetched the same exact commit
    with egress scoped to its TaskRun labels. Its Tekton Results record was stored at
    `atg-demo-flpath-5195/results/3dcf5997-6138-4cf8-9a07-919d88970642` before
    temporary resource cleanup. The Tekton provider package now renders and
    reconciles a per-run deny floor plus allowlist, binds both policy UIDs to
    the TaskRun, rejects overlapping grants, and removes the policies only after
    run/Pod deletion confirmation. This provider is not composed into the
    production control service or deployed. The earlier successful TaskRun's Results record remains at
    `atg-demo-flpath-5195/results/df67eb1e-f703-4729-acc2-bdb3b6baf9e4` before
    cleanup as well.
    A final TaskRun, `atg-creditcheck-dn-floor-20261216i` (UID
    `2c6bb7a0-3143-4369-957d-22158e681663`), fetched the same commit with the
    rendered selector including `tekton.dev/taskRun`, a per-run deny-all floor,
    and the DNS/GitHub allowlist. It ran under the same restricted identity and
    stored its Results record at
    `atg-demo-flpath-5195/results/2c6bb7a0-3143-4369-957d-22158e681663` before
    cleanup.

    **ATG-owned bundle resolver gate passed:** the upstream Tekton Catalog
    `git-clone` v0.7 bundle
    `gcr.io/tekton-releases/catalog/upstream/git-clone@sha256:f51ca50f1c065acba8290ef14adec8461915ecc5f70a8eb26190c6e8e0ededaf`
    could not be pulled because GCR returned `DENIED: Unauthenticated request`
    before worker Pod creation. After approval to publish an ATG-owned bundle,
    `workers/tekton/tasks/atg-source-checkout.yaml` was packaged with Tekton CLI
    v0.47.1 and published under tag
    `atg-control:flpath-5195-atg-source-checkout-20261216`.
    The checked-in lock binds Task SHA-256
    `sha256:6c610cd54513f067637fdf16e5bc01dcb7857f037316a678a2adbfccdbd1f484`
    to bundle digest
    `sha256:a3a952603253bbafbe12311ffed3ca89e3f9b102b360c60f09f77d6e7381855c`.
    Anonymous registry inspection and `tkn bundle list` verified the published
    digest and Task identity. TaskRun
    `atg-creditcheck-atg-bundle-20261216k` (UID
    `d3090951-92cc-40fd-827b-363766c72349`) resolved that digest, fetched commit
    `01a18a1b40e151ffcc1d7bef86bf335f87999750`, and stored Tekton Results at
    `atg-demo-flpath-5195/results/d3090951-92cc-40fd-827b-363766c72349` before
    temporary resource cleanup. The Pod ran as
    `atg-demo-run2-maven-worker` with `restricted-v2`, atg-worker node selection,
    `pids.max=256`, a per-TaskRun deny floor, and the narrow DNS/GitHub allowlist.
    This bundle currently contains only the source-checkout Task; the Maven,
    generation, preparation, and report worker Tasks and production composition
    remain outstanding.

    The upstream bundle failure is retained as registry evidence, not as an
    unresolved gate. The first ATG-owned bundle was published only after the
    publication scope was explicitly approved.

    The Tekton provider package now exists; next package versioned ATG worker
    Tasks into an approved digest-addressable bundle, then wire the provider into
    production composition and package it with
   [FLPATH-5054](https://redhat.atlassian.net/browse/FLPATH-5054). Bind each
   authorized dispatch to a stable identity and recorded TaskRun UID; reconcile
   uncertain creates without relaunching, and verify termination before
   authorizing a retry. Disable Tekton retries for ATG attempts. Keep networked
   preparation and offline Maven in separate Pods, using distinct TaskRuns for
   the ATG-authorized stages; Task steps share a Pod network boundary. Preserve
   workspace isolation, deadlines, resource and PID limits, and credential
    scoping. Retain digest-verified reports and observations before Tekton Results
    GC or cleanup; TaskRun success alone is not an ATG result. Change backend only
    for fresh dispatches, and reconcile or drain existing Jobs using their
    original provider. Do not run both providers for the same attempt.

    **Completion contract gate (partial):** completed Tekton observations now
    carry bounded TaskRun results (100 entries, 4 KiB per name/value, 512 KiB
    total). PostgreSQL persists them in the fenced observation payload and
    restores that payload on collection claims, so recovery does not depend on
    the TaskRun surviving Tekton Results GC. Model-free Go/race checks and the
    full PostgreSQL integration lane pass; the latter used a disposable
    loopback-only PostgreSQL 17.6 container that was removed after the run. The
    production `CompletionProcessor` remains Maven/KubeJob-specific. Still
    required before backend composition:
    define and validate the phase result-to-artifact contract, retain and verify
    report bytes/digests, and implement Tekton cleanup plus provisional/final
    publication semantics. TaskRun success alone remains insufficient evidence.

   **Direct-Job reference (already implemented):** The launcher and reconciliation
   path run alongside the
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
    `deploy/standalone-atg/` installs the direct-Job path without TSSC or
    Tekton, and that path has now completed a fresh model-backed OpenShift run.
    A Tekton worker backend is optional portability work, not a prerequisite for
    the first TSSC demo. Own the controller, Service, namespaced RBAC,
   and service accounts; make the OpenShift Route optional. Reference existing
   PostgreSQL, ODF buckets, separate input and evidence credentials, and TLS
   trust rather than provisioning them by default. The controller creates
    attempt Jobs at runtime; Helm does not template individual attempts or grant
    SCC privileges. The ATG namespace can be destroyed and recreated without
    deleting external state. Retain evidence before teardown and stop in-flight
    tasks before removing the controller. Demo GitOps may consume a separate
    lab deployment or an existing ATG endpoint.
 2. **Prove the standalone service path against the actual target before
    changing TSSC.** Still open. The fresh direct-Job `creditcheck` run below
    used inputs baked into ATG's profile and is only pinned-input flow evidence;
    it does not validate the TSSC target or prove that TSSC can use this service.
    Client checks that compare the checkout to the same configured pin prove
    internal consistency only, not source provenance.
  3. **Add an opt-in TSSC consumer path.** The legacy `agentic-test-generation`
    Pipeline stays unchanged. The new `agentic-test-generation-atg` Pipeline
    calls ATG through `ai-generate-tests-atg`, using the pinned repo/profile,
    commit, base branch, and automatic-review mode. Its client has stubbed tests
    for idempotent submission, usable patch, no tests, failure, and source,
    path, and digest mismatches. It verifies the final manifest and patch
     digests before adding only new `src/test/java` files. Eight stub tests,
      Kustomize rendering, and server-side dry-runs passed. These tests establish
      client behavior against configured values; they do not establish that
      those values identify the live TSSC target.
  4. **Provision the caller and trigger safely.** The `atg-api-caller` Secret
     was authorized and copied into `tssc-app-ci`; the `/generate-tests-atg`
     EventListener trigger and Kustomize bundle are applied. The API compares
     one static bearer token, so this is shared static authentication rather
     than a distinct per-consumer authorization identity.
  5. **Select an issue without duplicating an existing PR.** A prior successful
     legacy PipelineRun `agentic-test-generation-unit-issue-vkwjq` used GitLab
     project `development/spring-boot-example-application`, issue IID `7`, added
     four tests, and opened MR `/-/merge_requests/1` from commit
     `8d08ccfff213d3046e3ad7e78e0bd4d43b800c6a`. Select a new issue IID or
     explicitly authorize a second MR for IID 7.
  6. **Resolve the source identity mismatch before any TSSC submit.** TSSC's
     GitLab project currently has `main` at commit
     `8d08ccfff213d3046e3ad7e78e0bd4d43b800c6a`, tree
     `a94e92ba489665b7cfe121aebbffe6838e88152e`. The ATG profile is pinned to
     GitHub commit `01a18a1b40e151ffcc1d7bef86bf335f87999750`, tree
     `c1e0a8d33a60ba807947cfef7802be076895ae72`; GitLab returns 404 for that
     commit. The trees differ. The fail-closed TSSC client must not submit this
     pipeline as currently configured. (Historical: this recorded the state
     before the request-pinned contract; the GitLab end-to-end validation
     checkpoint below records the completed handoff.)
  7. **Bind the actual TSSC checkout, then run the first TSSC PipelineRun.**
     The source identity must originate from the TSSC clone (repository origin,
     resolved commit, and tree) and be carried into ATG admission and the
     execution input. ATG must verify the binding and run generation plus
     execution against those exact bytes; agreeing hardcoded repository and
     revision parameters is insufficient. After this contract is implemented
     and tested, select a new GitLab issue IID (IID 7 already has MR 1), trigger
     `/generate-tests-atg`, and verify the ATG run/patch/result references,
     Maven rerun, and issue-linked PR. Keep the legacy pipeline available for
     rollback.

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

Image identities below are recorded by digest; the publication registry
is environment-specific. An operator provides it in an ignored local
configuration file (never tracked): the registry identity, the three
image digests (controller, Maven worker, generation worker), the
execution/model egress rules, the source CA ConfigMap reference, and the
published Tekton bundle reference. The tracked lab configuration under
`deploy/lab/ocp-edge94/` (follow-on range) documents the full shape.
- Controller (`flpath-5195-lab-control-fd87e4c-amd64`): `atg-control@sha256:f0cb196157496922af4942dd03dae51743fa2adbea665964d3ede94b44ae19a4` (CRI-O PID profile enforcement, worker-pool node selection, admission guard)
- Maven worker (`flpath-5195-lab-maven-fd87e4c-amd64`): `atg-control@sha256:dcd384549bfb2d79214f4303ca92fc541a4f17153d2342c440f6b8effc0eb115`
- Pydantic generation worker (`flpath-5195-lab-generation-fd87e4c-amd64`): `atg-control@sha256:8487be11be4f84b38c98b4e154c8fe927ee135681e7cc04feea8f6d0953235b4`

These tags record the direct-Job checkpoint, not the latest verified controller
image or the planned Tekton backend. Commits `efbcfdd` and `cbcc933` fixed
harness identity and the read-only model credential mount. The resulting
controller image
(`sha256:6f7a8bbebfcfc41cc6793aec2af8b623e2610f94939b5a1b12b0a3cbd4c25007`)
reached Ready on OpenShift, and both worker readiness Jobs completed.

The first fresh `creditcheck` (`testgen-run-e1edde677d149ddcbd0fe191ce38a2d0`)
failed before Analyze or any model call. Its retained `source-command.log` in
`results/creditcheck/1797390685423/` records `Could not resolve host: github.com`.
The direct-Job NetworkPolicy allowed DNS in `openshift-dns` only on port 53,
while the cluster DNS Service `172.30.0.10:53` forwards to DNS Pods listening on
5353. A narrowly scoped lab override now allows the DNS Service IP on 53 and
the `openshift-dns` endpoints on 53/5353, UDP/TCP. The next Job-backed run
resolved GitHub and fetched the pinned source. These egress overrides are in
an ignored local values file; the tracked lab configuration
under `deploy/lab/ocp-edge94/` lands with the follow-on enablement range,
not this PR.

Three subsequent fresh runs exposed output-token failures in Analyze and Code
under the approved 8,192-token limit. The generation worker was tightened
without increasing that budget: Analyze is now limited to four facts, two
citations per fact, and bounded concise text; Code returns at most two new test
files, each capped at 4 KiB. The pinned-SDK tests, network-disabled image suite,
and worker probes passed. The final amd64 worker is
`atg-control@sha256:30b6c953e79eb2d6462f4ed41f14bbc25f501d8c9cf8dd9d2eafe89e20502684`
(`flpath-5195-generation-analyze-tight-935fee0-amd64`). It completed the fresh
direct-Job run `testgen-run-d9893aeebbf075c7f22bdd246b641ab8` against profile
`ssc-java17-maven@1.0.10`, digest
`sha256:3bd217ac79ba422cc5c846a405fb45dab5567ca027375138345268c22c1b3bc5`,
and the recorded DeepSeek Flash endpoint/model and unchanged request/token
policy. Base `01a18a1b40e151ffcc1d7bef86bf335f87999750` had one focused assertion
failure; candidate `83b6f931c08071133678284548ff19b13f6f8db0` passed. Maven verify
reported 7 passing plus that assertion on base, and 8 passing on candidate.
The verified test-only patch adds
`src/test/java/com/redhat/lightwell/service/CreditCheckQueryEncodingDemoTest.java`
with patch digest
`sha256:0b2bbe60904cb01a9b743df968eba30584f6256b662c8e56ef73692f095bbd24`,
test artifact digest
`sha256:c9585698b96406f392a7186059d5eec2283e4b5735e8369203fd16b218382644`,
and final result manifest
`sha256:fcccfde3fd58e3d290003d5963006d2160c81b2263729065c841cdcbb0a67db6`.
The bundle is `results/creditcheck/1797456000415/`. **Qualification:** this is
not a valid test of the TSSC target application. The run consumed the repository
and revision baked into the ATG profile, independently of the checkout used by
TSSC. The run proves only that the configured ATG flow completed for those
pinned inputs; it could succeed while the actual target application had drifted
or differed entirely. Exclude it from target-integration and parity evidence.
The manifest still says
`cleanup_confirmed: false`, even though the successful run's worker Jobs were
absent afterward, so the API does not yet assert that cleanup proof.

This run does not establish which worker backend is viable for the actual TSSC
target. Tekton migration may remain a separate portability track, but the
direct-Job path must first be exercised against source bound to TSSC's real
checkout before it can serve as evidence for the first demo.

### Request-pinned source deployment state (2026-12-17)

The request-carried source contract is implemented (commit `e4f02ab`), and the
TSSC consumer now submits the resolved checkout revision with a canonical
objective under the deployed admission principal. Controller image
`flpath-5195-request-pinned-ca19b75-amd64` (built from the pre-rebase twin of `e4f02ab`; the content is identical):
`atg-control@sha256:bb847cacc135226a9515d653bccacabbaf6ee5e1386b3e0936f631d6add1face`
(chart knob `testGeneration.requestPinnedSource`/`sourceCAConfigMap` in commit
`2b89f70`). The execution and generation worker images are unchanged from the
digests recorded above, so only the controller image rotates.

Deployment and service configuration that is NOT reconstructed from tracked
files, recorded here so a rebuild can restore it (the ignored local values
and out-of-band secrets must be provided separately; the secret handling itself
remains name-only in this document):

- Helm release `atg-demo-run3` (namespace `atg-demo-flpath-5195`), upgraded from
  an ignored local values file. That file remains the only
  authoritative copy of the current values: controller digest
  `sha256:bb847cac...`, `testGeneration.requestPinnedSource: true`,
  `testGeneration.sourceCAConfigMap: atg-gitlab-ca`, and the execution-egress
  addition `192.168.30.10/32:443` (the GitLab route VIP resolved in-cluster).
  The pre-existing DNS egress rules are unchanged.
- ConfigMap `atg-testgen-config` (same namespace), key `profile.json`, was
  updated out-of-band to the GitLab single-revision profile
  `ssc-java17-maven@1.0.6` pinned to repository
  `https://gitlab-gitlab.apps.ocp-edge94.qe.lab.redhat.com/development/spring-boot-example-application.git`
  at commit `8d08ccfff213d3046e3ad7e78e0bd4d43b800c6a`, with the seven-test
  `StatementImportServiceTest` baseline inventory. Local copy:
  an ignored local profile copy. Raw-profile digest
  `sha256:c94f4e0a2d180fb7aa46e7abd579a28e070c24b884b7b05d7af2189b6383abfd`;
  the server-bound profile digest (profile plus execution image) that requests
  and the consumer must use is
  `sha256:a0f5829eb6fdab67a2fa1c2bd2c2a0ae7181985b1464c051291776fa87e3b557`.
  Helm does not reconcile this ConfigMap.
- ConfigMap `atg-gitlab-ca` (same namespace), key `ca.crt`, created out-of-band
  from the `ca-bundle.crt` key of `ssc-router-ca` in `tssc-app-ci`. The
  execution worker mounts it read-only with `GIT_SSL_CAINFO` pointing at it so
  the source clone trusts the lab route certificate.
- Secret `atg-api-caller` in `tssc-app-ci` (authorized lab caller token) is
  deliberately untracked; it must be recreated from the same credential
  source, never committed.
- The ATG repository branch carrying this work has no fork remote configured;
  its commits are on the fork branch (a fork remote was added after this was
  first written). The TSSC consumer bundle is
  Argo-managed from `testetson22/tssc-validated-pattern` branch
  `flpath-5195-tssc-atg-integration` through the `tekton-config`, `tekton-tasks`,
  `tekton-pipelines`, and `tekton-triggers` Applications; the development
  copies with the consumer's tests live on branch `tls-keycloak-tweaks` of
  `testetson22/ssc-demo`.

Validation-run state on GitLab issue 8 (notes 8-16): the consumer required four
fixes on live evidence — Secret-workspace token symlinks, tolerance for the
shared Maven task's untracked `maven-generate/settings.xml` build-support file,
a PipelineRun-UID Task parameter (Tekton does not substitute
`$(context.pipelineRun.uid)` in step env), and the server-bound profile digest
above. A fifth fix matched the legacy unit pipeline's re-run semantics (`mvn
test`, not `verify`: the application pom binds `**/*FT.java` to failsafe and
those tests need an `APP_BASE_URL` no plain pipeline run provides; commit
`dfcd4b7` in the pattern repo, `74483cd` in ssc-demo).

**Checkpoint (2026-12-17, EnMaaS maintenance pause): the end-to-end GitLab
demo integration is validated.** PipelineRun
`agentic-test-generation-atg-issue-p5pfc` (issue 8, note 16) completed every
task: clone → package → ATG consumer → unit re-run → open-pr. ATG run
`testgen-run-43e34fe28b3e0c5c5b0f705707ed933b` completed against the actual
TSSC checkout — request-carried revision `8d08ccff...` equals the resolved
commit, bound to profile `ssc-java17-maven@1.0.6` digest `sha256:a0f5829e...`
under canonical `tssc-unit-additive` admission — and produced test-only patch
`sha256:0901c2da1940b82f8172d98e58ae3f8c7a75450e189d419e1cc383aa7e149c77`
adding `src/test/java/com/redhat/lightwell/service/TransactionTransferInsufficientFundsTest.java`
(test artifact `sha256:9fb35f36157c40834e92eef606e3dae0a94469559787b7b1ff0f428318507207`,
result manifest `sha256:43c08331bed02779e22be6231e31bf293400d5f82676d88f2eff9459f84b458d`,
`cleanup_confirmed: true`). The consumer verified and applied the patch, the
unit re-run passed, and GitLab MR 2
(`ai-tests/generated-1797545413` -> `main`, "Add AI-generated unit tests") was
opened referencing issue 8. The MR is left open for human review.

Repeatability and known limits at this checkpoint: a second ATG run
(`testgen-run-60512dba03fe54aca3ac51b0337838ab`) also completed the lifecycle
(adding `AccountServiceFindByCustomerIdTest.java`), so the flow is not a
one-off. Other attempts failed closed in Analyze on generation-harness
rejections — `array_bounds`, `schema_validation`, and `output_token_limit`
under the approved DeepSeek Flash configuration — and EnMaaS was entering a
maintenance window during the final attempts, which further degraded model
availability. None of those failures produced partial or applied output.
Remaining follow-ups when work resumes: merge-or-reject decision on MR 2
(human review), moving the ignored local deployment config into a tracked
lab profile, and the CVE-scenario sequence (driver-type oracle derivation,
evidence-level objective, Inkling 2 Small) on top of the now-proven binding.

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
custom pool to report Updated before enabling the controller. The lab applied
the manifest and admission guard; worker 1 returned Ready and the pool reported
Updated. For rollback, scale the controller to zero, remove the custom node
label, wait for the worker to return to the default pool and become Ready, then
delete the empty custom pool and MachineConfig. Remove the retained admission
policy and binding only after the CRI-O drop-in is gone.

This CRI-O mechanism is an experimental OpenShift-lab adapter, not a claim that
Kubernetes provides a portable per-container PID resource. Do not weaken either
profile limit. Before a fresh run on Tekton, verify that its generated Pods
enforce `pids.max` of exactly 256 and 128 for Maven and generation respectively;
the direct-Job admission rules do not establish that Tekton Pods comply.

The first lab run uses existing PostgreSQL-compatible and S3-compatible
services. ATG may be redeployed freely; it must not provision or own those
dependencies. The generation config supplies the scenario profile, policy,
caller and model Secrets, attributed admission/review identities, digest-pinned
workers, and separate restricted execution/model egress. Different supported
scenarios may require replacing the single active profile configuration and
redeploying the disposable ATG service.

Before a live request, consult the ignored local approval record (kept
outside the repository). It records the active-development approval for EnMaaS
DeepSeek Flash, the endpoint/model, and the generation policy's hard per-phase
request/token/time limits. Reuse that scope for the supported FLPATH-5195
scenarios without asking again. Do not exceed the limits, fall back to another
provider, or parallelize scenario calls. Request new approval only for a
different endpoint/model, higher budget, or work outside the recorded scope.
The `creditcheck` direct-Job run consumed the profile's pinned inputs and is
recorded as non-target flow evidence only; the later wiring validation DID
bind ATG to the TSSC checkout via the request-carried revision (see the
checkpoint). Retain both bundles; do not advance the paused Inkling run. The
separate Tekton backend remains unproven for full generation/execution and is
not a prerequisite for the first TSSC consumer demo.

## Validation

- **Baseline ATG:** Keep the existing contract, controller, worker, Podman
  one-shot, and model-free Kind regression lanes without Tekton. No demo-specific
  bypass for typed Analyze
  outcomes, review, source binding, or final verification. Preserve both
  single-revision and differential behavior.
- **Standalone OpenShift:** The direct-Job synthetic pair and restart recovery
  passed. The model-backed `creditcheck` run is pinned-input flow evidence only,
  not target validation. A valid target test must derive source identity from
  TSSC's actual clone and bind execution to the same verified source bytes.
  Keep Podman and Kind lanes Tekton-free. Tekton checkout and isolation
  checkpoints are useful, but full Tekton generation/execution, recovery,
  cancellation, and evidence retention remain a separate portability gate.
- **TSSC consumer:** A separate `agentic-test-generation-atg` Pipeline and
  `ai-generate-tests-atg` Task now leave the legacy pipeline unchanged. The
  standard-library client has eight stub tests covering a digest-bound patch,
  empty success, failed run, wrong checkout/base branch, wrong path/digest, and
  idempotent create retry. It verifies the final result manifest and patch
  digests, applies only newly added `src/test/java` files, and surfaces the
  cleanup flag without upgrading `false` to success. `kubectl kustomize` and
  server-side dry-runs pass. The `atg-api-caller` Secret was provisioned in
  `tssc-app-ci` from the authorized lab token, and the opt-in Pipeline,
  TriggerTemplate, and `/generate-tests-atg` EventListener are applied. The
  first comment-triggered PipelineRun then validated the full handoff
  end to end (see the GitLab end-to-end validation checkpoint): the consumer
  bound the request to the actual GitLab checkout revision, ATG ran the full
  lifecycle against it, and the digest-verified test-only patch reached an
  issue-linked MR. The consumer's configured revision remains a deployment
  default, not evidence of target identity; the request-carried revision is
  the binding the run and manifest verify.
- **TSSC acceptance:** Choose a new issue IID or authorize a second MR for
  existing issue 7 (legacy run `agentic-test-generation-unit-issue-vkwjq`
  already opened MR 1). First bind the actual clone origin, commit, and tree to
  ATG admission and execution. Then run one issue-linked request against those
  exact bytes. Verify the same `ATG_RUN_ID`, patch digest, and result reference
  reach the TSSC Task, Maven `verify` passes with the patch, and `open-pr-tests`
  creates the issue-linked PR. Do not claim arbitrary-branch support or
  API-proven cleanup until those contracts are added.

[FLPATH-5195](https://redhat.atlassian.net/browse/FLPATH-5195) owns the focused
demo replacement and its boundary tests. Track reusable OpenShift deployment
and provider work separately where needed; do not fold final-demo GitOps,
VPE/VEX, other test levels, or arbitrary target support into the unit-pipeline
ticket.
