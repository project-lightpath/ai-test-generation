# Deployment Composition

Deployment files compose the ATG service with external environments. They do not define ATG domain contracts.

- `development-harness/`: development-hosted test-generation integration guidance.
- `lab/`: tracked deployment configuration for concrete lab environments (for
  example `lab/ocp-edge94`), including Helm values and the execution profile
  loaded into the target cluster.
- `policies/`: environment-neutral generation policies.
- `standalone-atg/`: disposable Kubernetes/OpenShift lab deployment for direct ATG execution and opt-in test generation.

Use GitOps for shared environments. Keep credentials in approved secret references, not source. Record environment-specific workarounds separately from portable service configuration.

## Standalone ATG Lab

The controller manages its own worker Jobs directly (the `kubeengine`
backend): each execution and generation worker is a Kubernetes Job the
controller creates, observes, seals, and reclaims via a TTL. This is the
deployed backend; the `internal/provider/tekton` package is a separate
portability track and is not selected. The TSSC demo's Tekton pipelines
orchestrate the consumer side and call this controller over HTTP.

The `standalone-atg` chart installs the controller Deployment and Service,
namespace-scoped Job/PVC/NetworkPolicy permissions, TokenReview and
SubjectAccessReview permissions, and separate controller/worker service
accounts. An OpenShift Route is optional. It does not install PostgreSQL, S3,
artifact/catalog data, per-attempt Jobs, or storage claims. Those systems and
their lifecycle remain operator-owned; ATG writes its durable run, stage, and
result state to the configured PostgreSQL database and stores immutable
artifacts in the pre-provisioned S3-compatible bucket.

Build a Linux controller image and publish it to a registry accessible by the
cluster. Supply the registry's immutable digest as `image.reference`:

```bash
make -C services/control control-image \
  CONTROL_IMAGE=quay.io/example/atg-control:build \
  CONTROL_ARCH=amd64
```

Provide a lab values file outside source control. It must reference a
PostgreSQL connection Secret (`connection-url` by default, using
`sslmode=verify-full`), an approved catalog
ConfigMap (`catalog.json`, pinned by its SHA-256), a pre-provisioned bucket, a
`ca.crt` ConfigMap for S3 trust, a controller S3 credential Secret with
`AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` (plus optional
`AWS_SESSION_TOKEN`), and digest-pinned verifier, Git-preparation, Maven, and
report-reader images. If PostgreSQL uses a private CA, set
`database.caConfigMap` and include
`sslrootcert=/etc/atg-database-ca/ca.crt` in the connection URL.
The controller S3 identity needs bucket read/write access. The separate
input/preparation worker Secret must have read-only access to approved input
artifacts; Maven and report-reader Jobs do not receive those credentials. Set
`workers.imagePullSecrets` if the worker image registry
requires authentication. The PostgreSQL user must be authorized to apply ATG
migrations at controller startup.

Set `execution.preparationEgressRules` to explicit network-policy destinations
and ports required for the approved source and artifact endpoints. Broad
`0.0.0.0/0` or `::/0` destinations are rejected. Verify that the cluster CNI
enforces NetworkPolicy; rendering or creating policy objects alone does not
prove enforcement. Configure the execution storage class and PVC sizes for
attempt-exclusive workspace/results claims. The chart defaults worker Pods to
the OpenShift `restricted-v2` SCC and disables worker service-account token
mounting.

The install identity needs namespaced controller permissions and cluster-level
permission to create TokenReview/SubjectAccessReview bindings. The chart creates
a namespaced `*-execution-client` Role for direct callers but does not bind it
automatically; create a RoleBinding only for approved API clients. Tokens must
be minted for `authentication.apiAudience`.

Test generation is disabled by default. To exercise the full ATG workflow in the
lab, set `testGeneration.enabled=true` and explicitly set
`testGeneration.allowModelCalls=true`. Supply a ConfigMap with the pinned worker
profile and generation policy, Secrets for the ATG caller and model credential,
attributed caller/requester/reviewer fields, separate digest-pinned generation
and Maven worker images/service accounts, and restricted egress rules for model
and execution workers. The model Secret is mounted only into generation Jobs.
PostgreSQL and S3 remain BYOI dependencies; the chart creates neither. A
profile-bound quality approval file is optional and enables the same approved
differential quality projection as the local path.
When `testGeneration.requestPinnedSource=true` and the target repository is
served over TLS with a private CA, set `testGeneration.sourceCAConfigMap` to a
ConfigMap with a `ca.crt` key: the execution worker mounts it read-only and
points `GIT_SSL_CAINFO` at it. The mount is mandatory once the value is set —
a missing or misnamed ConfigMap leaves worker Pods in `ContainerCreating`
until the mount resolves.
Worker pods are reclaimed automatically: finished Jobs are deleted
(`workers.ttlSeconds` after completion, one hour by default), so test runs
do not accumulate dead pods. Sealed evidence lives in the artifact store,
not in the reclaimed pods.

The lab's `testGeneration.executionCPURequest` and
`testGeneration.generationCPURequest` values affect Kubernetes scheduling
requests only; worker CPU limits remain bound to the selected profile/policy.

For a generation-only demo with no seeded execution fixture, provide the
digest-pinned version-1 catalog document `{"version":1,"entries":[]}` and set
`catalog.allowEmpty=true`. This keeps direct execution-pair submission
fail-closed while allowing generated tasks to use their real profile-bound
execution path. It does not substitute fixture artifacts for Analyze, Plan,
Code, review, or Maven verification.

After the external services and namespace-local configuration are available,
review the rendered permissions and install the disposable lab deployment with:

```bash
helm upgrade --install atg deploy/standalone-atg \
  --namespace atg-standalone --create-namespace \
  --values /path/to/approved-atg-values.yaml
```

The lab ATG deployment may be destroyed and recreated. Before teardown, retain
run IDs, operation/evidence artifacts, and reports; uninstall does not delete the
external database or bucket. See
[`services/control/README.md`](../services/control/README.md) for runtime
configuration and verification details.
