package javajunit

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/report"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func TestFocusedQualityReportsRequiresAttributableJUnitOutcome(t *testing.T) {
	const id = "sample.CounterTest#countsItems"
	for _, tc := range []struct {
		name, marker, category, errorContains string
		exit                                  int
		succeeded                             bool
		status                                execution.ResultStatus
	}{
		{name: "pass", succeeded: true, status: execution.ResultCompleted},
		{name: "assertion failure", marker: "<failure/>", exit: 1, status: execution.ResultFailed, category: "test_assertion_failed"},
		{name: "runtime error", marker: "<error/>", exit: 1, errorContains: "execution error"},
		{name: "retry", marker: "<flakyError/>", exit: 1, errorContains: "retry or flaky"},
		{name: "contradictory exit", marker: "<failure/>", succeeded: true, errorContains: "exit does not match"},
		{name: "missing report", errorContains: "missing or oversized"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files, err := artifact.NewFileStore(t.TempDir(), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = files.Close() })
			ctx := context.Background()
			ids := []string{id}
			receipt := localworker.Evidence{
				Subject: "base", Phase: "focused_tests", ExitCode: tc.exit, Succeeded: tc.succeeded, ExpectedTestIDs: ids,
				Summary: report.Summary{MediaType: report.JUnitMediaType, ReportedTestIDs: ids, ExecutedTestIDs: ids, EvidenceComplete: true},
			}
			if tc.marker != "" {
				receipt.Summary.FailedTestIDs = ids
			}
			if tc.name != "missing report" {
				ref, err := files.Put(ctx, []byte(`<testsuite><testcase classname="sample.CounterTest" name="countsItems">`+tc.marker+`</testcase></testsuite>`))
				if err != nil {
					t.Fatal(err)
				}
				receipt.Artifacts = map[string]string{"reports/TEST-sample.CounterTest.xml": ref.Digest}
			}
			result, status, category, err := focusedQualityReports(ctx, files, receipt, ids)
			if tc.errorContains != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errorContains) || status != "" || category != "" {
					t.Fatalf("status=%q category=%q err=%v; want no classification and %q", status, category, err, tc.errorContains)
				}
				return
			}
			if err != nil || status != tc.status || category != tc.category || len(result.ReportArtifacts) != 1 || result.ReportArtifacts[0].Digest != receipt.Artifacts["reports/TEST-sample.CounterTest.xml"] {
				t.Fatalf("status=%q category=%q tests=%+v err=%v", status, category, result, err)
			}
		})
	}
}

func TestReconcileJUnitNestedClassBinaryNameMatchesSourceIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, className, testID string
	}{
		{name: "nested class", className: "sample.Outer$Inner", testID: "sample.Outer.Inner#countsItems"},
		{name: "top-level dollar identifier", className: "sample.Dollar$Test", testID: "sample.Dollar$Test#countsItems"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(`<testsuite><testcase classname="` + tc.className + `" name="countsItems"/></testsuite>`)
			ref := execution.Artifact{
				ArtifactID: "report-1", MediaType: "application/xml", Digest: artifact.Digest(body), SizeBytes: int64(len(body)),
			}
			summary := execution.TestExecutionEvidence{
				ExpectedTestIDs: []string{tc.testID}, ExecutedTestIDs: []string{tc.testID},
				ReportArtifacts: []execution.Artifact{ref},
			}
			if err := ReconcileJUnit(summary, []quality.ReportArtifactEvidence{{Reference: ref, Bytes: body}}); err != nil {
				t.Fatalf("reconcile nested test identity: %v", err)
			}
		})
	}
}

func TestReadFocusedQualityObservationsBindsPairToApprovedInputs(t *testing.T) {
	ctx := t.Context()
	files, err := artifact.NewFileStore(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = files.Close() })
	put := func(body []byte) string {
		t.Helper()
		ref, err := files.Put(ctx, body)
		if err != nil {
			t.Fatal(err)
		}
		return ref.Digest
	}
	putJSON := func(value any) string {
		t.Helper()
		body, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return put(body)
	}
	ids := []string{"sample.CounterTest#countsItems"}
	work := testgenflow.WorkRequest{RunID: "run-1", ResolvedCommit: "base-commit", TestArtifactDigest: "test-digest", PatchDigest: "patch-digest",
		Request: testgenflow.Request{ProfileDigest: "profile-digest"}}
	pair := testgenflow.PairEvidence{SchemaVersion: "1", Phase: "focused_tests", RunID: work.RunID, ProfileDigest: work.Request.ProfileDigest,
		TestArtifactDigest: work.TestArtifactDigest, PatchDigest: work.PatchDigest, Succeeded: true}
	for _, role := range []string{"base", "candidate"} {
		receipt := localworker.Evidence{SchemaVersion: "1", Subject: role, SourceCommit: role + "-commit", ProfileDigest: pair.ProfileDigest,
			Phase: pair.Phase, TestArtifactDigest: pair.TestArtifactDigest, PatchDigest: pair.PatchDigest, ExpectedTestIDs: ids,
			Summary: report.Summary{MediaType: report.JUnitMediaType, ReportedTestIDs: ids, ExecutedTestIDs: ids, EvidenceComplete: true}, Succeeded: role == "candidate"}
		marker := ""
		if role == "base" {
			receipt.ExitCode = 1
			receipt.Summary.FailedTestIDs = ids
			marker = "<failure/>"
		}
		receipt.Artifacts = map[string]string{"reports/TEST-Counter.xml": put([]byte(`<testsuite><testcase classname="sample.CounterTest" name="countsItems">` + marker + `</testcase></testsuite>`))}
		pair.Subjects = append(pair.Subjects, testgenflow.SubjectOutcome{Subject: role, Commit: receipt.SourceCommit, Succeeded: receipt.Succeeded, EvidenceRef: putJSON(receipt)})
	}
	focusedRef := putJSON(pair)
	got, err := readFocusedQualityObservations(ctx, files, focusedRef, work, ids)
	if err != nil || len(got) != 2 || got[0].Status != execution.ResultFailed || got[1].Status != execution.ResultCompleted {
		t.Fatalf("observations=%+v err=%v", got, err)
	}
	wrong := work
	wrong.PatchDigest = "another-patch"
	if _, err := readFocusedQualityObservations(ctx, files, focusedRef, wrong, ids); err == nil {
		t.Fatal("a different patch was credited")
	}
	pair.Subjects[1].EvidenceRef = pair.Subjects[0].EvidenceRef
	if _, err := readFocusedQualityObservations(ctx, files, putJSON(pair), work, ids); err == nil {
		t.Fatal("duplicate subject receipt was credited")
	}
}
