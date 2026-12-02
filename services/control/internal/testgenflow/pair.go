package testgenflow

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	if len(declared) == 0 {
		return "", false, nil
	}
	var mismatches []string
	for _, subject := range pair.Subjects {
		if declared[subject.Subject] == "fail" && subject.Succeeded {
			mismatches = append(mismatches, fmt.Sprintf("subject %s was declared to fail but passed", subject.Subject))
		}
	}
	if len(mismatches) == 0 {
		return "", false, nil
	}
	return "differential did not match the approved plan oracle: " + strings.Join(mismatches, "; ") + ". The test input does not discriminate between the pinned subjects; revise the input mechanism until the declared base/candidate outcomes are observed", true, nil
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
func declaredOutcomes(ctx context.Context, artifacts ArtifactReader, run Run, attempt int, paths []string) (map[string]string, string, error) {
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
				ExpectedOutcomes map[string]string `json:"expected_outcomes"`
			} `json:"scenarios"`
		} `json:"output"`
	}
	if json.Unmarshal(planRaw, &plan) != nil {
		return nil, "retained approved-plan result is malformed and cannot supply the declared oracle", nil
	}
	declared := map[string]string{}
	for _, scenario := range plan.Output.Scenarios {
		if !slices.Contains(paths, scenario.TestPath) {
			continue
		}
		for subject, expectation := range scenario.ExpectedOutcomes {
			switch expectation {
			case "fail":
				declared[subject] = "fail"
			case "pass", "any":
			default:
				return nil, fmt.Sprintf("approved plan declares an unsupported expected outcome %q for subject %s", expectation, subject), nil
			}
		}
	}
	return declared, "", nil
}
