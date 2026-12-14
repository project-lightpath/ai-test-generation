package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
)

func TestWorkerInputsS3Composition(t *testing.T) {
	endpoint := os.Getenv("ATG_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("ATG_TEST_S3_ENDPOINT is unset; requires a disposable loopback S3 service")
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || !net.ParseIP(parsed.Hostname()).IsLoopback() || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.EscapedPath() != "" && parsed.EscapedPath() != "/") {
		t.Fatal("ATG_TEST_S3_ENDPOINT must be an HTTP(S) origin on a literal loopback address")
	}
	access, secret := os.Getenv("ATG_TEST_S3_ACCESS_KEY"), os.Getenv("ATG_TEST_S3_SECRET_KEY")
	if access == "" || secret == "" {
		t.Fatal("disposable S3 credentials are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	binary := filepath.Join(t.TempDir(), "atg-worker-inputs")
	if output, err := exec.CommandContext(ctx, "go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build worker command: %v\n%s", err, output)
	}
	const bucket = "atg-worker-inputs-composition"
	client := s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: access, SecretAccessKey: secret}, nil
		}),
	})
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("create composition bucket on disposable endpoint: %v", err)
	}
	store, err := artifact.NewS3Store(client, bucket, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	request := workerInputRequest(t, func(mediaType string, data []byte) artifact.Reference {
		t.Helper()
		ref, err := store.Publish(ctx, mediaType, data)
		if err != nil {
			t.Fatalf("publish fixture artifact: %v", err)
		}
		return ref
	})
	envelope, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	setWorkerS3Env(t, endpoint, bucket, access, secret)
	type workerCommand struct {
		name string
		argv []string
	}
	workers := []workerCommand{{"native", []string{binary}}}
	image, gateway := os.Getenv("ATG_TEST_WORKER_INPUTS_IMAGE"), os.Getenv("ATG_TEST_S3_GATEWAY_CONTAINER")
	if image != "" || gateway != "" {
		engine := os.Getenv("ATG_TEST_CONTAINER_ENGINE")
		if image == "" || gateway == "" || (engine != "podman" && engine != "docker") {
			t.Fatal("container lane requires a verifier image, disposable gateway container, and docker or podman")
		}
		workers = append(workers, workerCommand{"container", []string{engine, "run", "--rm", "--interactive", "--read-only",
			"--cap-drop=ALL", "--security-opt=no-new-privileges", "--network=container:" + gateway,
			"--env", "ATG_WORKER_S3_ENDPOINT=http://127.0.0.1:8333", "--env", "ATG_WORKER_S3_BUCKET",
			"--env", "AWS_REGION", "--env", "AWS_ACCESS_KEY_ID", "--env", "AWS_SECRET_ACCESS_KEY", image, "-request-json", string(envelope)}})
	}
	run := func(argv []string) ([]byte, string, error) {
		command := exec.CommandContext(ctx, argv[0], argv[1:]...)
		command.Stdin = bytes.NewReader(envelope)
		var stderr bytes.Buffer
		command.Stderr = &stderr
		output, err := command.Output()
		return output, stderr.String(), err
	}
	for _, worker := range workers {
		t.Run(worker.name+"/verified", func(t *testing.T) {
			output, stderr, err := run(worker.argv)
			if err != nil {
				t.Fatalf("worker on published inputs: %v, stderr=%q", err, stderr)
			}
			assertWorkerReceipt(t, output, request)
		})
	}

	// Deliberately bypass the adapter's conditional writes in this disposable bucket.
	profile := request.ProfileArtifact
	key := strings.TrimPrefix(profile.URI, "s3://"+bucket+"/")
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key),
		Body: bytes.NewReader(bytes.Repeat([]byte{'x'}, int(profile.SizeBytes))),
	}); err != nil {
		t.Fatalf("replace stored profile with corrupt bytes: %v", err)
	}
	for _, worker := range workers {
		t.Run(worker.name+"/corrupt", func(t *testing.T) {
			output, stderr, err := run(worker.argv)
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 || len(output) != 0 || !strings.HasSuffix(stderr, "attempt artifact verification failed\n") {
				t.Fatalf("worker on corrupt profile: err=%v, stdout=%q, stderr=%q; want exit 1 and no receipt", err, output, stderr)
			}
		})
	}
}
