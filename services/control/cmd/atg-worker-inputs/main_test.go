package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

func TestVerifyInputsRejectsMalformedEnvelopeBeforeStoreSetup(t *testing.T) {
	t.Setenv("ATG_WORKER_S3_ENDPOINT", "")
	for _, input := range []string{`null`, `{"unknown":true}`, `{} {}`, strings.Repeat(" ", provider.MaxDispatchEnvelopeBytes+1)} {
		var output bytes.Buffer
		err := verifyInputs(context.Background(), strings.NewReader(input), &output)
		if err == nil || !strings.Contains(err.Error(), "dispatch envelope") || output.Len() != 0 {
			t.Fatalf("malformed envelope: error=%v receipt=%q", err, output.String())
		}
	}
}

func TestVerifyInputsReadsConfiguredS3AndEmitsOnlyVerificationReceipt(t *testing.T) {
	if os.Getenv("ATG_TEST_REPOSITORY_ASSETS") == "" {
		t.Skip("repository contract examples are not configured")
	}
	const bucket = "atg-test-artifacts"
	objects := make(map[string][]byte)
	request := workerInputRequest(t, func(mediaType string, data []byte) artifact.Reference {
		digest := artifact.Digest(data)
		key := "/" + bucket + "/sha256/" + digest[7:9] + "/" + digest[9:]
		objects[key] = data
		return artifact.Reference{URI: "s3:/" + key, Digest: digest, MediaType: mediaType, SizeBytes: int64(len(data))}
	})
	envelope, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int64
	var corrupt atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=fixture-key/") {
			http.Error(w, "expected a signed object read", http.StatusForbidden)
			return
		}
		data, ok := objects[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		if corrupt.Load() && "s3:/"+r.URL.Path == request.ProfileArtifact.URI {
			data = bytes.Repeat([]byte{'x'}, len(data))
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	setWorkerS3Env(t, server.URL, bucket, "fixture-key", "fixture-secret")
	var output bytes.Buffer
	if err := verifyInputs(context.Background(), bytes.NewReader(envelope), &output); err != nil {
		t.Fatal(err)
	}
	assertWorkerReceipt(t, output.Bytes(), request)
	if requests.Load() != 2 {
		t.Fatalf("signed reads=%d, want two", requests.Load())
	}
	path := filepath.Join(t.TempDir(), "termination-message")
	if err := verifyInputs(context.Background(), bytes.NewReader(envelope), receiptFile(path)); err != nil {
		t.Fatal(err)
	}
	receipt, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertWorkerReceipt(t, receipt, request)
	corrupt.Store(true)
	output.Reset()
	if err := verifyInputs(context.Background(), bytes.NewReader(envelope), &output); err == nil || err.Error() != "attempt artifact verification failed" || output.Len() != 0 || requests.Load() != 6 {
		t.Fatalf("corrupt profile: error=%v receipt=%q requests=%d", err, output.String(), requests.Load())
	}
	path += "-corrupt"
	if err := verifyInputs(context.Background(), bytes.NewReader(envelope), receiptFile(path)); err == nil || err.Error() != "attempt artifact verification failed" {
		t.Fatalf("corrupt profile with receipt file: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt profile must not create receipt file: %v", err)
	}
	t.Run("verifier fixture cannot stage an unpinned checkout", func(t *testing.T) {
		corrupt.Store(false)
		before := requests.Load()
		parent := t.TempDir()
		var handoff bytes.Buffer
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		err := prepareWorkspace(ctx, bytes.NewReader(envelope), &handoff, parent, "sha256:"+strings.Repeat("c", 64))
		if err == nil || err.Error() != "execution workspace preparation failed" || handoff.Len() != 0 || requests.Load()-before != 2 {
			t.Fatalf("preparation error=%v handoff=%q reads=%d; want verified reads and no handoff", err, handoff.String(), requests.Load()-before)
		}
		if entries, err := os.ReadDir(parent); err != nil || len(entries) != 0 {
			t.Fatalf("preparation left workspace entries %v: %v", entries, err)
		}
	})
}

func workerInputRequest(t *testing.T, publish func(string, []byte) artifact.Reference) provider.SubmitRequest {
	t.Helper()
	assets := os.Getenv("ATG_TEST_REPOSITORY_ASSETS")
	if assets == "" {
		t.Fatal("ATG_TEST_REPOSITORY_ASSETS is required for worker input fixtures")
	}
	readExample := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(assets, "contracts", "examples", name))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	spec, err := execution.DecodeTaskSpec(readExample("execution-task-spec.json"))
	if err != nil {
		t.Fatal(err)
	}
	profile := publish(spec.Profile.Artifact.MediaType, readExample("execution-profile-test.json"))
	spec.Profile.Artifact.URI = profile.URI
	spec.Profile.Artifact.Digest = profile.Digest
	spec.Profile.Artifact.SizeBytes = profile.SizeBytes
	spec.ProfileApproval.ApprovedProfileDigest = profile.Digest
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	task := publish("application/json", data)
	return provider.SubmitRequest{
		SubmissionToken: "fixture-submission", TaskID: spec.TaskSpecID, AttemptID: "fixture-attempt",
		TaskSpecDigest: task.Digest, ProfileID: spec.Profile.ProfileID, ProfileVersion: spec.Profile.ProfileVersion,
		ProfileDigest: profile.Digest, TaskSpecArtifact: task, ProfileArtifact: profile,
	}
}

func setWorkerS3Env(t *testing.T, endpoint, bucket, accessKey, secretKey string) {
	t.Helper()
	t.Setenv("ATG_WORKER_S3_ENDPOINT", endpoint)
	t.Setenv("ATG_WORKER_S3_BUCKET", bucket)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", accessKey)
	t.Setenv("AWS_SECRET_ACCESS_KEY", secretKey)
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", os.DevNull)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", os.DevNull)
}

func assertWorkerReceipt(t *testing.T, output []byte, request provider.SubmitRequest) {
	t.Helper()
	want := map[string]string{
		"status": "inputs_verified", "task_id": request.TaskID, "attempt_id": request.AttemptID,
		"task_spec_digest": request.TaskSpecDigest, "profile_digest": request.ProfileDigest,
	}
	var got map[string]string
	if err := json.Unmarshal(output, &got); err != nil || !maps.Equal(got, want) {
		t.Fatalf("receipt=%q err=%v, want %v", output, err, want)
	}
}
