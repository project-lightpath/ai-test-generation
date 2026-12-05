package testgenflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
)

func putPairArtifact(t *testing.T, store *artifact.FileStore, data []byte) string {
	t.Helper()
	ref, err := store.Put(context.Background(), data)
	if err != nil {
		t.Fatal(err)
	}
	return ref.Digest
}

func TestDifferentialOracleMismatchFailsNonDiscriminatingPair(t *testing.T) {
	store, err := artifact.NewFileStore(t.TempDir(), maxOracleArtifactBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	profileDigest := "sha256:" + strings.Repeat("a", 64)
	testPath := "src/test/java/example/GeneratedTest.java"
	artifactDigest := digest([]byte("approved tests"))
	planOut := fmt.Sprintf(`{"output":{"scenarios":[{"test_path":%q,"expected_outcomes":{"base":"fail","candidate":"pass"}}]}}`, testPath)
	planRef := putPairArtifact(t, store, []byte(planOut))
	stageRef := putPairArtifact(t, store, []byte(`{"result_ref":"`+planRef+`"}`))
	pair := PairEvidence{SchemaVersion: "1", Phase: "focused_tests", RunID: "run-1", ProfileDigest: profileDigest, TestArtifactDigest: artifactDigest, Subjects: []SubjectOutcome{
		{Subject: "base", Commit: strings.Repeat("c", 40), Succeeded: true, EvidenceRef: "sha256:" + strings.Repeat("e", 64)},
		{Subject: "candidate", Commit: strings.Repeat("d", 40), Succeeded: true, EvidenceRef: "sha256:" + strings.Repeat("f", 64)},
	}, Succeeded: true}
	pairRef := putPairArtifact(t, store, mustPairJSON(t, pair))
	run := Run{RunID: "run-1", Request: Request{ProfileDigest: profileDigest, InputMode: InputModeModelGeneration}, ChangedTestPaths: []string{testPath}, Reviews: []GenerationReview{{Stage: "plan", Action: "approve", Attempt: 1, ArtifactRef: stageRef}}}
	work := ExecutionRequest{WorkRequest: WorkRequest{RunID: "run-1", Attempt: 1, TestArtifactDigest: artifactDigest}, Phase: ExecutionPhaseFocusedTests}
	result := ExecutionResult{Succeeded: true, EvidenceRef: pairRef}

	diagnostic, mismatch, err := DifferentialOracleMismatch(context.Background(), store, run, work, result)
	if err != nil || !mismatch || !strings.Contains(diagnostic, "subject base was declared to fail but passed") || !strings.Contains(diagnostic, "does not discriminate") {
		t.Fatalf("non-discriminating pair not failed: mismatch=%t diagnostic=%q err=%v", mismatch, diagnostic, err)
	}

	pair.Subjects[0].Succeeded = false
	discriminating := ExecutionResult{Succeeded: true, EvidenceRef: putPairArtifact(t, store, mustPairJSON(t, pair))}
	if _, mismatch, err = DifferentialOracleMismatch(context.Background(), store, run, work, discriminating); err != nil || mismatch {
		t.Fatalf("discriminating pair was failed against its declared oracle: mismatch=%t err=%v", mismatch, err)
	}

	noReviews := run
	noReviews.Reviews = nil
	if _, mismatch, err = DifferentialOracleMismatch(context.Background(), store, noReviews, work, result); err != nil || mismatch {
		t.Fatalf("pair without a declared oracle was failed: mismatch=%t err=%v", mismatch, err)
	}
	if _, mismatch, err = DifferentialOracleMismatch(context.Background(), nil, run, work, result); err != nil || mismatch {
		t.Fatalf("pair without artifact access was failed: mismatch=%t err=%v", mismatch, err)
	}

	singleSubject := ExecutionResult{Succeeded: true, EvidenceRef: putPairArtifact(t, store, []byte(`{"schema_version":"1","phase":"focused_tests","source_commit":"`+strings.Repeat("c", 40)+`"}`))}
	if _, mismatch, err = DifferentialOracleMismatch(context.Background(), store, run, work, singleSubject); err != nil || mismatch {
		t.Fatalf("single-subject evidence treated as a conflicting pair: mismatch=%t err=%v", mismatch, err)
	}
}

func TestDifferentialOracleFailsClosedOnUnusableEvidence(t *testing.T) {
	store, err := artifact.NewFileStore(t.TempDir(), maxOracleArtifactBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	profileDigest := "sha256:" + strings.Repeat("a", 64)
	testPath := "src/test/java/example/GeneratedTest.java"
	artifactDigest := digest([]byte("approved tests"))
	run := Run{RunID: "run-1", Request: Request{ProfileDigest: profileDigest, InputMode: InputModeModelGeneration}, ChangedTestPaths: []string{testPath}}
	work := ExecutionRequest{WorkRequest: WorkRequest{RunID: "run-1", Attempt: 1, TestArtifactDigest: artifactDigest}, Phase: ExecutionPhaseFocusedTests}

	planOut := fmt.Sprintf(`{"output":{"scenarios":[{"test_path":%q,"expected_outcomes":{"base":"fail","candidate":"pass"}}]}}`, testPath)
	planRef := putPairArtifact(t, store, []byte(planOut))
	stageRef := putPairArtifact(t, store, []byte(`{"result_ref":"`+planRef+`"}`))
	run.Reviews = []GenerationReview{{Stage: "plan", Action: "approve", Attempt: 1, ArtifactRef: stageRef}}

	for name, evidence := range map[string][]byte{
		"corrupt pair document":  []byte(`{"subjects":[{"subject":"base"`),
		"pair binds other run":   mustPairJSON(t, PairEvidence{Phase: "focused_tests", RunID: "other-run", ProfileDigest: profileDigest, TestArtifactDigest: artifactDigest, Subjects: []SubjectOutcome{{Subject: "base", Succeeded: true}, {Subject: "candidate", Succeeded: true}}}),
		"pair wrong subject set": mustPairJSON(t, PairEvidence{Phase: "focused_tests", RunID: "run-1", ProfileDigest: profileDigest, TestArtifactDigest: artifactDigest, Subjects: []SubjectOutcome{{Subject: "base", Succeeded: true}}}),
		"pair duplicate subject": mustPairJSON(t, PairEvidence{Phase: "focused_tests", RunID: "run-1", ProfileDigest: profileDigest, TestArtifactDigest: artifactDigest, Subjects: []SubjectOutcome{{Subject: "candidate", Succeeded: true}, {Subject: "candidate", Succeeded: true}}}),
		"pair wrong phase":       mustPairJSON(t, PairEvidence{Phase: "verify", RunID: "run-1", ProfileDigest: profileDigest, TestArtifactDigest: artifactDigest, Subjects: []SubjectOutcome{{Subject: "base", Succeeded: true}, {Subject: "candidate", Succeeded: true}}}),
	} {
		t.Run(name, func(t *testing.T) {
			result := ExecutionResult{Succeeded: true, EvidenceRef: putPairArtifact(t, store, evidence)}
			diagnostic, mismatch, err := DifferentialOracleMismatch(context.Background(), store, run, work, result)
			if err != nil || !mismatch || diagnostic == "" {
				t.Fatalf("unusable pair evidence did not fail closed: mismatch=%t diagnostic=%q err=%v", mismatch, diagnostic, err)
			}
		})
	}

	for name, stage := range map[string]string{
		"malformed plan stage": `{"result_ref":`,
		"missing result ref":   `{"status":"completed"}`,
	} {
		t.Run(name, func(t *testing.T) {
			brokenRef := putPairArtifact(t, store, []byte(stage))
			broken := run
			broken.Reviews = []GenerationReview{{Stage: "plan", Action: "approve", Attempt: 1, ArtifactRef: brokenRef}}
			result := passingPairResult(t, store, run.RunID, profileDigest, artifactDigest)
			diagnostic, mismatch, err := DifferentialOracleMismatch(context.Background(), store, broken, work, result)
			if err != nil || !mismatch || diagnostic == "" {
				t.Fatalf("unusable plan evidence did not fail closed: mismatch=%t diagnostic=%q err=%v", mismatch, diagnostic, err)
			}
		})
	}

	t.Run("malformed plan result", func(t *testing.T) {
		brokenPlan := putPairArtifact(t, store, []byte(`{"output":{"scenarios":[`))
		brokenStage := putPairArtifact(t, store, []byte(`{"result_ref":"`+brokenPlan+`"}`))
		broken := run
		broken.Reviews = []GenerationReview{{Stage: "plan", Action: "approve", Attempt: 1, ArtifactRef: brokenStage}}
		result := passingPairResult(t, store, run.RunID, profileDigest, artifactDigest)
		diagnostic, mismatch, err := DifferentialOracleMismatch(context.Background(), store, broken, work, result)
		if err != nil || !mismatch || !strings.Contains(diagnostic, "malformed") {
			t.Fatalf("malformed plan result did not fail closed: mismatch=%t diagnostic=%q err=%v", mismatch, diagnostic, err)
		}
	})

	t.Run("unsupported expectation value", func(t *testing.T) {
		unsupported := putPairArtifact(t, store, []byte(fmt.Sprintf(`{"output":{"scenarios":[{"test_path":%q,"expected_outcomes":{"base":"maybe"}}]}}`, testPath)))
		unStage := putPairArtifact(t, store, []byte(`{"result_ref":"`+unsupported+`"}`))
		broken := run
		broken.Reviews = []GenerationReview{{Stage: "plan", Action: "approve", Attempt: 1, ArtifactRef: unStage}}
		result := passingPairResult(t, store, run.RunID, profileDigest, artifactDigest)
		diagnostic, mismatch, err := DifferentialOracleMismatch(context.Background(), store, broken, work, result)
		if err != nil || !mismatch || !strings.Contains(diagnostic, "unsupported expected outcome") {
			t.Fatalf("unsupported expectation did not fail closed: mismatch=%t diagnostic=%q err=%v", mismatch, diagnostic, err)
		}
	})

	t.Run("store failure is pending not failure", func(t *testing.T) {
		result := ExecutionResult{Succeeded: true, EvidenceRef: "sha256:" + strings.Repeat("9", 64)}
		_, mismatch, err := DifferentialOracleMismatch(context.Background(), store, run, work, result)
		if err == nil || mismatch || !errors.Is(err, ErrWorkPending) {
			t.Fatalf("missing store artifact must be a pending error, not a verdict: mismatch=%t err=%v", mismatch, err)
		}
	})
}

func TestCoordinatorFailsNonDiscriminatingFocusedPairAgainstDeclaredOracle(t *testing.T) {
	store, err := artifact.NewFileStore(t.TempDir(), maxOracleArtifactBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	run := startGeneration(t, modelRun(t))
	testPath := "src/test/java/example/GeneratedTest.java"
	planOut := fmt.Sprintf(`{"output":{"scenarios":[{"test_path":%q,"expected_outcomes":{"base":"fail","candidate":"pass"}}]}}`, testPath)
	planRef := putPairArtifact(t, store, []byte(planOut))
	stageRef := putPairArtifact(t, store, []byte(`{"result_ref":"`+planRef+`"}`))
	for _, stage := range []string{"analysis", "plan", "code"} {
		checkpoint := &GenerationCheckpoint{Stage: stage, ArtifactRef: stageRef, Attempt: 1, IssuedRevision: run.Revision + 1, ExpiresAt: run.UpdatedAt.Add(time.Hour)}
		checkpoint.ID = GenerationCheckpointID(run.RunID, run.RequestDigest, 1, stage, stageRef, checkpoint.IssuedRevision)
		run = apply(t, run, Event{Type: EventGenerationCheckpointRequested, Checkpoint: checkpoint}, run.UpdatedAt.Add(time.Second))
		review := modelReview(run, "approve")
		run = apply(t, run, Event{Type: EventGenerationReviewDecided, Review: &review}, review.DecidedAt)
	}
	run = completeModelGeneration(t, run)
	pair := PairEvidence{SchemaVersion: "1", Phase: "focused_tests", RunID: run.RunID, ProfileDigest: run.Request.ProfileDigest, TestArtifactDigest: run.Attempts[len(run.Attempts)-1].TestArtifactDigest, Subjects: []SubjectOutcome{
		{Subject: "base", Commit: strings.Repeat("c", 40), Succeeded: true, EvidenceRef: "sha256:" + strings.Repeat("e", 64)},
		{Subject: "candidate", Commit: strings.Repeat("d", 40), Succeeded: true, EvidenceRef: "sha256:" + strings.Repeat("f", 64)},
	}, Succeeded: true}
	pairRef := putPairArtifact(t, store, mustPairJSON(t, pair))

	repository := newMemoryRepository()
	if _, _, err := repository.CreateRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	workers := &fakeTestGenerationWorkers{execution: []ExecutionResult{{Succeeded: true, EvidenceRef: pairRef}}}
	coordinator := Coordinator{Repository: repository, Generation: workers, Execution: workers, Artifacts: store, Now: func() time.Time { return run.UpdatedAt }}
	updated, err := coordinator.Advance(context.Background(), run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Stage != StageGenerate || updated.Attempts[len(updated.Attempts)-1].Status != AttemptFailed || !strings.Contains(updated.LastError, "declared to fail but passed") {
		t.Fatalf("non-discriminating pair not routed to repair: stage=%s lastError=%q", updated.Stage, updated.LastError)
	}

	unwired := newMemoryRepository()
	recreated := cloneRun(run)
	if _, _, err := unwired.CreateRun(context.Background(), recreated); err != nil {
		t.Fatal(err)
	}
	workers = &fakeTestGenerationWorkers{execution: []ExecutionResult{{Succeeded: true, EvidenceRef: pairRef}}}
	coordinator = Coordinator{Repository: unwired, Generation: workers, Execution: workers, Now: func() time.Time { return recreated.UpdatedAt }}
	updated, err = coordinator.Advance(context.Background(), recreated.RunID)
	if err != nil || updated.Stage != StageFinalVerify || updated.Attempts[len(updated.Attempts)-1].Status != AttemptAccepted {
		t.Fatalf("coordinator without artifact access must not enforce the oracle: stage=%s err=%v", updated.Stage, err)
	}
}

func passingPairResult(t *testing.T, store *artifact.FileStore, runID, profileDigest, artifactDigest string) ExecutionResult {
	t.Helper()
	pair := PairEvidence{Phase: "focused_tests", RunID: runID, ProfileDigest: profileDigest, TestArtifactDigest: artifactDigest, Subjects: []SubjectOutcome{{Subject: "base", Succeeded: true}, {Subject: "candidate", Succeeded: true}}}
	return ExecutionResult{Succeeded: true, EvidenceRef: putPairArtifact(t, store, mustPairJSON(t, pair))}
}

func mustPairJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
