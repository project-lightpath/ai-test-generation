# Stage-Zero Controls

Stage zero is a control boundary before request-specific repository, model, or
execution work. It has two distinct results:

## Platform readiness

`atg.platform_readiness` describes service-level capability. It can be evaluated
at startup or on demand and does not consume a customer request. A warning is
allowed when the capability is not required by the deployment; required failed
or unevaluable checks make the platform blocked. Each check records its
timestamp, component identity/version, capability, and limitations. A degraded
capability blocks only requests that select that capability.

## Run admission

`atg.run_admission` describes one request. It validates the request envelope,
authorization, requested capabilities, and applicable policy before downstream
evidence is consumed. The HTTP boundary carries the transport retry identity in
the standard `Idempotency-Key` header; it is not part of `atg.request` or its
payload digest. Admission is also bound to durable request and run identities.
A required failed check atomically persists an `admission_blocked` event,
admission result, and `atg.run_terminal` record. The guarded evidence boundary
rejects publication for that run.

Admission is driver-neutral: a non-VPE request still binds its actual source,
repository, and trusted requester, without a placeholder VPE/VEX document. An
operator-supplied scenario or CVE label is context, not a policy decision or
authorization. Integrating the upstream VPE/VEX driver is separate from proving
these invariants for general inputs.

Target-specific checks such as immutable repository subjects, framework
profiles, and execution environments occur after admission as target
preconditions. They do not turn platform health into customer test evidence.

The archived Python HTTP component used deterministic checks and SQLite to
exercise this boundary. Its route layout is not a production API requirement.
The opt-in [Go local admission path](../../services/control/README.md#local-canonical-admission)
derives the canonical request from a submitted objective, a pinned profile, and
the configured bearer principal. It commits admission and any terminal record
at revision one in the same run journal, including the platform readiness
observation used for the decision. The plain objective path remains
profile-bound; neither path consumes arbitrary `atg.request` documents.
Production identity and policy, and live VPE/VEX, Tekton, signing, and
evidence-store adapters are not established by this development slice.

FLPATH-5044 owns this admission and terminal-control boundary. Repository
analysis, planning, generation, execution, quality/differential evidence, and
final publication belong to TG-3 through TG-7 and REL-1.
