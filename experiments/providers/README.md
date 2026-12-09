# Provider Experiments

Research and comparison work for TG-S2 (execution responsibility split) and
TG-S3 (evidence ownership and review sign-off). See `experiments/README.md`
for the general experiment rules: experiments must not become hidden runtime
dependencies or change domain contracts to fit a candidate framework.

Current experiments:

- `execution-responsibility-split.md` — FLPATH-5051 (TG-S2) service-owned vs.
  execution-provider-owned vs. hybrid responsibility comparison for ATG
  execution. Status: verdict and recommendation proposed in §6/§7 (Option C
  hybrid, plain Jobs primitive, Tekton optional, Argo sanctioned DAG engine),
  backed by §9 field evidence, five load waves, and two functional ports —
  pending review.
