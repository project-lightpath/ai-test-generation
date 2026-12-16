package provider

import (
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
)

func TestSubmitRequestRequiresDigestBoundArtifactReferencesForDispatch(t *testing.T) {
	request := SubmitRequest{
		SubmissionToken: "submission-1", TaskID: "task-1", AttemptID: "attempt-1",
		TaskSpecDigest: digest("a"), ProfileID: "profile-1", ProfileVersion: "1.0.0", ProfileDigest: digest("b"),
	}
	if err := request.ValidateForDispatch(); err == nil {
		t.Fatal("dispatch accepted without artifact references")
	}

	request.TaskSpecArtifact = artifact.Reference{
		URI: "s3://atg-artifacts/task.json", Digest: request.TaskSpecDigest,
		MediaType: "application/json", SizeBytes: 10,
	}
	request.ProfileArtifact = artifact.Reference{
		URI: "s3://atg-artifacts/profile.json", Digest: request.ProfileDigest,
		MediaType: "application/vnd.atg.execution-profile+json",
	}
	if err := request.ValidateForDispatch(); err != nil {
		t.Fatalf("valid references rejected: %v", err)
	}

	request.ProfileArtifact.Digest = digest("c")
	if err := request.ValidateForDispatch(); err == nil {
		t.Fatal("dispatch accepted profile artifact with a different approved digest")
	}
}

func TestObservationValidatesBoundedUniqueTaskResults(t *testing.T) {
	request := SubmitRequest{
		SubmissionToken: "submission-1", TaskID: "task-1", AttemptID: "attempt-1",
		TaskSpecDigest: digest("a"), ProfileID: "profile-1", ProfileVersion: "1.0.0", ProfileDigest: digest("b"),
	}
	observation := Observation{
		SubmissionToken: request.SubmissionToken, TaskID: request.TaskID, AttemptID: request.AttemptID,
		TaskSpecDigest: request.TaskSpecDigest, ProfileID: request.ProfileID, ProfileVersion: request.ProfileVersion,
		ProfileDigest: request.ProfileDigest, TaskResults: []TaskResult{{Name: "commit", Value: "0123456789abcdef"}},
	}
	if err := observation.ValidateFor(request); err != nil {
		t.Fatalf("valid task result rejected: %v", err)
	}

	for name, mutate := range map[string]func(*Observation){
		"duplicate name": func(value *Observation) {
			value.TaskResults = append(value.TaskResults, value.TaskResults[0])
		},
		"oversized value": func(value *Observation) {
			value.TaskResults[0].Value = strings.Repeat("x", MaxTaskResultValue+1)
		},
		"too many results": func(value *Observation) {
			value.TaskResults = make([]TaskResult, MaxTaskResults+1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			invalid := observation
			invalid.TaskResults = append([]TaskResult(nil), observation.TaskResults...)
			mutate(&invalid)
			if err := invalid.ValidateFor(request); err == nil {
				t.Fatal("invalid task results were accepted")
			}
		})
	}
}

func digest(char string) string { return "sha256:" + strings.Repeat(char, 64) }
