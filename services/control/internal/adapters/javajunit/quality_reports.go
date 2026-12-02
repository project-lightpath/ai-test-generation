package javajunit

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

type junitCase struct {
	Classname string          `xml:"classname,attr"`
	Name      string          `xml:"name,attr"`
	Children  []junitCaseNode `xml:",any"`
}

type junitCaseNode struct{ XMLName xml.Name }

type junitSuite struct {
	Cases  []junitCase  `xml:"testcase"`
	Suites []junitSuite `xml:"testsuite"`
}

type junitDocument struct {
	XMLName xml.Name
	Cases   []junitCase  `xml:"testcase"`
	Suites  []junitSuite `xml:"testsuite"`
}

// ReconcileJUnit verifies that retained JUnit reports match normalized execution evidence.
func ReconcileJUnit(summary execution.TestExecutionEvidence, reports []quality.ReportArtifactEvidence) error {
	if status, reason := reconcileJUnit(summary, reports); status != quality.CheckPass {
		return errors.New(reason)
	}
	return nil
}

func (Adapter) NormalizeReports(resultBytes []byte, reports []quality.ReportArtifactEvidence) (quality.CheckStatus, string) {
	var result execution.ExecutionResult
	decoder := json.NewDecoder(strings.NewReader(string(resultBytes)))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&result) != nil || result.Validate() != nil {
		return quality.CheckInconclusive, "execution result is invalid for report reconciliation"
	}
	return reconcileJUnit(result.Tests, reports)
}

func reconcileJUnit(summary execution.TestExecutionEvidence, reports []quality.ReportArtifactEvidence) (quality.CheckStatus, string) {
	const maxTotalReportBytes = 10_000_000
	if len(summary.ReportArtifacts) == 0 || len(reports) != len(summary.ReportArtifacts) {
		return quality.CheckInconclusive, "execution result report references have no matching report bytes"
	}
	byID := make(map[string]quality.ReportArtifactEvidence, len(reports))
	totalBytes := 0
	for _, report := range reports {
		if len(report.Bytes) > maxTotalReportBytes-totalBytes {
			return quality.CheckInconclusive, "JUnit report evidence exceeds the analyzer size bound"
		}
		totalBytes += len(report.Bytes)
		if report.Reference.ArtifactID == "" || len(report.Bytes) == 0 || report.Reference.Validate() != nil ||
			report.Reference.Digest != artifact.Digest(report.Bytes) || report.Reference.SizeBytes != int64(len(report.Bytes)) {
			return quality.CheckInconclusive, "JUnit report bytes do not match their artifact reference"
		}
		if _, duplicate := byID[report.Reference.ArtifactID]; duplicate {
			return quality.CheckInconclusive, "JUnit report artifact references are ambiguous"
		}
		byID[report.Reference.ArtifactID] = report
	}
	reported := map[string]string{}
	knownIDs := make(map[string]struct{})
	for _, ids := range [][]string{
		summary.ExpectedTestIDs, summary.DiscoveredTestIDs, summary.SelectedTestIDs,
		summary.ExecutedTestIDs, summary.FailedTestIDs, summary.SkippedTestIDs,
	} {
		for _, id := range ids {
			knownIDs[id] = struct{}{}
		}
	}
	for _, ref := range summary.ReportArtifacts {
		report, ok := byID[ref.ArtifactID]
		if !ok || report.Reference != ref || ref.MediaType != "application/xml" && ref.MediaType != "text/xml" && ref.MediaType != "application/junit+xml" {
			return quality.CheckInconclusive, "JUnit report reference differs from execution-result summary"
		}
		var document junitDocument
		if err := xml.Unmarshal(report.Bytes, &document); err != nil || document.XMLName.Local != "testsuite" && document.XMLName.Local != "testsuites" {
			return quality.CheckInconclusive, "JUnit report is malformed or uses an unsupported root element"
		}
		cases := append([]junitCase(nil), document.Cases...)
		for _, suite := range document.Suites {
			collectJUnitCases(suite, &cases)
		}
		if len(cases) == 0 {
			if len(summary.ExecutedTestIDs) == 0 && len(summary.FailedTestIDs) == 0 && len(summary.SkippedTestIDs) == 0 {
				continue
			}
			return quality.CheckInconclusive, "JUnit report contains no test cases"
		}
		for _, testCase := range cases {
			if testCase.Classname == "" || testCase.Name == "" {
				return quality.CheckInconclusive, "JUnit test case has no class or method identity"
			}
			id := testCase.Classname + "#" + testCase.Name
			if _, known := knownIDs[id]; !known {
				sourceClassID := strings.ReplaceAll(testCase.Classname, "$", ".") + "#" + testCase.Name
				if _, known := knownIDs[sourceClassID]; known {
					id = sourceClassID
				}
			}
			status := "passed"
			for _, child := range testCase.Children {
				switch child.XMLName.Local {
				case "failure", "skipped":
					if status != "passed" {
						return quality.CheckInconclusive, "JUnit test case contains multiple outcome elements"
					}
					status = child.XMLName.Local
				case "error":
					return quality.CheckInconclusive, "JUnit report records an execution error, not an assertion failure"
				case "rerunFailure", "rerunError", "flakyFailure", "flakyError":
					return quality.CheckInconclusive, "JUnit report contains retry or flaky outcome evidence"
				case "system-out", "system-err":
				default:
					return quality.CheckInconclusive, "JUnit report contains an unsupported test-case outcome element"
				}
			}
			if _, duplicate := reported[id]; duplicate {
				return quality.CheckInconclusive, "JUnit report contains duplicate test identities"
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
	if !sameStrings(executed, summary.ExecutedTestIDs) {
		return quality.CheckInconclusive, "JUnit test identities do not match executed-test summary"
	}
	if !sameStrings(failed, summary.FailedTestIDs) || !sameStrings(skipped, summary.SkippedTestIDs) {
		return quality.CheckInconclusive, "JUnit outcomes conflict with execution-result test summary"
	}
	return quality.CheckPass, ""
}

func collectJUnitCases(suite junitSuite, cases *[]junitCase) {
	*cases = append(*cases, suite.Cases...)
	for _, nested := range suite.Suites {
		collectJUnitCases(nested, cases)
	}
}

type qualitySubjectObservation struct {
	EvidenceRef, Commit, Subject string
	Status                       execution.ResultStatus
	FailureCategory              string
	Tests                        execution.TestExecutionEvidence
}

type qualityObservation struct {
	Version, MaterializationRef, FocusedRef string
	Subjects                                []qualitySubjectObservation
}

func (q *QualityFlow) retainFocusedQualityEvidence(ctx context.Context, work testgenflow.WorkRequest, materializationRef, focusedRef string) (string, error) {
	data, err := q.config.Artifacts.Get(ctx, materializationRef, 1<<20)
	if err != nil {
		return "", err
	}
	var materialization qualityMaterialization
	if artifact.Digest(data) != materializationRef || json.Unmarshal(data, &materialization) != nil ||
		materialization.RunID != work.RunID || materialization.Attempt != work.Attempt || materialization.ProfileDigest != work.Request.ProfileDigest ||
		materialization.TestDigest != work.TestArtifactDigest || materialization.PatchDigest != work.PatchDigest {
		return "", fmt.Errorf("retained quality materialization differs from the accepted attempt")
	}
	testBytes, err := q.config.Artifacts.Get(ctx, work.TestArtifactDigest, q.config.MaxTestArtifactBytes)
	if err != nil {
		return "", err
	}
	if artifact.Digest(testBytes) != work.TestArtifactDigest {
		return "", artifact.ErrCorrupt
	}
	tests, err := localworker.DecodeTestArtifact(testBytes)
	if err != nil {
		return "", err
	}
	observations, err := readFocusedQualityObservations(ctx, q.config.Artifacts, focusedRef, work, tests.ExpectedTestIDs)
	if err != nil {
		return "", err
	}
	data, err = json.Marshal(qualityObservation{"local-quality-observation/v1", materializationRef, focusedRef, observations})
	if err != nil {
		return "", err
	}
	ref, err := q.config.Artifacts.Put(ctx, data)
	return ref.Digest, err
}

// Read from the selected operation's retained pair, not from arbitrary files
// with the same role or a green verify receipt that includes baseline tests.
func readFocusedQualityObservations(ctx context.Context, files quality.ArtifactReader, evidenceRef string, work testgenflow.WorkRequest, expected []string) ([]qualitySubjectObservation, error) {
	var pair testgenflow.PairEvidence
	data, err := files.Get(ctx, evidenceRef, 1<<20)
	if err != nil {
		return nil, err
	}
	if artifact.Digest(data) != evidenceRef || json.Unmarshal(data, &pair) != nil || pair.SchemaVersion != "1" ||
		pair.RunID != work.RunID || pair.Phase != "focused_tests" || pair.ProfileDigest != work.Request.ProfileDigest ||
		pair.TestArtifactDigest != work.TestArtifactDigest || pair.PatchDigest != work.PatchDigest ||
		len(pair.Subjects) != 2 || pair.Subjects[0].Subject != "base" || pair.Subjects[1].Subject != "candidate" ||
		pair.Subjects[0].Commit != work.ResolvedCommit || pair.Subjects[0].Commit == pair.Subjects[1].Commit ||
		pair.Subjects[1].Commit == "" || pair.Subjects[0].EvidenceRef == pair.Subjects[1].EvidenceRef || pair.Succeeded != pair.Subjects[1].Succeeded {
		return nil, fmt.Errorf("focused pair evidence does not bind the approved execution inputs")
	}
	observations := make([]qualitySubjectObservation, 0, 2)
	for _, subject := range pair.Subjects {
		data, err := files.Get(ctx, subject.EvidenceRef, 1<<20)
		if err != nil {
			return nil, err
		}
		var receipt localworker.Evidence
		if artifact.Digest(data) != subject.EvidenceRef || json.Unmarshal(data, &receipt) != nil || receipt.SchemaVersion != "1" ||
			receipt.Subject != subject.Subject || receipt.SourceCommit != subject.Commit || receipt.Succeeded != subject.Succeeded ||
			receipt.ProfileDigest != work.Request.ProfileDigest || receipt.TestArtifactDigest != work.TestArtifactDigest || receipt.PatchDigest != work.PatchDigest {
			return nil, fmt.Errorf("focused %s receipt conflicts with the selected pair", subject.Subject)
		}
		tests, status, failure, err := focusedQualityReports(ctx, files, receipt, expected)
		if err != nil {
			return nil, fmt.Errorf("focused %s: %w", subject.Subject, err)
		}
		observations = append(observations, qualitySubjectObservation{subject.EvidenceRef, subject.Commit, subject.Subject, status, failure, tests})
	}
	return observations, nil
}

// focusedQualityReports converts an already bound worker receipt into test
// observations. It does not authorize a task, infer cleanup, or decide quality.
func focusedQualityReports(ctx context.Context, files quality.ArtifactReader, receipt localworker.Evidence, expected []string) (execution.TestExecutionEvidence, execution.ResultStatus, string, error) {
	if receipt.Partial || receipt.Phase != "focused_tests" || !receipt.Summary.EvidenceComplete ||
		receipt.Summary.MediaType != report.JUnitMediaType || len(expected) == 0 ||
		!slices.Equal(expected, receipt.ExpectedTestIDs) || len(receipt.Summary.MissingTestIDs) != 0 || len(receipt.Summary.UnexpectedTestIDs) != 0 {
		return execution.TestExecutionEvidence{}, "", "", fmt.Errorf("focused worker evidence does not bind the complete approved test inventory")
	}
	copyIDs := func(ids []string) []string { return append([]string{}, ids...) }
	tests := execution.TestExecutionEvidence{
		ExpectedTestIDs: copyIDs(expected), SelectedTestIDs: copyIDs(receipt.ExpectedTestIDs),
		DiscoveredTestIDs: copyIDs(receipt.Summary.ReportedTestIDs), ExecutedTestIDs: copyIDs(receipt.Summary.ExecutedTestIDs),
		SkippedTestIDs: copyIDs(receipt.Summary.SkippedTestIDs), FailedTestIDs: copyIDs(receipt.Summary.FailedTestIDs),
		ReportArtifacts: []execution.Artifact{},
	}
	var names []string
	for name := range receipt.Artifacts {
		if path.Dir(name) == "reports" && strings.HasPrefix(path.Base(name), "TEST-") && strings.HasSuffix(name, ".xml") {
			names = append(names, name)
		}
	}
	if len(names) == 0 || len(names) > 128 {
		return tests, "", "", fmt.Errorf("missing or oversized focused JUnit report inventory")
	}
	slices.Sort(names)
	remaining := int64(report.MaxReportBytes)
	var reports []quality.ReportArtifactEvidence
	for i, name := range names {
		if remaining <= 0 {
			return tests, "", "", fmt.Errorf("focused JUnit reports exceed byte limit")
		}
		digest := receipt.Artifacts[name]
		raw, err := files.Get(ctx, digest, remaining)
		if err != nil {
			return tests, "", "", fmt.Errorf("read retained focused JUnit report: %w", err)
		}
		if int64(len(raw)) > remaining || artifact.Digest(raw) != digest {
			return tests, "", "", fmt.Errorf("focused JUnit report violates its digest or size bound")
		}
		remaining -= int64(len(raw))
		ref := execution.Artifact{ArtifactID: fmt.Sprintf("report-%s-%d", receipt.Subject, i+1), MediaType: report.JUnitMediaType, Digest: digest, SizeBytes: int64(len(raw))}
		tests.ReportArtifacts = append(tests.ReportArtifacts, ref)
		reports = append(reports, quality.ReportArtifactEvidence{Reference: ref, Bytes: raw})
	}
	if err := ReconcileJUnit(tests, reports); err != nil {
		return tests, "", "", fmt.Errorf("focused JUnit observation is inconclusive: %w", err)
	}
	if len(tests.SkippedTestIDs) != 0 || len(tests.ExecutedTestIDs) != len(expected) {
		return tests, "", "", fmt.Errorf("focused phase did not execute every approved test")
	}
	if receipt.ExitCode == 0 && receipt.Succeeded && len(tests.FailedTestIDs) == 0 {
		return tests, execution.ResultCompleted, "", nil
	}
	if receipt.ExitCode != 0 && !receipt.Succeeded && len(tests.FailedTestIDs) > 0 {
		return tests, execution.ResultFailed, "test_assertion_failed", nil
	}
	return tests, "", "", fmt.Errorf("focused worker exit does not match retained JUnit outcomes")
}
