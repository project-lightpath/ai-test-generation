package materialization

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

func TestPrepareContainerWithPinnedSource(t *testing.T) {
	image := os.Getenv("ATG_TEST_WORKER_PREPARE_IMAGE")
	if image == "" {
		t.Skip("requires the Git preparation image and disposable SeaweedFS")
	}
	endpoint, err := url.Parse(os.Getenv("ATG_TEST_S3_ENDPOINT"))
	engine, gateway := os.Getenv("ATG_TEST_CONTAINER_ENGINE"), os.Getenv("ATG_TEST_S3_GATEWAY_CONTAINER")
	access, secret := os.Getenv("ATG_TEST_S3_ACCESS_KEY"), os.Getenv("ATG_TEST_S3_SECRET_KEY")
	if err != nil || endpoint.Scheme != "http" || !net.ParseIP(endpoint.Hostname()).IsLoopback() || endpoint.User != nil ||
		(engine != "docker" && engine != "podman") || gateway == "" || access == "" || secret == "" {
		t.Fatal("configure a disposable loopback SeaweedFS instance and its container name, engine, and credentials")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	const repository = "https://github.com/lzspangler/spring-boot-example-application"
	const commit = "83b6f931c08071133678284548ff19b13f6f8db0"
	repo := t.TempDir()
	var tree string
	for _, args := range [][]string{{"init", "--quiet", "--template="}, {"fetch", "--quiet", "--depth=1", repository, commit}, {"rev-parse", "FETCH_HEAD^{tree}"}} {
		command := exec.CommandContext(ctx, "git", args...)
		command.Dir = repo
		out, err := command.Output()
		if err != nil {
			t.Fatalf("inspect pinned public fixture with git %s: %v", args[0], err)
		}
		if args[0] == "rev-parse" {
			tree = strings.TrimSpace(string(out))
		}
	}
	var profile execution.ExecutionProfile
	profileBytes, err := os.ReadFile(filepath.Join(os.Getenv("ATG_TEST_REPOSITORY_ASSETS"), "contracts", "examples", "execution-profile-test.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(profileBytes, &profile); err != nil {
		t.Fatal(err)
	}
	profile.SourcePolicy.Repository = repository
	profileBytes, err = json.Marshal(profile)
	if err != nil {
		t.Fatal(err)
	}
	fixture := materializationRequest("")
	fixture.TaskSpec.Subject = execution.Subject{
		Source:   execution.Source{Locator: repository, Identity: execution.Identity{Kind: "git-commit", ID: commit, Digest: artifact.Digest([]byte(commit))}},
		Identity: execution.Identity{Kind: "source-tree", ID: tree, Digest: artifact.Digest([]byte(tree))},
	}
	fixture = bindApprovedRequest(fixture)
	const region, bucket = "us-east-1", "atg-preparation-composition"
	client := s3.New(s3.Options{Region: region, BaseEndpoint: aws.String(endpoint.String()), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: access, SecretAccessKey: secret}, nil
		})})
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatal(err)
	}
	store, err := artifact.NewS3Store(client, bucket, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range [][]byte{fixture.GenerationManifestJSON, fixture.Patch, fixture.MaterializedTestsJSON, fixture.BaseFilesJSON} {
		if _, err := store.Put(ctx, data); err != nil {
			t.Fatal(err)
		}
	}
	spec := fixture.TaskSpec
	profileRef, err := store.Publish(ctx, spec.Profile.Artifact.MediaType, profileBytes)
	if err != nil {
		t.Fatal(err)
	}
	spec.Profile.ProfileID, spec.Profile.ProfileVersion = profile.ProfileID, profile.ProfileVersion
	spec.Profile.Artifact.URI, spec.Profile.Artifact.Digest, spec.Profile.Artifact.SizeBytes = profileRef.URI, profileRef.Digest, profileRef.SizeBytes
	spec.ProfileApproval.ApprovedProfileDigest = profileRef.Digest
	task, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	taskRef, err := store.Publish(ctx, "application/json", task)
	if err != nil {
		t.Fatal(err)
	}
	const attempt = "fixture-preparation-attempt"
	envelope, err := json.Marshal(provider.SubmitRequest{TaskID: spec.TaskSpecID, AttemptID: attempt, SubmissionToken: "fixture-preparation-token",
		TaskSpecDigest: taskRef.Digest, ProfileID: profile.ProfileID, ProfileVersion: profile.ProfileVersion,
		ProfileDigest: profileRef.Digest, ProfileArtifact: profileRef, TaskSpecArtifact: taskRef})
	if err != nil {
		t.Fatal(err)
	}
	// The fixture only stages source and test bytes. No source or test command runs.
	command := exec.CommandContext(ctx, engine, "run", "--rm", "--interactive", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--tmpfs", "/work:rw,mode=1777,size=64m", "--network=container:"+gateway, "--env", "AWS_ACCESS_KEY_ID", "--env", "AWS_SECRET_ACCESS_KEY",
		"--env", "AWS_REGION="+region, "--env", "ATG_WORKER_S3_ENDPOINT=http://127.0.0.1:8333", "--env", "ATG_WORKER_S3_BUCKET="+bucket,
		"--env", "ATG_WORKER_EXECUTION_IMAGE_DIGEST="+profile.WorkerImage.Digest, "--entrypoint", "/bin/sh", image, "-ec",
		`/atg-worker-inputs -prepare-workspace /work -receipt-file /work/handoff.json
set -- /work/atg-checkout-*
test "$#" -eq 1
cd "$1"
test "$(git rev-parse HEAD)" = "$0"
printf 'class GeneratedTest {}\n' | cmp - tests/GeneratedTest.java
cat /work/handoff.json`, commit)
	command.Env = append(os.Environ(), "AWS_ACCESS_KEY_ID="+access, "AWS_SECRET_ACCESS_KEY="+secret)
	command.Stdin = bytes.NewReader(envelope)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("stage pinned fixture in container: %v\n%s\n%s", err, output, stderr.String())
	}
	var handoff map[string]string
	if err := json.Unmarshal(output, &handoff); err != nil || handoff["status"] != "workspace_prepared" || handoff["attempt_id"] != attempt ||
		handoff["task_spec_digest"] != taskRef.Digest || handoff["materialized_digest"] != fixture.ExpectedTestsDigest || !strings.HasPrefix(handoff["workspace"], "/work/atg-checkout-") {
		t.Fatalf("unexpected preparation handoff: %s (%v)", output, err)
	}
}
