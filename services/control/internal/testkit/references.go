package testkit

import (
	"context"
	"fmt"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
)

type ReferenceStore struct{}

func (ReferenceStore) Publish(ctx context.Context, mediaType string, content []byte) (artifact.Reference, error) {
	if err := ctx.Err(); err != nil {
		return artifact.Reference{}, err
	}
	digest := artifact.Digest(content)
	return ReferenceStore{}.Resolve(mediaType, digest, int64(len(content)))
}

func (ReferenceStore) Resolve(mediaType, digest string, size int64) (artifact.Reference, error) {
	return artifact.Reference{
		URI:       fmt.Sprintf("s3://test-artifacts/sha256/%s", strings.TrimPrefix(digest, "sha256:")),
		Digest:    digest,
		MediaType: mediaType,
		SizeBytes: size,
	}, nil
}
