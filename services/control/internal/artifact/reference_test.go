package artifact

import (
	"strings"
	"testing"
)

func TestReferenceValidateRequiresDigestBoundCredentialFreeLocation(t *testing.T) {
	valid := Reference{
		URI:    "s3://atg-artifacts/sha256/" + strings.Repeat("a", 64),
		Digest: "sha256:" + strings.Repeat("a", 64), MediaType: "application/json", SizeBytes: 12,
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid reference: %v", err)
	}

	for name, mutate := range map[string]func(*Reference){
		"missing digest":    func(ref *Reference) { ref.Digest = "" },
		"negative size":     func(ref *Reference) { ref.SizeBytes = -1 },
		"embedded identity": func(ref *Reference) { ref.URI = "https://user:secret@example.test/object" },
		"query credential":  func(ref *Reference) { ref.URI = "https://example.test/object?token=secret" },
		"unsupported scheme": func(ref *Reference) {
			ref.URI = "file:///tmp/object"
		},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := valid
			mutate(&candidate)
			if err := candidate.Validate(); err == nil {
				t.Fatal("invalid reference accepted")
			}
		})
	}
}
