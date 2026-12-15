# Deployment Composition

Deployment files compose the ATG service with external environments. They do not define ATG domain contracts.

- `local/`: temporary local development composition.
- `development-harness/`: development-hosted test-generation integration guidance.
- `final-demo/`: separately approved final-demo composition for A&P/VPE and ATG.
- `standalone-atg/`: Helm release for the direct Kubernetes/OpenShift ATG execution API.

Use GitOps for shared environments. Keep credentials in approved secret references, not source. Record environment-specific workarounds separately from portable service configuration.

## Standalone ATG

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

Provide a release values file outside source control. It must reference a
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
be minted for `authentication.apiAudience`. Quality evaluation is not wired in
this production profile and remains unavailable rather than silently succeeding.

After provisioning the external dependencies and reviewing the rendered
permissions, install or upgrade the release with:

```bash
helm upgrade --install atg deploy/standalone-atg \
  --namespace atg-standalone --create-namespace \
  --values /path/to/approved-atg-values.yaml
```

For upgrades, keep the external database, bucket, catalog, and credentials
stable. Before uninstall, stop new submissions and wait for in-flight tasks to
reach terminal state; uninstall removes the controller and worker service
accounts but does not delete external state. See
[`services/control/README.md`](../services/control/README.md) for runtime
configuration and verification details.
