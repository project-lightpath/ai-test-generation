package quality

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
)

//go:embed testdata/failure_register.json
var failureRegister embed.FS

const generatedTestID = "sample.GeneratedTest#detectsTarget"

func TestEvaluateFailureRegister(t *testing.T) {
	data, err := failureRegister.ReadFile("testdata/failure_register.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		ID       string  `json:"id"`
		Expected Outcome `json:"expected"`
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, test := range cases {
		t.Run(test.ID, func(t *testing.T) {
			input := validInput(t)
			switch test.ID {
			case "valid-fixed-behavior":
			case "base-does-not-fail-as-approved":
				input.Base.TaskStatus = "completed"
				mutateResult(t, &input.Base, func(result *execution.ExecutionResult) {
					result.Status = execution.ResultCompleted
					result.ObservedOutcome = execution.ResultCompleted
					result.FailureCategory = ""
					result.Tests.FailedTestIDs = []string{}
					result.Phases[0].Status = "succeeded"
					result.Phases[0].FailureCategory = ""
				})
			case "candidate-does-not-pass-as-approved":
				input.Candidate.TaskStatus = "failed"
				mutateResult(t, &input.Candidate, func(result *execution.ExecutionResult) {
					result.Status = execution.ResultFailed
					result.ObservedOutcome = execution.ResultFailed
					result.FailureCategory = "test_assertion_failed"
					result.Tests.FailedTestIDs = []string{generatedTestID}
					result.Phases[0].Status = "failed"
					result.Phases[0].FailureCategory = "test_assertion_failed"
				})
			case "base-build-failure-is-not-a-test-failure":
				mutateResult(t, &input.Base, func(result *execution.ExecutionResult) {
					result.FailureCategory = "build_failed"
					result.Phases[0].Phase = "build"
					result.Phases[0].FailureCategory = "build_failed"
				})
			case "candidate-blocked-is-not-a-pass":
				mutateResult(t, &input.Candidate, func(result *execution.ExecutionResult) {
					result.Status = execution.ResultBlocked
					result.ObservedOutcome = execution.ResultBlocked
				})
			case "candidate-cancelled-is-not-a-pass":
				mutateResult(t, &input.Candidate, func(result *execution.ExecutionResult) {
					result.Status = execution.ResultCancelled
					result.ObservedOutcome = execution.ResultCancelled
				})
			case "candidate-failed-phase-is-not-a-pass":
				mutateResult(t, &input.Candidate, func(result *execution.ExecutionResult) {
					result.Phases[0].Status = "failed"
					result.Phases[0].FailureCategory = "build_failed"
				})
			case "candidate-result-missing":
				input.Candidate.ResultBytes = nil
			case "stale-task-revision":
				input.CandidateTaskRevision--
			case "unsupported-source-language":
				input.Analysis.Unsupported = "unsupported source language"
			case "duplicate-test-identity":
				input.Analysis.Tests = append(input.Analysis.Tests, input.Analysis.Tests[0])
			case "duplicate-test-body":
				duplicate := input.Analysis.Tests[0]
				duplicate.ID = "sample.OtherTest#sameBody"
				addApprovedDifferentialTest(t, &input, duplicate.ID)
				originalFingerprint := duplicate.Fingerprint
				duplicate.Fingerprint = testDigest("distinct body")
				input.Analysis.Tests = append(input.Analysis.Tests, duplicate)
				if result := Evaluate(input); result.Outcome != OutcomeFixedBehavior {
					t.Fatalf("planned test with distinct body did not pass: %+v", result.Checks)
				}
				input.Analysis.Tests[1].Fingerprint = originalFingerprint
				if got := checkStatus(Evaluate(input), "generated-test-quality"); got != CheckFail {
					t.Fatalf("duplicate fingerprint quality status = %q, want fail", got)
				}
			case "assertion-free-test":
				input.Analysis.Tests[0].AssertionCount = 0
			case "weakened-existing-test":
				input.Analysis.Tests[0].HadPreviousTest = true
				input.Analysis.Tests[0].PreviousAssertions = 2
				input.Analysis.Tests[0].PreviousStrong = 2
			case "wrong-target-receiver":
				input.Analysis.Tests[0].TargetCalls = []string{"com.other.Other#handle"}
				input.Analysis.Tests[0].Assertions[0].TargetCalls = []string{"com.other.Other#handle"}
				input.Analysis.Tests[0].TargetAnalysisComplete = true
			case "test-not-collected":
				mutateResult(t, &input.Candidate, func(result *execution.ExecutionResult) {
					result.Tests.SelectedTestIDs = []string{}
					result.Tests.ExecutedTestIDs = []string{}
				})
			case "objective-test-association-missing":
				input.Plan.Objectives[0].TestIDs = nil
				input.Plan.Objectives[0].ExpectedOutcomes = nil
				refreshPlanEvidence(t, &input)
			case "approved-coverage-gap":
				input.Plan.ObjectiveRefs = append(input.Plan.ObjectiveRefs, "objective-gap")
				input.Plan.Objectives = append(input.Plan.Objectives, Objective{
					Ref: "objective-gap", Disposition: "stated_gap", Reason: "upstream fixture intentionally omits this scenario",
				})
				refreshPlanEvidence(t, &input)
			case "pair-subjects-conflict":
				candidateSpec := decodeSpec(t, input.Candidate.SpecificationBytes)
				candidateSpec.PairID = "different-pair"
				input.Candidate.SpecificationBytes = marshal(t, candidateSpec)
				mutateResult(t, &input.Candidate, func(result *execution.ExecutionResult) { result.PairID = "different-pair" })
			case "artifact-digest-conflict":
				input.Base.ResultRef.Digest = testDigest("conflicting-result-payload")
			default:
				t.Fatalf("fixture %q has no deterministic mutation", test.ID)
			}
			result := Evaluate(input)
			if result.Outcome != test.Expected {
				t.Fatalf("outcome = %q, want %q; checks=%+v", result.Outcome, test.Expected, result.Checks)
			}
			if test.ID == "valid-fixed-behavior" {
				if err := result.Validate(); err != nil {
					t.Fatalf("valid result rejected: %v", err)
				}
				if !slices.Equal(result.ExecutionRefs, []string{"result-base", "result-candidate"}) {
					t.Fatalf("execution refs = %v", result.ExecutionRefs)
				}
			}
		})
	}
}

func TestWrongReceiverCannotSatisfyQualifiedTargetObjective(t *testing.T) {
	input := validInput(t)
	input.Analysis.Tests[0].TargetCalls = []string{"com.other.Other#handle"}
	input.Analysis.Tests[0].Assertions[0].TargetCalls = []string{"com.other.Other#handle"}
	input.Analysis.Tests[0].TargetAnalysisComplete = true
	if got := checkStatus(Evaluate(input), "generated-test-quality"); got != CheckFail {
		t.Fatalf("wrong receiver quality status = %q, want fail", got)
	}
}

func TestUnrelatedAssertionCannotSupportTargetEvidence(t *testing.T) {
	input := validInput(t)
	input.Analysis.Tests[0].Assertions[0].TargetCalls = nil
	result := Evaluate(input)
	if result.Outcome == OutcomeFixedBehavior || checkStatus(result, "generated-test-quality") != CheckInconclusive {
		t.Fatalf("unrelated assertion supported target evidence: outcome=%q checks=%+v", result.Outcome, result.Checks)
	}
}

func TestUnsupportedAssertionAPIIsInconclusive(t *testing.T) {
	input := validInput(t)
	input.Analysis.Tests[0].AssertionAnalysisComplete = false
	if got := checkStatus(Evaluate(input), "generated-test-quality"); got != CheckInconclusive {
		t.Fatalf("unsupported assertion API status = %q, want inconclusive", got)
	}
}

func TestUnchangedExistingMethodsCanRemainOutsideFocusedPlan(t *testing.T) {
	input := validInput(t)
	existing := TestFact{
		ID: "sample.GeneratedTest#existingCoverage", Path: "src/test/java/sample/GeneratedTest.java",
		Fingerprint: testDigest("unchanged-existing-method"), AssertionCount: 1, StrongAssertions: 1,
		AssertionAnalysisComplete: true, TargetAnalysisComplete: true,
		HadPreviousTest: true, PreviousFingerprint: testDigest("unchanged-existing-method"),
		PreviousAssertionAnalysisComplete: true, PreviousTargetAnalysisComplete: true,
	}
	input.Analysis.Tests = append(input.Analysis.Tests, existing)
	if got := checkStatus(Evaluate(input), "generated-test-quality"); got != CheckPass {
		t.Fatalf("unchanged unplanned method quality status = %q, want pass", got)
	}

	existing.Fingerprint = testDigest("modified-existing-method")
	input.Analysis.Tests[1] = existing
	if got := checkStatus(Evaluate(input), "generated-test-quality"); got != CheckFail {
		t.Fatalf("modified unplanned method quality status = %q, want fail", got)
	}
}

func TestCoverageNormalizationDoesNotMutateNestedExpectedOutcomes(t *testing.T) {
	left := []Objective{{Ref: "objective-1", ExpectedOutcomes: []ExpectedOutcome{
		{TestID: "test-b", Base: "fail", Candidate: "pass"},
		{TestID: "test-a", Base: "pass", Candidate: "pass"},
	}}}
	right := []Objective{{Ref: "objective-1", ExpectedOutcomes: []ExpectedOutcome{
		{TestID: "test-a", Base: "pass", Candidate: "pass"},
		{TestID: "test-b", Base: "fail", Candidate: "pass"},
	}}}
	original := append([]ExpectedOutcome(nil), left[0].ExpectedOutcomes...)
	if !sameCoverage(left, right) {
		t.Fatal("equivalent coverage with reordered outcomes did not match")
	}
	if !slices.Equal(left[0].ExpectedOutcomes, original) {
		t.Fatalf("coverage comparison mutated input: got %v, want %v", left[0].ExpectedOutcomes, original)
	}
}

func TestNonSuccessQualityResultCanPreserveSparseInputReferences(t *testing.T) {
	result := Evaluate(validInput(t))
	result.InputRefs = []execution.Artifact{}
	result.Outcome = OutcomeInconclusive
	result.Checks[0].Status = CheckInconclusive
	if err := result.Validate(); err != nil {
		t.Fatalf("inconclusive result with sparse evidence was rejected: %v", err)
	}

	result.Outcome = OutcomeFixedBehavior
	result.Checks[0].Status = CheckPass
	if err := result.Validate(); err == nil {
		t.Fatal("positive result with sparse input provenance was accepted")
	}
}

func TestInputArtifactsHaveDeterministicTotalOrdering(t *testing.T) {
	input := Input{
		Plan:       Plan{Artifact: execution.Artifact{ArtifactID: "same", MediaType: "application/a", Digest: testDigest("same"), SizeBytes: 1}},
		Generation: Generation{Manifest: execution.Artifact{ArtifactID: "same", MediaType: "application/b", Digest: testDigest("same"), SizeBytes: 1}},
	}
	first := inputArtifacts(input)
	for range 10 {
		if next := inputArtifacts(input); !slices.Equal(next, first) {
			t.Fatalf("artifact ordering changed: first=%v next=%v", first, next)
		}
	}
}

func TestQualityResultValidatorRejectsIncompletePositiveCheckSets(t *testing.T) {
	result := Evaluate(validInput(t))
	if result.Outcome != OutcomeFixedBehavior {
		t.Fatalf("baseline outcome = %q", result.Outcome)
	}
	result.Checks = slices.DeleteFunc(result.Checks, func(check Check) bool { return check.Name == "execution-manifest" })
	if err := result.Validate(); err == nil {
		t.Fatal("positive result with an omitted required check validated")
	}
}

func TestMissingApprovedPlanProducesPersistableNonSuccess(t *testing.T) {
	input := validInput(t)
	input.Plan = Plan{}
	input.Generation.PlanID = ""
	input.Generation.PlanRevision = 0
	input.Generation.PlanDigest = ""
	result := Evaluate(input)
	if result.Outcome != OutcomeInconclusive || result.PlanID != "" || result.PlanRevision != 0 {
		t.Fatalf("missing-plan result = %#v", result)
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("missing-plan non-success result is not persistable: %v", err)
	}
}

func TestCancelledTaskCannotSupportPositiveQualityOutcome(t *testing.T) {
	input := validInput(t)
	input.Base.TaskStatus = "cancelled"
	result := Evaluate(input)
	if result.Outcome == OutcomeFixedBehavior || checkStatus(result, "execution-manifest") != CheckInconclusive {
		t.Fatalf("cancelled task supported positive outcome: outcome=%q checks=%+v", result.Outcome, result.Checks)
	}
}

func TestCancelledTaskCannotSupportBehavioralFailure(t *testing.T) {
	for _, status := range []string{"cancel_requested", "cancelled", "blocked", "outcome_unknown", "completed"} {
		t.Run(status, func(t *testing.T) {
			input := validInput(t)
			input.Candidate.TaskStatus = status
			mutateResult(t, &input.Candidate, func(result *execution.ExecutionResult) {
				result.Status, result.ObservedOutcome = execution.ResultFailed, execution.ResultFailed
				result.FailureCategory = "test_assertion_failed"
				result.Phases[0].Status, result.Phases[0].FailureCategory = "failed", "test_assertion_failed"
				result.Tests.FailedTestIDs = []string{generatedTestID}
			})
			result := Evaluate(input)
			if result.Outcome != OutcomeInconclusive || checkStatus(result, "differential-oracle") != CheckInconclusive {
				t.Fatalf("retained result classified behavior: outcome=%s, checks=%+v", result.Outcome, result.Checks)
			}
			input.Analysis.Tests[0].AssertionCount = 0
			result = Evaluate(input)
			if result.Outcome != OutcomeFailed || checkStatus(result, "generated-test-quality") != CheckFail {
				t.Fatalf("authoritative task status suppressed independent generation failure: %+v", result.Checks)
			}
		})
	}
}

func TestSkippedCasesAreRepresentedSeparatelyFromExecutedCases(t *testing.T) {
	input := validInput(t)
	mutateResult(t, &input.Candidate, func(result *execution.ExecutionResult) {
		result.Tests.ExecutedTestIDs = []string{}
		result.Tests.SkippedTestIDs = []string{generatedTestID}
	})
	result := Evaluate(input)
	if checkStatus(result, "evidence-completeness") != CheckPass || checkStatus(result, "execution-manifest") != CheckFail || checkStatus(result, "differential-oracle") != CheckNotRun {
		t.Fatalf("a reported skip did not reconcile as an unexecuted test: %+v", result.Checks)
	}
	for _, check := range result.Checks {
		if check.Name == "execution-manifest" && strings.Contains(check.Reason, "were skipped") {
			return
		}
	}
	t.Fatalf("missing skip diagnosis: %+v", result.Checks)
}

func TestReportRetrievalOrderDoesNotChangeQualityDecisionIdentity(t *testing.T) {
	input := validInput(t)
	other := input.Analysis.Tests[0]
	other.ID, other.Fingerprint = "sample.OtherTest#detectsTarget", testDigest("other test body")
	input.Analysis.Tests = append(input.Analysis.Tests, other)
	addApprovedDifferentialTest(t, &input, other.ID)
	var result execution.ExecutionResult
	if err := json.Unmarshal(input.Candidate.ResultBytes, &result); err != nil {
		t.Fatal(err)
	}
	input.Candidate.Reports, result.Tests.ReportArtifacts = nil, nil
	for i, id := range []string{generatedTestID, other.ID} {
		content := reportEvidenceBytes([]string{id}, nil, nil)
		ref := artifact(fmt.Sprintf("report-candidate-%d", i), "application/octet-stream", content)
		input.Candidate.Reports = append(input.Candidate.Reports, ReportArtifactEvidence{Reference: ref, Bytes: content, ReconciliationStatus: CheckPass})
		result.Tests.ReportArtifacts = append(result.Tests.ReportArtifacts, ref)
	}
	input.Candidate.ResultBytes = marshal(t, result)
	input.Candidate.ResultRef = artifact(result.ResultID, execution.ExecutionResultMediaType, input.Candidate.ResultBytes)
	first := Evaluate(input)
	slices.Reverse(input.Candidate.Reports)
	firstReport := input.Candidate.Reports[0].Reference
	second := Evaluate(input)
	if first.Outcome != OutcomeFixedBehavior || second.Outcome != first.Outcome || second.InputDigest != first.InputDigest || second.QualityID != first.QualityID || input.Candidate.Reports[0].Reference != firstReport {
		t.Fatalf("resolver order changed decision or was mutated: first=%+v, second=%+v", first, second)
	}
}

func addApprovedDifferentialTest(t *testing.T, input *Input, id string) {
	t.Helper()
	objective := &input.Plan.Objectives[0]
	objective.TestIDs = append(objective.TestIDs, id)
	objective.ExpectedOutcomes = append(objective.ExpectedOutcomes, ExpectedOutcome{TestID: id, Base: "fail", Candidate: "pass"})
	input.Generation.ExpectedTestIDs = append(input.Generation.ExpectedTestIDs, id)
	for _, subject := range []*SubjectEvidence{&input.Base, &input.Candidate} {
		spec := decodeSpec(t, subject.SpecificationBytes)
		spec.ExpectedTestIDs = append(spec.ExpectedTestIDs, id)
		subject.SpecificationBytes = marshal(t, spec)
		mutateResult(t, subject, func(result *execution.ExecutionResult) {
			result.Tests.ExpectedTestIDs = append(result.Tests.ExpectedTestIDs, id)
			result.Tests.DiscoveredTestIDs = append(result.Tests.DiscoveredTestIDs, id)
			result.Tests.SelectedTestIDs = append(result.Tests.SelectedTestIDs, id)
			result.Tests.ExecutedTestIDs = append(result.Tests.ExecutedTestIDs, id)
			if spec.SubjectRole == "base" {
				result.Tests.FailedTestIDs = append(result.Tests.FailedTestIDs, id)
			}
		})
	}
	refreshPlanEvidence(t, input)
}

func TestTypedPlanAndGenerationSummariesMustMatchTheirDigestedArtifacts(t *testing.T) {
	input := validInput(t)
	input.Plan.Objectives[0].Disposition = "stated_gap"
	input.Plan.Objectives[0].Reason = "resolver supplied an unapproved change"
	result := Evaluate(input)
	if result.Outcome != OutcomeInconclusive || checkStatus(result, "plan-coverage") != CheckInconclusive {
		t.Fatalf("unbound typed plan summary outcome=%q checks=%+v", result.Outcome, result.Checks)
	}

	input = validInput(t)
	input.Generation.Status = "rejected"
	result = Evaluate(input)
	if result.Outcome != OutcomeInconclusive || checkStatus(result, "pair-binding") != CheckInconclusive {
		t.Fatalf("unbound typed generation summary outcome=%q checks=%+v", result.Outcome, result.Checks)
	}
}

func TestPlanCoverageAccountsForEveryObjectiveReference(t *testing.T) {
	for name, mutate := range map[string]func(*Input){
		"orphan reference": func(input *Input) {
			input.Plan.ObjectiveRefs = append(input.Plan.ObjectiveRefs, "objective-unaccounted")
		},
		"duplicate reference": func(input *Input) {
			input.Plan.ObjectiveRefs = append(input.Plan.ObjectiveRefs, input.Plan.ObjectiveRefs[0])
		},
		"coverage row without reference": func(input *Input) {
			objective := input.Plan.Objectives[0]
			objective.Ref = "objective-unreferenced"
			input.Plan.Objectives = append(input.Plan.Objectives, objective)
		},
	} {
		t.Run(name, func(t *testing.T) {
			input := validInput(t)
			mutate(&input)
			refreshPlanEvidence(t, &input)
			result := Evaluate(input)
			if result.Outcome == OutcomeFixedBehavior || checkStatus(result, "plan-coverage") == CheckPass {
				t.Fatalf("incomplete objective coverage passed: outcome=%q checks=%+v", result.Outcome, result.Checks)
			}
		})
	}
}

func TestTargetRefsAreBoundedOpaqueIdentities(t *testing.T) {
	t.Run("opaque identity", func(t *testing.T) {
		input := validInput(t)
		ref := "module:component/operation"
		input.Plan.Objectives[0].TargetSymbols = []string{ref}
		input.Analysis.Tests[0].TargetCalls = []string{ref}
		input.Analysis.Tests[0].Assertions[0].TargetCalls = []string{ref}
		refreshPlanEvidence(t, &input)
		if got := checkStatus(Evaluate(input), "generated-test-quality"); got != CheckPass {
			t.Fatalf("opaque target identity status = %q, want pass", got)
		}
	})

	for name, ref := range map[string]string{
		"overlong":          strings.Repeat("x", 513),
		"control character": "module\x00operation",
	} {
		t.Run(name, func(t *testing.T) {
			input := validInput(t)
			input.Plan.Objectives[0].TargetSymbols = []string{ref}
			refreshPlanEvidence(t, &input)
			if got := checkStatus(Evaluate(input), "plan-coverage"); got != CheckInconclusive {
				t.Fatalf("invalid target identity plan status = %q, want inconclusive", got)
			}
		})
	}
}

func TestSharedTestMustCoverEveryAssociatedObjectiveRegardlessOfRowOrder(t *testing.T) {
	for name, reverse := range map[string]bool{"target-objective-last": false, "target-objective-first": true} {
		t.Run(name, func(t *testing.T) {
			input := validInput(t)
			targetObjective := input.Plan.Objectives[0]
			targetObjective.Ref = "objective-target"
			otherObjective := targetObjective
			otherObjective.Ref = "objective-other"
			otherObjective.TargetSymbols = []string{"com.example.Other#handle"}
			input.Plan.ObjectiveRefs = []string{targetObjective.Ref, otherObjective.Ref}
			input.Plan.Objectives = []Objective{otherObjective, targetObjective}
			if reverse {
				input.Plan.Objectives = []Objective{targetObjective, otherObjective}
			}
			refreshPlanEvidence(t, &input)
			result := Evaluate(input)
			if result.Outcome == OutcomeFixedBehavior || checkStatus(result, "generated-test-quality") == CheckPass {
				t.Fatalf("shared test passed without covering every objective: outcome=%q checks=%+v", result.Outcome, result.Checks)
			}
		})
	}
}

func TestGenerationManifestMustBindPatchAndArtifactReferences(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any){
		"patch digest mismatch": func(manifest map[string]any) {
			manifest["patch_digest"] = testDigest("unapproved-patch")
		},
		"required artifacts missing": func(manifest map[string]any) {
			manifest["artifacts"] = []any{}
		},
		"baseline artifact digest mismatch": func(manifest map[string]any) {
			artifacts := manifest["artifacts"].([]any)
			for _, raw := range artifacts {
				artifact := raw.(map[string]any)
				if artifact["artifact_id"] == "baseline-tests" {
					artifact["digest"] = testDigest("other-baseline")
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			input := validInput(t)
			var manifest map[string]any
			if err := json.Unmarshal(input.Generation.ManifestBytes, &manifest); err != nil {
				t.Fatal(err)
			}
			mutate(manifest)
			bindGenerationManifest(t, &input, manifest)
			result := Evaluate(input)
			if result.Outcome != OutcomeInconclusive || checkStatus(result, "pair-binding") != CheckInconclusive {
				t.Fatalf("unbound generation manifest outcome=%q checks=%+v", result.Outcome, result.Checks)
			}
		})
	}
}

func TestGenerationBaselineMustComeFromFinalVerifiedAttemptAndReadyHandoff(t *testing.T) {
	for name, mutate := range map[string]func(map[string]any){
		"missing attempts": func(manifest map[string]any) {
			delete(manifest, "attempts")
		},
		"earlier verified attempt does not make final attempt verified": func(manifest map[string]any) {
			attempts := manifest["attempts"].([]any)
			final := map[string]any{}
			for key, value := range attempts[0].(map[string]any) {
				final[key] = value
			}
			final["attempt"], final["status"] = 2, "rejected"
			manifest["attempts"] = append(attempts, final)
		},
		"final attempt selects another baseline": func(manifest map[string]any) {
			manifest["attempts"].([]any)[0].(map[string]any)["base_artifact_id"] = "other-baseline"
		},
		"final attempt output does not match patch": func(manifest map[string]any) {
			manifest["attempts"].([]any)[0].(map[string]any)["output_digest"] = testDigest("other-patch")
		},
		"missing handoff": func(manifest map[string]any) {
			delete(manifest, "materialization_handoff")
		},
		"handoff not ready": func(manifest map[string]any) {
			manifest["materialization_handoff"].(map[string]any)["status"] = "pending"
		},
		"handoff selects another baseline": func(manifest map[string]any) {
			manifest["materialization_handoff"].(map[string]any)["base_artifact_id"] = "other-baseline"
		},
		"handoff refers to a different plan decision": func(manifest map[string]any) {
			manifest["materialization_handoff"].(map[string]any)["plan_decision_id"] = "other-decision"
		},
		"handoff changed files differ from final attempt": func(manifest map[string]any) {
			changed := []string{"src/test/java/sample/OtherTest.java"}
			manifest["changed_files"] = changed
			manifest["materialization_handoff"].(map[string]any)["changed_files"] = changed
		},
		"handoff omits one subject": func(manifest map[string]any) {
			handoff := manifest["materialization_handoff"].(map[string]any)
			subjects := handoff["subjects"].([]any)
			subjects[1] = subjects[0]
		},
		"baseline ID is ambiguous": func(manifest map[string]any) {
			artifacts := manifest["artifacts"].([]any)
			for _, raw := range artifacts {
				ref := raw.(map[string]any)
				if ref["artifact_id"] == "baseline-tests" {
					manifest["artifacts"] = append(artifacts, map[string]any{
						"artifact_id": ref["artifact_id"], "media_type": ref["media_type"], "digest": testDigest("other-baseline"),
					})
					break
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			input := validInput(t)
			var manifest map[string]any
			if err := json.Unmarshal(input.Generation.ManifestBytes, &manifest); err != nil {
				t.Fatal(err)
			}
			mutate(manifest)
			bindGenerationManifest(t, &input, manifest)
			result := Evaluate(input)
			if result.Outcome != OutcomeInconclusive || checkStatus(result, "pair-binding") != CheckInconclusive {
				t.Fatalf("unbound baseline outcome=%q checks=%+v", result.Outcome, result.Checks)
			}
		})
	}
}

func TestQualityRejectsEarlierAttemptBaselineEvenWhenInApprovedInventory(t *testing.T) {
	input := validInput(t)
	var manifest map[string]any
	if err := json.Unmarshal(input.Generation.ManifestBytes, &manifest); err != nil {
		t.Fatal(err)
	}
	priorBytes := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; class GeneratedTest {}"}`)
	priorBaseline := artifact("earlier-baseline", "application/octet-stream", priorBytes)
	manifest["artifacts"] = append(manifest["artifacts"].([]any), priorBaseline)
	final := manifest["attempts"].([]any)[0].(map[string]any)
	prior := make(map[string]any, len(final))
	for key, value := range final {
		prior[key] = value
	}
	prior["base_artifact_id"], prior["status"] = priorBaseline.ArtifactID, "rejected"
	final["attempt"] = 2
	manifest["attempts"] = []any{prior, final}
	bindGenerationManifest(t, &input, manifest)
	if result := Evaluate(input); result.Outcome != OutcomeFixedBehavior || checkStatus(result, "pair-binding") != CheckPass {
		t.Fatalf("final attempt's baseline did not pass: outcome=%q checks=%+v", result.Outcome, result.Checks)
	}

	input.Generation.BaselineTests, input.Generation.BaselineBytes = priorBaseline, priorBytes
	input.Analysis.InputDigest = AnalysisInputDigest(input.Generation.Tests.Digest, priorBaseline.Digest)
	result := Evaluate(input)
	if result.Outcome != OutcomeInconclusive || checkStatus(result, "pair-binding") != CheckInconclusive {
		t.Fatalf("earlier baseline was not rejected: outcome=%q checks=%+v", result.Outcome, result.Checks)
	}
}

func TestGenerationManifestChecksArtifactSizeOnlyWhenPresent(t *testing.T) {
	for _, test := range []struct {
		name     string
		omitSize bool
		want     CheckStatus
	}{
		{"omitted", true, CheckPass},
		{"explicit zero", false, CheckInconclusive},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := validInput(t)
			var manifest map[string]any
			if err := json.Unmarshal(input.Generation.ManifestBytes, &manifest); err != nil {
				t.Fatal(err)
			}
			for _, item := range manifest["artifacts"].([]any) {
				ref := item.(map[string]any)
				if ref["artifact_id"] == input.Generation.Tests.ArtifactID {
					if test.omitSize {
						delete(ref, "size_bytes")
					} else {
						ref["size_bytes"] = 0
					}
				}
			}
			bindGenerationManifest(t, &input, manifest)
			if got := checkStatus(Evaluate(input), "pair-binding"); got != test.want {
				t.Fatalf("pair-binding status = %s, want %s", got, test.want)
			}
		})
	}
}

func bindGenerationManifest(t *testing.T, input *Input, manifest map[string]any) {
	t.Helper()
	input.Generation.ManifestBytes = marshal(t, manifest)
	input.Generation.Manifest = artifact(input.Generation.Manifest.ArtifactID, input.Generation.Manifest.MediaType, input.Generation.ManifestBytes)
	for _, evidence := range []*SubjectEvidence{&input.Base, &input.Candidate} {
		spec := decodeSpec(t, evidence.SpecificationBytes)
		spec.Generation.Manifest = input.Generation.Manifest
		spec.CodeApproval.ReviewedGenerationDigest = input.Generation.Manifest.Digest
		evidence.SpecificationBytes = marshal(t, spec)
		mutateResult(t, evidence, func(result *execution.ExecutionResult) {
			result.TaskSpecDigest = execution.DigestTaskSpec(evidence.SpecificationBytes)
		})
	}
}

func TestExplicitCoverageGapProducesPersistableStatedGap(t *testing.T) {
	input := validInput(t)
	input.Plan.ObjectiveRefs = append(input.Plan.ObjectiveRefs, "objective-gap")
	input.Plan.Objectives = append(input.Plan.Objectives, Objective{
		Ref: "objective-gap", Disposition: "stated_gap", Reason: "external scenario is not available",
	})
	refreshPlanEvidence(t, &input)
	result := Evaluate(input)
	if result.Outcome != OutcomeStatedGap || len(result.Limitations) != 1 {
		t.Fatalf("stated gap result = %#v", result)
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("stated gap result is not persistable: %v", err)
	}
}

func refreshPlanEvidence(t *testing.T, input *Input) {
	t.Helper()
	input.Plan.Bytes = planDocumentBytes(t, input.Plan)
	input.Plan.Artifact = artifact(input.Plan.Artifact.ArtifactID, input.Plan.Artifact.MediaType, input.Plan.Bytes)
	input.Generation.PlanDigest = input.Plan.Artifact.Digest
	baseSpec := decodeSpec(t, input.Base.SpecificationBytes)
	candidateSpec := decodeSpec(t, input.Candidate.SpecificationBytes)
	manifestBytes := generationManifestBytes(t, input.Plan, input.Generation.ID, input.Generation.Worker, baseSpec, candidateSpec, baseSpec.Generation.Patch, input.Generation.Tests, input.Generation.BaselineTests, input.EvaluatedAt)
	input.Generation.ManifestBytes = manifestBytes
	input.Generation.Manifest = artifact(input.Generation.Manifest.ArtifactID, input.Generation.Manifest.MediaType, manifestBytes)
	baseSpec.Generation.Manifest, candidateSpec.Generation.Manifest = input.Generation.Manifest, input.Generation.Manifest
	baseSpec.CodeApproval.ReviewedGenerationDigest = input.Generation.Manifest.Digest
	candidateSpec.CodeApproval.ReviewedGenerationDigest = input.Generation.Manifest.Digest
	input.Base.SpecificationBytes = marshal(t, baseSpec)
	input.Candidate.SpecificationBytes = marshal(t, candidateSpec)
	mutateResult(t, &input.Base, func(result *execution.ExecutionResult) {
		result.TaskSpecDigest = execution.DigestTaskSpec(input.Base.SpecificationBytes)
	})
	mutateResult(t, &input.Candidate, func(result *execution.ExecutionResult) {
		result.TaskSpecDigest = execution.DigestTaskSpec(input.Candidate.SpecificationBytes)
	})
}

func validInput(t *testing.T) Input {
	t.Helper()
	now := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)
	testsBytes := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertEquals; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { assertEquals(\"ok\", new Target().handle()); } }"}`)
	baselineBytes := []byte(`{}`)
	tests := artifact("materialized-tests", "application/vnd.atg.materialized-tests+json", testsBytes)
	baseline := artifact("baseline-tests", "application/octet-stream", baselineBytes)
	patch := execution.Artifact{ArtifactID: "patch", MediaType: "text/x-diff", Digest: testDigest("patch")}
	profileBytes := []byte(`{"profile_id":"java17-maven","version":"1.0.7"}`)
	profileArtifact := artifact("execution-profile", "application/vnd.atg.execution-profile+json", profileBytes)
	objective := Objective{
		Ref: "objective-1", Disposition: "planned", TargetSymbols: []string{"com.example.Target#handle"},
		TestIDs:          []string{generatedTestID},
		ExpectedOutcomes: []ExpectedOutcome{{TestID: generatedTestID, Base: "fail", Candidate: "pass"}},
	}
	plan := Plan{ID: "plan-1", RunID: "run-1", Revision: 4, Status: "approved", ObjectiveRefs: []string{objective.Ref}, Objectives: []Objective{objective}}
	plan.Bytes = planDocumentBytes(t, plan)
	planArtifact := artifact("approved-plan", "application/vnd.atg.plan+json", plan.Bytes)
	plan.Artifact = planArtifact

	placeholderManifest := artifact("generation-manifest", "application/vnd.atg.generation+json", []byte("placeholder"))
	baseSpec := taskSpec("task-base", "base", "base-commit", testDigest("base-subject"), placeholderManifest, patch, tests, profileArtifact)
	candidateSpec := taskSpec("task-candidate", "candidate", "candidate-commit", testDigest("candidate-subject"), placeholderManifest, patch, tests, profileArtifact)
	worker := execution.Identity{Kind: "generation-worker", ID: "worker-1", Version: "0.8.0", Digest: testDigest("worker")}
	manifestBytes := generationManifestBytes(t, plan, "generation-1", worker, baseSpec, candidateSpec, patch, tests, baseline, now)
	manifest := artifact("generation-manifest", "application/vnd.atg.generation+json", manifestBytes)
	baseSpec.Generation.Manifest, candidateSpec.Generation.Manifest = manifest, manifest
	baseSpec.CodeApproval.ReviewedGenerationDigest, candidateSpec.CodeApproval.ReviewedGenerationDigest = manifest.Digest, manifest.Digest
	baseSpecBytes := marshal(t, baseSpec)
	candidateSpecBytes := marshal(t, candidateSpec)
	baseResult := executionResult(baseSpec, "result-base", "attempt-base", execution.ResultFailed, []string{generatedTestID}, now)
	candidateResult := executionResult(candidateSpec, "result-candidate", "attempt-candidate", execution.ResultCompleted, []string{}, now)
	baseResultBytes := marshal(t, baseResult)
	candidateResultBytes := marshal(t, candidateResult)
	analysis := Analysis{
		Identity: analyzerIdentity(), InputDigest: AnalysisInputDigest(tests.Digest, baseline.Digest),
		Tests: []TestFact{{
			ID: generatedTestID, Path: "opaque-test-source", Fingerprint: testDigest("generated test body"),
			AssertionCount: 1, StrongAssertions: 1, AssertionAnalysisComplete: true,
			Assertions:  []AssertionFact{{API: "comparison", TargetCalls: []string{"com.example.Target#handle"}, ExpressionDigest: testDigest("assertion"), ContextDigest: testDigest("context")}},
			TargetCalls: []string{"com.example.Target#handle"}, TargetAnalysisComplete: true,
		}},
	}
	return Input{
		RunID: "run-1", PairID: "pair-1", ExpectedRevision: 7, CurrentRunRevision: 7,
		BaseTaskRevision: 2, CandidateTaskRevision: 2, ComparisonMode: "differential",
		Plan: plan,
		Generation: Generation{
			ID: "generation-1", PlanID: "plan-1", PlanRevision: 4, PlanDigest: planArtifact.Digest,
			Status: "verified", Manifest: manifest, ManifestBytes: manifestBytes,
			Tests: tests, TestsBytes: testsBytes, BaselineTests: baseline, BaselineBytes: baselineBytes,
			Worker: worker, ExpectedTestIDs: []string{generatedTestID},
		},
		Base: SubjectEvidence{
			TaskStatus: "failed", SpecificationBytes: baseSpecBytes, ResultBytes: baseResultBytes,
			ResultRef:           artifact("result-base", execution.ExecutionResultMediaType, baseResultBytes),
			Reports:             []ReportArtifactEvidence{{Reference: baseResult.Tests.ReportArtifacts[0], Bytes: reportEvidenceBytes([]string{generatedTestID}, []string{generatedTestID}, nil), ReconciliationStatus: CheckPass}},
			CurrentTaskRevision: 2,
		},
		Candidate: SubjectEvidence{
			TaskStatus: "completed", SpecificationBytes: candidateSpecBytes, ResultBytes: candidateResultBytes,
			ResultRef:           artifact("result-candidate", execution.ExecutionResultMediaType, candidateResultBytes),
			Reports:             []ReportArtifactEvidence{{Reference: candidateResult.Tests.ReportArtifacts[0], Bytes: reportEvidenceBytes([]string{generatedTestID}, nil, nil), ReconciliationStatus: CheckPass}},
			CurrentTaskRevision: 2,
		},
		Analysis: analysis, PolicyID: "quality-policy-v1", PolicyDigest: testDigest("quality-policy"), EvaluatedAt: now,
	}
}

func planDocumentBytes(t *testing.T, plan Plan) []byte {
	t.Helper()
	return marshal(t, map[string]any{
		"contract": "atg.plan", "version": "1.0", "plan_id": plan.ID, "run_id": plan.RunID,
		"analysis_id": "analysis-1", "analysis_artifact": map[string]any{
			"artifact_id": "analysis-artifact", "media_type": "application/vnd.atg.analysis+json", "digest": testDigest("analysis"),
		},
		"analysis_revision": 1, "subject": execution.Identity{Kind: "git_repository", ID: "repo", Version: "main", Digest: testDigest("source")},
		"plan_revision": plan.Revision, "objective_refs": plan.ObjectiveRefs,
		"steps":  []map[string]any{{"step_id": "step-1", "stage": "execute", "action": "run focused tests"}},
		"status": plan.Status, "created_at": "2026-12-01T16:00:00Z", "provenance_ref": "provenance-1",
		"artifact_refs": []string{"approved-plan"}, "allowed_paths": []string{"src/test/"},
		"coverage_matrix": plan.Objectives,
		"feasibility":     []map[string]any{{"objective_ref": "objective-1", "strategy": "focused-test", "status": "available"}},
	})
}

func generationManifestBytes(t *testing.T, plan Plan, generationID string, worker execution.Identity, base, candidate execution.TaskSpec, patch, tests, baseline execution.Artifact, now time.Time) []byte {
	t.Helper()
	model := execution.Identity{Kind: "model", ID: "approved-model", Version: "1"}
	endpoint := execution.Identity{Kind: "model-endpoint", ID: "approved-endpoint", Version: "1"}
	tool := execution.Identity{Kind: "generation-tool", ID: "bounded-generator", Version: "1"}
	changed := []string{"src/test/java/sample/GeneratedTest.java"}
	subjects := []map[string]any{
		{"subject": base.Subject.Identity, "test_digest": tests.Digest},
		{"subject": candidate.Subject.Identity, "test_digest": tests.Digest},
	}
	checks := []map[string]string{
		{"name": "approved_path", "status": "pass"}, {"name": "syntax", "status": "pass"},
		{"name": "format", "status": "pass"}, {"name": "compile", "status": "pass"},
		{"name": "collection", "status": "pass"}, {"name": "assertion", "status": "pass"},
		{"name": "target", "status": "pass"},
	}
	return marshal(t, map[string]any{
		"contract": "atg.generation", "version": "1.0", "generation_id": generationID, "run_id": base.RunID,
		"plan_id": plan.ID, "plan_revision": plan.Revision, "plan_artifact_digest": plan.Artifact.Digest,
		"plan_checkpoint_id": "plan-review-1", "plan_decision_id": "plan-decision-1",
		"base": base.Subject.Identity, "candidate": candidate.Subject.Identity,
		"patch_digest": patch.Digest, "materialized_test_digest": tests.Digest,
		"subject_materializations": subjects,
		"changed_files":            changed, "status": "verified", "created_at": now.UTC().Format(time.RFC3339Nano),
		"model": model, "model_endpoint": endpoint, "tool": tool, "worker": worker,
		"prompt_digest": testDigest("prompt"), "config_digest": testDigest("config"), "invocation_digest": testDigest("invocation"),
		"attempts": []map[string]any{{
			"attempt": 1, "input_digest": testDigest("input"), "output_digest": patch.Digest,
			"patch_artifact_id": patch.ArtifactID, "materialized_artifact_id": tests.ArtifactID, "base_artifact_id": baseline.ArtifactID,
			"changed_files": changed, "model": model, "model_endpoint": endpoint, "tool": tool, "worker": worker,
			"prompt_digest": testDigest("prompt"), "config_digest": testDigest("config"), "invocation_digest": testDigest("invocation"),
			"status": "verified", "checks": checks,
		}},
		"materialization_handoff": map[string]any{
			"status": "ready", "generation_id": generationID, "run_id": base.RunID,
			"plan_id": plan.ID, "plan_revision": plan.Revision, "plan_artifact_digest": plan.Artifact.Digest,
			"plan_checkpoint_id": "plan-review-1", "plan_decision_id": "plan-decision-1",
			"subjects": subjects, "allowed_paths": []string{"src/test/"}, "changed_files": changed,
			"patch_digest": patch.Digest, "materialized_test_digest": tests.Digest,
			"patch_artifact_id": patch.ArtifactID, "materialized_artifact_id": tests.ArtifactID, "base_artifact_id": baseline.ArtifactID,
		},
		"artifacts":   []execution.Artifact{patch, tests, baseline},
		"limitations": []any{},
	})
}

func taskSpec(taskID, role, subjectID, subjectDigest string, manifest, patch, tests, profile execution.Artifact) execution.TaskSpec {
	profileApproval := execution.ProfileApproval{
		DecisionID: "profile-decision", ApprovedProfileDigest: profile.Digest,
		Reviewer: execution.Reviewer{Identity: execution.Identity{Kind: "user", ID: "reviewer"}, Role: "approver", AuthorizationRef: "auth-profile"},
	}
	return execution.TaskSpec{
		Contract: "atg.execution_task_spec", Version: "1.0", TaskSpecID: taskID,
		RunID: "run-1", ExpectedRunRevision: 7, PairID: "pair-1", GenerationID: "generation-1",
		SubjectRole: role, ComparisonMode: "differential",
		Subject: execution.Subject{
			Source:   execution.Source{Identity: execution.Identity{Kind: "git_repository", ID: "repo", Version: "main", Digest: testDigest("source")}, Locator: "https://example.test/repo"},
			Identity: execution.Identity{Kind: "git_commit", ID: subjectID, Digest: subjectDigest},
		},
		Generation: execution.GenerationRefs{Manifest: manifest, Patch: patch, Tests: tests},
		CodeApproval: execution.CodeApproval{
			CheckpointID: "checkpoint-code", DecisionID: "code-decision", ReviewedGenerationDigest: manifest.Digest,
			Reviewer: execution.Reviewer{Identity: execution.Identity{Kind: "user", ID: "reviewer"}, Role: "approver", AuthorizationRef: "auth-code"},
		},
		Profile:         execution.ProfileRef{ProfileID: "java17-maven", ProfileVersion: "1.0.7", Artifact: profile},
		ProfileApproval: profileApproval, ExpectedTestIDs: []string{generatedTestID},
		RetryPolicy: execution.RetryPolicy{PolicyID: "retry-policy", MaxAttempts: 1, DeadlineAt: "2026-12-02T00:00:00Z", InitialBackoffSeconds: 0, MaxBackoffSeconds: 0},
		CreatedAt:   "2026-12-01T16:00:00Z",
	}
}

func executionResult(spec execution.TaskSpec, resultID, attemptID string, status execution.ResultStatus, failed []string, now time.Time) execution.ExecutionResult {
	started := now.Format(time.RFC3339Nano)
	phaseStatus, phaseFailure := "succeeded", ""
	observed := execution.ResultCompleted
	failure := ""
	if status == execution.ResultFailed {
		phaseStatus, phaseFailure = "failed", "test_assertion_failed"
		observed, failure = execution.ResultFailed, "test_assertion_failed"
	}
	result := execution.ExecutionResult{
		Contract: "atg.execution_result", Version: "1.0", ResultID: resultID, TaskID: spec.TaskSpecID,
		RunID: spec.RunID, PairID: spec.PairID, AttemptID: attemptID, AttemptNumber: 1,
		ExpectedTaskRevision: 2, TaskSpecDigest: execution.DigestTaskSpec(marshalMust(spec)), SubjectRole: spec.SubjectRole,
		Source: spec.Subject.Source.Identity, Subject: spec.Subject.Identity,
		Profile:  execution.ResultProfile{ProfileID: spec.Profile.ProfileID, ProfileVersion: spec.Profile.ProfileVersion, Digest: spec.Profile.Artifact.Digest},
		Provider: execution.Identity{Kind: "provider", ID: "local"}, ProviderJob: execution.Identity{Kind: "job", ID: "job-" + spec.SubjectRole},
		Worker:      execution.Identity{Kind: "worker", ID: "worker-1", Version: "1.0", Digest: testDigest("worker")},
		Environment: execution.Identity{Kind: "environment", ID: "test-env", Version: "1", Digest: testDigest("env")},
		Status:      status, ObservedOutcome: observed, FailureCategory: failure,
		Phases: []execution.ExecutionPhase{{Phase: "test", CommandID: "focused-tests", Status: phaseStatus, FailureCategory: phaseFailure, StartedAt: started, FinishedAt: started}},
		Tests: execution.TestExecutionEvidence{
			ExpectedTestIDs: []string{generatedTestID}, DiscoveredTestIDs: []string{generatedTestID},
			SelectedTestIDs: []string{generatedTestID}, ExecutedTestIDs: []string{generatedTestID},
			SkippedTestIDs: []string{}, FailedTestIDs: append([]string{}, failed...),
			ReportArtifacts: []execution.Artifact{artifact("report-"+spec.SubjectRole, "application/octet-stream", reportEvidenceBytes([]string{generatedTestID}, failed, nil))},
		},
		Artifacts: []execution.Artifact{}, Cleanup: execution.CleanupEvidence{Status: "succeeded", TerminationConfirmed: true, FinishedAt: started},
		StartedAt: started, UpdatedAt: started, FinalizedAt: started,
	}
	return result
}

func mutateResult(t *testing.T, evidence *SubjectEvidence, mutate func(*execution.ExecutionResult)) {
	t.Helper()
	var result execution.ExecutionResult
	if err := json.Unmarshal(evidence.ResultBytes, &result); err != nil {
		t.Fatal(err)
	}
	mutate(&result)
	for index, ref := range result.Tests.ReportArtifacts {
		content := reportEvidenceBytes(result.Tests.ExecutedTestIDs, result.Tests.FailedTestIDs, result.Tests.SkippedTestIDs)
		result.Tests.ReportArtifacts[index] = artifact(ref.ArtifactID, ref.MediaType, content)
		if index < len(evidence.Reports) {
			evidence.Reports[index] = ReportArtifactEvidence{Reference: result.Tests.ReportArtifacts[index], Bytes: content, ReconciliationStatus: CheckPass}
		}
	}
	evidence.ResultBytes = marshal(t, result)
	evidence.ResultRef = artifact(result.ResultID, execution.ExecutionResultMediaType, evidence.ResultBytes)
}

func replaceTestReport(t *testing.T, evidence *SubjectEvidence, content []byte) {
	t.Helper()
	var result execution.ExecutionResult
	if err := json.Unmarshal(evidence.ResultBytes, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Tests.ReportArtifacts) != 1 || len(evidence.Reports) != 1 {
		t.Fatalf("fixture must contain exactly one report: result=%+v evidence=%+v", result.Tests.ReportArtifacts, evidence.Reports)
	}
	ref := artifact(result.Tests.ReportArtifacts[0].ArtifactID, result.Tests.ReportArtifacts[0].MediaType, content)
	result.Tests.ReportArtifacts[0] = ref
	evidence.Reports[0] = ReportArtifactEvidence{Reference: ref, Bytes: content, ReconciliationStatus: CheckPass}
	evidence.ResultBytes = marshal(t, result)
	evidence.ResultRef = artifact(result.ResultID, execution.ExecutionResultMediaType, evidence.ResultBytes)
}

func reportEvidenceBytes(executed, failed, skipped []string) []byte {
	content, _ := json.Marshal(struct {
		Executed []string `json:"executed"`
		Failed   []string `json:"failed"`
		Skipped  []string `json:"skipped"`
	}{executed, failed, skipped})
	return content
}

func decodeSpec(t *testing.T, data []byte) execution.TaskSpec {
	t.Helper()
	spec, err := execution.DecodeTaskSpec(data)
	if err != nil {
		t.Fatal(err)
	}
	return spec
}

func artifact(id, mediaType string, data []byte) execution.Artifact {
	return execution.Artifact{ArtifactID: id, MediaType: mediaType, Digest: testDigest(string(data)), SizeBytes: int64(len(data))}
}

func testDigest(value string) string {
	digest := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(digest[:])
}

func analyzerIdentity() execution.Identity {
	return execution.Identity{Kind: "quality-analyzer", ID: "normalized-facts-test", Version: "1.0.0", Digest: testDigest("analyzer")}
}

func marshal(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func marshalMust(value any) []byte {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return encoded
}

func checkStatus(result Result, name string) CheckStatus {
	for _, check := range result.Checks {
		if check.Name == name {
			return check.Status
		}
	}
	return ""
}

func TestFailureRegisterFixtureHasUniqueCases(t *testing.T) {
	data, err := failureRegister.ReadFile(filepath.Join("testdata", "failure_register.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	seen := map[string]struct{}{}
	for _, item := range cases {
		if strings.TrimSpace(item.ID) == "" {
			t.Fatal("failure-register case has empty ID")
		}
		if _, exists := seen[item.ID]; exists {
			t.Fatalf("duplicate failure-register case %q", item.ID)
		}
		seen[item.ID] = struct{}{}
	}
	if len(cases) == 0 {
		t.Fatal("failure register is empty")
	}
	if _, err := os.Stat(filepath.Join("testdata", "failure_register.json")); err != nil {
		t.Fatal(err)
	}
}
