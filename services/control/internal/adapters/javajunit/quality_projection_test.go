package javajunit

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func TestLoadCompletedQualityEvidenceRejectsNonFinalAndUnboundPublications(t *testing.T) {
	files, err := artifact.NewFileStore(t.TempDir(), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = files.Close() })
	for _, tc := range []string{"not completed", "wrong mode", "cleanup unconfirmed", "wrong run", "wrong patch", "missing observation"} {
		t.Run(tc, func(t *testing.T) {
			run := testgenflow.Run{RunID: "run-1", Revision: 12, Status: testgenflow.StatusCompleted, PatchDigest: "patch-digest",
				Attempts: make([]testgenflow.GenerationAttempt, 1),
				Request:  testgenflow.Request{InputMode: testgenflow.InputModeModelGeneration, CompletionMode: testgenflow.CompletionModePatchOnly}}
			p := qualityPublication{Contract: executionRunManifestContract, Mode: "model_generation_patch_only", RunID: run.RunID,
				Accepted: run.AttemptCount(), PatchDigest: run.PatchDigest, Cleanup: true}
			switch tc {
			case "not completed":
				run.Status = testgenflow.StatusWaitingReview
			case "wrong mode":
				run.Request.InputMode = testgenflow.InputModeArtifactInput
			case "cleanup unconfirmed":
				p.Cleanup = false
			case "wrong run":
				p.RunID = "another-run"
			case "wrong patch":
				p.PatchDigest = "another-patch"
			}
			data, err := json.Marshal(p)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := files.Put(context.Background(), data)
			if err != nil {
				t.Fatal(err)
			}
			run.ResultArtifactRef = ref.Digest
			if _, err := loadCompletedQualityEvidence(t.Context(), files, run); !errors.Is(err, errQualityProjectionUnavailable) {
				t.Fatalf("wrong rejection: %v", err)
			}
		})
	}
}

func TestProjectFocusedResultRetainsObservedIdentityAndTimes(t *testing.T) {
	const id = "sample.CounterTest#countsItems"
	sha := artifact.Digest([]byte("retained bytes"))
	commit := execution.Identity{Kind: "git-commit", ID: "pinned-commit", Digest: sha}
	spec := execution.TaskSpec{RunID: "run-1", PairID: "pair-1", TaskSpecID: "task-base", SubjectRole: "base",
		Subject: execution.Subject{Source: execution.Source{Identity: commit}, Identity: commit}, ExpectedTestIDs: []string{id},
		Profile: execution.ProfileRef{ProfileID: "pinned-profile", ProfileVersion: "1.0.0", Artifact: execution.Artifact{Digest: sha}}}
	tests := execution.TestExecutionEvidence{
		ExpectedTestIDs: []string{id}, DiscoveredTestIDs: []string{id}, SelectedTestIDs: []string{id}, ExecutedTestIDs: []string{id},
		SkippedTestIDs: []string{}, FailedTestIDs: []string{id},
	}
	ob := qualitySubjectObservation{Commit: commit.ID, Subject: "base", Status: execution.ResultFailed, FailureCategory: "test_assertion_failed", Tests: tests}
	start := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
	collected := start.Add(time.Minute)
	finish := collected.Add(time.Minute)
	receipt := localworker.Evidence{Subject: "base", WorkerID: "real-container-id", SourceCommit: commit.ID, Engine: "podman",
		ImageID: sha, StartedAt: start, CollectedAt: collected, ProfileDigest: sha, ExitCode: 1, Artifacts: map[string]string{"toolchain": sha}}
	verify := execution.Artifact{ArtifactID: "final-verification", MediaType: "application/json", Digest: sha}
	result, err := projectFocusedResult(spec, []byte("spec body"), ob, receipt, verify, finish)
	if err != nil {
		t.Fatal(err)
	}
	if result.ProviderJob.ID != receipt.WorkerID || result.Worker.Digest != sha || result.Status != execution.ResultFailed ||
		result.Phases[0].FinishedAt != collected.Format(time.RFC3339Nano) || result.FinalizedAt != finish.Format(time.RFC3339Nano) || !result.Cleanup.TerminationConfirmed {
		t.Fatalf("projected result did not preserve the observation: %+v", result)
	}
	if _, err := projectFocusedResult(spec, []byte("spec body"), ob, receipt, verify, start); !errors.Is(err, errQualityProjectionUnavailable) {
		t.Fatalf("premature cleanup confirmation accepted: %v", err)
	}
}
