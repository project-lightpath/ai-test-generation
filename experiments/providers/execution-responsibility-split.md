# Execution Responsibility Split — TG-S2 (FLPATH-5051)

> **Status: evidence complete, verdict PROPOSED — not yet reviewed (§7).**
> Sections 1–2 define scope and criteria; §3–§5 evaluate the three options;
> §4.1 surveys provider candidates; §6 carries the comparison matrix, the
> Tekton verdict, and the proposed recommendation; §9 is the evidence
> appendix (field deployment, five load waves, two functional ports).
> Nothing is a decision until the review recorded in §7 is complete.

## 1. Purpose and scope

Determine whether responsibility for ATG execution (the Execute stage and its
supporting lifecycle) should be:

- **Service-owned** — the ATG service itself owns run/stage state, launches
  workers, and handles retries, cancellation, and reconciliation.
- **Provider-owned** — an execution provider (e.g., Tekton Pipelines, or
  custom controllers/Jobs) owns run/stage state and execution mechanics; ATG
  submits work and consumes results.
- **Hybrid** — a split such as a thin ATG intake/reconciliation controller
  that launches and monitors provider runs (e.g., Tekton `PipelineRun`s).

Tekton is a **candidate, not a requirement**. The recommendation must record
whether Tekton is selected, optional, or rejected for the MVP (§6).

### Hard constraints (must hold in every option)

The ATG contract, state, and artifact model must be preserved exactly
(FLPATH-5051 objective). Concretely, from the reviewed architecture:

- `contracts/v1/run-state.schema.json` / `run-event.schema.json`: append-only
  event projection; events valid only when `expected_revision` equals the
  stored revision; journal and snapshot committed atomically; event IDs unique
  per journal and bound to a payload digest; identical replay is a no-op;
  reused ID with a different payload rejected; events on stale revisions
  rejected.
- Checkpoint decisions identify active checkpoint, decision ID, authenticated
  reviewer identity, reviewer role, and authorization reference; replacement
  checkpoints name what they supersede; expiry returns the run to the creating
  stage (docs/architecture/run-state.md).
- `contracts/v1/execution.schema.json`: execution evidence requires subject,
  subject identity, worker, tool, command, command digest, environment,
  timing, artifacts, and limitations.
- Stage-zero separation (docs/architecture/stage-zero.md): platform readiness
  is never customer test evidence; `admission_blocked` is atomic and terminal
  for the run; target preconditions run after admission.
- Human review is durable and resumable, and waiting for review releases
  execution capacity; retries and callbacks are idempotent (FLPATH-5030 DoD).
- Model output, repository content, and generated code are untrusted inputs
  (FLPATH-5048 context).

### Related work

- FLPATH-5018 (AP-S2) — pipeline responsibility split at the A&P level.
  Coordinate; do not duplicate. Its candidate comparison (custom
  resources/controllers vs. Tekton, thin controller launching `PipelineRun`s)
  is the sibling decision for the assessment pipeline.
- FLPATH-5017 (AP-S3) — VEX format decision; relevant only where input
  identities cross the execution boundary.
- FLPATH-5048 (TG-6) — the implementation ticket this spike blocks. Whatever
  split is recommended here is what TG-6 builds.
- FLPATH-5052 (TG-S3) — parallel evidence-ownership spike; consumes the
  execution manifests this split produces.

## 2. Evaluation criteria

Each option must address every row below (FLPATH-5051 acceptance criteria).
Options are evaluated against the constraints in §1, not against convenience
of any single framework.

| # | Concern | Question to answer per option |
|---|---------|-------------------------------|
| 1 | Run/stage state | Who appends run events, enforces `expected_revision` CAS, and owns the journal/snapshot atomic write? |
| 2 | Artifact handoffs | How do versioned artifacts (plan, patch, manifests) move between stages — object store, workspace volume, API? Who records digests? |
| 3 | Retries | Who detects failure, decides retry vs. `retry_requested` event vs. terminal, and enforces idempotency? |
| 4 | Cancellation | Who observes cancellation (terminal for the run) and stops in-flight work? Is stop observable in state? |
| 5 | Stale-input detection | Who detects that an input (subject, patch, plan) was superseded between approval and execution? |
| 6 | Reconciliation | Who periodically compares desired vs. actual state and repairs drift (crashed workers, lost events)? |
| 7 | Cleanup | Who tears down workspaces/workers, and only after artifacts and logs persist (FLPATH-5048)? |
| 8 | Retention | Who enforces artifact/log retention policy and immutable-subject lifetime? Coordinate with TG-S3. |
| 9 | Credentials | How are credentials isolated between base and candidate executions, and from the service itself? |
| 10 | Workspace isolation | How are base/candidate workspaces isolated from each other and from untrusted generated code? |
| 11 | Resource limits | Who enforces CPU/memory/network limits on untrusted execution? |

Cross-cutting (record for each option): operational effort, local-kind
development effort, observability, and blast radius when the owner component
fails.

## 3. Option A — service-owned

The ATG service owns execution end-to-end: it schedules workers (processes,
containers it manages, or Jobs it creates directly), writes all run events,
and performs reconciliation.

Evaluated with plain `batch/v1 Jobs` as the worker mechanism (the §9.11
wave); the §6 matrix row-by-row findings apply here and are not repeated.
Summary against the §2 rows:

- State: the ATG journal is the only state; CAS, replay, and atomic
  journal/snapshot are enforced where the data lives. There is no
  provider state to translate. Evidence: Jobs carry no meaningful state
  of their own (§9.11).
- Artifact handoffs: object store keyed by digest; workers receive
  references, ATG records digests with the run events.
- Retries / cancellation: ATG decides retry vs. `retry_requested` vs.
  terminal (the §1 idempotency contract governs); cancellation is Job
  deletion plus a terminal run event.
- Stale-input / reconciliation: both ATG-owned — digest comparison at
  admission and before each stage; a small reconcile loop comparing
  desired vs. actual Jobs. The reconciliation surface is deliberately
  tiny because the primitive is stateless.
- Cleanup / retention: `ttlSecondsAfterFinished` per Job (§9.11
  correction: built in); the journal and object store are the retention
  layer, so engine-object retention and evidence retention are
  decoupled by construction.
- Credentials / workspace isolation / resource limits: one injection
  mechanism at Job creation; per-worker ephemeral workspace (no shared
  PVC between base and candidate); requests/limits set explicitly —
  the §9.2 request-saturation incident showed omission is the failure
  mode.
- Supporting components required: the ATG controller itself (intake,
  reconcile) and a token-validated intake receiver (~90 lines,
  validated in §9.13's Argo port). No new operators, CRDs, or
  controllers.
- Trade-offs, limitations, evidence: the lifecycle machinery (retry,
  cancel, reconcile) is built rather than reused — but §1 already
  mandates that machinery in the contract regardless of engine, so the
  marginal cost is the launcher/reconciler only. Evidence: §9.11
  (cheapest control plane measured), §9.13 (receiver pattern).

## 4. Option B — execution-provider-owned

The provider (Tekton Pipelines or custom controllers/Jobs) owns run/stage
state and execution mechanics. ATG submits an approved unit of work and
consumes results. Note docs/architecture/contract-distribution-and-api.md
already observes that "a Tekton-only implementation can exchange contract
artifacts through an approved workspace/object store and append state through
a worker or job" — this option must be evaluated against that framing, and
against the five triggers the same doc lists for justifying a coordinator API
(human review clients, multiple workers on one run, concurrent CAS writes,
external status/retry/cancel/recovery, central authorization/audit/evidence
publication).

**Which FLPATH-5030 coordinator-API triggers fire (recorded):** at least
three of the five fire in every measured provider. (a) *External
status/retry/cancel/recovery* — the §9.11 Argo wave left 3 workflows stuck
in Running forever with no external repair path short of manual deletion;
engine reconciliation repairs engine objects, not consumer intent. (b)
*Central authorization/audit/evidence publication* — the §9.4 exit-code
masking and the §9.13 evidence shape show engines cannot be the evidence
authority. (c) *Concurrent CAS writes* — any external status write (the
SSC demo's own issue-comment triggers, for example) races the engine's
status updates unless a coordinator serializes them. The remaining two
(human review clients, multiple workers per run) are workload-dependent
but are exactly what the Execute stage of the ATG lifecycle requires.

Evaluated against the §2 rows (details in §6, evidence in §9):

- State: a translation layer must map provider run state into ATG run
  events without breaking replay/revision invariants — double
  bookkeeping, and the provider half can be wrong (§9.11).
- Artifact handoffs: engine artifact plumbing (Argo artifacts, Tekton
  workspaces, AWX projects) — functional but each with its own
  credential and CA story (§9.13).
- Retries / cancellation: engine semantics actively harmful in places —
  §9.4 exit-code masking made a failed agent look successful; Tekton
  run timeouts cancel finally-tasks (§9 known edges).
- Stale-input / reconciliation: not offered by any measured engine;
  provider reconciliation ≠ ATG state (coordinate with FLPATH-5018).
- Cleanup / retention: per-engine and misconfigurable — Tekton's pruner
  gap (§9.2/§9.9), Argo opt-in podGC (§9.11), AWX built-in (§9.12).
- Credentials / workspace isolation / resource limits: per-task plumbing,
  inconsistent across tasks (§9.4); engine workspaces lean on shared
  PVCs (§9.13 ports).
- Supporting components required: the engine install itself plus a
  translation/reconciliation layer that ends up reimplementing much of
  Option A's controller against a harder interface.
- Trade-offs, limitations, evidence: least engineering for the happy
  path, most operational surface for the failure paths. Evidence:
  §9.1–§9.4 (the deployment effort), §9.11 (stuck-state gap).

### 4.1 Provider candidates beyond Tekton

Candidate survey for Option B/C, evaluated against the §2 concerns and the
§9 field evidence. Survey only — selection happens in §6.

**Plain Kubernetes Jobs + thin ATG controller.** The ATG service creates
`batch/v1 Jobs` directly and owns all run state in its own journal. Run
events stay where `expected_revision` CAS is enforced — no provider-state
translation. Smallest etcd footprint (one Job + one Pod per worker, zero
new CRDs, per §9 roughly a quarter of the object churn Tekton produces);
no trigger layer to fail silently. Cost: retries, cancellation, timeouts,
and reconciliation are built by hand — exactly the ownership question this
spike exists to answer. Ops burden lowest, engineering burden highest.

**Argo Workflows (+ direct webhook receiver; Argo Events optional).** Most
direct like-for-like replacement; Argo CD already runs on the reference
environment. Retention is built into the CR (`workflowHistory.limit`,
`ttlStrategy`) — directly addresses the biggest measured §9 gap (lingering
TaskRuns/pods; no separate pruner to misconfigure), and the TTL controller
garbage-collects pods with the workflow. One CR per run instead of four.
Artifacts are first-class (object store), mapping well to versioned
artifact handoffs. Caveat: Argo Events has its own sensor/filter layer
with the same class of silent-failure risk as the Tekton CEL case (§9.3);
intake should be an ATG API or small webhook receiver that submits
Workflows, not the event engine. Ops: one additional controller.

**GitLab CI (present in the SSC environment).** The trigger layer is the
product — comment-to-pipeline is native, eliminating the entire §9.3
failure category. Runners are containers; isolation comparable. But run
state lives in GitLab (its DB, its UI), the ATG contract would be webhook
glue against GitLab's pipeline model, and checkpoint/review/CAS would all
be indirection. Weakest fit for the FLPATH-5051 contract-preservation
objective. Reasonable for an SSC-shaped demo; wrong shape for the ATG
service.

**Ansible automation (AAP / AWX controller + Execution Environments).**
Execution model: playbooks run inside EE containers launched by a
controller cluster; job records live in the controller's own database, not
etcd — which incidentally removes the control-plane accumulation problem
measured in §9 entirely (pods still exist; CRs do not). Strengths: native
webhook receivers on job templates (no CEL); Event-Driven Ansible provides
a YAML rulebook trigger layer (simpler to lint than CEL expressions, though
it has its own silent-failure modes); built-in job retention/cleanup
schedules; EE containers give the same untrusted-code isolation story; task
idempotency is a first-class design principle, aligning with the spike's
idempotent-retry constraint; Red Hat supported. Weaknesses: playbook YAML
is an indirection layer between ATG contracts and execution (the exact
wrapper friction that hurt in the §9.4 Tekton experience — a bash bug in a
Task script becomes a playbook bug in an EE); state translation from
controller job records to ATG run events is still needed; per-run latency
and EE image weight are worse than a Job or a Workflow step; controller is
a clustered service with its own ops (and AAP licensing, or AWX without
support). Best fit is Day-0/Day-2 automation around the platform; a
plausible but awkward fit for per-run Execute-stage work.

**Temporal (durable execution engine).** Conceptually the closest match to
the §1 hard constraints: workflows are event-sourced with replay (nearly
the same model as the ATG append-only journal with idempotent replay);
retries, cancellation signals, and human-review-as-a-long-running-workflow
(signals/timers) are primitive operations. Workers execute activities as
containers. Costs: a new clustered service (server + database), a
programming-model commitment (Go/Java/Python SDK), and Temporal's own
history must not leak into or duplicate the ATG journal — effectively
"Option A with a framework."

Also considered and set aside: Concourse (stalled community; no advantage
over Argo Workflows), Jenkins/Jenkins X (ops burden and plugin surface),
Airflow/Prefect/Dagster (scheduling-first data orchestrators; wrong
primitives for untrusted generated-code execution).

| Concern (§2 / §9 evidence) | Jobs+controller | Argo Workflows | GitLab CI | Ansible (AAP/AWX) | Temporal |
|---|---|---|---|---|---|
| Run-state ownership | ATG owns (best) | provider | GitLab | controller DB | Temporal (duplication risk) |
| etcd/control-plane accumulation (§9.2, §9.8–9.10) | minimal | low (built-in TTL) | GitLab-managed | **none (own DB)** | external DB |
| Trigger-layer risk (§9.3) | none (API intake) | same class as Tekton | **native** | native receivers; EDA rules | none (API intake) |
| Retries / cancellation / reconciliation | build by hand | built-in | built-in | playbook-level | **best-in-class** |
| Retention built in | yes, opt-in (`ttlSecondsAfterFinished`) | **yes** | GitLab policy | **yes (cleanup schedules)** | history in DB |
| Untrusted-code isolation | container | container | container | container (EE) | container (activity) |
| New ops on cluster | **none** | one controller | runner fleet | controller cluster (+license) | server + DB |
| Contract fit (FLPATH-5051) | **best** | good | weak | weak-medium (playbook indirection) | good if wrapped |

Read of the survey (not a decision): the strongest candidates are a thin
controller over plain Jobs (full state control, zero platform additions —
the §9 evidence says the Kube-native primitives were never the problem,
the wrapper was) and Argo Workflows (proven engine with retention that
does not need a spike to configure). Tekton's remaining edges are
ecosystem (Chains signing, Results API) and already-deployed status.

## 5. Option C — hybrid

A thin ATG-side intake/reconciliation controller launches and monitors
provider runs; the provider owns stage execution mechanics. (Mirrors the
FLPATH-5018 candidate shape: thin controller + Tekton `PipelineRun`s —
this spike's proposal instantiates it with Jobs as the primitive.)

- Which responsibilities stay with the service, which move to the
  provider, and where exactly the boundary sits: **the boundary is the
  Job (or Workflow) object**. ATG owns intake, the run journal, CAS,
  stale-input checks, retry/cancellation decisions, evidence recording,
  and reconciliation; the provider owns nothing but executing one
  submitted unit of work to completion. Row-by-row in §6.
- Supporting components required: the ATG controller + Job launcher;
  a token-validated intake receiver (~90 lines, §9.13); Argo Workflows
  only where a stage is genuinely a multi-step DAG (installed and
  tuned on the reference cluster, §9.11/§9.13).
- Trade-offs, limitations, evidence: keeps Option A's state story
  (contract-mandated anyway) while reusing the platform's scheduling
  and pod lifecycle. The residual risk is provider-side drift, which
  the controller must verify rather than trust (§9.11 stuck-Running
  case) — i.e. the reconcile loop is not optional.

## 6. Comparison matrix and Tekton verdict

Filled from the §9 evidence (waves 1–5 and the §9.13 functional ports);
every cell cites its backing section. "Jobs" below means plain
`batch/v1 Jobs` as the execution primitive.

| Concern (§2) | A: service-owned (Jobs) | B: provider-owned (Tekton/Argo/AWX) | C: hybrid (ATG controller + Jobs; Argo for DAGs) |
|---|---|---|---|
| Run/stage state | **ATG owns the journal; CAS enforced where state lives; no translation** (§9.11: Jobs have no state of their own) | provider state must be translated into ATG events; provider state can be wrong (§9.11: 3 Argo workflows stuck Running forever) | **same as A** — controller verifies terminal state itself, never trusts provider phase |
| Artifact handoffs | object store + digests recorded by ATG workers | engine artifact plumbing (Argo artifacts, Tekton workspaces) | object store for artifacts; Jobs receive input refs, not engine-managed workspaces |
| Retries | ATG decides retry vs. `retry_requested` vs. terminal; idempotency from contract (§1) | engine retry semantics mask agent failure (§9.4 exit-code masking) | **ATG owns retry decisions**; Job `backoffLimit: 0` — the engine never retries on its own |
| Cancellation | delete the Job; observable as a run event | engine cancellation paths vary; Tekton timeout cancels finally-tasks (§9 known edges) | delete the Job; ATG records the terminal event |
| Stale-input detection | ATG compares input digests at execution admission | not offered by any measured engine | **ATG-owned** at intake and before each stage |
| Reconciliation | ATG controller compares desired vs. actual Jobs — small, testable surface | engines reconcile their own objects, not ATG truth (§9.11 stuck-Running gap) | **ATG-owned**; Argo used only where its DAG value justifies the phase-verification burden |
| Cleanup | `ttlSecondsAfterFinished` per Job (§9.11 correction: built-in) | Tekton needs a correctly-configured pruner (§9.2/§9.9 misconfig gap); Argo needs opt-in `podGC` (verified §9.11); AWX built-in (§9.12) | TTL on Jobs; `ttlStrategy`+`podGC` if Argo is used |
| Retention | TTL + ATG journal is the record | Tekton Results exists but must be wired to policy (§9.2.1) | **ATG journal is the retention layer**; engine objects are ephemeral |
| Credentials | injected into the worker pod by ATG; one mechanism, one place | per-task/per-template plumbing, inconsistent across tasks (§9.4, §9.13) | single ATG injection mechanism (the §9.13 ports show the per-engine cost of alternatives) |
| Workspace isolation | one Job per worker; k8s namespace + SCC isolation; no shared PVC between base/candidate | engine workspaces often shared-PVC based (§9.13 ports) | per-run ephemeral workspace; no cross-run volume sharing |
| Resource limits | set on the Job spec by ATG from contract limits | engine-level or omitted (§9.2: request-saturation incident) | **ATG sets requests/limits explicitly** — the §9.2 incident showed omitted requests are the failure mode |

Cross-cutting criteria (§2 footer), recorded per option:

| Cross-cutting | A: Jobs | B: provider-owned | C: hybrid (proposed) |
|---|---|---|---|
| Operational effort | lowest (nothing to install; TTL built in) | highest (installs, tuning, retention config; §9.11 Argo needed parallelism + QPS diagnosis; §9.12 AWX needed image build) | low (controller is ATG's own code; Argo optional and pre-tuned) |
| Local-kind development effort | trivial (Jobs are core k8s) | engine-specific (port-forward + CRDs per engine) | trivial for the Jobs path; Argo testable via the §9.13 template |
| Observability | worker logs + ATG events; no hidden state | engine UI/APIs useful, but trigger layer opaque (§9.3: silent CEL failures; no payload visibility) | ATG events are the audit surface; receiver logs are plain HTTP |
| Blast radius when owner fails | a failed ATG controller stalls new runs; in-flight Jobs run to completion and are reconciled on restart | engine-controller failure stalls ALL runs platform-wide (§9.11 rate-limiter collapse; §9.2 request saturation) | same as A; an Argo failure affects only DAG stages, and ATG still holds truth |

**Tekton verdict (required by acceptance criteria): OPTIONAL — not
selected for the ATG service MVP; retained for the SSC demo.** Reasoning:
Tekton executed the full demo faithfully and its stock controller was the
most resilient under burst (1,000 concurrent runs, §9.10), but it carries
the heaviest per-run control-plane cost measured (0.24–0.6 MB and ~250
raft writes per trivial run vs ~15 KB / ~34 writes for Jobs, §9.8–§9.11),
its trigger layer has a silent-failure mode (CEL, §9.3), its task-content
failure modes consumed most of the deployment effort (§9.4), and its
state must still be translated into ATG run events. The SSC demo keeps
Tekton (already deployed, Chains signing, Results installed); the ATG
service does not adopt it.

**Recommendation (proposed, pending §7 review): Option C — hybrid, with
plain Kubernetes Jobs as the execution primitive.** A thin ATG
intake/reconciliation controller owns the run journal, enforces
`expected_revision` CAS, performs stale-input checks, decides retries and
cancellation, and launches `batch/v1 Jobs` (backoffLimit 0,
`ttlSecondsAfterFinished`, explicit resource requests) for stage
execution. Intake is the ATG API (or the ~90-line receiver pattern
validated in §9.13: token-validated, plain-HTTP, no CEL). Argo Workflows
is the sanctioned optional engine for genuinely multi-step DAG
execution — proven by the §9.13 functional port — with the documented
caveats: parallelism must be sized to node capacity (§9.11), per-step
pods are 2–3 containers, and ATG must verify terminal state itself
rather than trust Workflow phase. AWX is not recommended for the
Execute stage (playbook/EE indirection, §9.12–§9.13) though its trigger
and retention story is the cleanest measured. Implementation follow-up
for TG-6 (FLPATH-5048): build the controller and Job launcher against
the existing contracts — no contract changes are required by this
recommendation.

## 7. Review and decision record

- Reviewed by: **PROPOSED — not yet reviewed**
- Date: 2026-11-25 (proposal)
- Outcome: **draft** — §6 verdict and recommendation proposed from the
  §9 evidence (field deployment, five load waves, two functional ports,
  three interim conclusions corrected by measurement). Requires review
  per this section before TG-6 (FLPATH-5048) proceeds on it.

## 8. Reproduction and evidence

Per experiments/README.md and the ticket's evidence requirements, record for
every experiment backing a cell in §3–§5:

| Item | Value |
|---|---|
| Source revision (repo commit) | this repository, branch `tg-s2-execution-ownership`, commits `b6ee72d..02f95d6` (evidence appendices §9.8–§9.13 and this proposal); demo source `project-lightpath/ssc-demo@79cd122` (main) with live overrides documented in §9.7 |
| Candidate versions | OpenShift 4.20.12 / k8s 1.33 / etcd 3.5.24; OpenShift Pipelines 1.24.3 (Tekton + Triggers + Chains + Results API); Argo Workflows v4.1.6 (namespace-install); AWX 24.6.1 via awx-operator 2.19.1; plain `batch/v1` Jobs (k8s core) |
| Configuration and manifests | §9.7 (environment identities), §9.8/§9.9 (load fixtures + pruner settings), §9.11 (Argo install: server-side CRD apply, RBAC, parallelism=25; Jobs fixture), §9.12 (AWX CR with minimal requests, CA wiring), §9.13 (WorkflowTemplate `atg-generate-tests`, receiver, EE Dockerfile, playbook branch `awx-spike-2`) |
| Local reproduction command | measurement: `etcdctl endpoint status --cluster -w json` before/during/after waves; submission loops with `oc create -f -` (fixtures above) or `curl` to the webhook receivers; object sizes via `oc get <kind> -o json` + serialized length |
| Evidence artifacts produced | GitLab MRs !1–!6 on the demo project (Tekton ×2, Argo ×2, AWX ×1, manual-API ×1); the wave tables in §9.8–§9.12; the comparative tables in §9.11/§9.13 |
| Limitations | single cluster, single observer, demo-scale volumes (~20 real runs; load waves up to 1,500 objects); Argo cost figures come from a degraded-then-recovered run; no kind-based local development was exercised; intermittent `oc`-over-SSH failures required retries throughout (environment artifact, not a finding about any candidate); agent/model variance is a confounder for wall-time comparisons (§9.14) |
| Removal or promotion decision | promoted: the §6 recommendation (Jobs primitive + Argo optional) proposes the §9.13 Argo port's WorkflowTemplate and receiver pattern as TG-6 starting points; all installed candidates (Argo ns `argo`, AWX ns `awx`) retained on the reference cluster for reviewer inspection; the AWX Execute-stage port is retained as a negative result (trigger/retention excellent, model fit poor) |

Contract/decision/environment identities needed to reproduce the result:
the SSC demo cluster on titan90 (kubeconfig
`/home/kni/clusterconfigs/auth/kubeconfig_scc-demo`); the ENMAAS AI
endpoint profile (§9.14); the GitLab project
`development/spring-boot-example-application` with its three live
webhooks (Tekton EventListener, Argo receiver, AWX receiver).

Field evidence gathered so far: §9 (Tekton operational characteristics under
sustained use — etcd load, retention, trigger-layer reliability, task-content
failure modes — from the SSC deployment environment).

### 8.1 Compatibility with FLPATH-5051 (self-assessment)

| Ticket requirement | Status |
|---|---|
| AC1 — *reviewed* matrix comparing service-owned / provider-owned / hybrid | matrix complete (§6, 11 rows + cross-cutting); **"reviewed" is the open item** — §7 records PROPOSED; the ticket cannot close until the §7 review happens |
| AC2 — each option covers the 11 named concerns | met — §3/§4/§5 address every row, §6 matrix carries the comparison |
| AC3 — recommendation names supporting components and follow-up without changing contract semantics | met — §6 names the controller/launcher, intake receiver, and optional Argo engine; states explicitly that no contract changes are required |
| AC4 — Tekton explicitly selected / optional / rejected for the MVP | met — §6 records OPTIONAL (not selected for the ATG service MVP; retained for the SSC demo) with reasoning |
| Coordinate with FLPATH-5018 / FLPATH-5017 | referenced and coordinated in content (§1, §4's FLPATH-5030 trigger analysis); cross-team sign-off is process, not document |
| Record source/artifact/contract/decision/environment identities | met for source/artifact/decision/environment (§8 table); **contract identity added below** |
| Test independently with mocks/fakes where the boundary is meaningful; validate real platform behavior separately | see the test-independence note below |
| Do not treat passing commands / model responses as evidence beyond the acceptance relationship | see the evidence-scope note below |

**Contract identity:** this spike evaluates the responsibility split
against `contracts/v1/` as of repository commit `b6ee72d` (branch
`tg-s2-execution-ownership`, parent of the evidence commits) — run-state,
run-event, and execution schemas unchanged by any commit in this spike.

**Test-independence note (ticket Development and Test Notes):** the
ticket asks for contract-driven mocks/simulators/fakes at meaningful
boundaries *and* separate real-platform validation. This spike's evidence
is real-platform validation (five load waves, two functional ports, live
webhooks) — the stronger half. Boundary-level mock/fake tests were not
built because the boundary under evaluation is the *responsibility split
itself*, which a mock of an engine cannot evidence; the split is instead
evidenced by porting the same contract-shaped flow across engines. The
mock/fake boundary tests belong to TG-6 (FLPATH-5048), where the ATG
controller's Job-launching boundary can be tested with deterministic Job
fakes; this is recorded as deferred, not omitted.

**Evidence-scope note:** the functional ports' outputs (MRs !1–!6 with
AI-generated tests) are evidence of *mechanism* — portability,
triggering, credential and CA plumbing, wall time — not of
generated-test quality or model correctness. No claim in §6 rests on the
content of the generated tests. Model-selection findings are recorded
separately as execution-design inputs (§9.14).

## 9. Appendix — field evidence: Tekton operational characteristics under sustained use (SSC deployment)

> **Status: field observations, not a decision.** Evidence gathered while
> deploying and operating the SSC demo's Tekton layer end-to-end (analysis,
> remediation, and test-generation flows driven by GitLab webhooks). It feeds
> §4 (Option B), the cross-cutting rows in §2 (operational effort, blast
> radius), and the retention/cleanup rows. It does not by itself select or
> reject Tekton.

### 9.1 Environment

- OpenShift 4.20.12 (Kubernetes 1.33), 3 masters + 3 workers, etcd 3.5.24,
  ~5 days of continuous operation, ~20 PipelineRuns (4–11 TaskRuns each)
  across agentic analysis / remediation / test-generation pipelines.
- OpenShift Pipelines operator v1.24.3 (Tekton Pipelines + Triggers +
  Chains), Tekton Results API deployed, Argo CD (separate instance) watching
  the pipeline namespace.
- Agent-driven runs: each pipeline includes an LLM step (aider /
  OpenAI-compatible SDK) with per-invocation timeouts (15–21 min) and
  retry/verify loops inside Task scripts.

### 9.2 etcd load under sustained use (measured + known mechanisms)

Measured after ~5 days: etcd DB 153–221 MB per member (quota 8 GB), raft
index ~9.6 M, 37 TaskRuns, 39 pods, 8 orphaned PVCs, ~1.4 k events
cluster-wide. Healthy — but the load profile that scales badly is already
visible, through four mechanisms:

1. **Object accumulation.** Every run creates a PipelineRun + 4–11 TaskRuns
   + pods + events (+ one PVC per run with `volumeClaimTemplate` workspaces).
   The deployment's pruner (TektonConfig) was enabled for `pipelinerun` only
   (`keep: 100`, daily) — **TaskRuns are not pruned by default** and
   accumulate ~5–10× faster than runs; workspace PVCs are not pruned at all.
   Sustained CI volume turns this into tens of thousands of CRs, growing db
   size toward the 8 GB default quota and MVCC revision history before
   compaction.
2. **Status-update write amplification.** TaskRun status is rewritten on
   every step transition. Where `embedded-status` is `full`, the parent
   PipelineRun additionally embeds all child TaskRun statuses, so each child
   update rewrites the (much larger) parent object too — the commonly
   reported etcd/API-server load source from Tekton at scale. **Correction
   after measurement (§9.8):** OpenShift Pipelines 1.24 defaults to the
   `minimal` behavior here (PipelineRun status carries `childReferences`
   only, no embedded TaskRun statuses), so this mechanism does NOT apply to
   this deployment; the measured amplification comes from events, pods, and
   CR churn instead (§9.8).
3. **Tekton Chains annotation bloat.** Chains stores signed
   provenance/attestations as TaskRun annotations (tens of KB, base64, per
   run). Annotations live in the object body, so every such write is a full
   write of a large etcd key, and the bloat persists until the TaskRun is
   pruned.
4. **Watch fan-out.** Every status churn notifies every watcher of the CRs —
   in this deployment both the Tekton controller and an Argo CD instance
   watching the namespace, doubling informer traffic per update.

Mitigations observed/available: pruner covering `taskrun` as well as
`pipelinerun`; `embedded-status: minimal`; workspace PVC cleanup (cron or
template change); Tekton Results already deployed to offload run history to
its own postgres, enabling aggressive in-etcd pruning; periodic `etcdctl
defrag` once db size passes ~0.5–1 GB.

### 9.3 Trigger-layer reliability (webhook → PipelineRun)

Failures in this layer are **silent**: a CEL interceptor filter that fails to
compile (observed: `(\s|$)` — a single `\s` is an invalid CEL string escape)
matches nothing, the EventListener still logs only `triggers.started` and
returns 202 to the SCM, and no error surfaces anywhere (not in listener
logs, not in the SCM's webhook view). Diagnosis required replaying a
synthesized payload against the EventListener route; there is no built-in
way to inspect the payload a listener actually received. Implication for
Option B/C: trigger/filter definitions need compile-time validation and a
dead-letter/observability path, or intake must bypass the interceptor layer.

### 9.4 Task-content failure modes relevant to provider-owned execution

Observed in the SSC tasks (all "runtime" failures of pipeline *content*,
not of Tekton itself):

- **Exit-code semantics can mask failure**: the agent task deliberately
  tolerates non-zero agent exits and reports Succeeded while having produced
  nothing ("Build file changes: 0"); the real error surfaced only
  downstream. Any provider-owned option needs the provider→ATG state
  translation to validate work products, not just exit codes.
- **Per-task, inconsistent TLS/credential plumbing** (some tasks mount an
  optional CA ConfigMap, others copy a bundle and run `update-ca-trust`,
  others need explicit `GIT_SSL_CAINFO`-style env; SDK-based steps ignore
  `SSL_CERT_FILE` entirely). The operator's cluster-CA injection into pods
  is not uniformly consumed by images/tools.
- **Bugs in embedded Task scripts surface only mid-run** (a bash heredoc
  syntax error detonated after ~10 minutes of LLM work, after the branch was
  already pushed). No linting exists between Task authoring and execution.
- **Hardcoded timeouts in task scripts** (not params) required Task-body
  patches to raise — and live patches of Tasks/Pipelines fight Argo CD
  `selfHeal` unless `ignoreDifferences` is maintained per resource (a
  recurring operational cost: array patches on `ignoreDifferences` replace,
  not append).
- **Debugging ergonomics**: `tkn` may be absent (runbook commands stop
  working; fallback is raw PipelineRun YAML); TaskRun logs require resolving
  pod + container names (`step-clone` vs taskrun `...-clone-repository`);
  script errors reference `/tekton/scripts/script-N` line numbers that must
  be re-mapped to the Task YAML.

### 9.5 What worked well (for balance)

Pipeline execution itself was dependable once inputs were correct: repeated
end-to-end runs of 11-task analysis, remediation (agent → verify → commit →
push → MR), and test-generation flows; task results/params plumbing through
TriggerTemplates; in-task retry/backoff (model retries) and Argo's retry on
the Tekton CRD install race. TaskRun/PipelineRun status and the Results API
provide usable audit surfaces.

### 9.6 Mapping to §2 concerns

| §2 concern | Evidence from this appendix |
|---|---|
| 7 Cleanup | PVCs and TaskRuns accumulate without explicit pruner coverage (§9.2.1) |
| 8 Retention | Chains annotations bloat retained objects; Results offload exists but must be wired to policy (§9.2.3) |
| Cross-cutting: operational effort | Live patching vs. selfHeal; trigger-layer silent failures; per-task TLS/credential plumbing (§9.3–§9.4) |
| Cross-cutting: blast radius | etcd pressure is cluster-global, not namespace-local: unpruned CR growth and status write amplification affect the shared control plane (§9.2) |
| Cross-cutting: observability | No payload visibility at the trigger layer; log targeting is pod/container-name-based (§9.3, §9.4) |

### 9.7 Reproduction (environment identities)

- Cluster: `scc-demo` on titan90 (OpenShift 4.20.12), kubeconfig
  `/home/kni/clusterconfigs/auth/kubeconfig_scc-demo`.
- Tekton layer: OpenShift Pipelines operator v1.24.3 (Pipelines, Triggers,
  Chains, Results API), namespace `tssc-app-ci`, Argo CD Applications
  `ssc-tekton-*` in `platform-gitops`.
- Measurement commands: `oc -n openshift-etcd exec etcd-<master>-0 -c etcd --
  etcdctl endpoint status -w table --cluster`; `oc -n tssc-app-ci get
  pipelinerun|taskrun|pvc --no-headers | wc -l`; pruner config via
  `oc -n openshift-operators get tektonconfig config -o jsonpath='{.spec.pruner}'`.
- Limitations: demo-scale volume (~20 runs over 5 days), not CI-fleet
  volume; single cluster, single observer; etcd numbers are point-in-time,
  not a time series. The load-growth conclusions rest on the identified
  mechanisms plus the measured accumulation trend, not on observed etcd
  saturation.

### 9.8 Load-test measurements (2026-11-23)

Controlled load test on the same environment: 101 no-op PipelineRuns (3
sequential `sleep` tasks each, no workspace/PVC/AI), submitted at ~3/second;
all completed in ~8 minutes. Measurements via `etcdctl endpoint status` and
object listing:

| Metric | Baseline | During load (peak) | After (steady state) |
|---|---|---|---|
| etcd db size (leader) | 154.7 MB | 216.7 MB (climbing) | **219.6 MB — does not shrink** |
| Raft write rate | idle | ~74 writes/s sustained | idle |
| Total raft writes | — | +25.5 k for 101 runs (~250 per run) | — |
| PipelineRuns / TaskRuns | 8 / 37 | — | +101 / +303 |
| Pods | 39 | — | **336 completed pods lingering** |
| Namespace events | ~few hundred | — | 6.4 k (~63 per run) |
| Avg object size | — | — | PR 2.4 KB, TR 2.8 KB |

Findings:

1. **~0.6 MB sticky etcd growth per trivial run.** db size rose 64 MB and
   stayed there after load ended and compaction ran — etcd backend size is a
   high-water mark that only `defrag` reclaims. Sustained CI volume
   ratchets the file upward monotonically (extrapolated ~600 MB/day at
   1,000 runs/day, against the 8 GB default quota).
2. **~250 raft writes per no-op run** — pure orchestration overhead (CR
   creation, status transitions, events, leases), before any real workload
   work.
3. **Completed pods are the biggest retention gap.** 336 completed pods
   (full pod specs, no requests) linger in etcd/API-server memory; nothing
   deletes them until their TaskRun is deleted, and the deployment's pruner
   covers `pipelinerun` only. Pods, not CRs, dominate the lingering
   footprint.
4. **~63 events per run** with 1 h TTL — transient but a steady write-churn
   contributor while runs are flowing.
5. **`embedded-status` is effectively `minimal`** in OpenShift Pipelines
   1.24 (PipelineRun status contains `childReferences` only) — see the
   correction in §9.2.2.

Reproduction: task/pipeline `atg-load-noop` (label
`app.kubernetes.io/part-of=atg-load-test`) in `tssc-app-ci`; submit
PipelineRuns with `generateName: atg-load-noop-`; measure with
`etcdctl endpoint status --cluster -w json` before/during/after.

### 9.9 Wave 2 — 500 runs with retention configured and automatic defrag observed

Follow-up on §9.8 (same environment). Before the wave: wave-1 objects fully
deleted (PR/TR/pods back to pre-test counts) — db did **not** shrink from
deletion (222.6 MB); a manual `etcdctl defrag` reclaimed it to 145.7 MB.
Then `taskrun` was added to the TektonConfig pruner (`keep: 100`, schedule
temporarily `*/5 * * * *`), and 500 no-op runs were submitted.

| t | db (leader) | PR | TR | pods |
|---|---|---|---|---|
| 0 (submit) | 145.7 MB | — | — | — |
| +5 min | 287.6 MB | 500 | 766 | 748 |
| +10 min | 346.2 MB | 500 | 1244 | 1189 |
| +15 min | 380.1 MB | 496 | 1290 | 1327 |
| +20 min | 381.0 MB | 445 | **409** | 448 |
| +25 min | 382.9 MB | 408 | 306 | 323 |
| +30 min | **193.4 MB** | 311 | 214 | 216 |
| +35 min | 202.5 MB | 213 | 168 | 170 |
| steady state | 202.5 MB | **100** | **85** | **87** |

Findings:

1. **Retention works once `taskrun` is covered.** The pruner's sawtooth is
   clearly visible (TR 1290 → 409 → … → 85); deleting a TaskRun garbage-
   collects its completed pod via ownerReference, so the pod footprint
   tracks TaskRuns down automatically. Wave 1 (pruner covering
   `pipelinerun` only) left 303 TaskRuns + 336 completed pods lingering
   indefinitely; wave 2 converges to ~100/85/87.
2. **The pruner cannot keep up during sustained submission** (~3 runs/s):
   objects still peaked at ~1.3 k TaskRuns / ~1.3 k pods before the first
   effective cycle. Pruner cadence must be sized to submission rate, or the
   peak footprint (and the etcd high-water mark it drives) still spikes.
3. **OpenShift's etcd operator defragments automatically.** At the wave-2
   peak the db dropped 383 → 193 MB with no manual action; the etcd member
   log records `starting defragment` via the maintenance API at 14:39.
   This qualifies §9.8.1: the high-water ratchet is real between defrags,
   but on OpenShift the operator reclaims it without operator intervention
   (defrag events are visible in the etcd member log, not the operator's).
4. **~0.47 MB db growth per run** at the 500-run scale (145.7 → ~383 peak),
   consistent with wave 1's ~0.6 MB/run.
5. Retention side effect worth knowing: an aggressive pruner also deletes
   *historical* demo runs (the 8 pre-test PipelineRuns were swept; run
   outputs — MRs, issues, images — live outside Tekton and were unaffected).
   If run history matters, Tekton Results must be the retention layer and
   in-etcd pruning can stay aggressive.

Reproduction: identical to §9.8, with TektonConfig
`spec.pruner.resources: ["pipelinerun","taskrun"]` and a shortened schedule.
All load-test objects and the `atg-load-noop` task/pipeline were removed
afterwards; pruner restored to `0 8 * * *` with taskrun coverage kept.

### 9.10 Wave 3 — 1,000 runs without active pruning (daily schedule)

Same fixtures and submission rate (~2.6 runs/s; 1,000 submitted over
6.5 min — `oc create` round-trips slow under load). Pruner left at the
daily `0 8 * * *` schedule, so this wave measures pure accumulation.

| t | db (leader) | PR | TR | pods |
|---|---|---|---|---|
| 0 (baseline) | 205.9 MB | 0 | 0 | 2 |
| +10 min | 318.5 MB | 1000 | 919 | 862 |
| +20 min | 368.6 MB | 1000 | 2063 | 1718 |
| +40 min (drained) | 444.0 MB | 1000 | 3000 | 3000 |
| +60 min (idle) | 447.3 MB | 1000 | 3000 | 3000 |
| +70 min | 459.7 MB | 1000 | 3000 | 3000 |
| +75 min | **598.0 MB** | 1000 | 3000 | 3000 |
| +80 min | 612.2 MB | 1000 | 3000 | 3000 |
| +85 min | **290.5 MB** | 1000 | 3000 | 3000 |

998/1000 runs Succeeded (2 transient failures, 0.2%). Findings:

1. **Per-run transient db growth without pruning is ~0.24 MB** (205.9 →
   444 MB for 1,000 runs) — *lower* than the ~0.5 MB/run of waves 1–2.
   With no pruning during load, each object is written fewer times (no
   delete/GC churn), so aggressive pruning during a load burst actually
   *increases* peak write pressure while bounding the retained footprint.
2. **Everything lingers without pruning**: 3,000 TaskRuns + 3,000
   completed pods sit in etcd/API-server memory indefinitely (daily
   pruner would eventually cap PipelineRuns at 100, but only at 08:00).
3. **A second unprompted auto-defrag.** db crept to ~460 MB while fully
   idle post-completion, jumped to 612 MB (bbolt page churn / scheduled
   compaction window), then dropped to 290.5 MB — the etcd member log
   shows one `starting defragment` in the window. Retained footprint of
   the full 1,000-run wave after defrag: **~85 MB (~0.085 MB/run)** —
   the difference between transient revision history and live objects.
4. Peak db 612 MB was ~3x baseline but nowhere near the 8 GB quota;
   extrapolated, a no-pruning CI day of ~10k small runs would reach
   ~2.5 GB steady — uncomfortable but survivable; the pod/CR API-server
   memory footprint (13k objects) is the sharper constraint.

Reproduction: identical to §9.8 with the pruner on its daily schedule.
Artifacts removed afterwards (see §9.9 note on historical-run sweeping —
this cleanup again deleted all load-test objects).

### 9.11 Wave 4 — plain Jobs and Argo Workflows (comparative)

Two further waves on the same environment to compare the §4.1 candidates
against the Tekton baselines (§9.8–§9.10).

**Jobs wave: 1,499 `batch/v1 Jobs`** (one sleep-3 pod each — structurally
equivalent to the Tekton 500-run wave's 1,500 TaskRun/pod work units),
submitted at the same rate, no TTL set:

| Metric | Tekton (per work unit) | Jobs (per work unit) |
|---|---|---|
| etcd writes | ~83/pod | **~34/pod** (~2.4x fewer) |
| db growth | ~80–160 KB/pod | **~15 KB/pod** (~6–10x less) |
| Drain time (equivalent work) | ~35 min | **~12 min** |

Transient db growth for the whole 1,499-Job wave was +22.8 MB; a further
automatic etcd defrag then took the db *below* the pre-wave baseline. This
quantifies the "wrapper tax": Tekton's CR orchestration costs roughly 2–3x
the etcd writes and an order of magnitude more db bytes per unit of work
than plain Jobs. Correction applied to the §4.1 table: Jobs *do* have
built-in retention via the TTL controller (`ttlSecondsAfterCompletion`),
opt-in per Job.

**Argo Workflows v4.1.6** (namespace install; CRDs required server-side
apply — client-side apply exceeds the 256 KB annotation limit). A 500-work
wave (same 3-sequential-step shape) hit three walls in sequence:

1. **Controller rate-limiter collapse** on stock settings: the default
   kubeclient QPS starved (`client rate limiter Wait returned an error`),
   workflows flipping to Error. **Correction (post-hoc):** the attempted
   remedy of `--kubeclient-qps/--kubeclient-burst` flags is INVALID on
   v4.1.6 — the flags do not exist, and adding them makes the binary print
   usage and exit (the deployment then crashloops behind the still-running
   old ReplicaSet, which masks the failure). What actually recovered
   throughput was lowering controller `parallelism` to 25 via the config
   map, which the running controller hot-reloads. The observation stands —
   Tekton's controller absorbed 1,000 concurrent runs on default operator
   settings while stock Argo collapsed at 500 — but the fix is parallelism
   capping, not client QPS flags (which may not exist in this release at
   all).
2. **API-server timeouts** under churn (`oc get pods` timing out).
3. **Node runtime saturation**: `CreateContainerError: context deadline
   exceeded` from kubelet — Argo pods carry 2–3 containers per step
   (init + wait sidecar + main) vs Tekton's 1, and the parallelism=100
   create-burst overwhelmed the container runtime. Lowered to
   parallelism=25, after which the controller drained ~37 workflows/min.

Outcome: 479/491 Succeeded (97.6%), 9 Failed, **3 stuck in Running
forever** — pods that died in the saturation window were never reconciled
by the controller (maps to §2 row 6, reconciliation: someone must own
re-submission). Avg workflow CR size 4.8 KB (vs Tekton's PR 2.4 KB + 3 x
TR 2.8 KB — fewer but bigger objects). db growth ~0.47 MB/workflow,
comparable to Tekton per-run in this (degraded, retry-laden) run; the
clean-throughput period suggests lower steady-state cost. 1,457 pods
lingered with no TTL set.

**Built-in retention verified**: a 20-workflow batch with
`ttlStrategy.secondsAfterCompletion: 120` and `podGC.deleteDelayDuration:
60s` — every workflow and pod vanished within ~2–4 minutes of completion,
no external pruner. The §4.1 retention claim holds as written.

| | Tekton | Jobs+controller | Argo Workflows |
|---|---|---|---|
| Stock-config burst survival (500) | yes | n/a (no controller) | **no — needs QPS + parallelism tuning** |
| etcd writes / work unit | ~83/pod | **~34/pod** | not cleanly measurable (degraded run) |
| db growth / run | 0.24–0.6 MB | **~0.015 MB** (per pod) | ~0.47 MB (degraded) |
| Stuck runs without reconciliation | no (observed) | n/a | **yes — 3/491 stuck Running** |
| Retention | pruner (misconfigurable, §9.2) | TTL, opt-in per Job | **ttlStrategy + podGC, verified** |
| Per-step pod overhead | 1 container | 1 container | **2–3 containers** |

All wave artifacts removed; the Argo Workflows installation (tuned
controller, `atg-load-wf` RBAC) was left in namespace `argo` for further
spike work.

### 9.12 Wave 5 — AWX (Ansible) controller on the same cluster

AWX 24.6.1 via awx-operator 2.19.1 (note: 2.19.1, mid-2024, is the newest
operator release — the release cadence has slowed), installed in namespace
`awx` with minimal resource requests on every component.

**Install experience (OpenShift-specific friction, all resolved):**
- The operator's kube-rbac-proxy sidecar pulls from gcr.io, which the
  cluster egress policy blocks — the sidecar must be removed (careful:
  it is container index 0, not 1, in the rendered manifest).
- CRD fields such as `extra_volumes`, `task_extra_env`,
  `ee_extra_volume_mounts` are **YAML-in-string** (block scalars), not
  arrays, in this operator version.
- The by-now-familiar router-CA trust gap hit project git sync; the CA
  must be mounted and `GIT_SSL_CAINFO` set in **both** the task and the
  EE containers (`task_extra_env` and `ee_extra_env`) — project sync runs
  in the EE.
- Webhook authentication is the `X-Gitlab-Token` header (compared against
  the template's webhook key), not a query parameter — a `?key=` attempt
  is an anonymous 403.
- A project-scoped GitLab bot token cannot create new repositories; the
  test playbook was committed to a dedicated branch of the existing app
  repository.

**Load wave: 100 jobs fired through the native GitLab webhook** (plus the
1 smoke-test job; playbook = one sleep-3 task, `allow_simultaneous` on):

| Metric | Result |
|---|---|
| Jobs | **101/101 successful** |
| Wall time | ~2.5 min for all 100 (high concurrency; ~62 s per job incl. EE startup) |
| etcd db growth | **0 MB (236.9 MB flat)** |
| EE pods | created per job (`automation-job-N`), **auto-deleted after completion** |
| Job records | in AWX postgres, not etcd |
| Retention | **built-in weekly cleanup schedules**, zero configuration |

Comparison with the earlier waves: Tekton costs 0.24–0.6 MB and ~250 etcd
writes per run and lingers until pruned; plain Jobs cost ~15 KB/pod and
linger; Argo cost ~0.5 MB/run in a degraded run and lingers without
opt-in TTL/podGC. AWX's per-run control-plane cost in etcd measured
**zero** (job state in its own database; EE pods transient and
self-cleaning). The costs move instead to: a standing controller stack
(web + task + redis + postgres + operator ≈ 6 pods), ~62 s per trivial
job (EE startup dominates vs ~12–35 min-equivalent drain times being
*worse* only in aggregate), and the playbook/EE indirection layer
documented in §4.1.

Caveats for the verdict: the AWX job model (playbook runs against an
inventory) does not map to "execute untrusted generated code and capture
structured evidence" without the same wrapper-translation cost that hurt
Tekton; reconciliation of failed webhooks and jobs is AWX-internal (not
observable in Kubernetes state); and the operator's slowed release
cadence is itself a platform risk. What the wave does establish: the
trigger layer is native and reliable (no CEL equivalent), the retention
story is zero-config, and the control-plane footprint is the smallest of
all candidates measured.

Artifacts: AWX instance retained in namespace `awx` (admin credentials in
secret `awx-admin-password`); job template `atg-load-noop` (id 9) with its
GitLab webhook; playbook on branch `awx-spike` of the app repository.

### 9.13 Functional ports — the /generate-tests flow on Argo Workflows and AWX

The waves in §9.8–§9.12 measured platform behavior with no-op workloads.
This section records **functional ports** of the demo's real
`/generate-tests` flow (clone the GitLab repo through the self-signed-CA
intranet → `mvn package` via Artifactory → aider agent generates JUnit
tests → `mvn package` verify → push branch → open MR), wired into the
**real GitLab webhook** so the UX matches the Tekton original: a comment
on an issue.

**Argo Workflows port** (v4.1.6, namespace `argo`):
- `WorkflowTemplate atg-generate-tests`: five step templates (clone /
  mvn / generate / verify / push-mr), all on the same
  `ai-agent-maven-aider` image as Tekton; secrets and ConfigMaps copied
  from `tssc-app-ci` (maven-settings, scm-clone-basic-auth,
  ai-agent-config, ai-agent-secret, agent-skills CM, trusted-ca); RWX
  PVC workspace (steps are separate pods).
- Trigger: a ~90-line stdlib-Python webhook receiver (Deployment +
  Route + minimal RBAC: create workflows only) registered as a second
  GitLab project webhook; it validates `X-Gitlab-Token`, filters on the
  exact `/generate-tests-argo` note, and submits a Workflow via the
  service-account token. No CEL anywhere; failures are plain HTTP codes
  and receiver logs.
- Result: end-to-end **Succeeded in 4m51s** (manual) and ~15 min
  (webhook-driven), producing MR !4 / MR !5 with AI-generated test
  classes (3 files, ~300 lines).

**AWX port** (24.6.1, namespace `awx`):
- Custom execution environment `quay.../tssc/awx-ee-aider:v2` — awx-ee
  base + java-17/maven/aider-chat + the cluster router CA **baked into
  the image** (EE pods cannot mount ConfigMaps; `update-ca-trust` in the
  build). Built with a one-off buildah pod, pushed to the demo Quay,
  registered in AWX with a Container Registry credential.
- Credentials via a custom AWX credential type with **env injectors**
  (SCM/AI/Artifactory values injected as environment variables into the
  job). Two AWX-specific traps found: multiline env injection silently
  delivers empty values (the maven settings.xml had to be generated in
  the playbook from single-line user/password fields instead), and a
  credential type's injectors cannot be patched while credentials of
  that type exist (delete credential → patch type → recreate).
- Playbook `atg-generate.yml` on branch `awx-spike-2` (with the agent
  skill committed alongside): the **first playbook task is the command
  filter** (`meta: end_host` unless the note is exactly
  `/generate-tests-awx`) — trigger filtering moves from the interceptor
  layer into the job itself.
- Trigger: AWX's native GitLab webhook receiver (auth via
  `X-Gitlab-Token` header), registered as a third GitLab project
  webhook. Zero custom intake code.
- Result: end-to-end **successful in ~3.5 min**, producing MR !6 with
  AI-generated test classes (2 files, ~210 lines).

**Comparative observations (functional, not just platform):**

| | Tekton (original) | Argo Workflows port | AWX port |
|---|---|---|---|
| Trigger layer | CEL interceptor (silent-failure mode, §9.3) | custom receiver (~90 lines, plain HTTP errors) | **native receiver; filter lives in the playbook** |
| Credential/CA plumbing | per-task mounts + env, inconsistent (§9.4) | per-template volume mounts (declared once at spec level) | **credential-type env injection; CA baked into EE image** |
| Steps run in | one pod per task, shared PVC | one pod per step, shared PVC | **one EE pod for the whole job** |
| Agent/tool image | shared with Tekton tasks | same image reused | **custom EE build required** (build+push+registry credential) |
| End-to-end wall time | ~10 min | ~5-15 min | **~3.5 min** |
| Output | MR with tests | MR !4/!5 with tests (plus aider cache files — the port commits them; the Tekton task excludes them) | MR !6 with tests (same wart) |

Both ports reproduce the demo flow faithfully, including the failure
modes that belong to the *content* (aider latency, model choice) rather
than the engine. The porting effort itself is the finding: the Argo
port is mostly re-declaring the same containers/mounts in Workflow
syntax plus a small receiver; the AWX port requires an image build, a
credential-type design, and moves filtering into the playbook —
confirming §4.1's "playbook/EE indirection" cost — while giving the
cleanest trigger story of the three.

Artifacts retained: WorkflowTemplate `atg-generate-tests` and receiver
`atg-receiver` (namespace `argo`); AWX JT `atg-generate-tests-awx`
(id 11), EE `awx-ee-aider`, credential type "ATG Demo Secrets"; GitLab
webhooks 3 (Argo receiver) and 4 (AWX receiver); playbook on branch
`awx-spike-2`.

### 9.14 Agent and model findings relevant to the Execute stage

The Execute stage runs an LLM coding agent (aider) as its worker, so the
agent-layer findings are execution findings even though they are not
engine findings. All observed on the SSC deployment:

- **Model selection is workload-dependent and must be configurable.**
  `rits/zai-org/glm-5-3` completed the small remediation task (single
  pom edit) reliably but never converged on test generation — 15–21
  minutes of chat reflection with zero applied edits, timing out on
  every attempt. Switching the same harness to `gpt-5.6-luna` produced
  passing tests in ~5 minutes. An execution design that hardcodes a
  model (or a single provider) inherits this failure mode.
- **Model identifiers are not portable across client libraries.**
  aider/litellm requires the provider-qualified form (`openai/<id>`)
  when the id contains slashes, while the OpenAI SDK sends the model
  string verbatim and rejects the prefixed form — one configuration
  value cannot serve both consumers. TG-6 should keep a single
  canonical model id in the contract and qualify per-client at the
  adapter boundary.
- **Agent time budgets belong in the execution contract, not the task
  script.** The original pipeline hardcoded `AGENT_TIMEOUT`/budgets in
  a Task body (§9.4); raising them required live patching plus an Argo
  ignore rule. Timeouts, retry counts, and budgets are execution
  policy and should flow from the run/admission parameters.
- **SDK trust stores age independently of the platform.** The
  `ai-python` image's certifi bundle predated the endpoint's 2026
  Let's Encrypt root hierarchy and failed TLS while system-tooling
  verification succeeded (§9.7-era finding); the fix (a CA-bundle
  ConfigMap + `AI_CA_BUNDLE`) is another per-image dependency that a
  single ATG credential/CA injection mechanism (§6) would collapse.
- **Agent artifacts leak into commits.** Both functional ports
  committed aider's `.aider.*` cache/history files because the
  "commit everything" publication step did not exclude them; the
  Tekton task does. Any Execute design must define the worker's
  commit hygiene (excludes, or a dedicated artifact path).

Also recorded for reproducibility: large CRD server-side applies
(Argo install) timed out against etcd while a load wave was running —
control-plane changes and load bursts contend; and intermittent
`oc`-over-SSH failures required retries throughout the measurement
campaign (an environment artifact of the SSH session handling, not a
finding about any candidate, but it explains occasional retries in the
reproduction transcripts).
