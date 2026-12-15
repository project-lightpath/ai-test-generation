package postgres

import (
	"errors"
	"reflect"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testkit"
)

func TestPostgresExecutionProviderStagesAreFencedAndRecoverable(t *testing.T) {
	store, _, claim, _ := lifecycleAttempt(t)
	ctx := t.Context()
	spec, err := execution.DecodeTaskSpec(claim.TaskSpec)
	if err != nil {
		t.Fatal(err)
	}
	refs := testkit.ReferenceStore{}
	taskRef, err := refs.Resolve("application/json", claim.TaskSpecDigest, int64(len(claim.TaskSpec)))
	if err != nil {
		t.Fatal(err)
	}
	profileRef, err := refs.Resolve(spec.Profile.Artifact.MediaType, spec.Profile.Artifact.Digest, spec.Profile.Artifact.SizeBytes)
	if err != nil {
		t.Fatal(err)
	}
	request := provider.SubmitRequest{
		TaskID: claim.TaskID, AttemptID: claim.AttemptID, SubmissionToken: claim.SubmissionToken,
		TaskSpecDigest: claim.TaskSpecDigest, TaskSpecArtifact: taskRef,
		ProfileID: spec.Profile.ProfileID, ProfileVersion: spec.Profile.ProfileVersion,
		ProfileDigest: profileRef.Digest, ProfileArtifact: profileRef, KnownJob: claim.ProviderJob,
	}
	stage := provider.ExecutionStageRecord{
		AttemptID: claim.AttemptID, SubmissionToken: claim.SubmissionToken, TaskSpecDigest: claim.TaskSpecDigest,
		ProviderJob: claim.ProviderJob, State: "preparing", WorkspaceClaim: "inputs-attempt", WorkspaceClaimUID: "workspace-claim-uid",
		ResultsClaim: "results-attempt", ResultsClaimUID: "results-claim-uid", PreparationPolicy: provider.JobRef{ID: "prep-policy-uid"},
	}
	if err := store.CreateExecutionStage(ctx, request, stage); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateExecutionStage(ctx, request, stage); err != nil {
		t.Fatalf("identical create replay: %v", err)
	}
	current, err := store.GetExecutionStage(ctx, request)
	if err != nil || current.Version != 1 || current.State != "preparing" {
		t.Fatalf("initial stage = %#v, %v", current, err)
	}

	preparing := current
	preparing.Version++
	preparing.PreparationJob = provider.JobRef{ID: "preparation-uid"}
	if err := store.UpdateExecutionStage(ctx, request, current.Version, preparing); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateExecutionStage(ctx, request, current.Version, preparing); err != nil {
		t.Fatalf("identical update replay: %v", err)
	}
	prepared := preparing
	prepared.Version++
	prepared.State = "prepared"
	prepared.PreparedHandoff = &provider.PreparedHandoff{
		Status: "workspace_prepared", AttemptID: claim.AttemptID, TaskSpecDigest: claim.TaskSpecDigest,
		Workspace: "/work/atg-checkout-1", MaterializedDigest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	if err := store.UpdateExecutionStage(ctx, request, preparing.Version, prepared); err != nil {
		t.Fatal(err)
	}
	executing := prepared
	executing.Version++
	executing.State = "executing"
	executing.MavenJob = provider.JobRef{ID: "maven-uid"}
	executing.MavenPolicy = provider.JobRef{ID: "maven-policy-uid"}
	if err := store.UpdateExecutionStage(ctx, request, prepared.Version, executing); err != nil {
		t.Fatal(err)
	}

	restarted := integrationStore(t)
	recovered, err := restarted.GetExecutionStage(ctx, request)
	if err != nil || !reflect.DeepEqual(recovered, executing) {
		t.Fatalf("recovered execution stage = %#v, %v; want %#v", recovered, err, executing)
	}
	conflict := executing
	conflict.MavenJob = provider.JobRef{ID: "replacement-maven-uid"}
	if err := restarted.UpdateExecutionStage(ctx, request, prepared.Version, conflict); !errors.Is(err, provider.ErrStageConflict) {
		t.Fatalf("conflicting stale stage update: %v", err)
	}
	wrong := request
	wrong.TaskSpecDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	wrong.TaskSpecArtifact.Digest = wrong.TaskSpecDigest
	if _, err := restarted.GetExecutionStage(ctx, wrong); !errors.Is(err, provider.ErrStageConflict) {
		t.Fatalf("wrong task digest stage lookup: %v", err)
	}
}
