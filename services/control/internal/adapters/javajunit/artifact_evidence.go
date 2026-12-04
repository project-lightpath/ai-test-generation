package javajunit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	artifactstore "github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
)

type Evidence = quality.Evidence
type ArtifactReader = quality.ArtifactReader
type Generation = quality.Generation
type ReportArtifactEvidence = quality.ReportArtifactEvidence

var ErrGenerationProvenance = errors.New("canonical generation provenance is unavailable")

type manifestArtifact struct {
	execution.Artifact
	SizeBytes *int64 `json:"size_bytes"`
}

type manifestMaterializationBinding struct {
	GenerationID           string `json:"generation_id"`
	RunID                  string `json:"run_id"`
	PlanID                 string `json:"plan_id"`
	PlanRevision           int64  `json:"plan_revision"`
	PlanArtifactDigest     string `json:"plan_artifact_digest"`
	PlanCheckpointID       string `json:"plan_checkpoint_id"`
	PlanDecisionID         string `json:"plan_decision_id"`
	PatchDigest            string `json:"patch_digest"`
	MaterializedTestDigest string `json:"materialized_test_digest"`
}

type manifestMaterializationArtifacts struct {
	PatchArtifactID        string `json:"patch_artifact_id"`
	MaterializedArtifactID string `json:"materialized_artifact_id"`
	BaseArtifactID         string `json:"base_artifact_id"`
}

type manifestSubjectMaterialization struct {
	Subject    execution.Identity `json:"subject"`
	TestDigest string             `json:"test_digest"`
}

type generationSnapshot struct {
	manifestMaterializationBinding
	Contract                string                           `json:"contract"`
	Version                 string                           `json:"version"`
	Base                    execution.Identity               `json:"base"`
	Candidate               execution.Identity               `json:"candidate"`
	Status                  string                           `json:"status"`
	Worker                  execution.Identity               `json:"worker"`
	Artifacts               []manifestArtifact               `json:"artifacts"`
	SubjectMaterializations []manifestSubjectMaterialization `json:"subject_materializations"`
	ChangedFiles            []string                         `json:"changed_files"`
	Attempts                []struct {
		manifestMaterializationArtifacts
		Status       string   `json:"status"`
		OutputDigest string   `json:"output_digest"`
		ChangedFiles []string `json:"changed_files"`
	} `json:"attempts"`
	Handoff struct {
		manifestMaterializationBinding
		manifestMaterializationArtifacts
		Status       string                           `json:"status"`
		AllowedPaths []string                         `json:"allowed_paths"`
		ChangedFiles []string                         `json:"changed_files"`
		Subjects     []manifestSubjectMaterialization `json:"subjects"`
	} `json:"materialization_handoff"`
}

type planSnapshot struct {
	Contract      string              `json:"contract"`
	Version       string              `json:"version"`
	PlanID        string              `json:"plan_id"`
	RunID         string              `json:"run_id"`
	PlanRevision  int64               `json:"plan_revision"`
	Status        string              `json:"status"`
	ObjectiveRefs []string            `json:"objective_refs"`
	Coverage      []quality.Objective `json:"coverage_matrix"`
}

func artifactKey(value execution.Artifact) string {
	return strings.Join([]string{value.ArtifactID, value.MediaType, value.Digest, value.URI, fmt.Sprint(value.SizeBytes)}, "\x00")
}

func sameStrings(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	left, right = slices.Clone(left), slices.Clone(right)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

// LoadArtifactEvidence follows only references rooted in the persisted task pair.
// The caller supplies the revision from its authoritative run repository.
func LoadArtifactEvidence(ctx context.Context, reader ArtifactReader, revision int64, base, candidate execution.TaskRecord) (Evidence, error) {
	spec, err := execution.DecodeTaskSpec(base.Specification)
	if err != nil {
		return Evidence{}, err
	}
	other, err := execution.DecodeTaskSpec(candidate.Specification)
	if err != nil {
		return Evidence{}, err
	}
	if err := execution.ValidatePair(spec, other); err != nil {
		return Evidence{}, err
	}
	evidence := Evidence{CurrentRunRevision: revision, PolicyID: "builtin-java-quality", PolicyDigest: quality.PolicyDigest()}
	if revision != spec.ExpectedRunRevision {
		return evidence, nil
	}
	const documentLimit = 1 << 20
	const reportBudget = 32 << 20
	load := func(ref execution.Artifact, maxBytes int64) ([]byte, error) {
		if ref.Validate() != nil || ref.SizeBytes > maxBytes {
			return nil, nil
		}
		data, err := reader.Get(ctx, ref.Digest, maxBytes)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, artifactstore.ErrTooLarge) || errors.Is(err, artifactstore.ErrCorrupt) {
			return nil, nil
		}
		return data, err
	}
	manifest, err := load(spec.Generation.Manifest, documentLimit)
	if err != nil {
		return Evidence{}, err
	}
	var snapshot generationSnapshot
	if json.Unmarshal(manifest, &snapshot) != nil || snapshot.Contract != "atg.generation" || snapshot.Version != "1.0" ||
		snapshot.GenerationID != spec.GenerationID || snapshot.RunID != spec.RunID || !validIdentity(snapshot.Worker) {
		return Evidence{}, ErrGenerationProvenance
	}
	evidence.Generation = Generation{
		ID: snapshot.GenerationID, PlanID: snapshot.PlanID, PlanRevision: snapshot.PlanRevision, PlanDigest: snapshot.PlanArtifactDigest,
		Status: snapshot.Status, Worker: snapshot.Worker, Manifest: spec.Generation.Manifest, ManifestBytes: manifest,
		Tests: spec.Generation.Tests, ExpectedTestIDs: spec.ExpectedTestIDs,
	}
	if evidence.Generation.TestsBytes, err = load(spec.Generation.Tests, documentLimit); err != nil {
		return Evidence{}, err
	}
	if reviewed := spec.CodeApproval.ReviewedTestArtifactDigest; reviewed != "" {
		for _, entry := range snapshot.Artifacts {
			if entry.Digest != reviewed || entry.MediaType != "application/vnd.atg.local-test-artifact+json" {
				continue
			}
			if evidence.Generation.ReviewedTests.ArtifactID != "" {
				return Evidence{}, ErrGenerationProvenance
			}
			ref := entry.Artifact
			if entry.SizeBytes != nil {
				ref.SizeBytes = *entry.SizeBytes
			}
			evidence.Generation.ReviewedBytes, err = load(ref, documentLimit)
			if err != nil {
				return Evidence{}, err
			}
			if entry.SizeBytes == nil {
				ref.SizeBytes = int64(len(evidence.Generation.ReviewedBytes))
			}
			evidence.Generation.ReviewedTests = ref
		}
	}
	if n := len(snapshot.Attempts); n > 0 && snapshot.Handoff.Status == "ready" &&
		snapshot.Attempts[n-1].Status == "verified" && snapshot.Attempts[n-1].BaseArtifactID == snapshot.Handoff.BaseArtifactID {
		for _, ref := range snapshot.Artifacts {
			if ref.ArtifactID != snapshot.Handoff.BaseArtifactID || ref.MediaType != "application/vnd.atg.base-files+json" {
				continue
			}
			if evidence.Generation.BaselineTests.ArtifactID != "" {
				return Evidence{}, ErrGenerationProvenance
			}
			evidence.Generation.BaselineTests = ref.Artifact
			if ref.SizeBytes != nil {
				evidence.Generation.BaselineTests.SizeBytes = *ref.SizeBytes
			}
		}
	}
	if evidence.Generation.BaselineBytes, err = load(evidence.Generation.BaselineTests, documentLimit); err != nil {
		return Evidence{}, err
	}
	if approvedDigest := spec.CodeApproval.ReviewedTestArtifactDigest; approvedDigest != "" {
		approved, decodeErr := localworker.DecodeTestArtifact(evidence.Generation.ReviewedBytes)
		sources, sourceErr := decodeSourceMap(evidence.Generation.TestsBytes)
		if decodeErr == nil && sourceErr == nil && evidence.Generation.ReviewedTests.Digest == approvedDigest &&
			sameStrings(approved.ExpectedTestIDs, spec.ExpectedTestIDs) && artifactstore.Digest(approved.PatchContent()) == snapshot.PatchDigest && len(sources) == len(approved.Files) {
			evidence.Generation.ReviewedTestsBound = true
			for _, file := range approved.Files {
				if raw, exists := sources[file.Path]; !exists || raw != file.Content {
					evidence.Generation.ReviewedTestsBound = false
					break
				}
			}
		}
	}
	if evidence.Generation.BaselineTests.SizeBytes == 0 {
		evidence.Generation.BaselineTests.SizeBytes = int64(len(evidence.Generation.BaselineBytes))
	}
	planRef := execution.Artifact{ArtifactID: snapshot.PlanID, Digest: snapshot.PlanArtifactDigest, MediaType: "application/vnd.atg.plan+json"}
	planBytes, err := load(planRef, documentLimit)
	if err != nil {
		return Evidence{}, err
	}
	var plan planSnapshot
	if json.Unmarshal(planBytes, &plan) == nil && plan.PlanID == snapshot.PlanID && plan.PlanRevision == snapshot.PlanRevision {
		planRef.SizeBytes = int64(len(planBytes))
		evidence.Plan = quality.Plan{ID: plan.PlanID, RunID: plan.RunID, Revision: plan.PlanRevision, Status: plan.Status,
			Artifact: planRef, Bytes: planBytes, ObjectiveRefs: plan.ObjectiveRefs, Objectives: plan.Coverage}
	}
	remaining := int64(reportBudget)
	loadResult := func(task execution.TaskRecord) ([]byte, []ReportArtifactEvidence, error) {
		if task.ExecutionResult == nil {
			return nil, nil, nil
		}
		data, err := load(*task.ExecutionResult, documentLimit)
		if err != nil {
			return nil, nil, err
		}
		var result execution.ExecutionResult
		if json.Unmarshal(data, &result) != nil || len(result.Tests.ReportArtifacts) > 128 || result.Validate() != nil ||
			result.ResultID != task.ExecutionResult.ArtifactID || result.TaskID != task.TaskID || result.RunID != spec.RunID ||
			result.PairID != spec.PairID || result.TaskSpecDigest != execution.DigestTaskSpec(task.Specification) {
			return data, nil, nil
		}
		var reports []ReportArtifactEvidence
		refs := result.Tests.ReportArtifacts
		slices.SortFunc(refs, func(a, b execution.Artifact) int { return strings.Compare(artifactKey(a), artifactKey(b)) })
		for _, ref := range refs {
			if remaining == 0 {
				return data, reports, nil
			}
			// Let the evaluator diagnose a report one byte above its size limit.
			content, err := load(ref, min(remaining, 10_000_001))
			if err != nil {
				return nil, nil, err
			}
			remaining -= int64(len(content))
			if len(content) != 0 {
				reports = append(reports, ReportArtifactEvidence{Reference: ref, Bytes: content})
			}
		}
		return data, reports, nil
	}
	if evidence.BaseResultBytes, evidence.BaseReports, err = loadResult(base); err != nil {
		return Evidence{}, err
	}
	evidence.CandidateResultBytes, evidence.CandidateReports, err = loadResult(candidate)
	if err != nil {
		return Evidence{}, err
	}
	evidence.BaseReports = normalizedReportEvidence(evidence.BaseResultBytes, evidence.BaseReports)
	evidence.CandidateReports = normalizedReportEvidence(evidence.CandidateResultBytes, evidence.CandidateReports)
	return evidence, err
}

func normalizedReportEvidence(resultBytes []byte, reports []ReportArtifactEvidence) []ReportArtifactEvidence {
	status, reason := (Adapter{}).NormalizeReports(resultBytes, reports)
	for i := range reports {
		reports[i].ReconciliationStatus = status
		reports[i].ReconciliationReason = reason
	}
	return reports
}
