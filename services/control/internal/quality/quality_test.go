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
	for _, invalid := range []string{`{"tests/A.java":null}`, `{"tests/A.java":""}{}`} {
		if _, err := decodeSourceMap([]byte(invalid)); err == nil {
			t.Fatalf("accepted malformed source map %s", invalid)
		}
	}
	if files, err := decodeSourceMap([]byte(`{"tests/A.java":""}`)); err != nil || len(files) != 1 || files["tests/A.java"] != "" {
		t.Fatalf("empty file was not preserved: %v, %v", files, err)
	}
}

func TestAnalyzeJavaDetectsAssertionsTargetsAndWeakening(t *testing.T) {
	identity := analyzerIdentity()
	tests := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertEquals; import com.acme.Target; class GeneratedTest { @Test void detectsTarget() { assertEquals(\"ok\", new Target().handle()); } }"}`)
	baseline := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertEquals; import static org.junit.jupiter.api.Assertions.assertNotNull; class GeneratedTest { @Test void detectsTarget() { assertEquals(\"ok\", new Target().handle()); assertNotNull(new Target()); } }"}`)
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

func TestAnalyzeJavaCountsAssertJFluentAssertionsAsStrong(t *testing.T) {
	tests := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import static org.assertj.core.api.Assertions.assertThat; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { assertThat(new Target().handle()).as(\"result\").isEqualTo(\"ok\"); } }"}`)
	baseline := []byte(`{"src/test/java/sample/OldTest.java":"package sample; class OldTest {}"}`)
	analysis, err := AnalyzeJavaArtifacts(tests, baseline, analyzerIdentity(), digest(tests), digest(baseline))
	if err != nil || analysis.Unsupported != "" || len(analysis.Tests) != 1 {
		t.Fatalf("AssertJ analysis=%+v err=%v", analysis, err)
	}
	fact := analysis.Tests[0]
	if fact.AssertionCount != 1 || fact.StrongAssertions != 1 || !fact.AssertionAnalysisComplete || !slices.Contains(fact.Assertions[0].TargetCalls, "com.example.Target#handle") {
		t.Fatalf("AssertJ fluent assertion facts = %+v", fact)
	}
}

func TestJavaLineCommentsDoNotContributeAssertionOrTargetFacts(t *testing.T) {
	tests := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertEquals; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { assertEquals(\"ok\", new Target().handle()); // assertFalse(true); new Other().fake();\n } }"}`)
	baseline := []byte(`{"src/test/java/sample/OldTest.java":"class OldTest {}"}`)
	analysis, err := AnalyzeJavaArtifacts(tests, baseline, analyzerIdentity(), digest(tests), digest(baseline))
	if err != nil || analysis.Unsupported != "" || len(analysis.Tests) != 1 {
		t.Fatalf("comment analysis=%+v err=%v", analysis, err)
	}
	fact := analysis.Tests[0]
	if fact.AssertionCount != 1 || slices.Contains(fact.TargetCalls, "sample.Other#fake") || !slices.Contains(fact.TargetCalls, "com.example.Target#handle") {
		t.Fatalf("comment text contributed Java facts: %+v", fact)
	}
}

func TestJavaCRCommentsEndBeforeNextStatement(t *testing.T) {
	before := `package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertEquals; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { `
	after := `assertEquals("ok", new Target().handle()); } }`
	file := SourceFile{Path: "tests/GeneratedTest.java", Content: []byte(before + "// comment\r" + after), Base: []byte(before + after)}
	analysis := AnalyzeJava([]SourceFile{file}, analyzerIdentity(), digest(file.Content), digest(file.Base))
	if analysis.Unsupported != "" || len(analysis.Tests) != 1 {
		t.Fatalf("CR-only analysis = %+v", analysis)
	}
	fact := analysis.Tests[0]
	if fact.AssertionCount != 1 || !fact.HadPreviousTest || fact.Fingerprint != fact.PreviousFingerprint {
		t.Fatalf("CR comment affected analysis or fingerprint: %+v", fact)
	}
}

func TestJavaAssertionReceiversUseMethodScopeAndEnclosingFields(t *testing.T) {
	source := `package sample; import org.junit.jupiter.api.Test; import org.junit.jupiter.api.Assertions;
		import com.example.Target; import com.other.Other;
		class GeneratedTest { Other subject;
			@Test void detectsTarget() {
				Target subject = new Target();
				Assertions.assertEquals("ok", subject.handle());
				Assertions.assertEquals("ok", this . subject.handle());
			}
			@Test void usesField() { Assertions.assertEquals("ok", subject.handle()); }
			class Nested { Target subject;
				@Test void usesNestedField() { org.junit.jupiter.api.Assertions.assertEquals("ok", subject.handle()); }
			}
		}`
	methods, err := parseJavaTests("tests/GeneratedTest.java", source)
	if err != nil || len(methods) != 3 {
		t.Fatalf("parsed methods = %+v, err=%v", methods, err)
	}
	want := [][]string{{"com.example.Target#handle", "com.other.Other#handle"}, {"com.other.Other#handle"}, {"com.example.Target#handle"}}
	for i, method := range methods {
		fact := method.fact
		if !fact.AssertionAnalysisComplete || !fact.TargetAnalysisComplete || len(fact.Assertions) != len(want[i]) {
			t.Fatalf("receiver facts = %+v", fact)
		}
		for j, assertion := range fact.Assertions {
			if !slices.Equal(assertion.TargetCalls, []string{want[i][j]}) || !slices.Contains(fact.TargetCalls, want[i][j]) {
				t.Fatalf("assertion %d of %s calls %v, method calls %v; want %s", j, fact.ID, assertion.TargetCalls, fact.TargetCalls, want[i][j])
			}
		}
	}
}

func TestJavaLanguageAssertOnlyCreditsCondition(t *testing.T) {
	for _, test := range []struct {
		statement string
		complete  bool
		calls     []string
	}{
		{`assert(flag) : new Target().message();`, true, nil},
		{`assert new Target().isReady() : new Target().message();`, true, []string{"com.example.Target#isReady"}},
		{`assert flag ? true : false : new Target().message();`, false, nil},
	} {
		t.Run(test.statement, func(t *testing.T) {
			source := `package sample; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { boolean flag = true; ` + test.statement + ` } }`
			methods, err := parseJavaTests("tests/GeneratedTest.java", source)
			if err != nil || len(methods) != 1 {
				t.Fatalf("parsed methods = %+v, err=%v", methods, err)
			}
			fact := methods[0].fact
			if fact.AssertionAnalysisComplete || !slices.Contains(fact.TargetCalls, "com.example.Target#message") {
				t.Fatalf("unexpected condition/message facts: %+v", fact)
			}
			if test.complete && (len(fact.Assertions) != 1 || !slices.Equal(fact.Assertions[0].TargetCalls, test.calls)) || !test.complete && len(fact.Assertions) != 0 {
				t.Fatalf("assertion facts = %+v, want target calls %v", fact.Assertions, test.calls)
			}
		})
	}
}

func TestAnalyzeJavaRejectsTrivialAssertionAsQualityFailure(t *testing.T) {
	identity := analyzerIdentity()
	tests := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertTrue; class GeneratedTest { @Test void detectsTarget() { assertTrue(true); new Target().handle(); } }"}`)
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

func TestJavaReceiverUsesFieldTypeInsteadOfShadowingLocal(t *testing.T) {
	tests := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertEquals; import com.example.Target; import com.other.Other; class GeneratedTest { Other subject; @Test void detectsTarget() { Target subject = new Target(); assertEquals(\"ok\", this.subject.handle()); } }"}`)
	baseline := []byte(`{"src/test/java/sample/OldTest.java":"package sample; class OldTest {}"}`)
	analysis, err := AnalyzeJavaArtifacts(tests, baseline, analyzerIdentity(), digest(tests), digest(baseline))
	if err != nil || analysis.Unsupported != "" || len(analysis.Tests) != 1 {
		t.Fatalf("field-shadow analysis=%+v err=%v", analysis, err)
	}
	fact := analysis.Tests[0]
	if !slices.Contains(fact.TargetCalls, "com.other.Other#handle") || slices.Contains(fact.TargetCalls, "com.example.Target#handle") || !fact.TargetAnalysisComplete {
		t.Fatalf("receiver attributed to wrong Java type: calls=%v complete=%t", fact.TargetCalls, fact.TargetAnalysisComplete)
	}
}

func TestAssertThrowsTypeChangesAreNotConsideredNonWeakening(t *testing.T) {
	tests := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertThrows; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { assertThrows(Exception.class, () -> new Target().handle()); } }"}`)
	baseline := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertThrows; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { assertThrows(IllegalArgumentException.class, () -> new Target().handle()); } }"}`)
	analysis, err := AnalyzeJavaArtifacts(tests, baseline, analyzerIdentity(), digest(tests), digest(baseline))
	if err != nil || analysis.Unsupported != "" || len(analysis.Tests) != 1 {
		t.Fatalf("assertThrows analysis=%+v err=%v", analysis, err)
	}
	fact := analysis.Tests[0]
	if len(fact.Assertions) != 1 || fact.Assertions[0].ExpectedExceptionType == "" || assertionsNotWeaker(fact.PreviousAssertionFacts, fact.Assertions) {
		t.Fatalf("broadened assertThrows was not detected: %+v", fact)
	}
}

func TestAssertionReplacementsMustPreserveExistingAssertionStrength(t *testing.T) {
	for _, test := range []struct {
		before, after string
		status        CheckStatus
	}{
		{`assertEquals("ok", new Target().handle());`, `assertEquals("ok", /* comment */ new Target().handle());`, CheckPass},
		{`assertEquals("ok", new Target().handle());`, `assertEquals("different", new Target().handle());`, CheckInconclusive},
		{`assertEquals("ok", new Target().handle());`, `assertNotEquals("ok", new Target().handle());`, CheckInconclusive},
		{`assertThat(new Target().handle()).isEqualTo("ok");`, `assertThat(new Target().handle()).isNotNull();`, CheckInconclusive},
	} {
		t.Run(test.after, func(t *testing.T) {
			input := validInput(t)
			prefix := `package sample; import com.example.Target; import static org.junit.jupiter.api.Assertions.assertEquals;
				import static org.junit.jupiter.api.Assertions.assertNotEquals; import static org.assertj.core.api.Assertions.assertThat;
				class GeneratedTest { @Test void detectsTarget() { `
			file := SourceFile{Path: "tests/GeneratedTest.java", Content: []byte(prefix + test.after + ` } }`), Base: []byte(prefix + test.before + ` } }`)}
			input.Analysis = AnalyzeJava([]SourceFile{file}, analyzerIdentity(), input.Generation.Tests.Digest, input.Generation.BaselineTests.Digest)
			if got := analysisStatus(input); got != test.status {
				t.Fatalf("quality status = %s, want %s; analysis=%+v", got, test.status, input.Analysis)
			}
		})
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

func TestJavaAnalyzerRejectsUnresolvedAssertionAPIsAndOverloads(t *testing.T) {
	for name, source := range map[string]string{
		"unresolved helper named assert":         `package sample; import org.junit.jupiter.api.Test; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { assertEquals("ok", new Target().handle()); } }`,
		"target call in overloaded message slot": `package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertEquals; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { assertEquals("ok", "ok", new Target().handle()); } }`,
	} {
		t.Run(name, func(t *testing.T) {
			tests := marshal(t, map[string]string{"src/test/java/sample/GeneratedTest.java": source})
			baseline := []byte(`{"src/test/java/sample/OldTest.java":"package sample; class OldTest {}"}`)
			analysis, err := AnalyzeJavaArtifacts(tests, baseline, analyzerIdentity(), digest(tests), digest(baseline))
			if err != nil || analysis.Unsupported != "" || len(analysis.Tests) != 1 || analysis.Tests[0].AssertionAnalysisComplete {
				t.Fatalf("ambiguous assertion was not marked incomplete: analysis=%+v err=%v", analysis, err)
			}
		})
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

func TestJUnitErrorsAndRetriesDoNotCorroborateAssertionFailure(t *testing.T) {
	for _, test := range []struct{ marker, reason string }{
		{"error", "execution error"},
		{"rerunFailure", "retry or flaky"}, {"rerunError", "retry or flaky"},
		{"flakyFailure", "retry or flaky"}, {"flakyError", "retry or flaky"},
	} {
		t.Run(test.marker, func(t *testing.T) {
			input := validInput(t)
			original := input.Base.Reports[0].Bytes
			replaceTestReport(t, &input.Base, []byte(strings.Replace(string(original), "<failure ", "<"+test.marker+" ", 1)))
			result := Evaluate(input)
			if result.Outcome != OutcomeInconclusive || checkStatus(result, "evidence-completeness") != CheckInconclusive || !strings.Contains(result.Checks[0].Reason, test.reason) {
				t.Fatalf("%s was credited as assertion failure: outcome=%s, checks=%+v", test.marker, result.Outcome, result.Checks)
			}
		})
	}
}

func TestJUnitSkippedCasesReconcileSeparatelyFromExecutedCases(t *testing.T) {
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
		content := junitReportBytes([]string{id}, nil, nil)
		ref := artifact(fmt.Sprintf("report-candidate-%d", i), "application/xml", content)
		input.Candidate.Reports = append(input.Candidate.Reports, ReportArtifactEvidence{Reference: ref, Bytes: content})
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

func TestExecutionReportsMustContainAndMatchReportedTests(t *testing.T) {
	for name, content := range map[string][]byte{
		"empty suite":   []byte(`<testsuite/>`),
		"wrong outcome": junitReportBytes([]string{generatedTestID}, nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			input := validInput(t)
			replaceTestReport(t, &input.Base, content)
			result := Evaluate(input)
			if result.Outcome != OutcomeInconclusive || checkStatus(result, "evidence-completeness") != CheckInconclusive {
				t.Fatalf("inconsistent report outcome=%q checks=%+v", result.Outcome, result.Checks)
			}
		})
	}
}

func TestExecutionReportBytesMustMatchTheirDigest(t *testing.T) {
	input := validInput(t)
	input.Base.Reports[0].Bytes = []byte(`<testsuite/>`)
	result := Evaluate(input)
	if result.Outcome != OutcomeInconclusive || checkStatus(result, "evidence-completeness") != CheckInconclusive {
		t.Fatalf("tampered report outcome=%q checks=%+v", result.Outcome, result.Checks)
	}
}

func TestExecutionReportsAreBounded(t *testing.T) {
	input := validInput(t)
	report := junitReportBytes([]string{generatedTestID}, []string{generatedTestID}, nil)
	content := append(report, []byte(strings.Repeat(" ", 10_000_000-len(report)))...)
	replaceTestReport(t, &input.Base, content)
	result := Evaluate(input)
	if result.Outcome != OutcomeFixedBehavior || checkStatus(result, "evidence-completeness") != CheckPass {
		t.Fatalf("report at the size limit was rejected: outcome=%q checks=%+v", result.Outcome, result.Checks)
	}
	replaceTestReport(t, &input.Base, append(content, ' '))
	result = Evaluate(input)
	for _, check := range result.Checks {
		if check.Name == "evidence-completeness" && check.Status == CheckInconclusive && strings.Contains(check.Reason, "exceeds the analyzer size bound") && result.Outcome == OutcomeInconclusive {
			return
		}
	}
	t.Fatalf("oversized report was not rejected by size check: outcome=%q checks=%+v", result.Outcome, result.Checks)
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
	priorBaseline := artifact("earlier-baseline", "application/vnd.atg.base-files+json", priorBytes)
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
	analysis, err := AnalyzeJavaArtifacts(input.Generation.TestsBytes, priorBytes, analyzerIdentity(), input.Generation.Tests.Digest, priorBaseline.Digest)
	if err != nil || analysis.Unsupported != "" {
		t.Fatalf("substitute baseline did not analyze: %v, %s", err, analysis.Unsupported)
	}
	input.Analysis = analysis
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
	testsBytes := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertEquals; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { assertEquals(\"ok\", new Target().handle()); } }"}`)
	baselineBytes := []byte(`{}`)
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
		Base: SubjectEvidence{
			TaskStatus: "failed", SpecificationBytes: baseSpecBytes, ResultBytes: baseResultBytes,
			ResultRef:           artifact("result-base", execution.ExecutionResultMediaType, baseResultBytes),
			Reports:             []ReportArtifactEvidence{{Reference: baseResult.Tests.ReportArtifacts[0], Bytes: junitReportBytes([]string{generatedTestID}, []string{generatedTestID}, nil)}},
			CurrentTaskRevision: 2,
		},
		Candidate: SubjectEvidence{
			TaskStatus: "completed", SpecificationBytes: candidateSpecBytes, ResultBytes: candidateResultBytes,
			ResultRef:           artifact("result-candidate", execution.ExecutionResultMediaType, candidateResultBytes),
			Reports:             []ReportArtifactEvidence{{Reference: candidateResult.Tests.ReportArtifacts[0], Bytes: junitReportBytes([]string{generatedTestID}, nil, nil)}},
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
			ReportArtifacts: []execution.Artifact{artifact("report-"+spec.SubjectRole, "application/xml", junitReportBytes([]string{generatedTestID}, failed, nil))},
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
		content := junitReportBytes(result.Tests.ExecutedTestIDs, result.Tests.FailedTestIDs, result.Tests.SkippedTestIDs)
		result.Tests.ReportArtifacts[index] = artifact(ref.ArtifactID, ref.MediaType, content)
		if index < len(evidence.Reports) {
			evidence.Reports[index] = ReportArtifactEvidence{Reference: result.Tests.ReportArtifacts[index], Bytes: content}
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
	evidence.Reports[0] = ReportArtifactEvidence{Reference: ref, Bytes: content}
	evidence.ResultBytes = marshal(t, result)
	evidence.ResultRef = artifact(result.ResultID, execution.ExecutionResultMediaType, evidence.ResultBytes)
}

func junitReportBytes(executed, failed, skipped []string) []byte {
	failedIDs, skippedIDs := map[string]struct{}{}, map[string]struct{}{}
	for _, id := range failed {
		failedIDs[id] = struct{}{}
	}
	for _, id := range skipped {
		skippedIDs[id] = struct{}{}
	}
	var report strings.Builder
	fmt.Fprintf(&report, `<testsuite tests="%d" failures="%d" skipped="%d">`, len(executed)+len(skipped), len(failed), len(skipped))
	for _, id := range slices.Concat(executed, skipped) {
		className, methodName, _ := strings.Cut(id, "#")
		fmt.Fprintf(&report, `<testcase classname="%s" name="%s">`, className, methodName)
		if _, ok := failedIDs[id]; ok {
			report.WriteString(`<failure message="assertion failed"/>`)
		}
		if _, ok := skippedIDs[id]; ok {
			report.WriteString(`<skipped/>`)
		}
		report.WriteString(`</testcase>`)
	}
	report.WriteString(`</testsuite>`)
	return []byte(report.String())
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
