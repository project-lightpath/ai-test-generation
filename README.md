# AI Test Generation

AI Test Generation (ATG) provides a driver-agnostic, evidence-driven service for the `Analyze -> Plan -> Code -> Execute` lifecycle.

## Repository Status

This is the active implementation repository for ATG. It contains the Go control
service, the Python generation worker, execution profiles, and the canonical
versioned contracts. See the [component and build boundaries](docs/architecture/repository-layout.md).

The standalone CreditCheck demo has been verified with live model calls, from
readiness and admission through Analyze, Plan, Code, and differential execution.
That verification covers the local demo, not production deployment or full
canonical lifecycle conformance.

The historical Python controller was removed from this repository and is
preserved in `ai-test-generation-research` at commit `be9d866` under
`archive/python-reference/`. The active Python generation worker is not part of
that archive.

## Start Here

- [FLPATH-5050 candidate conclusion](experiments/harness/FLPATH-5050-conclusion.md) - evaluation results, limits, and next steps.
- `CONTRIBUTING.md` - contributor workflow and boundary rules.
- `docs/architecture/repository-layout.md` - workstream-to-path integration map.
- `docs/architecture/flpath-5048-runtime.md` - initial production controller runtime and storage boundary.
- `docs/architecture/run-state.md` - lifecycle invariants and required controller task/attempt recovery model.
- `docs/contributor/parallel-paths.md` - where each parallel workstream places changes.
- `contracts/README.md` - versioned contract and compatibility rules.
- `tests/README.md` - local, component, replay, and integration validation.
- [Script index and example output](scripts/README.md) - choose the one-shot demo, an existing-service verifier, or contract tooling.
- `experiments/README.md` - temporary harness and provider experiments.
- `deploy/README.md` - development-harness and final-demo composition boundaries.
- [Local test runbook](deploy/development-harness/README.md#choose-a-test-lane) - choose model-free, PostgreSQL, OCI, live differential, or canonical quality validation; includes prerequisites, commands, and evidence cleanup.
- `services/generation-worker/` - bounded generation-stage module; SDK-free and pinned-SDK mock tests are separate from explicitly permitted live generation. The runbook records a verified development differential run, not general provider readiness.

## Current Target

The ATG controller runs in Go, independently of the target application and
the active Python generation worker. Profile-driven execution starts with the
Java 17/Spring Boot sample application. The VPE/A&P-selected Java 21/Quarkus fixture is
the second-profile portability milestone; it does not block first-target service
development. See the
[initial runtime boundary](docs/architecture/flpath-5048-runtime.md).

The [development demo](deploy/development-harness/README.md#development-demo-inputs)
can use a pinned application profile and a reviewed objective, with an optional
canned scenario or CVE reference as context. VPE/VEX is a separate input
integration, not a prerequisite for this demo or driver-neutral lifecycle work.

## ATG Service Flow

![ATG service flow: admission, Analyze, Plan, Code, and Execute. The same generated test fails by assertion on the base and passes on the candidate.](docs/media/atg-demo.gif)

The replay shows a request flowing through the ATG service, from admission
through Analyze, Plan, Code, and Execute.
[Run the demo locally](deploy/development-harness/README.md#standalone-atg-demo-with-admission).

```mermaid
flowchart TD
    subgraph Admission[Admission]
        Request[Submit request] --> Admit{Checks pass?}
    end
    subgraph Setup[Pre-generation setup]
        Source[Resolve pinned source] --> Baseline[Run baseline tests]
    end
    subgraph Analysis[Analyze]
        Analyze[Analyze context] --> AnalyzeReview[Review analysis]
    end
    subgraph Planning[Plan]
        Plan[Draft test plan] --> PlanReview[Review plan]
    end
    subgraph Coding[Code]
        Code[Generate tests] --> CodeReview[Review code]
    end
    subgraph Execution[Execute]
        Focused[Run focused tests] -->|Expected results| Verify[Run final verification]
    end

    Admit -->|No| Blocked[Blocked: no dispatch]
    Admit -->|Yes| Source
    Baseline -->|Pass| Analyze
    Baseline -->|Fail| Failed[Stop and retain evidence]
    AnalyzeReview -->|Approved| Plan
    PlanReview -->|Approved| Code
    CodeReview -->|Approved| Focused
    Focused -->|Retry allowed| Analyze
    Focused -->|Cannot retry| Failed
    Verify -->|Pass| Complete[Complete and retain evidence]
    Verify -->|Fail| Failed
```

Analyze, Plan, and Code pause for review. Before Execute, accepted Plan
feedback returns the run to Plan and requires fresh approval. The controller
can retry a generation phase once after a retryable protocol validation
failure; this is separate from starting a new generation attempt after focused
execution. That loop returns to Analyze with retained failure feedback only
if the failure is eligible and attempts remain. If dispatched work cannot be
reconciled, the controller records `outcome_unknown` rather than automatically
rerunning it.
