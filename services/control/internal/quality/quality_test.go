package quality

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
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
				mutateResult(t, &input.Base, func(result *execution.ExecutionResult) {
					result.Status = execution.ResultCompleted
					result.ObservedOutcome = execution.ResultCompleted
					result.FailureCategory = ""
					result.Tests.FailedTestIDs = []string{}
					result.Phases[0].Status = "succeeded"
					result.Phases[0].FailureCategory = ""
				})
			case "candidate-does-not-pass-as-approved":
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
				input.Analysis.Tests = append(input.Analysis.Tests, duplicate)
			case "assertion-free-test":
				input.Analysis.Tests[0].AssertionCount = 0
			case "weakened-existing-test":
				input.Analysis.Tests[0].HadPreviousTest = true
				input.Analysis.Tests[0].PreviousAssertions = 2
				input.Analysis.Tests[0].PreviousStrong = 2
			case "wrong-target-receiver":
				input.Analysis.Tests[0].TargetCalls = []string{"com.other.Other#handle"}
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

func TestAnalyzeJavaArtifactsRejectsUnsupportedAndDuplicatePaths(t *testing.T) {
	identity := analyzerIdentity()
	base := []byte(`{"src/test/java/sample/OldTest.java":"package sample; class OldTest {}"}`)
	for name, tests := range map[string][]byte{
		"unsupported language": []byte(`{"tests/test_case.py":"def test_it(): pass"}`),
		"unsafe path":          []byte(`{"tests/../GeneratedTest.java":"class GeneratedTest {}"}`),
	} {
		t.Run(name, func(t *testing.T) {
			analysis, err := AnalyzeJavaArtifacts(tests, base, identity, digest(tests), digest(base))
			if name == "unsupported language" {
				if err != nil || analysis.Unsupported == "" {
					t.Fatalf("analysis=%+v err=%v", analysis, err)
				}
				return
			}
			if err == nil {
				t.Fatal("unsafe source path accepted")
			}
		})
	}
	duplicate := []byte(`{"tests/A.java":"class A {}","tests/A.java":"class A {}"}`)
	if _, err := AnalyzeJavaArtifacts(duplicate, base, identity, digest(duplicate), digest(base)); err == nil {
		t.Fatal("duplicate source path accepted")
	}
}

func TestAnalyzeJavaDetectsAssertionsTargetsAndWeakening(t *testing.T) {
	identity := analyzerIdentity()
	tests := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import com.acme.Target; class GeneratedTest { @Test void detectsTarget() { assertEquals(\"ok\", new Target().handle()); } }"}`)
	baseline := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; class GeneratedTest { @Test void detectsTarget() { assertEquals(\"ok\", new Target().handle()); assertNotNull(new Target()); } }"}`)
	analysis, err := AnalyzeJavaArtifacts(tests, baseline, identity, digest(tests), digest(baseline))
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Unsupported != "" || len(analysis.Tests) != 1 || analysis.Tests[0].ID != generatedTestID {
		t.Fatalf("unexpected analysis: %+v", analysis)
	}
	fact := analysis.Tests[0]
	if fact.AssertionCount != 1 || fact.StrongAssertions != 1 || !fact.HadPreviousTest || fact.PreviousAssertions != 2 || fact.PreviousStrong != 1 {
		t.Fatalf("assertion facts = %+v", fact)
	}
	if !slices.Contains(fact.Symbols, "handle") {
		t.Fatalf("target method not observed: %v", fact.Symbols)
	}
	if !slices.Contains(fact.TargetCalls, "com.acme.Target#handle") || !fact.TargetAnalysisComplete {
		t.Fatalf("qualified target calls = %v, complete %t", fact.TargetCalls, fact.TargetAnalysisComplete)
	}
}

func TestAnalyzeJavaRejectsTrivialAssertionAsQualityFailure(t *testing.T) {
	identity := analyzerIdentity()
	tests := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; class GeneratedTest { @Test void detectsTarget() { assertTrue(true); new Target().handle(); } }"}`)
	baseline := []byte(`{"src/test/java/sample/OldTest.java":"package sample; class OldTest {}"}`)
	analysis, err := AnalyzeJavaArtifacts(tests, baseline, identity, digest(tests), digest(baseline))
	if err != nil {
		t.Fatal(err)
	}
	input := validInput(t)
	input.Analysis.Tests[0].TrivialAssertions = analysis.Tests[0].TrivialAssertions
	if got := checkStatus(Evaluate(input), "generated-test-quality"); got != CheckFail {
		t.Fatalf("assertion quality check = %q, want fail; analysis=%+v", got, analysis)
	}
}

func TestWrongReceiverCannotSatisfyQualifiedTargetObjective(t *testing.T) {
	input := validInput(t)
	input.Analysis.Tests[0].TargetCalls = []string{"com.other.Other#handle"}
	input.Analysis.Tests[0].TargetAnalysisComplete = true
	if got := checkStatus(Evaluate(input), "generated-test-quality"); got != CheckFail {
		t.Fatalf("wrong receiver quality status = %q, want fail", got)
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

func TestAnalyzeJavaRejectsMalformedSourceAsInconclusive(t *testing.T) {
	identity := analyzerIdentity()
	tests := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; class GeneratedTest { @Test void test() { assertTrue(true);"}`)
	baseline := []byte(`{"src/test/java/sample/OldTest.java":"package sample; class OldTest {}"}`)
	analysis, err := AnalyzeJavaArtifacts(tests, baseline, identity, digest(tests), digest(baseline))
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Unsupported == "" {
		t.Fatalf("malformed source was not marked unsupported: %+v", analysis)
	}
}

func validInput(t *testing.T) Input {
	t.Helper()
	now := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)
	testsBytes := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { assertEquals(\"ok\", new Target().handle()); } }"}`)
	baselineBytes := []byte(`{"src/test/java/sample/OldTest.java":"package sample; class OldTest {}"}`)
	tests := artifact("materialized-tests", "application/vnd.atg.materialized-tests+json", testsBytes)
	baseline := artifact("baseline-tests", "application/vnd.atg.base-files+json", baselineBytes)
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
	analysis, err := AnalyzeJavaArtifacts(testsBytes, baselineBytes, analyzerIdentity(), tests.Digest, baseline.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if analysis.Unsupported != "" {
		t.Fatalf("test fixture is unsupported: %s", analysis.Unsupported)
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
		Base:      SubjectEvidence{SpecificationBytes: baseSpecBytes, ResultBytes: baseResultBytes, ResultRef: artifact("result-base", execution.ExecutionResultMediaType, baseResultBytes), CurrentTaskRevision: 2},
		Candidate: SubjectEvidence{SpecificationBytes: candidateSpecBytes, ResultBytes: candidateResultBytes, ResultRef: artifact("result-candidate", execution.ExecutionResultMediaType, candidateResultBytes), CurrentTaskRevision: 2},
		Analysis:  analysis, PolicyID: "quality-policy-v1", PolicyDigest: testDigest("quality-policy"), EvaluatedAt: now,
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
		"subject_materializations": []map[string]any{
			{"subject": base.Subject.Identity, "test_digest": tests.Digest},
			{"subject": candidate.Subject.Identity, "test_digest": tests.Digest},
		},
		"changed_files": changed, "status": "verified", "created_at": now.UTC().Format(time.RFC3339Nano),
		"model": model, "model_endpoint": endpoint, "tool": tool, "worker": worker,
		"prompt_digest": testDigest("prompt"), "config_digest": testDigest("config"), "invocation_digest": testDigest("invocation"),
		"attempts": []map[string]any{{
			"attempt": 1, "input_digest": testDigest("input"), "output_digest": testDigest("output"),
			"patch_artifact_id": patch.ArtifactID, "materialized_artifact_id": tests.ArtifactID, "base_artifact_id": baseline.ArtifactID,
			"changed_files": changed, "model": model, "model_endpoint": endpoint, "tool": tool, "worker": worker,
			"prompt_digest": testDigest("prompt"), "config_digest": testDigest("config"), "invocation_digest": testDigest("invocation"),
			"status": "verified", "checks": checks,
		}},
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
			ReportArtifacts: []execution.Artifact{{ArtifactID: "report-" + spec.SubjectRole, MediaType: "application/xml", Digest: testDigest("report-" + spec.SubjectRole)}},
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
	evidence.ResultBytes = marshal(t, result)
	evidence.ResultRef = artifact(result.ResultID, execution.ExecutionResultMediaType, evidence.ResultBytes)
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
	return execution.Identity{Kind: "quality-analyzer", ID: "java-source", Version: "1.0.0", Digest: testDigest("analyzer")}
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
