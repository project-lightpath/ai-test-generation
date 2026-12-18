package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

const maxS3PutBytes = 5 * 1024 * 1024 * 1024

var s3BucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

// S3Store uses one pre-provisioned bucket and requires conditional PutObject
// support. The supplied client determines endpoint and credential policy.
type S3Store struct {
	client   *s3.Client
	bucket   string
	maxBytes int64
}

var (
	_ Store          = (*S3Store)(nil)
	_ ReferenceStore = (*S3Store)(nil)
)

func NewS3Store(client *s3.Client, bucket string, maxBytes int64) (*S3Store, error) {
	if client == nil || !s3BucketPattern.MatchString(bucket) || maxBytes <= 0 || maxBytes > maxS3PutBytes {
		return nil, errors.New("S3 artifacts require a client, a bucket name without dots, and a size limit between 1 byte and 5 GiB")
	}
	return &S3Store{client: client, bucket: bucket, maxBytes: maxBytes}, nil
}

func (s *S3Store) Resolve(mediaType, digest string, size int64) (Reference, error) {
	if !validDigest(digest) {
		return Reference{}, ErrInvalidDigest
	}
	if size > s.maxBytes {
		return Reference{}, ErrTooLarge
	}
	ref := Reference{URI: "s3://" + s.bucket + "/" + s3ObjectKey(digest), Digest: digest, MediaType: mediaType, SizeBytes: size}
	if err := ref.Validate(); err != nil {
		return Reference{}, err
	}
	return ref, nil
}

func (s *S3Store) Put(ctx context.Context, content []byte) (Ref, error) {
	ref, err := s.Publish(ctx, "application/octet-stream", content)
	return Ref{Digest: ref.Digest, SizeBytes: ref.SizeBytes}, err
}

func (s *S3Store) Publish(ctx context.Context, mediaType string, content []byte) (Reference, error) {
	if err := ctx.Err(); err != nil {
		return Reference{}, err
	}
	size := int64(len(content))
	if size > s.maxBytes {
		return Reference{}, ErrTooLarge
	}
	hash := sha256.Sum256(content)
	ref, err := s.Resolve(mediaType, "sha256:"+hex.EncodeToString(hash[:]), size)
	if err != nil {
		return Reference{}, err
	}
	// Object metadata is independent of the logical media type in a reference:
	// identical bytes can be used for more than one purpose.
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.bucket), Key: aws.String(s3ObjectKey(ref.Digest)),
		Body: bytes.NewReader(content), ContentLength: aws.Int64(size),
		ContentType: aws.String("application/octet-stream"), IfNoneMatch: aws.String("*"),
		ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(hash[:])),
	})
	if err == nil {
		return ref, nil
	}
	var apiErr smithy.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "PreconditionFailed" {
		return Reference{}, fmt.Errorf("publish S3 artifact: %w", err)
	}
	// A previous request or a concurrent writer may already have published it.
	existing, err := s.Get(ctx, ref.Digest, max(1, size))
	if errors.Is(err, ErrTooLarge) || err == nil && !bytes.Equal(existing, content) {
		return Reference{}, ErrCorrupt
	}
	if err != nil {
		return Reference{}, fmt.Errorf("verify existing S3 artifact: %w", err)
	}
	return ref, nil
}

func (s *S3Store) Get(ctx context.Context, digest string, maxBytes int64) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !validDigest(digest) {
		return nil, ErrInvalidDigest
	}
	if maxBytes <= 0 || maxBytes > s.maxBytes {
		maxBytes = s.maxBytes
	}
	object, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(s3ObjectKey(digest))})
	if err != nil {
		var missing *types.NoSuchKey
		if errors.As(err, &missing) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("get S3 artifact: %w", err)
	}
	defer object.Body.Close()
	if aws.ToInt64(object.ContentLength) > maxBytes {
		return nil, ErrTooLarge
	}
	content, err := io.ReadAll(io.LimitReader(object.Body, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read S3 artifact: %w", err)
	}
	if int64(len(content)) > maxBytes {
		return nil, ErrTooLarge
	}
	if Digest(content) != digest {
		return nil, ErrCorrupt
	}
	return content, nil
}

func s3ObjectKey(digest string) string {
	return "sha256/" + digest[7:9] + "/" + digest[9:]
}
