package postgres

import (
	"errors"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testkit"
)

func TestPostgresMavenEvidenceCheckpoint(t *testing.T) {
	store, _, claim, now := lifecycleAttempt(t)
	ctx := t.Context()
	spec, err := execution.DecodeTaskSpec(claim.TaskSpec)
	if err != nil {
		t.Fatal(err)
	}
	refs := testkit.ReferenceStore{}
	task, err := refs.Resolve("application/json", claim.TaskSpecDigest, int64(len(claim.TaskSpec)))
	if err != nil {
		t.Fatal(err)
	}
	approved := spec.Profile.Artifact
	profile, err := refs.Resolve(approved.MediaType, approved.Digest, approved.SizeBytes)
	if err != nil {
		t.Fatal(err)
	}
	request := provider.SubmitRequest{TaskID: claim.TaskID, AttemptID: claim.AttemptID, SubmissionToken: claim.SubmissionToken,
		TaskSpecDigest: task.Digest, TaskSpecArtifact: task, ProfileID: spec.Profile.ProfileID, ProfileVersion: spec.Profile.ProfileVersion,
		ProfileDigest: profile.Digest, ProfileArtifact: profile, KnownJob: claim.ProviderJob}
	mavenJobUID := "maven-job-uid"
	stage := provider.ExecutionStageRecord{
		Version: 1, AttemptID: claim.AttemptID, SubmissionToken: claim.SubmissionToken, TaskSpecDigest: claim.TaskSpecDigest,
		ProviderJob: claim.ProviderJob, State: "preparing", WorkspaceClaim: "workspace-evidence", ResultsClaim: "results-evidence",
	}
	if err := store.CreateExecutionStage(ctx, request, stage); err != nil {
		t.Fatal(err)
	}
	withPreparation := stage
	withPreparation.Version++
	withPreparation.WorkspaceClaimUID, withPreparation.ResultsClaimUID = "workspace-uid", "results-uid"
	withPreparation.PreparationJob, withPreparation.PreparationPolicy = provider.JobRef{ID: "preparation-uid"}, provider.JobRef{ID: "preparation-policy-uid"}
	if err := store.UpdateExecutionStage(ctx, request, stage.Version, withPreparation); err != nil {
		t.Fatal(err)
	}
	prepared := withPreparation
	prepared.Version++
	prepared.State = "prepared"
	prepared.PreparedHandoff = &provider.PreparedHandoff{Status: "workspace_prepared", AttemptID: claim.AttemptID,
		TaskSpecDigest: claim.TaskSpecDigest, Workspace: "/work/atg-checkout-123", MaterializedDigest: spec.Generation.Tests.Digest}
	if err := store.UpdateExecutionStage(ctx, request, withPreparation.Version, prepared); err != nil {
		t.Fatal(err)
	}
	executing := prepared
	executing.Version++
	executing.State = "executing"
	executing.MavenJob, executing.MavenPolicy = provider.JobRef{ID: mavenJobUID}, provider.JobRef{ID: "maven-policy-uid"}
	if err := store.UpdateExecutionStage(ctx, request, prepared.Version, executing); err != nil {
		t.Fatal(err)
	}
	completedStage := executing
	completedStage.Version++
	completedStage.State = "completed"
	if err := store.UpdateExecutionStage(ctx, request, executing.Version, completedStage); err != nil {
		t.Fatal(err)
	}
	ref := artifact.Ref{Digest: artifact.Digest([]byte("evidence")), SizeBytes: 8}
	if err := store.RecordMavenEvidence(ctx, request, mavenJobUID, ref); !errors.Is(err, execution.ErrResultNotReady) {
		t.Fatalf("checkpoint before completion: %v", err)
	}
	completed := testObservation(t, claim, uint64(claim.FencingToken), provider.StatusCompleted, claim.ProviderJob, now)
	if err := store.RecordObservation(ctx, claim, completed, now, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordMavenEvidence(ctx, request, mavenJobUID, ref); err != nil {
		t.Fatal(err)
	}
	restarted := integrationStore(t)
	if got, err := restarted.MavenEvidence(ctx, request, mavenJobUID); err != nil || got != ref {
		t.Fatalf("recovered evidence = %v, %v; want %v", got, err, ref)
	}
	if err := restarted.RecordMavenEvidence(ctx, request, mavenJobUID, ref); err != nil {
		t.Fatalf("identical replay: %v", err)
	}
	if err := restarted.RecordMavenEvidence(ctx, request, mavenJobUID, artifact.Ref{Digest: artifact.Digest([]byte("other")), SizeBytes: 5}); !errors.Is(err, execution.ErrResultConflict) {
		t.Fatalf("conflicting replay: %v", err)
	}
	wrong := request
	wrong.KnownJob.ID = "replacement"
	if got, err := restarted.MavenEvidence(ctx, wrong, mavenJobUID); !errors.Is(err, provider.ErrAttemptConflict) || got != (artifact.Ref{}) {
		t.Fatalf("replacement lookup = %v, %v", got, err)
	}
	if err := restarted.RecordMavenEvidence(ctx, wrong, mavenJobUID, ref); !errors.Is(err, provider.ErrAttemptConflict) {
		t.Fatalf("replacement write: %v", err)
	}
	if got, err := restarted.MavenEvidence(ctx, request, "replacement-maven-uid"); !errors.Is(err, provider.ErrAttemptConflict) || got != (artifact.Ref{}) {
		t.Fatalf("replacement Maven Job lookup = %v, %v", got, err)
	}
	current, err := restarted.GetTask(ctx, claim.TaskID)
	if err != nil || current.ExecutionResult != nil || current.Status != "collecting" {
		t.Fatalf("checkpoint changed the task result: %#v, %v", current, err)
	}
}

func TestPostgresCompletedAttemptSchedulesCollectionClaim(t *testing.T) {
	store, _, claim, now := lifecycleAttempt(t)
	ctx := t.Context()
	completed := testObservation(t, claim, uint64(claim.FencingToken), provider.StatusCompleted, claim.ProviderJob, now)
	completed.TaskResults = []provider.TaskResult{{Name: "commit", Value: "0123456789abcdef"}}
	if err := store.RecordObservation(ctx, claim, completed, now, time.Second); err != nil {
		t.Fatal(err)
	}

	collection, err := store.ClaimNext(ctx, "collection-controller", claim.Provider, now.Add(time.Second), time.Minute, time.Second)
	if err != nil || collection == nil || collection.Action != execution.ActionCollect || collection.AttemptID != claim.AttemptID ||
		collection.ProviderJob != claim.ProviderJob || collection.TaskRevision != 4 || !collection.StartedAt.Equal(now) ||
		collection.LastObservation == nil || len(collection.LastObservation.TaskResults) != 1 || collection.LastObservation.TaskResults[0] != completed.TaskResults[0] {
		if collection == nil {
			t.Fatalf("completed attempt collection claim is nil: %v", err)
		}
		t.Fatalf("completed attempt collection claim action=%q attempt=%q job=%q task_revision=%d started_at=%s err=%v; want fenced collection at task revision 4", collection.Action, collection.AttemptID, collection.ProviderJob.ID, collection.TaskRevision, collection.StartedAt, err)
	}
	if retry2, err := store.ClaimNext(ctx, "second-collection-controller", claim.Provider, now.Add(2*time.Second), time.Minute, time.Second); err != nil || retry2 != nil {
		t.Fatalf("concurrent collection claim must not double-claim: claim=%#v err=%v", retry2, err)
	}
	if err := store.ScheduleReconciliation(ctx, *collection, now.Add(2*time.Second), time.Second); err != nil {
		t.Fatalf("reschedule incomplete collection: %v", err)
	}
	retry, err := store.ClaimNext(ctx, "collection-retry", claim.Provider, now.Add(3*time.Second), time.Minute, time.Second)
	if err != nil || retry == nil || retry.Action != execution.ActionCollect || retry.AttemptID != claim.AttemptID || retry.FencingToken != collection.FencingToken+1 {
		t.Fatalf("recovered collection claim = %#v, %v; want same attempt with a new fence", retry, err)
	}
	if retry.LastObservation == nil || len(retry.LastObservation.TaskResults) != 1 || retry.LastObservation.TaskResults[0] != completed.TaskResults[0] {
		t.Fatalf("recovered collection lost provider results: %#v", retry.LastObservation)
	}
}
