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
	ref := artifact.Ref{Digest: artifact.Digest([]byte("evidence")), SizeBytes: 8}
	if err := store.RecordMavenEvidence(ctx, request, ref); !errors.Is(err, execution.ErrResultNotReady) {
		t.Fatalf("checkpoint before completion: %v", err)
	}
	completed := testObservation(t, claim, uint64(claim.FencingToken), provider.StatusCompleted, claim.ProviderJob, now)
	if err := store.RecordObservation(ctx, claim, completed, now, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordMavenEvidence(ctx, request, ref); err != nil {
		t.Fatal(err)
	}
	restarted := integrationStore(t)
	if got, err := restarted.MavenEvidence(ctx, request); err != nil || got != ref {
		t.Fatalf("recovered evidence = %v, %v; want %v", got, err, ref)
	}
	if err := restarted.RecordMavenEvidence(ctx, request, ref); err != nil {
		t.Fatalf("identical replay: %v", err)
	}
	if err := restarted.RecordMavenEvidence(ctx, request, artifact.Ref{Digest: artifact.Digest([]byte("other")), SizeBytes: 5}); !errors.Is(err, execution.ErrResultConflict) {
		t.Fatalf("conflicting replay: %v", err)
	}
	wrong := request
	wrong.KnownJob.ID = "replacement"
	if got, err := restarted.MavenEvidence(ctx, wrong); !errors.Is(err, provider.ErrAttemptConflict) || got != (artifact.Ref{}) {
		t.Fatalf("replacement lookup = %v, %v", got, err)
	}
	if err := restarted.RecordMavenEvidence(ctx, wrong, ref); !errors.Is(err, provider.ErrAttemptConflict) {
		t.Fatalf("replacement write: %v", err)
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
	if err := store.RecordObservation(ctx, claim, completed, now, time.Second); err != nil {
		t.Fatal(err)
	}

	collection, err := store.ClaimNext(ctx, "collection-controller", claim.Provider, now.Add(time.Second), time.Minute, time.Second)
	if err != nil || collection == nil || collection.Action != execution.ActionCollect || collection.AttemptID != claim.AttemptID ||
		collection.ProviderJob != claim.ProviderJob || collection.TaskRevision != 4 || !collection.StartedAt.Equal(now) {
		if collection == nil {
			t.Fatalf("completed attempt collection claim is nil: %v", err)
		}
		t.Fatalf("completed attempt collection claim action=%q attempt=%q job=%q task_revision=%d started_at=%s err=%v; want fenced collection at task revision 4", collection.Action, collection.AttemptID, collection.ProviderJob.ID, collection.TaskRevision, collection.StartedAt, err)
	}
	if _, err := store.ClaimNext(ctx, "second-collection-controller", claim.Provider, now.Add(2*time.Second), time.Minute, time.Second); err != nil {
		t.Fatalf("concurrent collection claim: %v", err)
	}
	if err := store.ScheduleReconciliation(ctx, *collection, now.Add(2*time.Second), time.Second); err != nil {
		t.Fatalf("reschedule incomplete collection: %v", err)
	}
	retry, err := store.ClaimNext(ctx, "collection-retry", claim.Provider, now.Add(3*time.Second), time.Minute, time.Second)
	if err != nil || retry == nil || retry.Action != execution.ActionCollect || retry.AttemptID != claim.AttemptID || retry.FencingToken != collection.FencingToken+1 {
		t.Fatalf("recovered collection claim = %#v, %v; want same attempt with a new fence", retry, err)
	}
}
