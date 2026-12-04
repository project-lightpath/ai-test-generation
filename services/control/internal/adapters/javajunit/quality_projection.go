package javajunit

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

const executionRunManifestContract = "atg.execution_run_manifest/v1"
const legacyLocalExecutionManifestContract = "local-execution-result/v1"

var errQualityProjectionUnavailable = execution.ErrResultNotReady

type qualityPublication struct {
	Contract       string   `json:"schema_version"`
	Mode           string   `json:"mode"`
	RunID          string   `json:"run_id"`
	Accepted       int      `json:"accepted_attempt"`
	TestDigest     string   `json:"test_artifact_digest"`
	PatchDigest    string   `json:"patch_digest"`
	Paths          []string `json:"changed_test_paths"`
	Cleanup        bool     `json:"cleanup_confirmed"`
	ObservationRef string   `json:"quality_observation_ref"`
}

type completedQualityEvidence struct {
	Publication     qualityPublication
	Materialization qualityMaterialization
	Observation     qualityObservation
	Receipts        []localworker.Evidence
	Profile         localworker.Profile
	Tests           localworker.TestArtifact
}

// loadCompletedQualityEvidence traverses durable content addresses from the
// terminal run, never from caller-supplied receipts. It validates the inputs
// for projection; it does not attest that a canonical approval exists.
func loadCompletedQualityEvidence(ctx context.Context, reader quality.ArtifactReader, run testgenflow.Run) (completedQualityEvidence, error) {
	var out completedQualityEvidence
	if run.Status != testgenflow.StatusCompleted || run.Request.InputMode != testgenflow.InputModeModelGeneration ||
		run.Request.CompletionMode != testgenflow.CompletionModePatchOnly || run.Revision < 1 {
		return out, errQualityProjectionUnavailable
	}
	load := func(ref string, value any) error {
		if ref == "" {
			return errQualityProjectionUnavailable
		}
		body, err := reader.Get(ctx, ref, 1<<20)
		if err != nil {
			return err
		}
		if artifact.Digest(body) != ref {
			return artifact.ErrCorrupt
		}
		return json.Unmarshal(body, value)
	}
	if err := load(run.ResultArtifactRef, &out.Publication); err != nil {
		return out, fmt.Errorf("read final quality publication: %w", err)
	}
	p := out.Publication
	if (p.Contract != executionRunManifestContract && p.Contract != legacyLocalExecutionManifestContract) || p.Mode != "model_generation_patch_only" || !p.Cleanup || p.RunID != run.RunID ||
		p.Accepted < 1 || p.Accepted != run.AttemptCount() || p.PatchDigest != run.PatchDigest || !slices.Equal(p.Paths, run.ChangedTestPaths) {
		return out, errQualityProjectionUnavailable
	}
	if err := load(p.ObservationRef, &out.Observation); err != nil {
		return out, fmt.Errorf("read focused quality observation: %w", err)
	}
	o := out.Observation
	if o.Version != "local-quality-observation/v1" || o.FocusedRef == "" || len(o.Subjects) != 2 {
		return out, errQualityProjectionUnavailable
	}
	if err := load(o.MaterializationRef, &out.Materialization); err != nil {
		return out, fmt.Errorf("read approved quality materialization: %w", err)
	}
	m := out.Materialization
	if m.RunID != run.RunID || m.Attempt != p.Accepted || m.ProfileDigest != run.Request.ProfileDigest || m.TestDigest != p.TestDigest || m.PatchDigest != p.PatchDigest {
		return out, errQualityProjectionUnavailable
	}
	var binding qualityProfileBinding
	if err := load(m.ProfileDigest, &binding); err != nil {
		return out, fmt.Errorf("read immutable workload profile: %w", err)
	}
	profile, err := decodeBoundProfileQuality(binding)
	if err != nil || binding.Image == "" || !qualityDocumentDigest(binding.ProfileDigest) || profile.ExecutionPair == nil ||
		profile.ID != run.Request.ProfileID || profile.Version != run.Request.ProfileVersion || profile.RepositoryURL != run.Request.RepositoryURL ||
		profile.ExecutionPair.BaseCommit != run.ResolvedCommit || profile.ExecutionPair.BaseCommit != o.Subjects[0].Commit ||
		profile.ExecutionPair.CandidateCommit != o.Subjects[1].Commit {
		return out, errQualityProjectionUnavailable
	}
	out.Profile = profile
	var raw json.RawMessage
	if err := load(p.TestDigest, &raw); err != nil {
		return out, fmt.Errorf("read code-approved tests: %w", err)
	}
	out.Tests, err = localworker.DecodeTestArtifact(raw)
	if err != nil {
		return out, err
	}
	if artifact.Digest(out.Tests.PatchContent()) != p.PatchDigest {
		return out, errQualityProjectionUnavailable
	}
	work := testgenflow.WorkRequest{RunID: run.RunID, Request: run.Request, ResolvedCommit: run.ResolvedCommit, TestArtifactDigest: p.TestDigest, PatchDigest: p.PatchDigest}
	replayed, err := readFocusedQualityObservations(ctx, reader, o.FocusedRef, work, out.Tests.ExpectedTestIDs)
	if err != nil {
		return out, err
	}
	for i, subject := range replayed {
		if subject.EvidenceRef != o.Subjects[i].EvidenceRef || subject.Commit != o.Subjects[i].Commit || subject.Subject != o.Subjects[i].Subject ||
			subject.Status != o.Subjects[i].Status || subject.FailureCategory != o.Subjects[i].FailureCategory {
			return out, errQualityProjectionUnavailable
		}
		var receipt localworker.Evidence
		if err := load(subject.EvidenceRef, &receipt); err != nil {
			return out, err
		}
		if receipt.ImageID != binding.Image || receipt.WorkerID == "" || receipt.Engine == "" || receipt.StartedAt.IsZero() ||
			receipt.CollectedAt.Before(receipt.StartedAt) || receipt.CollectedAt.After(run.UpdatedAt) {
			return out, errQualityProjectionUnavailable
		}
		out.Receipts = append(out.Receipts, receipt)
	}
	out.Observation.Subjects = replayed
	return out, nil
}

// projectFocusedResult preserves the observation times and references from the
// completed local run. FinalizedAt is when cleanup confirmation became durable,
// not a reconstructed container termination timestamp.
func projectFocusedResult(spec execution.TaskSpec, specBytes []byte, observation qualitySubjectObservation,
	receipt localworker.Evidence, verification execution.Artifact, completedAt time.Time) (execution.ExecutionResult, error) {
	if receipt.Subject != spec.SubjectRole || receipt.Subject != observation.Subject || receipt.SourceCommit != observation.Commit ||
		receipt.SourceCommit != spec.Subject.Source.Identity.ID || receipt.ProfileDigest != spec.Profile.Artifact.Digest ||
		!slices.Equal(spec.ExpectedTestIDs, observation.Tests.ExpectedTestIDs) || receipt.StartedAt.IsZero() ||
		receipt.CollectedAt.Before(receipt.StartedAt) || completedAt.Before(receipt.CollectedAt) || verification.Validate() != nil {
		return execution.ExecutionResult{}, errQualityProjectionUnavailable
	}
	started, observed, finalized := receipt.StartedAt.Format(time.RFC3339Nano), receipt.CollectedAt.Format(time.RFC3339Nano), completedAt.Format(time.RFC3339Nano)
	phaseStatus := "succeeded"
	if observation.Status == execution.ResultFailed {
		phaseStatus = "failed"
	}
	result := execution.ExecutionResult{
		Contract: "atg.execution_result", Version: "1.0", ResultID: spec.TaskSpecID + "-result", TaskID: spec.TaskSpecID,
		RunID: spec.RunID, PairID: spec.PairID, AttemptID: spec.TaskSpecID + "-attempt", AttemptNumber: 1,
		ExpectedTaskRevision: 1, TaskSpecDigest: execution.DigestTaskSpec(specBytes), SubjectRole: spec.SubjectRole,
		Source: spec.Subject.Source.Identity, Subject: spec.Subject.Identity,
		Profile:     execution.ResultProfile{ProfileID: spec.Profile.ProfileID, ProfileVersion: spec.Profile.ProfileVersion, Digest: spec.Profile.Artifact.Digest},
		Provider:    execution.Identity{Kind: "local-oci-engine", ID: receipt.Engine},
		ProviderJob: execution.Identity{Kind: "container", ID: receipt.WorkerID},
		Worker:      execution.Identity{Kind: "oci-image", ID: receipt.ImageID, Digest: receipt.ImageID},
		Environment: execution.Identity{Kind: "maven-toolchain", ID: "local-maven", Digest: receipt.Artifacts["toolchain"]},
		Status:      observation.Status, ObservedOutcome: observation.Status, FailureCategory: observation.FailureCategory,
		Phases: []execution.ExecutionPhase{{Phase: "test", CommandID: "maven:focused_tests", Status: phaseStatus,
			ExitCode: &receipt.ExitCode, FailureCategory: observation.FailureCategory, StartedAt: started, FinishedAt: observed,
			Artifacts: observation.Tests.ReportArtifacts}},
		Tests: observation.Tests, Artifacts: []execution.Artifact{verification},
		Cleanup:   execution.CleanupEvidence{Status: "succeeded", TerminationConfirmed: true, FinishedAt: finalized},
		StartedAt: started, UpdatedAt: finalized, FinalizedAt: finalized,
	}
	return result, result.Validate()
}

// ProjectCompletedQualityPair is retryable and has no dispatch side effects.
// qualityProfileBinding is the retained workload binding that pins a profile
// file digest to the exact local worker image.
type qualityProfileBinding struct {
	SchemaVersion string          `json:"schema_version"`
	ProfileDigest string          `json:"profile_digest"`
	Profile       json.RawMessage `json:"profile"`
	Image         string          `json:"local_image_id"`
}

// decodeBoundProfileQuality decodes the profile embedded in a retained
// workload binding. json.Marshal compacts the embedded raw profile bytes, so a
// digest recomputed from the decoded artifact is not byte-stable; the binding's
// recorded profile digest is the authoritative file identity and is restored
// onto the decoded profile.
func decodeBoundProfileQuality(binding qualityProfileBinding) (localworker.Profile, error) {
	if binding.SchemaVersion != "1" {
		return localworker.Profile{}, errQualityProjectionUnavailable
	}
	profile, err := localworker.DecodeProfile(binding.Profile)
	if err != nil {
		return localworker.Profile{}, err
	}
	profile.Digest = binding.ProfileDigest
	return profile, nil
}

func (q *QualityFlow) ProjectCompletedQualityPair(ctx context.Context, run testgenflow.Run) (execution.PairRecord, error) {
	approval := q.config.ProfileApproval
	if approval.ApprovedProfileDigest != run.Request.ProfileDigest || run.Request.Generation == nil || q.config.ExecutionAPI == nil || !q.config.ExecutionAPI.QualityReady() {
		return execution.PairRecord{}, errQualityProjectionUnavailable
	}
	e, err := loadCompletedQualityEvidence(ctx, q.config.Artifacts, run)
	if err != nil {
		return execution.PairRecord{}, err
	}
	if e.Profile.Digest != q.config.Profile.Digest || e.Profile.ID != q.config.Profile.ID || e.Profile.Version != q.config.Profile.Version {
		return execution.PairRecord{}, errQualityProjectionUnavailable
	}
	m := e.Materialization
	work := testgenflow.WorkRequest{RunID: run.RunID, RequestDigest: run.RequestDigest, Attempt: e.Publication.Accepted, Request: run.Request, ResolvedCommit: run.ResolvedCommit,
		ChangedTestPaths: e.Publication.Paths, TestArtifactDigest: m.TestDigest, PatchDigest: m.PatchDigest}
	planned, err := q.config.PlanDecoder.ReadApprovedPlan(ctx, q.config.Generation, m.PlanRef, work)
	if err != nil {
		return execution.PairRecord{}, err
	}
	journal, err := q.config.Repository.ListTestGenerationOperations(ctx, run.RunID)
	if err != nil {
		return execution.PairRecord{}, err
	}
	stages := map[string]testgenflow.Operation{}
	for _, op := range journal {
		phase := strings.TrimPrefix(op.Kind, "generation:")
		if (phase == "analyze" || phase == "plan" || phase == "code" || phase == "materialize") && qualityOperationMatches(work, phase, op) {
			stages[phase] = op
		}
	}
	code, err := qualityStageResult(work, "code", stages["code"])
	if err != nil {
		return execution.PairRecord{}, err
	}
	codeApproval, err := qualityDocumentApproval(work, run.Reviews, "code", code.ArtifactRef)
	if err != nil {
		return execution.PairRecord{}, err
	}
	loadRef := func(ref, media string) (execution.Artifact, []byte, error) {
		body, err := q.config.Artifacts.Get(ctx, ref, 1<<20)
		if err == nil && artifact.Digest(body) != ref {
			err = artifact.ErrCorrupt
		}
		return execution.Artifact{ArtifactID: ref, MediaType: media, Digest: ref, SizeBytes: int64(len(body))}, body, err
	}
	putJSON := func(value any, media string) (execution.Artifact, error) {
		body, err := json.Marshal(value)
		if err != nil {
			return execution.Artifact{}, err
		}
		ref, err := q.config.Artifacts.Put(ctx, body)
		return execution.Artifact{ArtifactID: ref.Digest, Digest: ref.Digest, SizeBytes: int64(len(body)), MediaType: media}, err
	}
	_, data, err := loadRef(code.ArtifactRef, "application/json")
	var worker agentworker.Evidence
	if err != nil || json.Unmarshal(data, &worker) != nil || worker.RunID != run.RunID || worker.Phase != "code" ||
		worker.PolicyDigest != run.Request.Generation.PolicyDigest || worker.Partial || worker.InvalidResult || worker.Status != "completed" {
		return execution.PairRecord{}, errQualityProjectionUnavailable
	}
	_, data, err = loadRef(worker.ResultRef, "application/json")
	var codeResult agentworker.Result
	if err != nil || json.Unmarshal(data, &codeResult) != nil || codeResult.RunID != run.RunID || codeResult.Attempt != work.Attempt ||
		codeResult.JobID != worker.JobID || codeResult.Phase != "code" || codeResult.Status != "completed" ||
		codeResult.ProfileDigest != m.ProfileDigest || codeResult.PolicyDigest != worker.PolicyDigest || codeResult.RequestDigest != worker.TaskRef {
		return execution.PairRecord{}, errQualityProjectionUnavailable
	}
	_, data, err = loadRef(worker.PolicyDigest, "application/json")
	var policy struct {
		Image  string `json:"local_image_id"`
		Prompt string `json:"prompt_version"`
	}
	if err != nil || json.Unmarshal(data, &policy) != nil || policy.Image != worker.ImageID || policy.Prompt == "" {
		return execution.PairRecord{}, errQualityProjectionUnavailable
	}
	metadata := qualityGenerationMetadata{
		Model:         execution.Identity{Kind: "model", ID: codeResult.Model.Name},
		ModelEndpoint: execution.Identity{Kind: "endpoint", ID: codeResult.Model.Provider, Digest: artifact.Digest([]byte(codeResult.Model.Endpoint))},
		Tool:          execution.Identity{Kind: "generation-harness", ID: codeResult.Harness, Digest: worker.ImageID},
		Worker:        execution.Identity{Kind: "oci-image", ID: worker.ImageID, Version: "generation-v8", Digest: worker.ImageID},
		// The retained identity binds the prompt template version, worker image,
		// and exact input envelope rather than claiming a provider transcript.
		PromptDigest: artifact.Digest([]byte(policy.Prompt + "\x00" + worker.ImageID + "\x00" + worker.TaskRef)),
		ConfigDigest: worker.PolicyDigest, InvocationDigest: worker.TaskRef,
	}
	var subjects []execution.Identity
	for _, subject := range e.Observation.Subjects {
		subjects = append(subjects, execution.Identity{Kind: "git-commit", ID: subject.Commit, Digest: artifact.Digest([]byte(subject.Commit))})
	}
	plan, err := buildQualityPlan(work, m, run.Reviews, planned, stages["analyze"], stages["plan"], subjects[0])
	if err != nil {
		return execution.PairRecord{}, err
	}
	planRef, err := putJSON(plan, "application/vnd.atg.plan+json")
	if err != nil {
		return execution.PairRecord{}, err
	}
	gen, err := buildQualityGeneration(work, m, run.Reviews, plan, planRef.Digest, stages["code"], stages["materialize"], subjects[0], subjects[1], metadata)
	if err != nil {
		return execution.PairRecord{}, err
	}
	sources := make(map[string]string, len(e.Tests.Files))
	for _, file := range e.Tests.Files {
		sources[file.Path] = file.Content
	}
	testsRef, err := putJSON(sources, "application/vnd.atg.materialized-tests+json")
	if err != nil {
		return execution.PairRecord{}, err
	}
	patchRef, _, err := loadRef(m.PatchDigest, "text/x-diff")
	if err != nil {
		return execution.PairRecord{}, err
	}
	baselineRef, _, err := loadRef(m.BaselineRef, "application/vnd.atg.base-files+json")
	if err != nil {
		return execution.PairRecord{}, err
	}
	reviewedRef, _, err := loadRef(m.TestDigest, "application/vnd.atg.local-test-artifact+json")
	if err != nil {
		return execution.PairRecord{}, err
	}
	gen.Artifacts = append([]execution.Artifact{patchRef, testsRef, baselineRef, reviewedRef}, gen.Artifacts[3:]...)
	gen.MaterializedTestDigest, gen.Handoff.MaterializedTestDigest = testsRef.Digest, testsRef.Digest
	gen.Handoff.MaterializedArtifactID, gen.Attempts[0].MaterializedArtifactID = testsRef.ArtifactID, testsRef.ArtifactID
	for i := range gen.SubjectMaterializations {
		gen.SubjectMaterializations[i].TestDigest, gen.Handoff.Subjects[i].TestDigest = testsRef.Digest, testsRef.Digest
	}
	manifest, err := putJSON(gen, "application/vnd.atg.generation+json")
	if err != nil {
		return execution.PairRecord{}, err
	}
	profileRef, _, err := loadRef(m.ProfileDigest, "application/vnd.atg.execution-profile+json")
	if err != nil {
		return execution.PairRecord{}, err
	}
	verifyRef, _, err := loadRef(run.EvidenceRef, "application/json")
	if err != nil {
		return execution.PairRecord{}, err
	}
	pairID := "pair-" + strings.TrimPrefix(artifact.Digest([]byte(run.RunID+"\x00"+gen.GenerationID)), "sha256:")
	var specBodies [][]byte
	var results []execution.ExecutionResult
	var resultRefs []execution.Artifact
	for i, observed := range e.Observation.Subjects {
		kind := "reviewer"
		if codeApproval.DecisionMode == "automatic" {
			kind = "service"
		}
		spec := execution.TaskSpec{
			Contract: "atg.execution_task_spec", Version: "1.0", TaskSpecID: pairID + "-" + observed.Subject,
			RunID: run.RunID, ExpectedRunRevision: run.Revision, PairID: pairID, GenerationID: gen.GenerationID,
			SubjectRole: observed.Subject, ComparisonMode: "differential",
			Subject:    execution.Subject{Identity: subjects[i], Source: execution.Source{Identity: subjects[i], Locator: run.Request.RepositoryURL}},
			Generation: execution.GenerationRefs{Manifest: manifest, Tests: testsRef, Patch: patchRef},
			CodeApproval: execution.CodeApproval{CheckpointID: codeApproval.CheckpointID, DecisionID: codeApproval.DecisionID,
				Reviewer:                   execution.Reviewer{Identity: execution.Identity{Kind: kind, ID: codeApproval.ReviewerID}, Role: codeApproval.ReviewerRole, AuthorizationRef: codeApproval.AuthorizationRef},
				ReviewedTestArtifactDigest: reviewedRef.Digest},
			Profile:         execution.ProfileRef{ProfileID: run.Request.ProfileID, ProfileVersion: run.Request.ProfileVersion, Artifact: profileRef},
			ProfileApproval: approval, ExpectedTestIDs: e.Tests.ExpectedTestIDs,
			RetryPolicy: execution.RetryPolicy{PolicyID: "observed-local-no-dispatch", MaxAttempts: 1, DeadlineAt: run.UpdatedAt.Format(time.RFC3339Nano), RetryableFailures: []string{}},
			CreatedAt:   run.UpdatedAt.Format(time.RFC3339Nano),
		}
		body, err := json.Marshal(spec)
		if err != nil {
			return execution.PairRecord{}, err
		}
		res, err := projectFocusedResult(spec, body, observed, e.Receipts[i], verifyRef, run.UpdatedAt)
		if err != nil {
			return execution.PairRecord{}, err
		}
		ref, err := putJSON(res, execution.ExecutionResultMediaType)
		if err != nil {
			return execution.PairRecord{}, err
		}
		ref.ArtifactID = res.ResultID
		specBodies, results, resultRefs = append(specBodies, body), append(results, res), append(resultRefs, ref)
	}
	return q.config.Repository.RecordLocalExecutionPair(ctx, execution.PairInput{BaseSpec: specBodies[0], CandidateSpec: specBodies[1], IdempotencyKey: pairID, CreatedAt: run.UpdatedAt},
		results[0], results[1], resultRefs[0], resultRefs[1])
}
