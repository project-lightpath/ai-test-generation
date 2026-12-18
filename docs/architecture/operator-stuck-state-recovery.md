# Operator recovery for fail-closed stuck states

The execution backends fail closed: when evidence is ambiguous, attempts block
rather than guess. Five such states have no automatic exit. This section gives
an operator the safe manual unwedge for each. All recovery paths preserve the
invariant that cleanup happens only after durable evidence (or cancellation),
and every manual action below is a last resort after the bounded automatic
paths (deadline, cancellation) have not resolved the state.

Recovery common to all states: request cancellation for the attempt (the
controller's cancel action) and let the deadline elapse. Cancellation is the
preferred exit for every state below; the manual steps exist for when
cancellation itself is wedged or must be accelerated.

1. **Kubejob Maven evidence stranded on pod churn** —
   `RetainMavenEvidence` requires exactly one pod owned by the Job
   (`len(pods) != 1` fails the binding check). After an evicted-and-replaced
   pod, the completed pod plus its replacement strand evidence collection.
   *Recovery:* the Job controller recreates pods until the Job completes, so
   transient churn resolves itself once exactly one pod remains in a terminal
   phase. If a stale non-terminated pod persists, delete the pod (not the
   Job) with `kubectl delete pod -n <namespace> <pod>` and let the controller
   reconcile; if a completed pod lingers alongside a replacement, delete the
   older completed pod. Never delete the Job: that discards the evidence the
   claim needs. If the pod set cannot be reduced to one, cancel the attempt
   and resubmit.

2. **Kubejob Cleanup refuses a non-completed stage** —
   `Cleanup` only deletes Jobs and PVCs for stages whose recorded state is
   completed, so a failed or wedged attempt's resources are deliberately
   retained for inspection. *Recovery:* cancel the attempt (Cancel is the only
   path that deletes Jobs and PVCs outside evidence-gated cleanup); after
   cancellation completes, re-run cleanup. If Cancel cannot run because the
   claim is wedged, use the manual Job/PVC deletion in state 5's pattern and
   record the operator action in the run notes.

3. **Tekton `outcome_unknown` stage has no outgoing transition** —
   `CanAdvanceTo` accepts `outcome_unknown` as a target but never as a source,
   so a stage that lands there can never advance. Nothing writes this state
   today (it is latent), but the recovery must be documented before anything
   does. *Recovery:* the intended transition (observe the run, then advance to
   a definite terminal state) is a design decision that is deliberately not
   implemented; until it is, an operator must manually correct the stage row
   in the `execution_stages` table to the observed terminal state after
   verifying the run's actual status against the provider, and file the event
   in the run record. This state is a known trap; do not introduce writers
   for it without adding the transition.

4. **Poison collection claim head-of-line** —
   a collection claim whose processing fails is rolled back without
   rescheduling, so a repeatedly failing claim blocks the queue until the
   attempt deadline flips it to cancellation. *Recovery:* the automatic exit
   is bounded: the deadline converts the claim to a cancel action. To unblock
   faster, reschedule the claim with a fresh fencing token via
   `ScheduleReconciliation` (the same call the controller makes), or fix the
   underlying failure (e.g. the stuck state 5 policy mismatch) so the next
   claim succeeds. Do not delete claim rows: the fencing token history is the
   double-claim guard.

5. **Replaced egress policy bricks collection (Tekton)** —
   the provider binds the run to the egress policy's UID at creation; if an
   operator replaces the policy, observation refuses to collect (UID mismatch)
   and the deny floor keeps matching nothing or the wrong pods. *Recovery:*
   cancel the attempt — cancellation paths delete policies by name without
   the UID precondition — then let the next attempt create fresh policies.
   If cancellation is also blocked, delete the two `atg-*` NetworkPolicies by
   name in the release namespace, then cancel. Never recreate the policy
   manually hoping to match the recorded UID: UIDs are immutable.

**Escalation rule:** if any manual action here deletes a resource, record the
run ID, the resource, and the reason in the run notes; the evidence chain must
show operator intervention rather than a silent gap.
