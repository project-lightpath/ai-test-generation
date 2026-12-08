package testgenflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// SubjectOutcome records one immutable subject's execution outcome.
type SubjectOutcome struct {
	Subject     string `json:"subject"`
	Commit      string `json:"commit"`
	Succeeded   bool   `json:"succeeded"`
	EvidenceRef string `json:"evidence_ref"`
	Diagnostic  string `json:"diagnostic,omitempty"`
}

// PairEvidence is the provider-neutral differential phase document: the same
// admitted test artifact executed against both pinned subjects, with
// per-subject outcomes. Execution providers return this shape so oracle
// enforcement does not depend on a specific worker composition.
type PairEvidence struct {
	SchemaVersion        string           `json:"schema_version"`
	Phase                string           `json:"phase"`
	RunID                string           `json:"run_id"`
	ProfileDigest        string           `json:"profile_digest"`
	TestArtifactDigest   string           `json:"test_artifact_digest,omitempty"`
	PatchDigest          string           `json:"patch_digest,omitempty"`
	Subjects             []SubjectOutcome `json:"subjects"`
	Succeeded            bool             `json:"succeeded"`
	DifferentialObserved bool             `json:"differential_observed"`
	Diagnostic           string           `json:"diagnostic,omitempty"`
}

// ArtifactReader reads retained artifacts by digest. It is the minimal
// provider-neutral dependency for oracle enforcement.
type ArtifactReader interface {
	Get(ctx context.Context, ref string, maxBytes int64) ([]byte, error)
}

const maxOracleArtifactBytes = 32 << 20

// DifferentialOracleMismatch compares a successful focused differential pair
// against the approved plan's declared expected outcomes. Outcomes are
// tri-state and never infer success from unusable evidence:
//
//   - (diagnostic, true, nil): the observation conflicts with the declared
//     oracle -- a declared-fail subject passed, or retained evidence that
//     should carry the oracle is malformed or binds another run. The focused
//     observation must fail, not pass.
//   - ("", false, nil): no pair document or no declared oracle applies; the
//     observation stands on its own evidence.
//   - (error): the oracle evidence is temporarily unavailable (store read
//     failure). The observation cannot be evaluated yet; the caller retries
//     rather than recording success or failure.
func DifferentialOracleMismatch(ctx context.Context, artifacts ArtifactReader, run Run, work ExecutionRequest, result ExecutionResult) (string, bool, error) {
	if artifacts == nil {
		return "", false, nil
	}
	paths := work.ChangedTestPaths
	if len(paths) == 0 {
		paths = run.ChangedTestPaths
	}
	if len(paths) == 0 {
		return "", false, nil
	}
	raw, err := artifacts.Get(ctx, result.EvidenceRef, maxOracleArtifactBytes)
	if err != nil {
		return "", false, &WorkerFailure{Diagnostic: "focused pair evidence unavailable for oracle evaluation", Cause: fmt.Errorf("%w: %w", ErrWorkPending, err)}
	}
	if !isPairDocument(raw) {
		return "", false, nil
	}
	var pair PairEvidence
	artifactDigest := work.TestArtifactDigest
	if artifactDigest == "" && run.Candidate != nil {
		artifactDigest = run.Candidate.TestArtifactDigest
	}
	if json.Unmarshal(raw, &pair) != nil {
		return "retained focused pair evidence is malformed and cannot be evaluated against the approved plan oracle", true, nil
	}
	if len(pair.Subjects) != 2 || pair.ProfileDigest != run.Request.ProfileDigest || pair.TestArtifactDigest != artifactDigest {
		return "retained focused pair evidence conflicts with this run's profile or admitted candidate and cannot support the declared oracle", true, nil
	}
	if pair.RunID != run.RunID || pair.Phase != "focused_tests" {
		return "retained focused pair evidence is bound to a different run or phase and cannot support the declared oracle", true, nil
	}
	subjectCounts := map[string]int{}
	for _, subject := range pair.Subjects {
		subjectCounts[subject.Subject]++
	}
	if len(subjectCounts) != 2 || subjectCounts["base"] != 1 || subjectCounts["candidate"] != 1 {
		return "retained focused pair evidence does not record exactly one base and one candidate subject and cannot support the declared oracle", true, nil
	}
	declared, conflict, err := declaredOutcomes(ctx, artifacts, run, work.Attempt, paths)
	if err != nil {
		return "", false, err
	}
	if conflict != "" {
		return conflict, true, nil
	}
	if declared == nil {
		return "", false, nil
	}
	if len(declared.tests) > 0 {
		return checkFocusedTestOutcomes(ctx, artifacts, run, work.Attempt, pair, declared.tests)
	}
	var mismatches []string
	for _, subject := range pair.Subjects {
		if declared.subjects[subject.Subject] == "fail" && subject.Succeeded {
			mismatches = append(mismatches, fmt.Sprintf("subject %s was declared to fail but passed", subject.Subject))
		}
	}
	if len(mismatches) == 0 {
		return "", false, nil
	}
	return "differential did not match the approved plan oracle: " + strings.Join(mismatches, "; ") + ". The test input does not discriminate between the pinned subjects; revise the input mechanism until the declared base/candidate outcomes are observed", true, nil
}

func checkFocusedTestOutcomes(ctx context.Context, artifacts ArtifactReader, run Run, attempt int, pair PairEvidence, tests map[string]map[string]string) (string, bool, error) {
	var approved []string
	for i := len(run.Reviews) - 1; i >= 0; i-- {
		review := run.Reviews[i]
		if review.Attempt == attempt && review.Stage == "code" && review.Action == "approve" {
			approved = review.ExpectedTestIDs
			break
		}
	}
	if !slices.Equal(slices.Sorted(slices.Values(approved)), slices.Sorted(maps.Keys(tests))) {
		return "approved Plan oracle does not cover the exact Code-approved test inventory", true, nil
	}
	sameIDs := func(a, b []string) bool {
		return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
	}
	for _, subject := range pair.Subjects {
		var failures []string
		for _, id := range approved {
			if tests[id][subject.Subject] == "fail" {
				failures = append(failures, id)
			}
		}
		var receipt struct {
			Subject, Phase string
			Commit         string `json:"source_commit"`
			ProfileDigest  string `json:"profile_digest"`
			TestDigest     string `json:"test_artifact_digest"`
			ExitCode       *int   `json:"exit_code"`
			Succeeded      bool   `json:"succeeded"`
			Partial        bool   `json:"partial"`
			Summary        struct {
				Complete   bool     `json:"evidence_complete"`
				Executed   []string `json:"executed_test_ids"`
				Failed     []string `json:"failed_test_ids"`
				Assertions []string `json:"assertion_failed_test_ids"`
				Skipped    []string `json:"skipped_test_ids"`
			} `json:"summary"`
		}
		raw, err := artifacts.Get(ctx, subject.EvidenceRef, maxOracleArtifactBytes)
		if err != nil {
			return "", false, &WorkerFailure{Diagnostic: "focused subject evidence unavailable for oracle evaluation", Cause: fmt.Errorf("%w: %w", ErrWorkPending, err)}
		}
		if json.Unmarshal(raw, &receipt) != nil || receipt.Subject != subject.Subject || receipt.Commit != subject.Commit ||
			receipt.Phase != pair.Phase || receipt.ProfileDigest != pair.ProfileDigest || receipt.TestDigest != pair.TestArtifactDigest ||
			receipt.Partial || !receipt.Summary.Complete || len(receipt.Summary.Skipped) != 0 || !sameIDs(receipt.Summary.Executed, approved) {
			return "focused " + subject.Subject + " evidence does not bind the exact Code-approved test inventory", true, nil
		}
		if receipt.Succeeded != subject.Succeeded || subject.Succeeded != (len(failures) == 0) ||
			!sameIDs(receipt.Summary.Failed, failures) || !sameIDs(receipt.Summary.Assertions, failures) {
			return "focused " + subject.Subject + " did not match the approved Plan's per-test assertion outcomes", true, nil
		}
		if receipt.ExitCode == nil || (*receipt.ExitCode == 0) != (len(receipt.Summary.Failed) == 0) {
			return "focused " + subject.Subject + " worker exit does not match retained JUnit outcomes", true, nil
		}
	}
	return "", false, nil
}

// isPairDocument distinguishes differential pair evidence from single-subject
// evidence: any focused document that claims a subjects field must be a
// well-formed, correctly binding pair, so a truncated or corrupt pair
// document is still detected as intended pair evidence and fails closed.
func isPairDocument(raw []byte) bool {
	return bytes.Contains(raw, []byte(`"subjects"`))
}

// declaredOutcomes reads the approved plan's declared expected_outcomes for
// the scenarios the admitted candidate implemented. Plan output is untrusted
// data: it was human-approved, and here it can only require an observation to
// fail. An approved plan whose retained evidence is malformed or declares
// unsupported expectation values is conflicting evidence and fails the
// observation rather than disabling the check.
type pairOracle struct {
	subjects map[string]string
	tests    map[string]map[string]string
}

func declaredOutcomes(ctx context.Context, artifacts ArtifactReader, run Run, attempt int, paths []string) (*pairOracle, string, error) {
	planRef := ""
	for i := len(run.Reviews) - 1; i >= 0; i-- {
		review := run.Reviews[i]
		if review.Stage == "plan" && review.Action == "approve" && review.Attempt == attempt {
			planRef = review.ArtifactRef
			break
		}
	}
	if planRef == "" {
		return nil, "", nil
	}
	stageRaw, err := artifacts.Get(ctx, planRef, maxOracleArtifactBytes)
	if err != nil {
		return nil, "", &WorkerFailure{Diagnostic: "approved plan evidence unavailable for oracle evaluation", Cause: fmt.Errorf("%w: %w", ErrWorkPending, err)}
	}
	var stage struct {
		ResultRef string `json:"result_ref"`
	}
	if json.Unmarshal(stageRaw, &stage) != nil {
		return nil, "retained approved-plan evidence is malformed and cannot supply the declared oracle", nil
	}
	if stage.ResultRef == "" {
		return nil, "retained approved-plan evidence lacks its result reference and cannot supply the declared oracle", nil
	}
	planRaw, err := artifacts.Get(ctx, stage.ResultRef, maxOracleArtifactBytes)
	if err != nil {
		return nil, "", &WorkerFailure{Diagnostic: "approved plan result unavailable for oracle evaluation", Cause: fmt.Errorf("%w: %w", ErrWorkPending, err)}
	}
	var plan struct {
		Output struct {
			Scenarios []struct {
				TestPath         string            `json:"test_path"`
				TestIDs          []string          `json:"test_ids"`
				ExpectedOutcomes map[string]string `json:"expected_outcomes"`
			} `json:"scenarios"`
		} `json:"output"`
	}
	if json.Unmarshal(planRaw, &plan) != nil {
		return nil, "retained approved-plan result is malformed and cannot supply the declared oracle", nil
	}
	declared := &pairOracle{subjects: map[string]string{}, tests: map[string]map[string]string{}}
	unmapped := false
	for _, scenario := range plan.Output.Scenarios {
		if !slices.Contains(paths, scenario.TestPath) {
			continue
		}
		unmapped = unmapped || len(scenario.TestIDs) == 0
		for subject, expectation := range scenario.ExpectedOutcomes {
			switch expectation {
			case "fail":
				declared.subjects[subject] = "fail"
			case "pass", "any":
			default:
				return nil, fmt.Sprintf("approved plan declares an unsupported expected outcome %q for subject %s", expectation, subject), nil
			}
		}
		for _, id := range scenario.TestIDs {
			base, candidate := scenario.ExpectedOutcomes["base"], scenario.ExpectedOutcomes["candidate"]
			if base == "any" || candidate == "any" {
				return nil, "approved Plan requires concrete pass or fail outcomes for selected differential test mappings", nil
			}
			if id == "" || declared.tests[id] != nil || len(scenario.ExpectedOutcomes) != 2 ||
				(base != "pass" && base != "fail") || (candidate != "pass" && candidate != "fail") {
				return nil, "approved Plan has ambiguous per-test outcomes", nil
			}
			declared.tests[id] = scenario.ExpectedOutcomes
		}
	}
	if unmapped && len(declared.tests) > 0 {
		return nil, "approved Plan mixes subject-level and per-test outcomes for selected differential scenarios", nil
	}
	return declared, "", nil
}
