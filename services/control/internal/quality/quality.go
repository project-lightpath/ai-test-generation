package quality

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
)

const GateVersion = "1.0.1"

type Outcome string

const (
	OutcomeValidated     Outcome = "validated"
	OutcomeFixedBehavior Outcome = "fixed_behavior"
	OutcomeFailed        Outcome = "failed"
	OutcomeBlocked       Outcome = "blocked"
	OutcomeInconclusive  Outcome = "inconclusive"
	OutcomeStatedGap     Outcome = "stated_gap"
)

type CheckStatus string

const (
	CheckPass         CheckStatus = "pass"
	CheckFail         CheckStatus = "fail"
	CheckInconclusive CheckStatus = "inconclusive"
	CheckNotRun       CheckStatus = "not_run"
)

type Check struct {
	Name         string      `json:"name"`
	Status       CheckStatus `json:"status"`
	EvidenceRefs []string    `json:"evidence_refs,omitempty"`
	Reason       string      `json:"reason,omitempty"`
}

type Limitation struct {
	Code        string `json:"code"`
	Description string `json:"description"`
	Severity    string `json:"severity,omitempty"`
}

type Result struct {
	Contract              string               `json:"contract"`
	Version               string               `json:"version"`
	QualityID             string               `json:"quality_id"`
	RunID                 string               `json:"run_id"`
	PairID                string               `json:"pair_id,omitempty"`
	GenerationID          string               `json:"generation_id,omitempty"`
	PlanID                string               `json:"plan_id,omitempty"`
	PlanRevision          int64                `json:"plan_revision,omitempty"`
	EvaluatedRevision     int64                `json:"evaluated_revision"`
	DecisionRevision      int64                `json:"decision_revision"`
	BaseTaskRevision      int64                `json:"base_task_revision"`
	CandidateTaskRevision int64                `json:"candidate_task_revision"`
	ComparisonMode        string               `json:"comparison_mode"`
	EvaluatedAt           string               `json:"evaluated_at"`
	GateVersion           string               `json:"gate_version"`
	PolicyID              string               `json:"policy_id"`
	PolicyDigest          string               `json:"policy_digest"`
	InputDigest           string               `json:"input_digest"`
	InputRefs             []execution.Artifact `json:"input_refs"`
	ExecutionRefs         []string             `json:"execution_refs"`
	GenerationWorker      execution.Identity   `json:"generation_worker"`
	Analyzer              execution.Identity   `json:"analyzer"`
	Checks                []Check              `json:"checks"`
	Outcome               Outcome              `json:"outcome"`
	Limitations           []Limitation         `json:"limitations,omitempty"`
}

type Objective struct {
	Ref              string            `json:"objective_ref"`
	Disposition      string            `json:"disposition"`
	Reason           string            `json:"reason,omitempty"`
	TargetSymbols    []string          `json:"target_symbols,omitempty"`
	TestIDs          []string          `json:"test_ids,omitempty"`
	ExpectedOutcomes []ExpectedOutcome `json:"expected_outcomes,omitempty"`
}

type Plan struct {
	ID            string
	RunID         string
	Revision      int64
	Artifact      execution.Artifact
	Bytes         []byte
	Status        string
	ObjectiveRefs []string
	Objectives    []Objective
}

type ExpectedOutcome struct {
	TestID    string `json:"test_id"`
	Base      string `json:"base"`
	Candidate string `json:"candidate"`
}

type Generation struct {
	ID              string
	PlanID          string
	PlanRevision    int64
	PlanDigest      string
	Status          string
	Manifest        execution.Artifact
	ManifestBytes   []byte
	Tests           execution.Artifact
	TestsBytes      []byte
	BaselineTests   execution.Artifact
	BaselineBytes   []byte
	Worker          execution.Identity
	ExpectedTestIDs []string
}

type TestFact struct {
	ID                                string          `json:"test_id"`
	Path                              string          `json:"path"`
	Fingerprint                       string          `json:"fingerprint"`
	AssertionCount                    int             `json:"assertion_count"`
	TrivialAssertions                 int             `json:"trivial_assertions"`
	StrongAssertions                  int             `json:"strong_assertions"`
	Assertions                        []AssertionFact `json:"assertions"`
	AssertionAnalysisComplete         bool            `json:"assertion_analysis_complete"`
	Symbols                           []string        `json:"symbols"`
	TargetCalls                       []string        `json:"target_calls"`
	TargetAnalysisComplete            bool            `json:"target_analysis_complete"`
	PreviousAssertions                int             `json:"previous_assertions"`
	PreviousTrivial                   int             `json:"previous_trivial_assertions"`
	PreviousStrong                    int             `json:"previous_strong_assertions"`
	PreviousFingerprint               string          `json:"previous_fingerprint,omitempty"`
	PreviousAssertionFacts            []AssertionFact `json:"previous_assertions_detail,omitempty"`
	PreviousTargetCalls               []string        `json:"previous_target_calls,omitempty"`
	PreviousAssertionAnalysisComplete bool            `json:"previous_assertion_analysis_complete,omitempty"`
	PreviousTargetAnalysisComplete    bool            `json:"previous_target_analysis_complete,omitempty"`
	HadPreviousTest                   bool            `json:"had_previous_test"`
}

type AssertionFact struct {
	API                   string   `json:"api"`
	ExpectedExceptionType string   `json:"expected_exception_type,omitempty"`
	TargetCalls           []string `json:"target_calls,omitempty"`
	ExpressionDigest      string   `json:"expression_digest,omitempty"`
	ContextDigest         string   `json:"context_digest,omitempty"`
}

type Analysis struct {
	Identity     execution.Identity `json:"identity"`
	InputDigest  string             `json:"input_digest"`
	Tests        []TestFact         `json:"tests"`
	RemovedTests []TestFact         `json:"removed_tests,omitempty"`
	NoTests      bool               `json:"no_tests,omitempty"`
	Unsupported  string             `json:"unsupported,omitempty"`
}

type SourceAnalyzer interface {
	Identity() execution.Identity
	Analyze(testsBytes, baselineBytes []byte, testsDigest, baselineDigest string) Analysis
}

type JavaSourceAnalyzer struct {
	AnalyzerIdentity execution.Identity
}

func (a JavaSourceAnalyzer) Identity() execution.Identity { return a.AnalyzerIdentity }

func (a JavaSourceAnalyzer) Analyze(testsBytes, baselineBytes []byte, testsDigest, baselineDigest string) Analysis {
	analysis, err := AnalyzeJavaArtifacts(testsBytes, baselineBytes, a.AnalyzerIdentity, testsDigest, baselineDigest)
	if err != nil {
		return Analysis{
			Identity: a.AnalyzerIdentity, InputDigest: AnalysisInputDigest(testsDigest, baselineDigest),
			Unsupported: err.Error(),
		}
	}
	return analysis
}

type SubjectEvidence struct {
	TaskID              string
	TaskStatus          string
	SpecificationBytes  []byte
	ResultBytes         []byte
	ResultRef           execution.Artifact
	Reports             []ReportArtifactEvidence
	CurrentTaskRevision int64
}

type ReportArtifactEvidence struct {
	Reference execution.Artifact
	Bytes     []byte
}

type Input struct {
	RunID                 string
	PairID                string
	ExpectedRevision      int64
	CurrentRunRevision    int64
	BaseTaskRevision      int64
	CandidateTaskRevision int64
	ComparisonMode        string
	Plan                  Plan
	Generation            Generation
	Base                  SubjectEvidence
	Candidate             SubjectEvidence
	Analysis              Analysis
	PolicyID              string
	PolicyDigest          string
	EvaluatedAt           time.Time
}

type Evidence struct {
	CurrentRunRevision   int64
	Plan                 Plan
	Generation           Generation
	BaseResultBytes      []byte
	CandidateResultBytes []byte
	BaseReports          []ReportArtifactEvidence
	CandidateReports     []ReportArtifactEvidence
	PolicyID             string
	PolicyDigest         string
}

type decodedSubject struct {
	spec       execution.TaskSpec
	result     execution.ExecutionResult
	resultRef  execution.Artifact
	taskStatus string
}

func Evaluate(input Input) Result {
	// Reconciliation and identity must see the same report order, even for invalid evidence.
	for _, subject := range []*SubjectEvidence{&input.Base, &input.Candidate} {
		subject.Reports = slices.Clone(subject.Reports)
		slices.SortFunc(subject.Reports, func(a, b ReportArtifactEvidence) int {
			if order := strings.Compare(artifactKey(a.Reference), artifactKey(b.Reference)); order != 0 {
				return order
			}
			return bytes.Compare(a.Bytes, b.Bytes)
		})
	}
	baseReference := input.Base.ResultRef.ArtifactID
	if baseReference == "" {
		baseReference = input.Base.TaskID
	}
	candidateReference := input.Candidate.ResultRef.ArtifactID
	if candidateReference == "" {
		candidateReference = input.Candidate.TaskID
	}
	result := Result{
		Contract: "atg.quality", Version: "1.0", RunID: input.RunID,
		PairID: input.PairID, GenerationID: input.Generation.ID,
		PlanID: input.Plan.ID, PlanRevision: input.Plan.Revision,
		EvaluatedRevision: input.ExpectedRevision, DecisionRevision: 1,
		BaseTaskRevision: input.BaseTaskRevision, CandidateTaskRevision: input.CandidateTaskRevision,
		ComparisonMode: input.ComparisonMode,
		GateVersion:    GateVersion, GenerationWorker: input.Generation.Worker,
		PolicyID: input.PolicyID, PolicyDigest: input.PolicyDigest,
		InputRefs:     inputArtifacts(input),
		Analyzer:      input.Analysis.Identity,
		ExecutionRefs: compactIDs([]string{baseReference, candidateReference}),
		Checks:        make([]Check, 0, 8),
	}
	if !input.EvaluatedAt.IsZero() {
		result.EvaluatedAt = input.EvaluatedAt.UTC().Format(time.RFC3339Nano)
	}
	result.InputDigest = inputDigest(input)
	result.QualityID = "quality-" + strings.TrimPrefix(result.InputDigest, "sha256:")

	base, baseState := decodeSubject(input.Base, "base")
	candidate, candidateState := decodeSubject(input.Candidate, "candidate")
	appendCheck(&result, "evidence-completeness", mergeStatus(baseState.Status, candidateState.Status), compactIDs([]string{input.Base.ResultRef.ArtifactID, input.Candidate.ResultRef.ArtifactID}), joinReasons(baseState.Reason, candidateState.Reason))
	decoded := baseState.Status == CheckPass && candidateState.Status == CheckPass
	if decoded {
		appendCheck(&result, "pair-binding", pairStatus(input, base, candidate), compactIDs([]string{base.spec.Generation.Manifest.ArtifactID, candidate.spec.Generation.Manifest.ArtifactID}), "pair specifications and results must share approved inputs and differ only by subject")
	} else {
		appendCheck(&result, "pair-binding", CheckNotRun, nil, "task/result evidence is unavailable")
	}
	appendCheck(&result, "plan-coverage", planStatus(input.Plan, input.RunID, input.Generation), []string{input.Plan.Artifact.ArtifactID}, "every planned objective needs an explicit test association; unsupported or absent mapping is not a pass")
	appendCheck(&result, "generated-test-quality", analysisStatus(input), []string{input.Generation.Tests.ArtifactID}, "test facts must bind to the exact materialized artifact and satisfy assertion, target, duplicate, and non-weakening checks")
	executionCheck := executionStatus(input, base, candidate, decoded)
	executionReason := "approved tests must be discovered, selected, and executed without skipped or missing cases"
	if executionCheck == CheckFail && (len(base.result.Tests.SkippedTestIDs) > 0 || len(candidate.result.Tests.SkippedTestIDs) > 0) {
		executionReason = "one or more approved tests were skipped"
	}
	appendCheck(&result, "execution-manifest", executionCheck, compactIDs([]string{input.Base.ResultRef.ArtifactID, input.Candidate.ResultRef.ArtifactID}), executionReason)
	if input.ComparisonMode == "differential" {
		appendCheck(&result, "differential-oracle", differentialStatus(input, base, candidate, executionCheck), compactIDs([]string{input.Base.ResultRef.ArtifactID, input.Candidate.ResultRef.ArtifactID}), "positive differential claims require the approved base-fail/candidate-pass oracle")
	}

	result.Outcome = outcomeFor(result.Checks, hasStatedGap(input.Plan))
	if result.Outcome == OutcomeStatedGap {
		for _, objective := range input.Plan.Objectives {
			if objective.Disposition == "stated_gap" {
				result.Limitations = append(result.Limitations, Limitation{
					Code: "objective-coverage-gap", Description: objective.Ref + ": " + objective.Reason, Severity: "warning",
				})
			}
		}
	}
	return result
}

func inputArtifacts(input Input) []execution.Artifact {
	values := []execution.Artifact{
		input.Plan.Artifact, input.Generation.Manifest, input.Generation.Tests, input.Generation.BaselineTests,
		input.Base.ResultRef, input.Candidate.ResultRef,
	}
	for _, evidence := range [][]ReportArtifactEvidence{input.Base.Reports, input.Candidate.Reports} {
		for _, report := range evidence {
			values = append(values, report.Reference)
		}
	}
	byID := make(map[string]execution.Artifact, len(values))
	for _, value := range values {
		if value.ArtifactID == "" {
			continue
		}
		key := artifactKey(value)
		byID[key] = value
	}
	result := make([]execution.Artifact, 0, len(byID))
	for _, value := range byID {
		result = append(result, value)
	}
	slices.SortFunc(result, func(left, right execution.Artifact) int {
		if order := strings.Compare(left.ArtifactID, right.ArtifactID); order != 0 {
			return order
		}
		if order := strings.Compare(left.MediaType, right.MediaType); order != 0 {
			return order
		}
		if order := strings.Compare(left.Digest, right.Digest); order != 0 {
			return order
		}
		if left.SizeBytes < right.SizeBytes {
			return -1
		}
		if left.SizeBytes > right.SizeBytes {
			return 1
		}
		return strings.Compare(left.URI, right.URI)
	})
	return result
}

func decodeSubject(evidence SubjectEvidence, role string) (decodedSubject, Check) {
	if len(evidence.SpecificationBytes) == 0 || len(evidence.ResultBytes) == 0 {
		return decodedSubject{}, Check{Status: CheckNotRun, Reason: role + " task specification or finalized result is missing"}
	}
	spec, err := execution.DecodeTaskSpec(evidence.SpecificationBytes)
	if err != nil || spec.SubjectRole != role {
		return decodedSubject{}, Check{Status: CheckInconclusive, Reason: role + " task specification is invalid or has the wrong subject role"}
	}
	var result execution.ExecutionResult
	decoder := json.NewDecoder(strings.NewReader(string(evidence.ResultBytes)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil || result.Validate() != nil {
		return decodedSubject{}, Check{Status: CheckInconclusive, Reason: role + " execution result is invalid"}
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return decodedSubject{}, Check{Status: CheckInconclusive, Reason: role + " execution result contains trailing JSON"}
	}
	if err := evidence.ResultRef.Validate(); err != nil || evidence.ResultRef.ArtifactID != result.ResultID || evidence.ResultRef.MediaType != execution.ExecutionResultMediaType || evidence.ResultRef.Digest != digest(evidence.ResultBytes) || evidence.ResultRef.SizeBytes != int64(len(evidence.ResultBytes)) {
		return decodedSubject{}, Check{Status: CheckInconclusive, Reason: role + " execution result artifact digest or identity conflicts with its payload"}
	}
	if result.TaskID != spec.TaskSpecID || result.RunID != spec.RunID || result.PairID != spec.PairID || result.SubjectRole != role || result.TaskSpecDigest != execution.DigestTaskSpec(evidence.SpecificationBytes) || result.ExpectedTaskRevision < 1 ||
		result.Source != spec.Subject.Source.Identity || result.Subject != spec.Subject.Identity ||
		result.Profile.ProfileID != spec.Profile.ProfileID || result.Profile.ProfileVersion != spec.Profile.ProfileVersion || result.Profile.Digest != spec.Profile.Artifact.Digest ||
		!sameSet(result.Tests.ExpectedTestIDs, spec.ExpectedTestIDs) {
		return decodedSubject{}, Check{Status: CheckInconclusive, Reason: role + " result does not bind to its approved task specification"}
	}
	if result.Status == execution.ResultProvisional || !result.Cleanup.TerminationConfirmed {
		return decodedSubject{}, Check{Status: CheckNotRun, Reason: role + " execution is provisional or termination is unconfirmed"}
	}
	if status, reason := validateTestReports(result.Tests, evidence.Reports); status != CheckPass {
		return decodedSubject{}, Check{Status: status, Reason: reason}
	}
	return decodedSubject{spec: spec, result: result, resultRef: evidence.ResultRef, taskStatus: evidence.TaskStatus}, Check{Status: CheckPass}
}

type junitCase struct {
	Classname string          `xml:"classname,attr"`
	Name      string          `xml:"name,attr"`
	Children  []junitCaseNode `xml:",any"`
}

type junitCaseNode struct {
	XMLName xml.Name
}

type junitSuite struct {
	Cases  []junitCase  `xml:"testcase"`
	Suites []junitSuite `xml:"testsuite"`
}

type junitDocument struct {
	XMLName xml.Name
	Cases   []junitCase  `xml:"testcase"`
	Suites  []junitSuite `xml:"testsuite"`
}

func validateTestReports(summary execution.TestExecutionEvidence, reports []ReportArtifactEvidence) (CheckStatus, string) {
	const maxTotalReportBytes = 10_000_000
	if len(summary.ReportArtifacts) == 0 || len(reports) != len(summary.ReportArtifacts) {
		return CheckInconclusive, "execution result report references have no matching report bytes"
	}
	byID := make(map[string]ReportArtifactEvidence, len(reports))
	totalBytes := 0
	for _, report := range reports {
		if len(report.Bytes) > maxTotalReportBytes-totalBytes {
			return CheckInconclusive, "JUnit report evidence exceeds the analyzer size bound"
		}
		totalBytes += len(report.Bytes)
		if report.Reference.ArtifactID == "" || len(report.Bytes) == 0 || report.Reference.Validate() != nil ||
			report.Reference.Digest != digest(report.Bytes) || report.Reference.SizeBytes != int64(len(report.Bytes)) {
			return CheckInconclusive, "JUnit report bytes do not match their artifact reference"
		}
		if _, duplicate := byID[report.Reference.ArtifactID]; duplicate {
			return CheckInconclusive, "JUnit report artifact references are ambiguous"
		}
		byID[report.Reference.ArtifactID] = report
	}
	reported := map[string]string{}
	for _, ref := range summary.ReportArtifacts {
		report, ok := byID[ref.ArtifactID]
		if !ok || report.Reference != ref || ref.MediaType != "application/xml" && ref.MediaType != "text/xml" && ref.MediaType != "application/junit+xml" {
			return CheckInconclusive, "JUnit report reference differs from execution-result summary"
		}
		var document junitDocument
		if err := xml.Unmarshal(report.Bytes, &document); err != nil || document.XMLName.Local != "testsuite" && document.XMLName.Local != "testsuites" {
			return CheckInconclusive, "JUnit report is malformed or uses an unsupported root element"
		}
		cases := append([]junitCase(nil), document.Cases...)
		for _, suite := range document.Suites {
			collectJUnitCases(suite, &cases)
		}
		if len(cases) == 0 {
			if len(summary.ExecutedTestIDs) == 0 && len(summary.FailedTestIDs) == 0 && len(summary.SkippedTestIDs) == 0 {
				continue
			}
			return CheckInconclusive, "JUnit report contains no test cases"
		}
		for _, testCase := range cases {
			if testCase.Classname == "" || testCase.Name == "" {
				return CheckInconclusive, "JUnit test case has no class or method identity"
			}
			id := testCase.Classname + "#" + testCase.Name
			status := "passed"
			for _, child := range testCase.Children {
				switch child.XMLName.Local {
				case "failure", "skipped":
					if status != "passed" {
						return CheckInconclusive, "JUnit test case contains multiple outcome elements"
					}
					status = child.XMLName.Local
				case "error":
					return CheckInconclusive, "JUnit report records an execution error, not an assertion failure"
				case "rerunFailure", "rerunError", "flakyFailure", "flakyError":
					return CheckInconclusive, "JUnit report contains retry or flaky outcome evidence"
				case "system-out", "system-err":
				default:
					return CheckInconclusive, "JUnit report contains an unsupported test-case outcome element"
				}
			}
			if _, duplicate := reported[id]; duplicate {
				return CheckInconclusive, "JUnit report contains duplicate test identities"
			}
			reported[id] = status
		}
	}
	var executed, failed, skipped []string
	for id, status := range reported {
		if status == "skipped" {
			skipped = append(skipped, id)
			continue
		}
		executed = append(executed, id)
		if status == "failure" {
			failed = append(failed, id)
		}
	}
	if !sameSet(executed, summary.ExecutedTestIDs) {
		return CheckInconclusive, "JUnit test identities do not match executed-test summary"
	}
	if !sameSet(failed, summary.FailedTestIDs) || !sameSet(skipped, summary.SkippedTestIDs) {
		return CheckInconclusive, "JUnit outcomes conflict with execution-result test summary"
	}
	return CheckPass, ""
}

func collectJUnitCases(suite junitSuite, cases *[]junitCase) {
	*cases = append(*cases, suite.Cases...)
	for _, nested := range suite.Suites {
		collectJUnitCases(nested, cases)
	}
}

func pairStatus(input Input, base, candidate decodedSubject) CheckStatus {
	if err := execution.ValidatePair(base.spec, candidate.spec); err != nil {
		return CheckInconclusive
	}
	if input.RunID == "" || input.PairID == "" || input.ExpectedRevision < 1 || input.CurrentRunRevision != input.ExpectedRevision || input.BaseTaskRevision < 1 || input.CandidateTaskRevision < 1 ||
		base.spec.RunID != input.RunID || candidate.spec.RunID != input.RunID ||
		base.spec.PairID != input.PairID || candidate.spec.PairID != input.PairID ||
		base.spec.ExpectedRunRevision != input.ExpectedRevision || candidate.spec.ExpectedRunRevision != input.ExpectedRevision ||
		base.spec.GenerationID != input.Generation.ID || candidate.spec.GenerationID != input.Generation.ID ||
		input.Plan.RunID != input.RunID || input.Generation.PlanID != input.Plan.ID ||
		input.Generation.PlanRevision != input.Plan.Revision || input.Generation.PlanDigest != input.Plan.Artifact.Digest ||
		input.Generation.Manifest != base.spec.Generation.Manifest || input.Generation.Manifest != candidate.spec.Generation.Manifest ||
		input.Generation.Tests != base.spec.Generation.Tests || input.Generation.Tests != candidate.spec.Generation.Tests ||
		base.spec.ComparisonMode != input.ComparisonMode || candidate.spec.ComparisonMode != input.ComparisonMode ||
		input.Base.CurrentTaskRevision != input.BaseTaskRevision || input.Candidate.CurrentTaskRevision != input.CandidateTaskRevision ||
		input.Generation.Status != "verified" || input.Generation.Manifest.Validate() != nil || input.Generation.Tests.Validate() != nil ||
		len(input.Generation.ManifestBytes) == 0 || len(input.Generation.TestsBytes) == 0 || len(input.Generation.BaselineBytes) == 0 ||
		input.Generation.Manifest.Digest != digest(input.Generation.ManifestBytes) || input.Generation.Manifest.SizeBytes != int64(len(input.Generation.ManifestBytes)) ||
		input.Generation.Tests.Digest != digest(input.Generation.TestsBytes) || input.Generation.Tests.SizeBytes != int64(len(input.Generation.TestsBytes)) ||
		input.Generation.BaselineTests.Validate() != nil || input.Generation.BaselineTests.Digest != digest(input.Generation.BaselineBytes) || input.Generation.BaselineTests.SizeBytes != int64(len(input.Generation.BaselineBytes)) ||
		input.PolicyID == "" || !validDigest(input.PolicyDigest) {
		return CheckInconclusive
	}
	if input.ComparisonMode == "differential" && base.spec.Subject.Identity.Digest == candidate.spec.Subject.Identity.Digest {
		return CheckFail
	}
	if input.ComparisonMode == "same_subject_control" && base.spec.Subject.Identity.Digest != candidate.spec.Subject.Identity.Digest {
		return CheckFail
	}
	if !generationManifestMatches(input, base, candidate) {
		return CheckInconclusive
	}
	return CheckPass
}

type manifestArtifact struct {
	execution.Artifact
	SizeBytes *int64 `json:"size_bytes"`
}

type manifestMaterializationBinding struct {
	GenerationID           string `json:"generation_id"`
	RunID                  string `json:"run_id"`
	PlanID                 string `json:"plan_id"`
	PlanRevision           int64  `json:"plan_revision"`
	PlanArtifactDigest     string `json:"plan_artifact_digest"`
	PlanCheckpointID       string `json:"plan_checkpoint_id"`
	PlanDecisionID         string `json:"plan_decision_id"`
	PatchDigest            string `json:"patch_digest"`
	MaterializedTestDigest string `json:"materialized_test_digest"`
}

type manifestMaterializationArtifacts struct {
	PatchArtifactID        string `json:"patch_artifact_id"`
	MaterializedArtifactID string `json:"materialized_artifact_id"`
	BaseArtifactID         string `json:"base_artifact_id"`
}

type manifestSubjectMaterialization struct {
	Subject    execution.Identity `json:"subject"`
	TestDigest string             `json:"test_digest"`
}

func generationManifestMatches(input Input, base, candidate decodedSubject) bool {
	var snapshot struct {
		manifestMaterializationBinding
		Contract                string                           `json:"contract"`
		Version                 string                           `json:"version"`
		Base                    execution.Identity               `json:"base"`
		Candidate               execution.Identity               `json:"candidate"`
		Status                  string                           `json:"status"`
		Worker                  execution.Identity               `json:"worker"`
		Artifacts               []manifestArtifact               `json:"artifacts"`
		SubjectMaterializations []manifestSubjectMaterialization `json:"subject_materializations"`
		ChangedFiles            []string                         `json:"changed_files"`
		Attempts                []struct {
			manifestMaterializationArtifacts
			Status       string   `json:"status"`
			OutputDigest string   `json:"output_digest"`
			ChangedFiles []string `json:"changed_files"`
		} `json:"attempts"`
		Handoff struct {
			manifestMaterializationBinding
			manifestMaterializationArtifacts
			Status       string                           `json:"status"`
			AllowedPaths []string                         `json:"allowed_paths"`
			ChangedFiles []string                         `json:"changed_files"`
			Subjects     []manifestSubjectMaterialization `json:"subjects"`
		} `json:"materialization_handoff"`
	}
	if json.Unmarshal(input.Generation.ManifestBytes, &snapshot) != nil ||
		snapshot.Contract != "atg.generation" || snapshot.Version != "1.0" ||
		snapshot.GenerationID != input.Generation.ID || snapshot.RunID != input.RunID ||
		snapshot.PlanID != input.Plan.ID || snapshot.PlanRevision != input.Plan.Revision ||
		snapshot.PlanArtifactDigest != input.Plan.Artifact.Digest ||
		snapshot.Base != base.spec.Subject.Identity || snapshot.Candidate != candidate.spec.Subject.Identity ||
		snapshot.PatchDigest != base.spec.Generation.Patch.Digest ||
		snapshot.MaterializedTestDigest != input.Generation.Tests.Digest ||
		snapshot.Status != input.Generation.Status || snapshot.Worker != input.Generation.Worker ||
		snapshot.PlanCheckpointID == "" || snapshot.PlanDecisionID == "" || len(snapshot.Attempts) == 0 || len(snapshot.ChangedFiles) == 0 {
		return false
	}
	// The task specs bind the reviewed manifest digest. Its ready handoff, not
	// the inventory of artifacts from all attempts, selects the baseline.
	handoff := snapshot.Handoff
	final := snapshot.Attempts[len(snapshot.Attempts)-1]
	if handoff.Status != "ready" || handoff.manifestMaterializationBinding != snapshot.manifestMaterializationBinding ||
		len(handoff.AllowedPaths) == 0 || !slices.Equal(handoff.ChangedFiles, snapshot.ChangedFiles) ||
		final.Status != "verified" || final.OutputDigest != handoff.PatchDigest || !slices.Equal(final.ChangedFiles, handoff.ChangedFiles) ||
		final.manifestMaterializationArtifacts != handoff.manifestMaterializationArtifacts ||
		handoff.PatchArtifactID != base.spec.Generation.Patch.ArtifactID || handoff.MaterializedArtifactID != input.Generation.Tests.ArtifactID ||
		handoff.BaseArtifactID != input.Generation.BaselineTests.ArtifactID || input.Generation.BaselineTests.MediaType != "application/vnd.atg.base-files+json" {
		return false
	}
	baseMaterialization := manifestSubjectMaterialization{Subject: snapshot.Base, TestDigest: snapshot.MaterializedTestDigest}
	candidateMaterialization := manifestSubjectMaterialization{Subject: snapshot.Candidate, TestDigest: snapshot.MaterializedTestDigest}
	for _, subjects := range [][]manifestSubjectMaterialization{snapshot.SubjectMaterializations, handoff.Subjects} {
		if len(subjects) != 2 || !(subjects[0] == baseMaterialization && subjects[1] == candidateMaterialization ||
			subjects[0] == candidateMaterialization && subjects[1] == baseMaterialization) {
			return false
		}
	}
	artifacts := make(map[string]manifestArtifact, len(snapshot.Artifacts))
	for _, artifact := range snapshot.Artifacts {
		if _, duplicate := artifacts[artifact.ArtifactID]; duplicate || artifact.Validate() != nil || artifact.SizeBytes != nil && *artifact.SizeBytes < 0 {
			return false
		}
		artifacts[artifact.ArtifactID] = artifact
	}
	for _, expected := range []execution.Artifact{base.spec.Generation.Patch, input.Generation.Tests, input.Generation.BaselineTests} {
		artifact, found := artifacts[expected.ArtifactID]
		if !found || artifact.MediaType != expected.MediaType || artifact.Digest != expected.Digest || artifact.URI != expected.URI ||
			artifact.SizeBytes != nil && *artifact.SizeBytes != expected.SizeBytes {
			return false
		}
	}
	return true
}

func planStatus(plan Plan, runID string, generation Generation) CheckStatus {
	if plan.ID == "" || plan.RunID == "" || plan.Revision < 1 || plan.Status != "approved" || plan.Artifact.Validate() != nil || !validDigest(plan.Artifact.Digest) || len(plan.Bytes) == 0 || plan.Artifact.Digest != digest(plan.Bytes) || plan.Artifact.SizeBytes != int64(len(plan.Bytes)) {
		return CheckNotRun
	}
	if plan.RunID != runID || generation.PlanID != plan.ID || generation.PlanRevision != plan.Revision || generation.PlanDigest != plan.Artifact.Digest {
		return CheckInconclusive
	}
	var snapshot struct {
		Contract      string      `json:"contract"`
		Version       string      `json:"version"`
		PlanID        string      `json:"plan_id"`
		RunID         string      `json:"run_id"`
		PlanRevision  int64       `json:"plan_revision"`
		Status        string      `json:"status"`
		ObjectiveRefs []string    `json:"objective_refs"`
		Coverage      []Objective `json:"coverage_matrix"`
	}
	if err := json.Unmarshal(plan.Bytes, &snapshot); err != nil || snapshot.Contract != "atg.plan" || snapshot.Version != "1.0" || snapshot.PlanID != plan.ID || snapshot.RunID != plan.RunID || snapshot.PlanRevision != plan.Revision || snapshot.Status != plan.Status ||
		!sameSet(snapshot.ObjectiveRefs, plan.ObjectiveRefs) || !sameCoverage(snapshot.Coverage, plan.Objectives) {
		return CheckInconclusive
	}
	if len(plan.Objectives) == 0 {
		return CheckNotRun
	}
	if len(plan.ObjectiveRefs) != len(plan.Objectives) || !uniqueStrings(plan.ObjectiveRefs) {
		return CheckInconclusive
	}
	seen := map[string]struct{}{}
	plannedTests := map[string]struct{}{}
	for _, objective := range plan.Objectives {
		if objective.Ref == "" || strings.TrimSpace(objective.Ref) != objective.Ref {
			return CheckInconclusive
		}
		if _, duplicate := seen[objective.Ref]; duplicate {
			return CheckFail
		}
		seen[objective.Ref] = struct{}{}
		switch objective.Disposition {
		case "planned":
			if len(objective.TestIDs) == 0 || len(objective.TargetSymbols) == 0 {
				return CheckInconclusive
			}
			if !uniqueStrings(objective.TestIDs) || !uniqueStrings(objective.TargetSymbols) {
				return CheckFail
			}
			for _, target := range objective.TargetSymbols {
				separator := strings.LastIndex(target, "#")
				if separator < 1 || separator == len(target)-1 || !strings.Contains(target[:separator], ".") {
					return CheckInconclusive
				}
			}
			if len(objective.ExpectedOutcomes) != len(objective.TestIDs) || !uniqueExpected(objective.ExpectedOutcomes) {
				return CheckInconclusive
			}
			for _, outcome := range objective.ExpectedOutcomes {
				if !slices.Contains(objective.TestIDs, outcome.TestID) || !validExpectedOutcome(outcome) {
					return CheckInconclusive
				}
			}
			for _, testID := range objective.TestIDs {
				plannedTests[testID] = struct{}{}
			}
		case "excluded", "stated_gap":
			if strings.TrimSpace(objective.Reason) == "" {
				return CheckFail
			}
		case "not_evaluable":
			return CheckInconclusive
		default:
			return CheckInconclusive
		}
	}
	if !sameSet(mapKeys(seen), plan.ObjectiveRefs) || !sameSet(mapKeys(plannedTests), generation.ExpectedTestIDs) {
		return CheckInconclusive
	}
	if _, ok := approvedExpectedOutcomes(plan); !ok {
		return CheckInconclusive
	}
	return CheckPass
}

func sameCoverage(left, right []Objective) bool {
	normalize := func(values []Objective) []Objective {
		result := append([]Objective(nil), values...)
		for i := range result {
			result[i].TestIDs = append([]string(nil), result[i].TestIDs...)
			result[i].TargetSymbols = append([]string(nil), result[i].TargetSymbols...)
			result[i].ExpectedOutcomes = append([]ExpectedOutcome(nil), result[i].ExpectedOutcomes...)
			slices.Sort(result[i].TestIDs)
			slices.Sort(result[i].TargetSymbols)
			slices.SortFunc(result[i].ExpectedOutcomes, func(a, b ExpectedOutcome) int {
				if order := strings.Compare(a.TestID, b.TestID); order != 0 {
					return order
				}
				if order := strings.Compare(a.Base, b.Base); order != 0 {
					return order
				}
				return strings.Compare(a.Candidate, b.Candidate)
			})
		}
		slices.SortFunc(result, func(a, b Objective) int { return strings.Compare(a.Ref, b.Ref) })
		return result
	}
	return slices.EqualFunc(normalize(left), normalize(right), func(a, b Objective) bool {
		return a.Ref == b.Ref && a.Disposition == b.Disposition && a.Reason == b.Reason &&
			slices.Equal(a.TestIDs, b.TestIDs) && slices.Equal(a.TargetSymbols, b.TargetSymbols) && slices.Equal(a.ExpectedOutcomes, b.ExpectedOutcomes)
	})
}

func approvedExpectedOutcomes(plan Plan) ([]ExpectedOutcome, bool) {
	byTest := map[string]ExpectedOutcome{}
	for _, objective := range plan.Objectives {
		if objective.Disposition != "planned" {
			continue
		}
		for _, expected := range objective.ExpectedOutcomes {
			if prior, exists := byTest[expected.TestID]; exists && prior != expected {
				return nil, false
			}
			byTest[expected.TestID] = expected
		}
	}
	result := make([]ExpectedOutcome, 0, len(byTest))
	for _, expected := range byTest {
		result = append(result, expected)
	}
	slices.SortFunc(result, func(a, b ExpectedOutcome) int { return strings.Compare(a.TestID, b.TestID) })
	return result, len(result) > 0
}

func validExpectedOutcome(value ExpectedOutcome) bool {
	return value.TestID != "" && (value.Base == "pass" || value.Base == "fail") && (value.Candidate == "pass" || value.Candidate == "fail")
}

func analysisStatus(input Input) CheckStatus {
	if input.Analysis.Unsupported != "" {
		return CheckInconclusive
	}
	if input.Analysis.NoTests {
		return CheckFail
	}
	if !validIdentity(input.Analysis.Identity) || input.Analysis.InputDigest == "" || input.Analysis.InputDigest != AnalysisInputDigest(input.Generation.Tests.Digest, input.Generation.BaselineTests.Digest) || len(input.Analysis.Tests) == 0 {
		return CheckInconclusive
	}
	expected := map[string][]Objective{}
	for _, objective := range input.Plan.Objectives {
		if objective.Disposition == "planned" {
			for _, testID := range objective.TestIDs {
				expected[testID] = append(expected[testID], objective)
			}
		}
	}
	if len(expected) == 0 {
		return CheckInconclusive
	}
	seenIDs, seenFingerprints := map[string]struct{}{}, map[string]struct{}{}
	for _, fact := range input.Analysis.Tests {
		if fact.ID == "" || fact.Fingerprint == "" || fact.Path == "" {
			return CheckInconclusive
		}
		if _, duplicate := seenIDs[fact.ID]; duplicate {
			return CheckFail
		}
		seenIDs[fact.ID] = struct{}{}
		objectives, planned := expected[fact.ID]
		if !planned {
			if unchangedExistingTest(fact) {
				continue
			}
			if fact.HadPreviousTest && fact.Fingerprint == fact.PreviousFingerprint {
				return CheckInconclusive
			}
			return CheckFail
		}
		if _, duplicate := seenFingerprints[fact.Fingerprint]; duplicate {
			return CheckFail
		}
		seenFingerprints[fact.Fingerprint] = struct{}{}
		if !fact.AssertionAnalysisComplete || !fact.TargetAnalysisComplete {
			return CheckInconclusive
		}
		if fact.AssertionCount < 1 || fact.TrivialAssertions >= fact.AssertionCount {
			return CheckFail
		}
		if fact.HadPreviousTest {
			if fact.AssertionCount < fact.PreviousAssertions || fact.TrivialAssertions > fact.PreviousTrivial || fact.StrongAssertions < fact.PreviousStrong {
				return CheckFail
			}
			if !fact.PreviousAssertionAnalysisComplete || !assertionsNotWeaker(fact.PreviousAssertionFacts, fact.Assertions) {
				return CheckInconclusive
			}
		}
		for _, objective := range objectives {
			if containsTargetAssertion(fact.Assertions, objective.TargetSymbols) {
				continue
			}
			var assertedCalls []string
			for _, assertion := range fact.Assertions {
				assertedCalls = append(assertedCalls, assertion.TargetCalls...)
			}
			if len(assertedCalls) > 0 {
				return CheckFail
			}
			if len(fact.TargetCalls) > 0 {
				return CheckInconclusive
			}
			return CheckFail
		}
	}
	for testID := range expected {
		if _, found := seenIDs[testID]; !found {
			return CheckFail
		}
	}
	for _, removed := range input.Analysis.RemovedTests {
		if removed.AssertionCount > 0 {
			return CheckFail
		}
	}
	return CheckPass
}

func unchangedExistingTest(fact TestFact) bool {
	return fact.HadPreviousTest && fact.Fingerprint == fact.PreviousFingerprint &&
		fact.AssertionAnalysisComplete == fact.PreviousAssertionAnalysisComplete &&
		fact.TargetAnalysisComplete == fact.PreviousTargetAnalysisComplete &&
		slices.Equal(fact.TargetCalls, fact.PreviousTargetCalls) && sameAssertionFacts(fact.Assertions, fact.PreviousAssertionFacts) &&
		slices.EqualFunc(fact.Assertions, fact.PreviousAssertionFacts, func(current, previous AssertionFact) bool {
			return current.ContextDigest == previous.ContextDigest
		})
}

func sameAssertionFacts(left, right []AssertionFact) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i].API != right[i].API || left[i].ExpectedExceptionType != right[i].ExpectedExceptionType || left[i].ExpressionDigest != right[i].ExpressionDigest || !sameSet(left[i].TargetCalls, right[i].TargetCalls) {
			return false
		}
	}
	return true
}

func containsTargetAssertion(assertions []AssertionFact, targets []string) bool {
	for _, assertion := range assertions {
		if containsTargetCall(assertion.TargetCalls, targets) {
			return true
		}
	}
	return false
}

func assertionsNotWeaker(previous, current []AssertionFact) bool {
	// Matching text is not enough when earlier statements or source declarations changed.
	used := make([]bool, len(current))
	for _, prior := range previous {
		if !validDigest(prior.ExpressionDigest) || !validDigest(prior.ContextDigest) {
			return false
		}
		preserved := false
		for index, candidate := range current {
			if !used[index] && candidate.API == prior.API && candidate.ExpectedExceptionType == prior.ExpectedExceptionType && candidate.ExpressionDigest == prior.ExpressionDigest && candidate.ContextDigest == prior.ContextDigest && sameSet(candidate.TargetCalls, prior.TargetCalls) {
				used[index] = true
				preserved = true
				break
			}
		}
		if !preserved {
			return false
		}
	}
	return true
}

func executionStatus(input Input, base, candidate decodedSubject, decoded bool) CheckStatus {
	if !decoded {
		return CheckNotRun
	}
	subjects := []decodedSubject{base, candidate}
	for _, subject := range subjects {
		if (subject.taskStatus != "completed" && subject.taskStatus != "failed") || subject.taskStatus != string(subject.result.Status) {
			return CheckInconclusive
		}
	}
	for _, subject := range subjects {
		result := subject.result
		if result.Status == execution.ResultCompleted {
			if result.ObservedOutcome != execution.ResultCompleted || result.FailureCategory != "" || !allPhasesSucceeded(result) {
				return CheckInconclusive
			}
		} else if result.Status == execution.ResultFailed {
			if result.ObservedOutcome != execution.ResultFailed || result.FailureCategory != "test_assertion_failed" || len(result.Tests.FailedTestIDs) == 0 || !onlyExpectedAssertionFailurePhase(result) {
				return CheckInconclusive
			}
		} else {
			return CheckInconclusive
		}
		if !sameSet(result.Tests.ExpectedTestIDs, subject.spec.ExpectedTestIDs) ||
			!sameSet(result.Tests.SelectedTestIDs, subject.spec.ExpectedTestIDs) ||
			!sameSet(result.Tests.ExecutedTestIDs, subject.spec.ExpectedTestIDs) ||
			len(result.Tests.SkippedTestIDs) > 0 || len(result.Tests.FailedTestIDs) > 0 && result.Status != execution.ResultFailed {
			return CheckFail
		}
		for _, expected := range subject.spec.ExpectedTestIDs {
			if !slices.Contains(result.Tests.DiscoveredTestIDs, expected) {
				return CheckFail
			}
		}
		if len(result.Tests.ReportArtifacts) == 0 {
			return CheckInconclusive
		}
	}
	if !sameSet(base.spec.ExpectedTestIDs, candidate.spec.ExpectedTestIDs) || input.Generation.Tests.Digest != base.spec.Generation.Tests.Digest || input.Generation.Tests.Digest != candidate.spec.Generation.Tests.Digest {
		return CheckInconclusive
	}
	if input.ComparisonMode == "same_subject_control" {
		expected, ok := approvedExpectedOutcomes(input.Plan)
		if !ok || len(expected) != len(base.spec.ExpectedTestIDs) {
			return CheckInconclusive
		}
		for _, outcome := range expected {
			if !slices.Contains(base.spec.ExpectedTestIDs, outcome.TestID) {
				return CheckInconclusive
			}
			baseFailed := slices.Contains(base.result.Tests.FailedTestIDs, outcome.TestID)
			candidateFailed := slices.Contains(candidate.result.Tests.FailedTestIDs, outcome.TestID)
			if outcome.Base != observedOutcome(baseFailed) || outcome.Candidate != observedOutcome(candidateFailed) {
				return CheckFail
			}
		}
	}
	return CheckPass
}

func observedOutcome(failed bool) string {
	if failed {
		return "fail"
	}
	return "pass"
}

func differentialStatus(input Input, base, candidate decodedSubject, executionCheck CheckStatus) CheckStatus {
	if executionCheck == CheckInconclusive {
		return CheckInconclusive
	}
	if executionCheck != CheckPass {
		return CheckNotRun
	}
	expectedOutcomes, ok := approvedExpectedOutcomes(input.Plan)
	if !ok || len(expectedOutcomes) == 0 {
		return CheckInconclusive
	}
	if base.result.Status != execution.ResultFailed || base.result.FailureCategory != "test_assertion_failed" {
		if base.result.Status == execution.ResultCompleted {
			return CheckFail
		}
		return CheckInconclusive
	}
	if candidate.result.Status != execution.ResultCompleted {
		if candidate.result.Status == execution.ResultFailed && candidate.result.FailureCategory == "test_assertion_failed" {
			return CheckFail
		}
		return CheckInconclusive
	}
	if !sameSet(base.result.Tests.FailedTestIDs, base.spec.ExpectedTestIDs) || len(candidate.result.Tests.FailedTestIDs) != 0 {
		return CheckFail
	}
	for _, expected := range expectedOutcomes {
		if !slices.Contains(base.spec.ExpectedTestIDs, expected.TestID) || expected.Base != "fail" || expected.Candidate != "pass" {
			return CheckInconclusive
		}
		baseFailed := slices.Contains(base.result.Tests.FailedTestIDs, expected.TestID)
		candidateFailed := slices.Contains(candidate.result.Tests.FailedTestIDs, expected.TestID)
		if !baseFailed || candidateFailed {
			return CheckFail
		}
	}
	if len(expectedOutcomes) != len(base.spec.ExpectedTestIDs) {
		return CheckInconclusive
	}
	return CheckPass
}

func allPhasesSucceeded(result execution.ExecutionResult) bool {
	if len(result.Phases) == 0 {
		return false
	}
	for _, phase := range result.Phases {
		if phase.Status != "succeeded" {
			return false
		}
	}
	return true
}

func onlyExpectedAssertionFailurePhase(result execution.ExecutionResult) bool {
	failedPhase := false
	if len(result.Phases) == 0 {
		return false
	}
	for _, phase := range result.Phases {
		if phase.Status == "failed" {
			if phase.Phase != "test" || phase.FailureCategory != "test_assertion_failed" {
				return false
			}
			failedPhase = true
			continue
		}
		if phase.Status != "succeeded" {
			return false
		}
	}
	return failedPhase
}

func outcomeFor(checks []Check, statedGap bool) Outcome {
	hasFail, hasInconclusive, hasNotRun := false, false, false
	for _, check := range checks {
		switch check.Status {
		case CheckFail:
			hasFail = true
		case CheckInconclusive:
			hasInconclusive = true
		case CheckNotRun:
			hasNotRun = true
		}
	}
	if hasFail {
		return OutcomeFailed
	}
	if hasInconclusive {
		return OutcomeInconclusive
	}
	if hasNotRun {
		return OutcomeBlocked
	}
	if statedGap {
		return OutcomeStatedGap
	}
	for _, check := range checks {
		if check.Name == "differential-oracle" {
			return OutcomeFixedBehavior
		}
	}
	return OutcomeValidated
}

func hasStatedGap(plan Plan) bool {
	for _, objective := range plan.Objectives {
		if objective.Disposition == "stated_gap" {
			return true
		}
	}
	return false
}

func appendCheck(result *Result, name string, status CheckStatus, refs []string, reason string) {
	check := Check{Name: name, Status: status, EvidenceRefs: refs}
	if status != CheckPass && reason != "" {
		check.Reason = reason
	}
	result.Checks = append(result.Checks, check)
}

func mergeStatus(left, right CheckStatus) CheckStatus {
	if left == CheckFail || right == CheckFail {
		return CheckFail
	}
	if left == CheckInconclusive || right == CheckInconclusive {
		return CheckInconclusive
	}
	if left == CheckNotRun || right == CheckNotRun {
		return CheckNotRun
	}
	return CheckPass
}

func joinReasons(left, right string) string {
	return strings.Trim(strings.Join([]string{left, right}, "; "), "; ")
}

func compactIDs(values []string) []string {
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" && !slices.Contains(result, value) {
			result = append(result, value)
		}
	}
	slices.Sort(result)
	return result
}

func sameSet(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	return slices.Equal(compactIDs(left), compactIDs(right))
}

func mapKeys(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	return result
}

func uniqueStrings(values []string) bool { return len(values) == len(compactIDs(values)) }

func uniqueExpected(values []ExpectedOutcome) bool {
	seen := map[string]struct{}{}
	for _, value := range values {
		if value.TestID == "" {
			return false
		}
		if _, exists := seen[value.TestID]; exists {
			return false
		}
		seen[value.TestID] = struct{}{}
	}
	return true
}

func containsTargetCall(calls, targetRefs []string) bool {
	for _, target := range targetRefs {
		if slices.Contains(calls, normalizeTargetRef(target)) {
			return true
		}
	}
	return false
}

func normalizeTargetRef(value string) string {
	return strings.ReplaceAll(strings.TrimSpace(value), "$", ".")
}

func validIdentity(identity execution.Identity) bool {
	return identity.Kind != "" && identity.ID != "" && identity.Version != "" && validDigest(identity.Digest)
}

func validDigest(value string) bool {
	if !strings.HasPrefix(value, "sha256:") || len(value) != len("sha256:")+64 {
		return false
	}
	_, err := hex.DecodeString(strings.TrimPrefix(value, "sha256:"))
	return err == nil
}

func digest(value []byte) string {
	hash := sha256.Sum256(value)
	return "sha256:" + hex.EncodeToString(hash[:])
}

func AnalysisInputDigest(testsDigest, baselineDigest string) string {
	payload, _ := json.Marshal(struct {
		Tests    string `json:"tests"`
		Baseline string `json:"baseline"`
	}{Tests: testsDigest, Baseline: baselineDigest})
	return digest(payload)
}

func inputDigest(input Input) string {
	payload, err := json.Marshal(struct {
		RunID                 string
		PairID                string
		ExpectedRevision      int64
		CurrentRunRevision    int64
		BaseTaskRevision      int64
		CandidateTaskRevision int64
		ComparisonMode        string
		Plan                  Plan
		Generation            Generation
		Base                  SubjectEvidence
		Candidate             SubjectEvidence
		Analysis              Analysis
		PolicyID              string
		PolicyDigest          string
		GateVersion           string
	}{input.RunID, input.PairID, input.ExpectedRevision, input.CurrentRunRevision, input.BaseTaskRevision, input.CandidateTaskRevision, input.ComparisonMode,
		input.Plan, input.Generation, input.Base, input.Candidate, input.Analysis,
		input.PolicyID, input.PolicyDigest, GateVersion})
	if err != nil {
		return ""
	}
	return digest(payload)
}

func (r Result) Validate() error {
	if r.Contract != "atg.quality" || r.Version != "1.0" || r.QualityID == "" || r.RunID == "" || r.PairID == "" || r.GenerationID == "" || r.EvaluatedRevision < 1 ||
		r.DecisionRevision < 1 || r.BaseTaskRevision < 1 || r.CandidateTaskRevision < 1 ||
		!slices.Contains([]string{"differential", "same_subject_control"}, r.ComparisonMode) ||
		r.GateVersion == "" || r.PolicyID == "" || !validDigest(r.PolicyDigest) || !validDigest(r.InputDigest) || r.InputRefs == nil || len(r.ExecutionRefs) != 2 || len(r.Checks) == 0 || !validIdentity(r.GenerationWorker) || !validIdentity(r.Analyzer) {
		return fmt.Errorf("quality result identity or provenance is incomplete")
	}
	if !slices.Contains([]Outcome{OutcomeValidated, OutcomeFixedBehavior, OutcomeFailed, OutcomeBlocked, OutcomeInconclusive, OutcomeStatedGap}, r.Outcome) {
		return fmt.Errorf("quality result outcome is invalid")
	}
	if (r.Outcome == OutcomeValidated || r.Outcome == OutcomeFixedBehavior || r.Outcome == OutcomeStatedGap) && len(r.InputRefs) < 4 {
		return fmt.Errorf("successful quality result has incomplete input provenance")
	}
	if r.PlanID == "" {
		if r.PlanRevision != 0 || r.Outcome == OutcomeValidated || r.Outcome == OutcomeFixedBehavior || r.Outcome == OutcomeStatedGap {
			return fmt.Errorf("quality result outcome requires approved plan provenance")
		}
	} else if r.PlanRevision < 1 {
		return fmt.Errorf("quality result plan revision is invalid")
	}
	if _, err := time.Parse(time.RFC3339Nano, r.EvaluatedAt); err != nil {
		return fmt.Errorf("quality result evaluation time is invalid")
	}
	if r.QualityID != "quality-"+strings.TrimPrefix(r.InputDigest, "sha256:") || !uniqueStrings(r.ExecutionRefs) {
		return fmt.Errorf("quality result identity does not bind its inputs")
	}
	inputRefKeys := map[string]struct{}{}
	for _, ref := range r.InputRefs {
		if ref.ArtifactID == "" || ref.Validate() != nil {
			return fmt.Errorf("quality input artifact reference is invalid")
		}
		key := artifactKey(ref)
		if _, duplicate := inputRefKeys[key]; duplicate {
			return fmt.Errorf("quality input artifact references must be unique")
		}
		inputRefKeys[key] = struct{}{}
	}
	seen := map[string]struct{}{}
	allPassed := true
	hasDifferential := false
	hasFail, hasInconclusive, hasNotRun := false, false, false
	for _, check := range r.Checks {
		if check.Name == "" || !slices.Contains([]CheckStatus{CheckPass, CheckFail, CheckInconclusive, CheckNotRun}, check.Status) {
			return fmt.Errorf("quality check name or status is invalid")
		}
		if _, exists := seen[check.Name]; exists {
			return fmt.Errorf("quality check names must be unique")
		}
		seen[check.Name] = struct{}{}
		if check.Status != CheckPass {
			allPassed = false
		}
		hasFail = hasFail || check.Status == CheckFail
		hasInconclusive = hasInconclusive || check.Status == CheckInconclusive
		hasNotRun = hasNotRun || check.Status == CheckNotRun
		if check.Name == "differential-oracle" && check.Status == CheckPass {
			hasDifferential = true
		}
	}
	requiredChecks := []string{"evidence-completeness", "pair-binding", "plan-coverage", "generated-test-quality", "execution-manifest"}
	if r.ComparisonMode == "differential" {
		requiredChecks = append(requiredChecks, "differential-oracle")
	}
	if len(seen) != len(requiredChecks) {
		return fmt.Errorf("quality result is missing required checks or contains unknown checks")
	}
	for _, name := range requiredChecks {
		if _, exists := seen[name]; !exists {
			return fmt.Errorf("quality result is missing required check %q", name)
		}
	}
	if (r.Outcome == OutcomeValidated || r.Outcome == OutcomeFixedBehavior) && !allPassed {
		return fmt.Errorf("successful quality outcomes require every check to pass")
	}
	switch r.Outcome {
	case OutcomeValidated:
		if r.ComparisonMode != "same_subject_control" || hasDifferential {
			return fmt.Errorf("validated outcome requires a same-subject control evaluation")
		}
	case OutcomeFixedBehavior:
		if r.ComparisonMode != "differential" || !hasDifferential {
			return fmt.Errorf("fixed_behavior requires a passing differential oracle")
		}
	case OutcomeFailed:
		if !hasFail {
			return fmt.Errorf("failed outcome requires a failed quality check")
		}
	case OutcomeBlocked:
		if !hasNotRun {
			return fmt.Errorf("blocked outcome requires a not-run quality check")
		}
	case OutcomeInconclusive:
		if !hasInconclusive {
			return fmt.Errorf("inconclusive outcome requires an inconclusive quality check")
		}
	case OutcomeStatedGap:
		if !allPassed || len(r.Limitations) == 0 {
			return fmt.Errorf("stated_gap requires complete checks and explicit limitations")
		}
	}
	for _, limitation := range r.Limitations {
		if limitation.Code == "" || limitation.Description == "" || limitation.Severity != "" && !slices.Contains([]string{"info", "warning", "error"}, limitation.Severity) {
			return fmt.Errorf("quality limitation is invalid")
		}
	}
	return nil
}

func artifactKey(value execution.Artifact) string {
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s", value.ArtifactID, value.MediaType, value.Digest, value.SizeBytes, value.URI)
}
