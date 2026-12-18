package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
	batchv1 "k8s.io/api/batch/v1"
)

func TestRenderPreparationJob(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	config := map[string]string{
		"ATG_PREPARE_IMAGE": "example.invalid/prepare@" + digest, "ATG_PREPARE_SERVICE_ACCOUNT": "prepare",
		"ATG_PREPARE_CREDENTIALS_SECRET": "read-fixtures", "ATG_PREPARE_WORKSPACE_CLAIM": "fixture-workspace",
		"ATG_EXECUTION_IMAGE": "example.invalid/execute@" + digest, "ATG_PREPARE_REQUIRED_SCC": "restricted-v2",
		"ATG_WORKER_S3_ENDPOINT": "https://s3.example.invalid", "ATG_WORKER_S3_BUCKET": "inputs", "AWS_REGION": "us-east-1",
	}
	getenv := func(k string) string { return config[k] }
	request := provider.SubmitRequest{SubmissionToken: "token", AttemptID: "attempt", TaskID: "task", ProfileID: "profile", ProfileVersion: "1.0.0",
		TaskSpecDigest: digest, ProfileDigest: digest,
		TaskSpecArtifact: artifact.Reference{URI: "s3://inputs/task", MediaType: "application/json", Digest: digest, SizeBytes: 123},
		ProfileArtifact:  artifact.Reference{URI: "s3://inputs/profile", MediaType: "application/vnd.atg.execution-profile+json", Digest: digest, SizeBytes: 123},
	}
	var input, output bytes.Buffer
	if err := json.NewEncoder(&input).Encode(request); err != nil {
		t.Fatal(err)
	}
	if err := renderPreparationJob(bytes.NewReader(input.Bytes()), &output, getenv); err != nil {
		t.Fatal(err)
	}
	var job batchv1.Job
	if err := json.Unmarshal(output.Bytes(), &job); err != nil || job.Kind != "Job" || job.Spec.Template.Spec.ServiceAccountName != "prepare" {
		t.Fatalf("rendered Job incorrect: %v", err)
	}
	output.Reset()
	delete(config, "ATG_PREPARE_CREDENTIALS_SECRET")
	if err := renderPreparationJob(bytes.NewReader(input.Bytes()), &output, getenv); err == nil || output.Len() != 0 {
		t.Fatalf("missing Secret rendered %q with error %v", output.String(), err)
	}
	if err := renderPreparationJob(strings.NewReader(input.String()+"{}"), &output, getenv); err == nil || err.Error() != "invalid dispatch envelope" || output.Len() != 0 {
		t.Fatalf("trailing JSON rendered %q with error %v", output.String(), err)
	}
}
