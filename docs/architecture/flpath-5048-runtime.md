# FLPATH-5048 Initial Runtime Boundary

Status: Initial implementation decision; not a production deployment claim.
Date: 2026-11-17

## Decision

- Implement the first production **control component in Go**. Keep it in this
  repository under `services/control/` with its own module, native tests,
  packaging, and CI. The runtime owns task/attempt lifecycle, dispatch
  authorization, retry scheduling, reconciliation, cancellation, and evidence
  acceptance. It does not execute repository build/test commands itself.
- Use **Go 1.26.2 or newer** as the minimum compiler/runtime baseline. This
  matches the patched-toolchain floor already required by adjacent Lightpath
  source-acquisition code. CI and the module must pin a patched exact release;
  the current local Go 1.25.0 installation is insufficient for the component.
- Use **PostgreSQL** for durable controller metadata, transactional work claims,
  fencing, task/attempt state, and outbox/reconciliation records. Production
  migrations and supported PostgreSQL versions belong to the component module.
  The Python reference SQLite schema is not a production storage interface.
- Define an **S3-compatible object-storage boundary** for immutable,
  content-addressed execution artifacts and explicit durable-write acknowledgement.
  The deployed implementation/bucket policy is a deployment decision. Local
  filesystem storage may implement the same port for development tests only;
  it is not a production fallback.
- Do not add an agent runner to the initial execution service. The first vertical
  slice consumes already-approved generation artifacts. If Pydantic AI is later
  selected for Analyze/Plan/Code, its Python runner remains a separate task
  adapter and cannot own controller lifecycle or worker credentials.
- Run repository builds/tests in separate profile-driven workers. First onboard
  Java 17/Spring sample application; later add Java 21/Quarkus as a second profile
  using unchanged controller state/retry/recovery semantics.

## Rationale

The control workload is a long-lived, I/O-oriented coordinator with concurrent
claims, durable retry budgets, and external side effects requiring reconciliation.
Go provides one native production build for the controller without making the
Python reference a hidden runtime dependency. PostgreSQL supplies transactional
claims and coordination across replicas. Immutable object storage separates
artifact retention from database state and worker lifetime. The framework/tool
chain belongs to the selected workload profile, not the controller process.
This selects Go for the execution control component, not a Go-only rule for every
phase or an AI framework. See
[Provisional Phase Runtime Boundaries](repository-layout.md#provisional-phase-runtime-boundaries)
for the current recommendation on Analyze/Plan/Code and external harness adapters.

## Explicit Non-Goals

- This does not select an agent framework/model, a public deployment topology,
  or the production object's bucket/vendor. The later FLPATH-5051 decision
  selects Kubernetes Jobs as the execution primitive; it does not validate a
  live ATG Job backend or select a production cluster policy.
- This does not require a separate service/repository for the agent runner,
  worker, provider adapter, database, or artifact storage.
- This does not claim that the first application profile or second Quarkus profile is
  already implemented/approved, or that either target has a valid differential
  base/candidate pair.
- This does not make local filesystem or fake-provider composition a production
  fallback.

## Selected Provider Boundary

FLPATH-5051 accepted Option C for the MVP: the ATG controller owns lifecycle
state, retry/cancellation decisions, reconciliation, and evidence acceptance;
Kubernetes `batch/v1` Jobs execute individual authorized attempts. Tekton remains
in use for the SSC demo pipeline and is not an ATG service dependency. See the
[decision record](../../experiments/providers/execution-responsibility-split.md#7-review-and-decision-record).

The `services/control/internal/provider/tekton` package is a working provider
implementation kept on the separate Tekton portability track; the direct-Job
backend (`kubejob`/`kubeengine` composition) is what the standalone OpenShift
service selects today. The production service wires the Kubernetes Job client,
the S3-backed verifier, and durable result collection
(`services/control/cmd/atg-control/production.go`); see
`services/control/README.md` for the Kind and OpenShift verification lanes.

The provider request boundary carries credential-free URI, digest, media type,
and size references for the exact task-spec bytes and approved profile. The
controller publishes the task spec after dispatch admission and checks that the
published reference is identical to the deterministic reference used for
reconciliation. The S3 adapter is wired into the production service and tested
against a disposable endpoint in the Kind lanes.

The control component remains the sole authority for task/attempt creation,
retry, deadlines, cancellation intent, reconciliation, and evidence acceptance.
The candidate provider maps each authorized attempt to one deterministic run
resource and reports attributed observations; it cannot approve profiles or
declare tests successful. The workload image executes the approved profile.
Cluster operators remain responsible for API/RBAC configuration, admission,
isolation enforcement, and operational support; no team/on-call assignment is
made here. Non-Tekton providers remain possible without changing the lifecycle.

Promotion beyond offline fixtures requires a concrete FLPATH-5051 decision (or a
superseding approval), the supported cluster/CRD version, task/pipeline and worker
image identities, namespace/service-account policy, artifact retention behavior,
and observed cancellation/termination and teardown guarantees. These requirements
must be verified before live adapter composition or workload execution.

## Evidence And Replay Gates

The Python reference's generic event endpoint cannot authorize execution or
substitute caller-supplied artifact metadata for accepted execution results.
New execution start/completion events, execution/quality review checkpoints,
approvals of those reviews, and positive quality completion fail closed until a
trusted execution-ledger bridge is implemented. Historical journals retain their
original replay semantics and exact duplicate protection; replay compatibility
does not authorize new advancement through those checkpoints.

The provider boundary carries the persisted job UID into reconciliation and
checks it before cancellation or deletion. Resource absence alone is neither
termination nor cleanup confirmation: cleanup requires an independent API check
that the identified run and its owned workload resources are gone, even after
the run object disappears or the adapter restarts. These offline port guarantees
still require validation in any future concrete platform client.

## First Sample Target Profile (Source Pinned; Execution Profile Pending)

The target is the original sample-application use case, not a target selected by
the later VPE analysis work. The demo's GitLab seed configuration imports
`https://github.com/lzspangler/spring-boot-example-application.git` as
`development/spring-boot-example-application` with default branch `main`.
`01a18a1b40e151ffcc1d7bef86bf335f87999750` was the public upstream `main` head
on both 2026-10-30 and 2026-11-02, based on GitHub history queries. Read-only
GitLab API inspection on 2026-11-18 confirmed the imported project's current
default branch is also `main` at that exact SHA. Three successful
`agentic-test-generation` runs on 2026-11-02 requested `main` and recorded the
same resolved SHA. This confirms the date-aligned candidate as the sample app
source, independent of VPE's later use of that commit. At offline verification,
current public upstream `main` was `83b6f931c08071133678284548ff19b13f6f8db0`,
eight commits beyond the imported source; it is a comparison point, not the
profile subject.

On 2026-11-20, fresh authenticated-cluster and ingress-CA-verified Git reads
confirmed both the re-seeded GitLab project's `main` and public upstream `main`
at `83b6f931c08071133678284548ff19b13f6f8db0`. The initial profile subject remains
the explicit `01a18a1...` pin, not this moving branch. The bounded validation
below checked out that pin directly from the public upstream.

The imported POM identifies Java 17, Maven, and Spring Boot 2.7.18. The source
tree has eight `*IntegrationTest.java` classes, along with unit/regression test
classes. This imported POM does **not** declare Failsafe or `*FT` tests. The
newer upstream `83b6f931...` POM adds a Failsafe `*FT` suite; do not apply that
newer test plan to the pinned source. The imported README's 121-test claim was
independently confirmed by the retained 2026-11-20 package and verify reports
below; it was not verified by the earlier historical TaskRun status alone.

The successful Nov. 2 package TaskRun used the `maven` Task with subdirectory
`source` and its default `package` goal. This is the strongest available
baseline command evidence; the run completed against the exact imported SHA.
The Task's OpenJDK 17 Maven-goals image was
`registry.redhat.io/ubi9/openjdk-17@sha256:5d619e202695acf76a5f32c07ace6709f5ee5d3999bf977e1bf95ad34197f44a`;
its settings-generation step used a digest-pinned UBI9 image. These are observed
demo task inputs, not approved ATG worker identities or resource limits.

The cluster also has a `test-image-integration` Pipeline installed, with
`clone-repository -> create-test-namespace -> deploy-app-image -> run-tests ->
comment-test-evidence` and unconditional namespace cleanup. It has no recorded
PipelineRun. Its test command uses `test-compile`, direct Failsafe
`integration-test`/`verify`, and `-Dit.test=*IT,*IntegrationTest`. That selector
selects the eight imported integration classes. The old POM does not pin the
Failsafe plugin, so a profile choosing this separate Failsafe route must pin a
reviewed plugin version and prove nonzero, expected test counts. Failsafe is not
required merely to discover these class names: they end in `Test.java`, match
Surefire's default `**/*Test.java` include, and the pinned application POM
declares no Surefire include/exclude override or Failsafe binding. Maven
`package` runs through Surefire's `test` phase, so it is expected to select the
`*IntegrationTest` classes as well as the regression `*Test` classes. The
2026-11-20 reports confirm 23 classes, including all eight integration classes. A
separately invoked Failsafe command would run the selected integration classes
under Failsafe reports, so avoid running both routes in one profile unless
duplicate execution is intentional. Record exactly which tests each command
executes rather than label `package` as unit-only. One historical package
TaskRun succeeded; the cluster also retains five failed generation PipelineRuns
whose logs were not inspected.

The current legacy-cluster `test-image-integration` path is a reference, not an ATG profile
or execution evidence. The sample application's Argo Application currently has
`sync=Unknown`, and its `spring-boot-example-dev` destination namespace does not
exist; no running app image digest was available. The demo platform's CI
PipelineRuns are historical evidence, not a current app deployment. Functional
endpoint tests are not present at the imported SHA.

Candidate command shapes to verify in an isolated, pinned profile are:

```sh
mvn -B -s "$MAVEN_SETTINGS" clean package
mvn -B -s "$MAVEN_SETTINGS" test-compile org.apache.maven.plugins:maven-failsafe-plugin:<pinned-version>:integration-test org.apache.maven.plugins:maven-failsafe-plugin:<pinned-version>:verify '-Dit.test=*IT,*IntegrationTest'
```

The first follows the observed Maven `package` behavior. The second is only a
candidate for separately selecting the integration classes and must pin the
plugin rather than inherit Maven prefix/version resolution. Do not run both
commands as one combined suite without accounting for duplicate execution of
`*IntegrationTest` classes. Validate the chosen route against the captured
source and worker. Retain Surefire/Failsafe JUnit XML, command exit/timing,
resolved dependency inventory, and immutable source/profile/worker identities.
The measured 121-test inventory is evidence for this source/worker run, not a
general profile oracle; validate the selected suites under any adopted worker.

## MVP Target-Test-Level Decision

For the first ATG MVP, tests generated for a target repository and executed by
its profile are **unit tests only**. This boundary is about target tests; it does
not limit ATG's own unit, component, or integration test suites.

An MVP target-test profile must select an explicit, reviewable set of unit-test
IDs and retain the executed IDs and results. It must not use a broad command such
as `mvn package` as proof of unit-only execution when that command also selects
integration tests. Class names alone do not establish test level: profile review
must account for test annotations, application startup, and external fixtures.
Tests that boot the application, use a database/container, call a real or
separately deployed service, or otherwise require an external system are outside
this MVP scope.

In-process mocks and fakes are allowed. A test-local HTTP mock may be used as a
unit-test double only when the approved profile permits loopback sockets: bind
to `127.0.0.1` on an ephemeral port, return bounded fixed responses, and prevent
off-host requests. It does not authorize calling `example.invalid`, public
services, or a separately deployed application. For parser or external-entity
behavior, prefer an in-process resolver/test seam when available. If the target
offers no safe unit-level seam or the expected behavior is not specified, report
the result as `inconclusive` or `blocked` rather than promoting the test to an
integration level.

The retained 125-test local baseline for the newer sample revision includes
integration tests. It remains useful development evidence, but it does not meet
this MVP unit-only profile requirement and must not be presented as doing so.

The local Maven worker's unit profile records `test_network_mode` as part of its
immutable profile digest. `offline` is the default: source checkout, pinned
Maven dependency/plugin-resolution goals, and the profile's pinned Surefire
provider are prepared in the bounded worker with its development egress.
Selected methods then run with Maven offline inside a nested user/network
namespace. Readiness verifies that the namespace exposes no
interface other than loopback and fails closed if it cannot create that
namespace. `online` is an explicit development-only alternative whose changed
profile digest records that target tests were allowed egress; it is not evidence
of the no-egress MVP boundary. The current offline profile does not enable
loopback sockets; use an in-process seam or preserve an explicit gap when a test
requires one. The rootless OCI readiness probe and pinned seven-method unit
baseline both pass in offline mode; no generated tests or CVE-specific inputs
were used in that validation.

Maven settings are not part of the public application source and the README
documents Lightwell repository credentials. The existing cluster Artifactory is
the dependency-mirror candidate; do not provision another mirror unless its
configured virtual repository cannot serve the pinned dependency graph.
The temporary demo fork shows the intended route: all Maven resolution goes through the
Artifactory `maven` virtual repository, with Maven Central configured as an
upstream. Its example/settings helper uses the Artifactory `admin` credential
because OSS anonymous access is disabled, and explicitly treats this as
development-only. The user accepts existing development credentials for the
current compatibility work; credential hardening is a follow-on and does not
block that implementation. Keep credential values out of source/profile data.
The current demo agent path combines model credentials, repository edits, and
Maven execution; that is a known compatibility-mode limitation, not an approved
ATG execution boundary. Conformant or higher-trust use requires credential
separation and a least-privilege read credential or approved anonymous-read
policy.

Functional `*FT` execution is excluded from this initial candidate because no
such tests exist at the pinned SHA. If a later target revision adds endpoint
tests, its app lifecycle, credentials, isolation, and reset/cleanup policy need
separate approval.

### Differential Execution Scope And Demo Stretch Goal

The committed objective for FLPATH-5048 is profile-driven differential test
execution: run the same approved/generated test artifact against immutable base
and candidate subjects, retain attributable results for both, and support CVE
fix validation. A same-tree generation-and-execution run validates plumbing only;
it does not establish that a CVE is present on the base or fixed on the candidate.
VPE context and its delivery contract are still in active development. Their
absence does not block development of the execution pair, and this repository
must not invent their schema.

The execution path should keep target-independent lifecycle in the controller,
Maven commands and report conventions in a versioned profile, and subject
materialization/execution behind provider and worker boundaries. Pair execution
must use the same approved test artifact and compatible profile for both
immutable subjects, keep workspaces isolated, and bind each result to its exact
source, profile, worker, command, and test identities. The controller owns pair
identity and lifecycle; FLPATH-5049 owns differential quality interpretation.

Differential execution is implemented in the local Maven worker as a
revision-based pair. A v1.0.7 profile pins an `execution_pair`: the base commit
(the profile's pinned revision) and a distinct candidate commit of the same
repository. `focused_tests` and `verify` dispatch one isolated container per
subject with subject-suffixed idempotency keys and a subject label; each
subject's evidence binds its own commit, and a pair document retains both
subjects' outcomes plus a `differential_observed` flag. Phase success binds to
the candidate subject: a base failure with candidate success is a successful
differential observation, while a candidate failure fails the phase and can
enter the existing repair loop. `package`/baseline and source resolution remain
single-subject on the base revision. The shipped
`workers/java17-maven/profile-unit-pair-online.json` is a machinery-validation
pair of two real upstream revisions (the candidate is the older imported
revision, not a fix); a CVE-fix run replaces the candidate with the fixed
revision (for example, a Woodstox upgrade to a patched version) while keeping
the same profile rules.

A successful pair is also checked against the approved plan's declared
`expected_outcomes`: if a subject the plan declared to fail actually passed,
the focused observation fails with a non-discrimination diagnostic and enters
the repair loop instead of terminating the run. Repair feedback for pair
documents retains both subjects' outcomes, their commits, the base subject's
command log, and the prior candidate, so the next attempt can revise the input
mechanism. Declared-outcome parsing is best-effort and can only fail an
attempt, never pass one; the plan output that declares the oracle was already
human-approved at its review checkpoint. Oracle enforcement lives in the
provider-neutral coordinator (`testgenflow.DifferentialOracleMismatch`) behind
an `ArtifactReader` seam, so any execution provider returning the
`PairEvidence` shape gets the same enforcement without the local worker
composition.

Review gates are configurable: `manual` (default) requires an attributable
human decision through the review API, and `automatic` lets the service apply
the decision itself when a checkpoint is reached. Automatic decisions carry
full attribution plus a `decision_mode: automatic` marker in the durable audit
trail, use a deterministic decision identity and time derived from the
checkpoint so retries replay identically, and approve only what independent
structural validation already admitted (protocol-validated paths, test
identifiers, declared oracles, scenario accounting). Code approvals under the
automatic gate derive their expected-test inventory from the stage result's
model-suggested identifiers and still pass through the materialization
validation that binds the retained artifact. Configure the mode with
`ATG_GENERATION_REVIEW_GATE_MODE=manual|automatic`; automatic mode requires
model generation mode.

The primary 5048 success criterion is a real base/candidate run with attributable
execution evidence sufficient to establish the observed test outcomes on both
subjects. For CVE validation, the CVE-relevant test must demonstrate the expected
base/candidate distinction under an approved oracle; do not infer a fix from
candidate-only success. Integration with the existing demo is an optional stretch
goal if time permits, not a 5048 completion gate or a commitment to modify that
repository.

For the local development path, use the Go control component with the local
profile-driven worker while keeping provider APIs behind the provider boundary.
Kubernetes Jobs are the selected OpenShift execution primitive and the
production service wires them (`production.go`); the Tekton provider remains a
separate portability track behind its package seam. The existing Python
`GenerationService` remains a reference, not the production generator. Calling
this path from the legacy demo and adapting its request/result handoff is an
optional stretch goal if time permits, not a prerequisite for 5048 completion.
Cluster deployment or teardown is not part of the local differential-execution
proof.

The VPE/VEX input contract and policy conformance remain upstream work under
FLPATH-5017; consume that published contract when confirmed and do not duplicate
it here. Durable Analyze/Plan review gates are now implemented in the staged Go
generation path; owner-reviewed signed evidence and canonical VPE/VEX admission
remain separate integration work. These gates do not defer 5048's base/candidate
test execution requirement. The development flow uses a pinned app profile,
repository discovery, and a reviewed objective with optional bounded input
such as a canned CVE reference. Report that no VPE policy was evaluated. The
generation policy digest binds worker configuration, not a VPE decision.

### Read-Only Cluster Snapshot (2026-11-18)

The cluster health check showed OpenShift 4.20.12, all six nodes Ready, and all
cluster operators Available with none progressing or degraded. The imported
GitLab project `development/spring-boot-example-application` currently has
default branch `main` at `01a18a1b40e151ffcc1d7bef86bf335f87999750`. Three
successful legacy-demo `agentic-test-generation` runs on Nov. 2 requested that branch
and recorded the same resolved source SHA. This directly confirms the
date-aligned source candidate.

The `spring-boot-example-dev` Argo Application points at the imported
`development/spring-boot-example-gitops` repository, chart path
`app/spring-boot-example`, and branch `main`, but reported `sync=Unknown`; its
destination namespace `spring-boot-example-dev` did not exist. No deployed
sample-application image digest was therefore available. Demo platform services
are deployed; that does not mean the sample application itself is currently
running.

The demo's CI namespace has the `maven` Task and the `test-image-integration`
and `test-image-functional` Pipelines installed, but no PipelineRuns for either
test-image pipeline. The successful Nov. 2 package TaskRun used the Maven Task's
default `package` goal and
`registry.redhat.io/ubi9/openjdk-17@sha256:5d619e202695acf76a5f32c07ace6709f5ee5d3999bf977e1bf95ad34197f44a`.
Read-only inspection of that pinned image reports Red Hat Maven 3.8.5 and
OpenJDK 17.0.15. The
namespace currently has no LimitRange or ResourceQuota. The current `maven` Task
steps have empty `computeResources`, and the retained package TaskRun pods have
no CPU/memory requests or limits. The current `ai-generate-tests-unit` Task
declares 500m CPU and 2Gi memory requests with a 4Gi memory limit. Retained Nov. 2
TaskRuns instead reference the older `ai-generate-tests` Task; their embedded
resolved TaskSpec explicitly declared 100m CPU, 2Gi memory, and a 4Gi memory
limit. That 100m was a Task setting, not a namespace LimitRange default. No
retained TaskRun shows execution with the newer 500m setting, so its runtime
effect has not been observed. The
Argo Application managing `pipelines/tasks` is `OutOfSync` (health reports
Healthy) and points at the legacy demo repository revision
`8655bc84d850f9c2559be69231019b8ba21cc480`; do not assume the live task set is
identical to the local validated deployment-pattern checkout without reconciling that state.

Artifactory is deployed in the `artifactory` namespace. Its Argo Application is
`Synced/Healthy` at chart revision `107.161.26`; its route/service exist and all
four StatefulSet/Deployment workloads were ready in this snapshot. The
Artifactory and router containers had recent restarts (the router's last
termination exit code was 137) despite being Ready; no logs were read and the
restart cause is undiagnosed. The successful package TaskRun confirms Maven
resolution worked at that time. That historical run bound `maven-settings` to a
PVC of that name, but the PVC no longer exists. The later local temporary demo fork
helper instead binds `maven-settings` to a Secret; that binding is not assumed
active because the task GitOps Application is OutOfSync. No settings/PVC/Secret
contents were read.

This snapshot used read-only `oc get` and unauthenticated GitLab API GET
requests with the cluster's public ingress CA. No Secret values were read and no
cluster resources or PipelineRuns were created or changed. The app source SHA is
now established, and Artifactory is available as the mirror candidate. The
resolved dependency inventory, live Maven settings/credential binding, active
app image, selected worker image/limits, and profile approval remain
outstanding.

The local validated deployment-pattern checkout is the deployment-pattern reference
for this workstream; its checked-out revision was `1f9d2842b9f4763e1da7a9b490e5b837889a4437`.
Its Maven task currently references digest-pinned UBI9/OpenJDK 17 images, but
those are observations for evaluation, not selected ATG worker images; the task
does not define explicit CPU/memory resource limits. Its bootstrap defaults
currently point GitOps at the legacy demo repository's configured branch, not at this local
pattern checkout, so the rendered/deployed source must be verified before
relying on those values. The local temporary demo fork snapshot
(`79cd122f776b6f85e14f5dd52ffc2318cd44e348`) has a top-level `cluster/`
preparation directory absent from the validated deployment-pattern checkout; the user identifies
FLPATH-5132 as the work to close that gap. Keep those cluster scripts and local
configuration out of the ATG runtime/profile dependency. Its helper also has a
developer-specific checkout default and references additional bootstrap files
outside the inspected checkouts, so do not treat it as a portable bootstrap
without FLPATH-5132's completion. The snapshot above used the approved login and
read-only inventory workflow; no cluster bootstrap scripts were run.

### Temporary Demo-Fork Workspace And Image Pattern

The local demo action helper binds a per-run `workspace` using a fresh
5-GiB `ReadWriteOnce` `volumeClaimTemplate`. It binds `maven-settings` as a
Secret-backed workspace, not a PVC, and uses a separate Git-auth Secret. This
does address the persistent Maven-settings-PVC concern in the fork: source/build
files are isolated in an ephemeral per-run workspace, while Maven settings are
mounted as a Secret. The historical Nov. 2 run used a PVC-backed
`maven-settings` workspace; the fork's later helper is not proof that this
binding is deployed in the active cluster.

The fork provides different images for test execution and generation:

- **Build/test task candidate:** `pipelines/tasks/maven.yaml` uses the
  digest-pinned `registry.redhat.io/ubi9/openjdk-17` image observed in a
  successful cluster TaskRun. It runs as UID 65532 and has empty
  `computeResources`; this is a useful Java 17/Maven baseline, but CPU/memory
  requests and limits still need definition.
- **Generation-agent candidate:** `agentic-test-generation` defaults to
  the demo's Aider generation image at version `v1.0.1` (or a Claude flavor). The Aider
  Dockerfile pins Maven 3.9.9 and Aider 0.86.2 but uses mutable
  `ubi9/ubi-minimal:latest`, and the pipeline reference is a tag, not a digest.
  The `ai-generate-tests` task injects `ai-agent-secret` into its environment
  while the agent also runs Maven verification. Treat this as a generation
  runtime reference, not the isolated worker for untrusted tests. Keep model
  credentials out of the test-execution worker and pin an adopted agent image by
  digest.

The resource history explains the 100m/500m discrepancy: the retained Nov. 2
`ai-generate-tests` TaskRun resolved to 100m CPU, while the current local fork
Task and currently installed `ai-generate-tests-unit` Task declare 500m. The
historical `maven` TaskRun has no CPU/memory requests or limits, matching its
empty `computeResources`; it should receive explicit profile sizing rather than
relying on cluster defaults. The 500m setting is present in current Task
configuration but has not yet been verified by a corresponding run.

There is a credential-leak hazard in the fork's Maven Task: its
`maven-generate` helper prints the copied/generated `settings.xml` to step
stdout. The sample Secret contains an Artifactory `admin` credential, so Secret
mounting alone does not prevent disclosure through Tekton logs. The checked-in
example uses a placeholder, but its instructions generate the real settings
with the `admin` credential. The user accepts development-only credentials for
the current compatibility work; retain the settings-log exposure as a follow-on
hardening item and do not use broad credentials outside development. Remove or
redact settings logging before production or higher-trust use.
No Secret values or TaskRun logs were read. The out-of-sync live Task Application
means this local fork behavior has not been assumed to match the installed Task.

The application target profile is the pinned sample source at
`01a18a1b40e151ffcc1d7bef86bf335f87999750`. The worker/execution policy is still
pending review: record the exact dependency state, approved Maven mirror and
credential reference, immutable worker image/toolchain, command and test
selectors, report handling, resource/deadline limits, egress policy, workspace
isolation, and reviewer/authorization identity. A same-subject control can
validate the mechanism; no behavioral differential is claimed until a
characterized candidate and expected comparison are attributable.

### Bounded Baseline Validation (2026-11-20)

After development-cluster access was restored, the standalone
[`spring-profile-validation.yaml`](../../deploy/development-harness/spring-profile-validation.yaml)
probe exercised the pinned application without deploying ATG, calling a model,
changing application source, or creating a PR. This is real baseline execution
evidence, not an approved execution profile or a live Go/Tekton-provider test.

The current demo GitOps task/pipeline applications were `Synced/Healthy` at
`1f9d2842b9f4763e1da7a9b490e5b837889a4437`. Its unit pipeline is now
`agentic-test-generation-unit`, whose final Maven rerun is `test`, not `verify`.
The legacy action helper's `agentic-test-generation` name and
`scm-clone-basic-auth` reference cannot be assumed valid: that Secret was absent.
The separate `ssc-orchestrator` application's degraded resource was its
deadline-exceeded setup Job; the standalone probe did not depend on that Job or
change it. These observations supersede current-state assumptions in the
historical snapshots above, without rewriting their results.

Successful probe identity:

- Pod: `atg-spring-profile-validation-98664`, namespace `tssc-app-ci`, UID
  `3eb77810-8d39-4302-be8d-f74f9a676bb3`, node `ocp-edge94-worker-2`.
- Source: clean detached checkout of
  `01a18a1b40e151ffcc1d7bef86bf335f87999750`; POM SHA-256
  `dd3f3da1018249ddae26adaca6b28eb3d7e20e56bcd26aac30989beaef349c1a`.
- Clone image:
  `quay.io/konflux-ci/git-clone@sha256:4e53ebd9242f05ca55bfc8d58b3363d8b9d9bc3ab439d9ab76cdbdf5b1fd42d9`.
- Observed Maven image:
  `registry.redhat.io/ubi9/openjdk-17@sha256:5d619e202695acf76a5f32c07ace6709f5ee5d3999bf977e1bf95ad34197f44a`;
  Maven 3.8.5 (Red Hat 3.8.5-6), OpenJDK 17.0.15+6-LTS, Linux/amd64.
- Both containers used UID/GID 65532 and a shared fsGroup, with privilege
  escalation disabled, all capabilities dropped, and RuntimeDefault seccomp.
  No API token or Secret was mounted. Dependency resolution used public Maven
  Central with a fresh per-pod cache, not the credential-bearing Artifactory
  settings. This does not validate the intended Artifactory/credential route.
- Admission used the namespace's `default` service account and existing
  `artifactory-scc`. The manifest's fixed UID/fsGroup depends on that development
  admission policy; it is not evidence of acceptance under restricted SCCs or an
  approved ATG service-account policy. No SCC or permission grant was changed.

All commands used working directory `/workspace/source` and the common prefix
`mvn -B -ntp -Dmaven.repo.local=/workspace/m2`:

| Phase | Additional arguments | UTC interval | Exit | Observed reports |
| --- | --- | --- | --- | --- |
| Baseline | `clean package` | 18:51:41-18:53:20 (99s) | 0 | 121 passed, 23 XML files/classes |
| Focused | `-Dtest=com.redhat.lightwell.service.StatementImportServiceTest test` | 18:53:20-18:53:27 (7s) | 0 | 7 passed, 1 XML file/class |
| Final | `verify` | 18:53:27-18:54:07 (40s) | 0 | 121 passed, 23 XML files/classes |
| Dependency inventory | `org.apache.maven.plugins:maven-dependency-plugin:3.6.1:list -DoutputFile=/workspace/evidence/resolved-dependencies.txt` | 18:54:07-18:54:21 (14s) | 0 | Resolved project dependency list |

The package and verify inventories have identical 121 unique `classname#name`
IDs, with zero failures, errors, or skips. All eight integration classes ran
under Surefire, so this is not a unit-only suite. Reports from each phase were
moved to separate evidence directories before the next invocation; the focused
report count does not include stale package reports. A final JaCoCo XML report
and checksums for 333 downloaded JARs (dependencies and build plugins, not 333
application dependencies) were also retained. No coverage increase or
behavioral differential is claimed.

The probe has a 900-second Pod deadline, phase timeouts of 480/90/120/60 seconds,
a 4-GiB ephemeral workspace/storage limit, and a 512-MiB per-file limit. The
Maven container requests 2Gi memory and limits memory to 4Gi and CPU to 2 cores;
the clone container requests 128Mi and limits memory to 256Mi and CPU to 500m.
Both request 25m CPU. This very small CPU reservation is a development scheduling
workaround, not approved sizing: all three workers had about 99% of allocatable
CPU reserved despite approximately 14% measured utilization. An initial 500m
CPU/2Gi Maven request did not schedule; no existing workload was displaced or
resized. Memory/resource maxima and these timings are not capacity guarantees.
Egress and PID policy still need explicit selection for an adopted profile.

Earlier probes are not successes: one container failed before Maven because
the two images used different default UIDs; another executed all 121 tests but
failed Spring Boot repackaging because the probe's original 32-MiB per-file
limit also bounded the application JAR. Its package failure and `not_reached`
focused/verify phases were retained separately. The successful rerun corrected
the shared UID and raised the per-file limit without changing application code.

Raw reports, commands, logs, versions, checksums, a derived test-ID summary, and
the Pod metadata are retained locally under the ignored `.kilo/` directory with
prefix `flpath-5048-spring-20261120-98664`. The raw `.tar` archive SHA-256 is
`091bcf83e892871d7ccbc5a9ee0392afd101982052f2991b6ca2842b5a55704b`.
Every retained member digest was checked before acknowledging collection. The
worker then reached `Succeeded`; all probe Pods were deleted and their ephemeral
workspaces released. This is local development retention, not a published,
signed, production-durable evidence artifact.

The previously missing real test counts, report inventory, pinned-worker
toolchain, and bounded same-tree Maven command observations are now available.
Still outstanding are the approved profile identity/digest and policies,
Artifactory settings path, representative worker sizing, durable artifact
publication, actual Maven runner/provider wiring, generation-worker handoff,
and any source change/differential or full demo integration. This probe does
not resolve FLPATH-5051 or select a FLPATH-5050 harness.

### Standalone Local Execution Service (2026-11-23)

The explicit loopback `ATG_MODE=local-development` now composes the Go service
with real PostgreSQL, the persistent development FileStore, and a rootless local
Podman adapter. It requires no cluster or Python reference service. Default
production execution-pair routes remain unconfigured; the offline simulator is
unchanged. See the [local build/start instructions](../../deploy/development-harness/README.md#standalone-local-execution).

This first service slice admits a **supplied** bounded Java test artifact using
`input_mode: artifact_input` and `completion_mode: patch_only`. It does not
pretend that input was generated: generation attempts remain empty, no harness
or model is invoked, no reviewer approval is fabricated, and SCM is never
called. The source/profile/layout are server-owned, not caller shell commands.
The local profile is an explicit development policy, not an approved production
execution profile or a substitute for the generic execution API's review gates.

The workflow now binds focused requests to the pending artifact/patch/paths and
repair attempt, and final verification to the accepted candidate. New modes are
explicit and digest-bound; omitted modes retain historical generation/PR JSON
and replay semantics. Migration `0004_local_test_generation.sql` adds fenced
claims and an immutable operation journal without replacing run-event CAS.
Intent precedes dispatch, completed observations are reused after lost
acknowledgements, and missing ambiguous jobs become `outcome_unknown` rather
than triggering replacement work. Cancellation confirms termination and retains
partial evidence. A separately journaled provisional result makes final
publication recoverable after worker cleanup.

There is one independently buildable worker recipe/entrypoint at
`workers/java17-maven/`, not local/Tekton image variants. The controller passes
the validated source identity to the image instead of baking application source
into it. The adapter freezes the resolved **local image ID** and retains exact
profile bytes plus their image binding; a different image creates a different
dispatch-profile digest. Native unit tests do not require a sibling checkout;
the workload profile is an explicitly configured shared test artifact. Registry
publishing is unnecessary for local builds/runs and was not performed.

Successful native ARM64 HTTP validation:

- Run `testgen-run-da9d7639b56ec1ea43457395b4f0d63e`, pinned application source
  `01a18a1b40e151ffcc1d7bef86bf335f87999750`.
- Worker base index
  `docker.io/library/maven@sha256:7d92f4b97ceca94699c70dfe41e186115de1a9e34dd50413ab3f96ce32bc60ec`;
  resolved local worker image
  `sha256:358db5e07f729187038d1743d31938f7118d34bc2da858782240320f999f60d1`.
- Observed Temurin OpenJDK 17.0.21+9, Maven 3.10.0, Git 2.53.0, Linux/aarch64.
  This is a newly measured environment, not the November 20 AMD64/UBI worker.
- Bound development profile
  `sha256:bc2d2c4d146e437ffc19163110bac1007795d708a66831e14166cfca420ed975`.
- Baseline `clean package`: 121 passed. Supplied lowercase XML-deposit test:
  1 passed under focused `clean test`. Final `clean verify`: 122 passed.
- The API/controller process was killed during baseline execution. The restarted
  service reconciled the same baseline worker
  `cb37e71b69cec9507faa1a8b518cc791ce135636dd9a71485817271259382559`;
  successful final evidence identifies that worker, not a replacement.
- Final result
  `sha256:b922e1c3af126116faf953743e4da5e53e246a83ceab5971202f07459fee00b6`.
  The opt-in HTTP client verified 65 artifact hashes, exact test inventories,
  raw XML, checked patch bytes, source identity, and post-cleanup publication.
- Separate run `testgen-run-ce40a98ee2af7c4130b720cb5ec6d535` was cancelled
  during actual Maven work; its retained termination manifest is
  `sha256:b9fff5ffcca3d0b4f7cbbc4db544e3665486c4745312d76c8c09af2f05682b53`.
  Readiness also returned 503 during a deliberate local database pause and
  returned 200 after resume. No cluster resources were involved.

Each operation gets a fresh checkout/cache in bounded tmpfs, nonroot UID,
read-only root, dropped capabilities, CPU/memory/PID/file-size/time bounds, and
no host/socket mounts or credentials. Public egress is deliberately allowed,
not represented as a network allowlist. The service uses public Maven Central,
not the Artifactory settings path. The sandbox does not establish production
adversarial-code containment. File-size limits were corrected to 512MiB after
initial failed probes; those outcomes remain failed, not rewritten as successes.

Evidence and summaries persist locally under ignored `.kilo/` storage. This
standalone artifact-input service closes the execution-only local-service gap;
it does not itself perform live Analyze/Plan/Code. The separate staged
model-generation path below covers those phases. Production profile
authorization, S3 publication, a concrete Tekton API client, VPE/VEX integration,
harness selection, and differential remediation proof remain separate concerns.

### Staged Generation and Live Validation

The control service supports `model_generation` as an explicit input mode while
retaining `patch_only`. Go authorizes durable Analyze/Plan/Code operations and
holds analysis, Plan, and Code review checkpoints in the same run authority.
Plan feedback can return to Plan during generation and creates a new immutable
Plan operation/checkpoint. The staged checkpoints still bind internal
`generation-stage-result` artifacts; canonical `atg.analysis`/`atg.plan`
normalization and run-state projection remain separate conformance work. Mode
selection does not authorize external effects:
`ATG_ALLOW_MODEL_CALLS=true` and explicit worker/model/reviewer configuration
are separate prerequisites.

The independently packaged `services/generation-worker/` consumes the versioned
`generation-stage-task` contract and emits digest-bound `generation-stage-result`
documents. Pydantic AI is an isolated optional SDK adapter. Aider has a common
protocol/process seam but live execution is deliberately blocked until its
budget and shell/tool limits can be verified. Neither harness owns run status,
review decisions, retry authorization, task recovery, Maven or SCM.

Generation-worker protocol-validation failures (for example, citations that
do not bind to the supplied repository context) receive one bounded retry for
that phase with a distinct idempotency key. Retained evidence includes the
invalid citations and available source paths, and retry feedback carries that
bounded diagnostic context. Model-declared `blocked`/`inconclusive` outcomes,
credential violations, and policy-budget failures are not retried; they remain
explicit non-success outcomes. Exhausting the protocol retry also returns
explicit `inconclusive` evidence.

Each phase binds source snapshots, selected context, policy/image, model identity
and exact serialized task bytes. Prior analyses/plans and repository contents
are untrusted data, never tool or approval authority. Model-suggested test IDs
do not authorize execution: code review supplies an independent inventory and
retains the checked test artifact before the existing materialization path.
Review IDs bind actor, role, authorization reference, current checkpoint,
artifact, attempt, revision and time. Rejection, expired reviews and stated
uncertainty cannot become successful or automatically approved execution.

Model claims are filtered by input mode, execution profile and generation policy.
Completed phases survive review/restart without new calls; review metadata is
excluded from immutable model-phase inputs. Repair has new phase/review scope
and bounded prior-candidate/verified-failure data. Final evidence preserves failed
historical observations rather than requiring or pretending all attempts passed.
Cancellation reconciles both worker roles and does not replace missing jobs.

One `workers/generation/Containerfile` serves local and potential future
launchers. The Python base is digest-pinned at build time; `.dockerignore`
restricts the root build context to explicit module/entrypoint inputs. Pydantic's
Python 3.12 dependency lock is hash-checked. A bounded live Pydantic AI run,
`testgen-run-29a863d0d481546b0cae6dc0ee766454`, completed Analyze, Plan, Code,
review, materialization, focused Maven execution, and verification using
repository discovery; seven baseline IDs plus the generated unit-test ID passed.
That historical run was same-tree generation/execution evidence; it did not
exercise the distinct Analyze-review checkpoint or Plan-feedback return added
later. The 5048 execution milestone was then closed by differential pair runs:
machinery pair run
`testgen-run-3147e9313d48ff45066f82e3ea550cd5` executed the same approved test
against both pinned upstream revisions with per-subject evidence, and CVE
fix-pinning run `testgen-run-a48174f5ce2a3b5aeb464e87f2cc3ff0` (local-GitLab
pair profile, base Woodstox 6.0.3, candidate 6.4.0) recorded
`differential_observed: true` under the approved plan oracle: the vulnerable
base accepted the deeply nested DTD content model without a bound while the
fixed candidate rejected it through the service's documented exception path.
Precision on that evidence: the literal stack overflow on the base was not
reproduced at the tested depth; the demonstrated distinction is the missing
versus present depth bound, which is the fix the advisory ships. A prior
entity-nesting candidate honestly recorded no discrimination (both versions
bound entity depth) and was revised from its own evidence.

After those runs, oracle enforcement moved to the provider-neutral coordinator
(`testgenflow.DifferentialOracleMismatch` behind an `ArtifactReader` seam) so a
non-discriminating pair — a subject the approved plan declared to fail actually
passed — fails the focused observation into the repair loop with pair-aware
repair feedback. The check is tri-state: conflicting or malformed oracle
evidence fails the observation closed, temporarily unavailable evidence is a
retryable pending outcome, and only the absence of a declared oracle disables
it. Review gates became configurable (`manual` default, `automatic` with
attributable, replay-stable decisions marked `decision_mode: automatic`).
Both behaviors are covered by the component test suites and have been
exercised live: run `testgen-run-cdb5e1ea7f9f89145990314f71abc2c2` completed
through both automatically decided checkpoints with full attribution and a
model-suggested inventory, and run
`testgen-run-4863536c31c23d6b1dcb02d436f7ea9c` exercised the pair-aware repair
loop end to end (attempt 1 candidate failure, attempt 2 regenerated from
retained pair evidence and accepted). Live exercise of these paths found and
fixed three composition wiring gaps that the component suites had missed
(reviewer-mode validation before mode wiring, gate decisions skipped on
pending checkpoint acknowledgements, and the gate mode dropped during API
config composition). The non-discrimination mismatch trigger itself did not
engage in the remaining live attempts: the model gateway produced invalid
citations or omitted the structured `expected_outcomes` declaration, so those
runs honestly blocked or completed without a declared oracle. That trigger
remains covered by the coordinator-level wiring test, and reliable structured
oracle declaration is an input-quality consideration for FLPATH-5049's gates.
Local development infrastructure (compose-based postgres + GitLab,
deterministic fix candidate seeding) is documented in the development harness.
Production object-storage/provider wiring, VPE/VEX integration, and demo
integration remain out of scope as stated above. The
[verification gates](../../deploy/development-harness/README.md#generation-verification-gates)
still apply to any production claim.

## Reconsideration Conditions

Revisit a choice only with concrete evidence that it blocks a required supported
deployment or violates an operational/security requirement. Record migration and
compatibility impact before changing controller runtime, durable state authority,
or artifact identity semantics. Agent/provider choices remain independently
replaceable behind their contracts.
