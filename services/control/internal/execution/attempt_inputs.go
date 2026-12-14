package execution

import (
	"context"
	"fmt"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

// AttemptInputStore reads content from a configured store. The dispatch URI
// identifies the expected location; it is never used as a network endpoint.
type AttemptInputStore interface {
	Resolve(string, string, int64) (artifact.Reference, error)
	Get(context.Context, string, int64) ([]byte, error)
}

// LoadAttemptInputs verifies inputs for an already authorized attempt. It does
// not authenticate dispatch, obtain source, or run any profile command.
func LoadAttemptInputs(ctx context.Context, store AttemptInputStore, request provider.SubmitRequest) (TaskSpec, ExecutionProfile, error) {
	if err := request.ValidateForDispatch(); err != nil {
		return TaskSpec{}, ExecutionProfile{}, err
	}
	if store == nil {
		return TaskSpec{}, ExecutionProfile{}, fmt.Errorf("attempt input store is required")
	}
	if err := ctx.Err(); err != nil {
		return TaskSpec{}, ExecutionProfile{}, err
	}
	for _, ref := range []artifact.Reference{request.TaskSpecArtifact, request.ProfileArtifact} {
		resolved, err := store.Resolve(ref.MediaType, ref.Digest, ref.SizeBytes)
		if err != nil {
			return TaskSpec{}, ExecutionProfile{}, fmt.Errorf("resolve attempt input: %w", err)
		}
		if resolved != ref {
			return TaskSpec{}, ExecutionProfile{}, fmt.Errorf("%w: attempt input is outside the configured store", provider.ErrInvalidSubmission)
		}
	}
	if request.TaskSpecArtifact.SizeBytes > MaxTaskSpecBytes || request.ProfileArtifact.SizeBytes > MaxExecutionProfileBytes {
		return TaskSpec{}, ExecutionProfile{}, artifact.ErrTooLarge
	}
	task, err := store.Get(ctx, request.TaskSpecDigest, request.TaskSpecArtifact.SizeBytes)
	if err != nil {
		return TaskSpec{}, ExecutionProfile{}, fmt.Errorf("read task specification: %w", err)
	}
	if int64(len(task)) != request.TaskSpecArtifact.SizeBytes || DigestTaskSpec(task) != request.TaskSpecDigest {
		return TaskSpec{}, ExecutionProfile{}, fmt.Errorf("task specification: %w", artifact.ErrCorrupt)
	}
	spec, err := DecodeTaskSpec(task)
	if err != nil {
		return TaskSpec{}, ExecutionProfile{}, err
	}
	profileRef := spec.Profile.Artifact
	if spec.TaskSpecID != request.TaskID || spec.Profile.ProfileID != request.ProfileID || spec.Profile.ProfileVersion != request.ProfileVersion ||
		profileRef.Digest != request.ProfileDigest || profileRef.MediaType != request.ProfileArtifact.MediaType ||
		profileRef.URI != "" && profileRef.URI != request.ProfileArtifact.URI ||
		profileRef.SizeBytes > 0 && profileRef.SizeBytes != request.ProfileArtifact.SizeBytes {
		return TaskSpec{}, ExecutionProfile{}, fmt.Errorf("%w: task and profile bindings differ from dispatch", provider.ErrInvalidSubmission)
	}
	profileLimit := request.ProfileArtifact.SizeBytes
	if profileLimit == 0 {
		profileLimit = MaxExecutionProfileBytes
	}
	profileBytes, err := store.Get(ctx, request.ProfileDigest, profileLimit)
	if err != nil {
		return TaskSpec{}, ExecutionProfile{}, fmt.Errorf("read execution profile: %w", err)
	}
	if request.ProfileArtifact.SizeBytes > 0 && int64(len(profileBytes)) != request.ProfileArtifact.SizeBytes {
		return TaskSpec{}, ExecutionProfile{}, fmt.Errorf("execution profile: %w", artifact.ErrCorrupt)
	}
	profile, err := DecodeBoundProfile(spec, profileBytes)
	if err != nil {
		return TaskSpec{}, ExecutionProfile{}, err
	}
	return spec, profile, nil
}
