package executioncatalog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/httpapi"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/materialization"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/provider"
)

const MaxCatalogBytes = 4 * 1024 * 1024

var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

type PairCatalog struct {
	entries map[string]catalogEntry
	byTask  map[string]execution.TaskSpec
}

type catalogDocument struct {
	Version int                `json:"version"`
	Entries []catalogEntryJSON `json:"entries"`
}

type catalogEntryJSON struct {
	RunID                   string          `json:"run_id"`
	ExpectedRunRevision     int64           `json:"expected_run_revision"`
	GenerationID            string          `json:"generation_id"`
	ProfileID               string          `json:"profile_id"`
	ProfileVersion          string          `json:"profile_version"`
	SelectionID             string          `json:"selection_id"`
	ComparisonMode          string          `json:"comparison_mode"`
	BaseTaskSpec            json.RawMessage `json:"base_task_spec"`
	BaseTaskSpecDigest      string          `json:"base_task_spec_digest"`
	CandidateTaskSpec       json.RawMessage `json:"candidate_task_spec"`
	CandidateTaskSpecDigest string          `json:"candidate_task_spec_digest"`
}

type catalogEntry struct {
	request        httpapi.CreatePairRequest
	base           execution.TaskSpec
	candidate      execution.TaskSpec
	baseBytes      []byte
	candidateBytes []byte
}

func Load(ctx context.Context, path, expectedDigest string, references artifact.ReferenceStore, store artifact.Store) (*PairCatalog, error) {
	return load(ctx, path, expectedDigest, references, store, false)
}

// LoadAllowEmpty admits a digest-pinned empty catalog for lab deployments that
// expose test generation while deliberately disabling direct execution-pair
// submissions.
func LoadAllowEmpty(ctx context.Context, path, expectedDigest string, references artifact.ReferenceStore, store artifact.Store) (*PairCatalog, error) {
	return load(ctx, path, expectedDigest, references, store, true)
}

func load(ctx context.Context, path, expectedDigest string, references artifact.ReferenceStore, store artifact.Store, allowEmpty bool) (*PairCatalog, error) {
	if path == "" || references == nil || store == nil || !validDigest(expectedDigest) {
		return nil, errors.New("execution catalog requires a path, pinned digest, and artifact stores")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read approved execution catalog: %w", err)
	}
	return newCatalog(ctx, data, expectedDigest, references, store, allowEmpty)
}

func New(ctx context.Context, data []byte, expectedDigest string, references artifact.ReferenceStore, store artifact.Store) (*PairCatalog, error) {
	return newCatalog(ctx, data, expectedDigest, references, store, false)
}

func NewAllowEmpty(ctx context.Context, data []byte, expectedDigest string, references artifact.ReferenceStore, store artifact.Store) (*PairCatalog, error) {
	return newCatalog(ctx, data, expectedDigest, references, store, true)
}

func newCatalog(ctx context.Context, data []byte, expectedDigest string, references artifact.ReferenceStore, store artifact.Store, allowEmpty bool) (*PairCatalog, error) {
	if len(data) == 0 || len(data) > MaxCatalogBytes || artifact.Digest(data) != expectedDigest || references == nil || store == nil {
		return nil, errors.New("approved execution catalog failed size, digest, or dependency validation")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var document catalogDocument
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("decode approved execution catalog: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, errors.New("approved execution catalog must contain exactly one JSON value")
	}
	if document.Version != 1 || (!allowEmpty && len(document.Entries) == 0) || len(document.Entries) > 64 {
		return nil, errors.New("approved execution catalog version or entry count is invalid")
	}
	catalog := &PairCatalog{entries: make(map[string]catalogEntry, len(document.Entries)), byTask: make(map[string]execution.TaskSpec, len(document.Entries)*2)}
	for _, rawEntry := range document.Entries {
		entry, err := resolveEntry(ctx, rawEntry, references, store)
		if err != nil {
			return nil, err
		}
		key := pairKey(entry.request.RunID, entry.request.GenerationID, entry.request.ProfileID, entry.request.ProfileVersion, entry.request.SelectionID)
		if _, exists := catalog.entries[key]; exists {
			return nil, errors.New("approved execution catalog contains duplicate pair selectors")
		}
		if _, exists := catalog.byTask[entry.base.TaskSpecID]; exists {
			return nil, errors.New("approved execution catalog contains duplicate task specification IDs")
		}
		if _, exists := catalog.byTask[entry.candidate.TaskSpecID]; exists {
			return nil, errors.New("approved execution catalog contains duplicate task specification IDs")
		}
		catalog.entries[key] = entry
		catalog.byTask[entry.base.TaskSpecID] = entry.base
		catalog.byTask[entry.candidate.TaskSpecID] = entry.candidate
	}
	return catalog, nil
}

func (c *PairCatalog) ResolvePair(ctx context.Context, _ httpapi.Principal, request httpapi.CreatePairRequest) (execution.PairInput, error) {
	if c == nil {
		return execution.PairInput{}, httpapi.ErrReferenceNotFound
	}
	entry, exists := c.entries[pairKey(request.RunID, request.GenerationID, request.ProfileID, request.ProfileVersion, request.SelectionID)]
	if !exists || entry.request.ExpectedRunRevision != request.ExpectedRunRevision || entry.request.ComparisonMode != request.ComparisonMode {
		return execution.PairInput{}, httpapi.ErrReferenceNotFound
	}
	if err := ctx.Err(); err != nil {
		return execution.PairInput{}, err
	}
	return execution.PairInput{BaseSpec: append([]byte(nil), entry.baseBytes...), CandidateSpec: append([]byte(nil), entry.candidateBytes...)}, nil
}

func (c *PairCatalog) Check(_ context.Context, spec execution.TaskSpec, _ provider.Identity) error {
	if c == nil {
		return execution.AdmissionError{Category: "profile_unapproved", Reason: "execution catalog is unavailable"}
	}
	approved, exists := c.byTask[spec.TaskSpecID]
	if !exists || !reflect.DeepEqual(approved, spec) {
		return execution.AdmissionError{Category: "profile_unapproved", Reason: "task specification is not in the approved execution catalog"}
	}
	return nil
}

func resolveEntry(ctx context.Context, raw catalogEntryJSON, references artifact.ReferenceStore, store artifact.Store) (catalogEntry, error) {
	if raw.RunID == "" || raw.ExpectedRunRevision < 1 || raw.GenerationID == "" || raw.ProfileID == "" ||
		raw.ProfileVersion == "" || raw.SelectionID == "" || raw.BaseTaskSpecDigest == "" || raw.CandidateTaskSpecDigest == "" {
		return catalogEntry{}, errors.New("approved execution catalog entry is missing identities or spec digests")
	}
	if artifact.Digest(raw.BaseTaskSpec) != raw.BaseTaskSpecDigest || artifact.Digest(raw.CandidateTaskSpec) != raw.CandidateTaskSpecDigest {
		return catalogEntry{}, errors.New("approved execution catalog task specification digest mismatch")
	}
	base, err := execution.DecodeTaskSpec(raw.BaseTaskSpec)
	if err != nil {
		return catalogEntry{}, fmt.Errorf("decode base execution task: %w", err)
	}
	candidate, err := execution.DecodeTaskSpec(raw.CandidateTaskSpec)
	if err != nil {
		return catalogEntry{}, fmt.Errorf("decode candidate execution task: %w", err)
	}
	if err := execution.ValidatePair(base, candidate); err != nil || base.CodeApproval.ReviewedTestArtifactDigest != "" ||
		base.RunID != raw.RunID || candidate.RunID != raw.RunID || base.ExpectedRunRevision != raw.ExpectedRunRevision ||
		base.GenerationID != raw.GenerationID || candidate.GenerationID != raw.GenerationID ||
		base.Profile.ProfileID != raw.ProfileID || candidate.Profile.ProfileID != raw.ProfileID ||
		base.Profile.ProfileVersion != raw.ProfileVersion || candidate.Profile.ProfileVersion != raw.ProfileVersion ||
		base.ComparisonMode != raw.ComparisonMode || candidate.ComparisonMode != raw.ComparisonMode {
		return catalogEntry{}, errors.New("approved execution pair does not match its catalog selector")
	}
	base, err = bindTaskArtifacts(ctx, base, references, store)
	if err != nil {
		return catalogEntry{}, fmt.Errorf("resolve base task artifacts: %w", err)
	}
	candidate, err = bindTaskArtifacts(ctx, candidate, references, store)
	if err != nil {
		return catalogEntry{}, fmt.Errorf("resolve candidate task artifacts: %w", err)
	}
	if err := execution.ValidatePair(base, candidate); err != nil {
		return catalogEntry{}, err
	}
	baseBytes, err := json.Marshal(base)
	if err != nil {
		return catalogEntry{}, err
	}
	candidateBytes, err := json.Marshal(candidate)
	if err != nil {
		return catalogEntry{}, err
	}
	return catalogEntry{
		request: httpapi.CreatePairRequest{
			RunID: raw.RunID, ExpectedRunRevision: raw.ExpectedRunRevision, GenerationID: raw.GenerationID,
			ProfileID: raw.ProfileID, ProfileVersion: raw.ProfileVersion, SelectionID: raw.SelectionID, ComparisonMode: raw.ComparisonMode,
		},
		base: base, candidate: candidate, baseBytes: baseBytes, candidateBytes: candidateBytes,
	}, nil
}

func bindTaskArtifacts(ctx context.Context, spec execution.TaskSpec, references artifact.ReferenceStore, store artifact.Store) (execution.TaskSpec, error) {
	refs := []*execution.Artifact{&spec.Generation.Manifest, &spec.Generation.Patch, &spec.Generation.Tests, &spec.Profile.Artifact}
	for _, ref := range refs {
		limit := int64(materialization.MaxJSONBytes)
		if ref.MediaType == "text/x-diff" {
			limit = materialization.MaxPatchBytes
		}
		if ref.MediaType == "application/vnd.atg.execution-profile+json" {
			limit = execution.MaxExecutionProfileBytes
		}
		if ref.SizeBytes > limit {
			return execution.TaskSpec{}, artifact.ErrTooLarge
		}
		content, err := store.Get(ctx, ref.Digest, limit)
		if err != nil {
			return execution.TaskSpec{}, err
		}
		if int64(len(content)) > limit || ref.SizeBytes > 0 && int64(len(content)) != ref.SizeBytes || artifact.Digest(content) != ref.Digest {
			return execution.TaskSpec{}, artifact.ErrCorrupt
		}
		canonical, err := references.Resolve(ref.MediaType, ref.Digest, int64(len(content)))
		if err != nil || ref.URI != "" && ref.URI != canonical.URI {
			return execution.TaskSpec{}, httpapi.ErrReferenceInvalid
		}
		ref.URI, ref.SizeBytes = canonical.URI, int64(len(content))
	}
	profileBytes, err := store.Get(ctx, spec.Profile.Artifact.Digest, spec.Profile.Artifact.SizeBytes)
	if err != nil {
		return execution.TaskSpec{}, err
	}
	if _, err := execution.DecodeBoundProfile(spec, profileBytes); err != nil {
		return execution.TaskSpec{}, err
	}
	if err := materialization.ValidateApprovedArtifacts(ctx, spec, store); err != nil {
		return execution.TaskSpec{}, fmt.Errorf("approved generation closure is invalid: %w", err)
	}
	return spec, nil
}

func pairKey(runID, generationID, profileID, profileVersion, selectionID string) string {
	return strings.Join([]string{runID, generationID, profileID, profileVersion, selectionID}, "\x00")
}

func validDigest(value string) bool {
	return digestPattern.MatchString(value)
}
