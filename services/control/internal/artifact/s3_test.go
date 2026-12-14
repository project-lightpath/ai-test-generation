package artifact

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestS3StoreResolvesWithoutContactingEndpoint(t *testing.T) {
	store, err := NewS3Store(s3.New(s3.Options{}), "atg-artifacts", 12)
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	want := Reference{
		URI:    "s3://atg-artifacts/sha256/aa/" + strings.Repeat("a", 62),
		Digest: digest, MediaType: "application/json", SizeBytes: 12,
	}
	if got, err := store.Resolve(want.MediaType, digest, 12); err != nil || got != want {
		t.Fatalf("resolve = (%#v, %v), want %#v", got, err, want)
	}
	if _, err := store.Resolve(want.MediaType, digest, 13); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized reference: %v, want ErrTooLarge", err)
	}
	if _, err := store.Resolve(want.MediaType, "sha256:../other", 12); !errors.Is(err, ErrInvalidDigest) {
		t.Fatalf("invalid digest: %v, want ErrInvalidDigest", err)
	}
}

func TestS3StoreIntegration(t *testing.T) {
	endpoint := os.Getenv("ATG_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("ATG_TEST_S3_ENDPOINT is unset; requires a disposable loopback S3 service")
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || !net.ParseIP(parsed.Hostname()).IsLoopback() {
		t.Fatal("ATG_TEST_S3_ENDPOINT must be an HTTP(S) URL on a literal loopback address")
	}
	access, secret := os.Getenv("ATG_TEST_S3_ACCESS_KEY"), os.Getenv("ATG_TEST_S3_SECRET_KEY")
	if access == "" || secret == "" {
		t.Fatal("disposable S3 credentials are required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(endpoint), UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: access, SecretAccessKey: secret}, nil
		}),
	})
	bucket := "atg-artifact-integration"
	if _, err := client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatalf("create bucket on disposable endpoint: %v", err)
	}
	store, err := NewS3Store(client, bucket, 128)
	if err != nil {
		t.Fatal(err)
	}
	// Use a fresh adapter on retry to rule out in-process caching.
	restarted, err := NewS3Store(client, bucket, 128)
	if err != nil {
		t.Fatal(err)
	}
	content := []byte("{ \"task\": \"test\" }\n")
	ref, err := store.Publish(ctx, "application/json", content)
	want := Reference{URI: "s3://" + bucket + "/" + s3ObjectKey(Digest(content)), Digest: Digest(content), MediaType: "application/json", SizeBytes: int64(len(content))}
	if err != nil || ref != want {
		t.Fatalf("publish = (%#v, %v), want %#v", ref, err, want)
	}
	if got, err := restarted.Publish(ctx, ref.MediaType, content); err != nil || got != ref {
		t.Fatalf("repeat publish = (%#v, %v), want %#v", got, err, ref)
	}
	if got, err := restarted.Get(ctx, ref.Digest, ref.SizeBytes); err != nil || !bytes.Equal(got, content) {
		t.Fatalf("retrieve = (%q, %v), want %q", got, err, content)
	}
	if got, err := restarted.Get(ctx, ref.Digest, ref.SizeBytes-1); !errors.Is(err, ErrTooLarge) || got != nil {
		t.Fatalf("bounded retrieve = (%q, %v), want ErrTooLarge without bytes", got, err)
	}
	if got, err := restarted.Get(ctx, Digest([]byte("missing")), 128); !errors.Is(err, os.ErrNotExist) || got != nil {
		t.Fatalf("missing retrieve = (%q, %v), want os.ErrNotExist", got, err)
	}

	corrupt := bytes.Repeat([]byte{'x'}, len(content))
	key := s3ObjectKey(ref.Digest)
	if _, err := client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(corrupt)}); err != nil {
		t.Fatalf("seed corrupt object: %v", err)
	}
	if got, err := restarted.Get(ctx, ref.Digest, ref.SizeBytes); !errors.Is(err, ErrCorrupt) || got != nil {
		t.Fatalf("corrupt retrieve = (%q, %v), want ErrCorrupt without bytes", got, err)
	}
	if got, err := restarted.Publish(ctx, ref.MediaType, content); !errors.Is(err, ErrCorrupt) || got != (Reference{}) {
		t.Fatalf("republish over corruption = (%#v, %v), want ErrCorrupt and no reference", got, err)
	}
	if _, err := restarted.Get(ctx, ref.Digest, ref.SizeBytes); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("corrupt object was overwritten: %v", err)
	}
}
