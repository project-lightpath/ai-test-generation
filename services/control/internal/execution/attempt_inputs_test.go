package execution

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testkit"
)

func TestLoadAttemptInputsBindsReadsToDispatchAndApprovedProfile(t *testing.T) {
	profile := syntheticProfile()
	spec, profileBytes := bindSyntheticProfile(t, profile)
	store := &attemptInputFixture{objects: make(map[string][]byte)}
	ref := func(mediaType string, data []byte) artifact.Reference {
		t.Helper()
		result, err := store.Resolve(mediaType, DigestTaskSpec(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		store.objects[result.Digest] = data
		return result
	}
	profileRef := ref(spec.Profile.Artifact.MediaType, profileBytes)
	spec.Profile.Artifact.URI = profileRef.URI
	taskBytes, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	taskRef := ref("application/json", taskBytes)
	request := provider.SubmitRequest{
		SubmissionToken: "submission-1", TaskID: spec.TaskSpecID, AttemptID: "attempt-1",
		TaskSpecDigest: taskRef.Digest, ProfileID: profile.ProfileID, ProfileVersion: profile.ProfileVersion,
		ProfileDigest: profileRef.Digest, TaskSpecArtifact: taskRef, ProfileArtifact: profileRef,
	}
	taskRead := attemptInputRead{taskRef.Digest, taskRef.SizeBytes}
	profileRead := attemptInputRead{profileRef.Digest, profileRef.SizeBytes}
	gotTask, gotProfile, err := LoadAttemptInputs(context.Background(), store, request)
	if err != nil || gotTask.TaskSpecID != spec.TaskSpecID || gotTask.Profile.Artifact.URI != profileRef.URI ||
		gotProfile.WorkerImage != profile.WorkerImage || !slices.Equal(store.reads, []attemptInputRead{taskRead, profileRead}) {
		t.Fatalf("load = (%q, %#v, %v), reads=%#v; want bound inputs with exact read limits", gotTask.TaskSpecID, gotProfile.WorkerImage, err, store.reads)
	}

	for _, tt := range []struct {
		name   string
		mutate func(*provider.SubmitRequest, map[string][]byte)
		err    error
		reads  []attemptInputRead
	}{
		{"foreign endpoint", func(r *provider.SubmitRequest, _ map[string][]byte) {
			r.ProfileArtifact.URI = "https://elsewhere.invalid/profile.json"
		}, provider.ErrInvalidSubmission, nil},
		{"oversized task", func(r *provider.SubmitRequest, _ map[string][]byte) {
			r.TaskSpecArtifact.SizeBytes = MaxTaskSpecBytes + 1
		}, artifact.ErrTooLarge, nil},
		{"wrong task identity", func(r *provider.SubmitRequest, _ map[string][]byte) {
			r.TaskID = "different-task"
		}, provider.ErrInvalidSubmission, []attemptInputRead{taskRead}},
		{"wrong approved profile", func(r *provider.SubmitRequest, _ map[string][]byte) {
			r.ProfileID = "different-profile"
		}, provider.ErrInvalidSubmission, []attemptInputRead{taskRead}},
		{"wrong declared profile size", func(r *provider.SubmitRequest, _ map[string][]byte) {
			r.ProfileArtifact.SizeBytes++
		}, provider.ErrInvalidSubmission, []attemptInputRead{taskRead}},
		{"corrupt task bytes", func(_ *provider.SubmitRequest, objects map[string][]byte) {
			objects[taskRef.Digest][0] = '['
		}, artifact.ErrCorrupt, []attemptInputRead{taskRead}},
		{"missing profile", func(_ *provider.SubmitRequest, objects map[string][]byte) {
			delete(objects, profileRef.Digest)
		}, os.ErrNotExist, []attemptInputRead{taskRead, profileRead}},
		{"corrupt profile bytes", func(_ *provider.SubmitRequest, objects map[string][]byte) {
			objects[profileRef.Digest][0] = '['
		}, ErrInvalidExecutionProfile, []attemptInputRead{taskRead, profileRead}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := request
			broken := &attemptInputFixture{objects: map[string][]byte{
				taskRef.Digest: slices.Clone(taskBytes), profileRef.Digest: slices.Clone(profileBytes),
			}}
			tt.mutate(&input, broken.objects)
			task, executionProfile, err := LoadAttemptInputs(context.Background(), broken, input)
			if !errors.Is(err, tt.err) || task.TaskSpecID != "" || executionProfile.ProfileID != "" || !slices.Equal(broken.reads, tt.reads) {
				t.Fatalf("load = (%q, %q, %v), reads=%#v; want no inputs, err=%v and reads=%#v", task.TaskSpecID, executionProfile.ProfileID, err, broken.reads, tt.err, tt.reads)
			}
		})
	}
}

type attemptInputRead struct {
	digest string
	limit  int64
}

type attemptInputFixture struct {
	testkit.ReferenceStore
	objects map[string][]byte
	reads   []attemptInputRead
}

func (s *attemptInputFixture) Get(_ context.Context, digest string, limit int64) ([]byte, error) {
	s.reads = append(s.reads, attemptInputRead{digest, limit})
	if content, exists := s.objects[digest]; exists {
		return content, nil
	}
	return nil, os.ErrNotExist
}
