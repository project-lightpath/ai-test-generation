package javajunit

import (
	"encoding/json"
	"fmt"
	"regexp"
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

const qualityAllowedPath = "src/test/"

// contracts/v1/generation.schema.json bounds both the handoff and attempt inventory.
const qualityGenerationMaxFiles = localworker.MaxGeneratedTestFiles

type qualityPlanDocument struct {
	Contract         string               `json:"contract"`
	Version          string               `json:"version"`
	PlanID           string               `json:"plan_id"`
	RunID            string               `json:"run_id"`
	AnalysisID       string               `json:"analysis_id"`
	AnalysisArtifact execution.Artifact   `json:"analysis_artifact"`
	AnalysisRevision int                  `json:"analysis_revision"`
	Subject          execution.Identity   `json:"subject"`
	PlanRevision     int64                `json:"plan_revision"`
	ObjectiveRefs    []string             `json:"objective_refs"`
	Steps            []qualityPlanStep    `json:"steps"`
	Status           string               `json:"status"`
	CreatedAt        time.Time            `json:"created_at"`
	ProvenanceRef    string               `json:"provenance_ref"`
	ArtifactRefs     []string             `json:"artifact_refs"`
	AllowedPaths     []string             `json:"allowed_paths"`
	ApprovedBy       string               `json:"approved_by"`
	Gaps             []string             `json:"gaps,omitempty"`
	Coverage         []quality.Objective  `json:"coverage_matrix"`
	Feasibility      []qualityFeasibility `json:"feasibility"`
}

type qualityPlanStep struct {
	ID        string   `json:"step_id"`
	Stage     string   `json:"stage"`
	Action    string   `json:"action"`
	TestLevel string   `json:"test_level,omitempty"`
	Oracle    []string `json:"oracle"`
}

type qualityFeasibility struct {
	ObjectiveRef string `json:"objective_ref"`
	Strategy     string `json:"strategy"`
	Status       string `json:"status"`
	Reason       string `json:"reason"`
}

// buildQualityPlan expects the Plan read back and validated from materialization.PlanRef.
// Its Analyze revision and provenance identify local stage receipts, not entries
// in the canonical lifecycle graph. The builder writes no artifacts.
func buildQualityPlan(work testgenflow.WorkRequest, materialization qualityMaterialization, reviews []testgenflow.GenerationReview,
	approvedPlan Plan, analyzeOp, planOp testgenflow.Operation, base execution.Identity) (qualityPlanDocument, error) {
	if err := validateQualityDocumentInputs(work, materialization); err != nil {
		return qualityPlanDocument{}, err
	}
	if !validQualityDocumentIdentity(base) || base.Digest == "" {
		return qualityPlanDocument{}, fmt.Errorf("quality Plan requires an immutable base subject")
	}
	analysis, err := qualityStageResult(work, "analyze", analyzeOp)
	if err != nil {
		return qualityPlanDocument{}, err
	}
	plan, err := qualityStageResult(work, "plan", planOp)
	if err != nil {
		return qualityPlanDocument{}, err
	}
	if plan.ArtifactRef != materialization.PlanRef || planOp.UpdatedAt.Before(analyzeOp.UpdatedAt) {
		return qualityPlanDocument{}, fmt.Errorf("selected Plan operation differs from the materialization or precedes Analyze")
	}
	approval, err := qualityDocumentApproval(work, reviews, "plan", plan.ArtifactRef)
	if err != nil {
		return qualityPlanDocument{}, err
	}
	if approval.PlanRevision < 1 {
		return qualityPlanDocument{}, fmt.Errorf("approved Plan has no server-owned artifact revision")
	}
	if len(approvedPlan.Scenarios) == 0 || strings.TrimSpace(approvedPlan.Summary) == "" {
		return qualityPlanDocument{}, fmt.Errorf("reviewed Plan lacks scenarios or summary")
	}
	analysisArtifact := execution.Artifact{
		ArtifactID: analysis.ArtifactRef, MediaType: "application/json", Digest: analysis.ArtifactRef,
	}
	doc := qualityPlanDocument{
		Contract: "atg.plan", Version: "1.0", PlanID: approval.CheckpointID, RunID: work.RunID,
		AnalysisID: analysisArtifact.ArtifactID, AnalysisArtifact: analysisArtifact, AnalysisRevision: work.Attempt,
		Subject: base, PlanRevision: approval.PlanRevision, Status: "approved", CreatedAt: planOp.UpdatedAt.UTC(),
		ProvenanceRef: plan.ArtifactRef, ArtifactRefs: []string{analysis.ArtifactRef, plan.ArtifactRef, materialization.SourceRef},
		AllowedPaths: []string{qualityAllowedPath}, ApprovedBy: approval.ReviewerID, Gaps: slices.Clone(approvedPlan.Limitations),
	}
	coverage := make(map[string]quality.Objective, len(materialization.Objectives))
	for _, objective := range materialization.Objectives {
		if _, exists := coverage[objective.Ref]; exists {
			return qualityPlanDocument{}, fmt.Errorf("duplicate materialized objective %q", objective.Ref)
		}
		coverage[objective.Ref] = objective
	}
	coveredPaths := make(map[string]bool, len(work.ChangedTestPaths))
	coveredTests := make(map[string]bool)
	for i, scenario := range approvedPlan.Scenarios {
		ref := fmt.Sprintf("objective-%d", i+1) // Identity retained by approvedQualityCoverage.
		if strings.TrimSpace(scenario.Behavior) == "" || strings.TrimSpace(scenario.Oracle) == "" {
			return qualityPlanDocument{}, fmt.Errorf("invalid approved scenario %q", scenario.Name)
		}
		stepLevel, mapped := qualityDocumentTestLevel(scenario.TestLevel)
		if !mapped {
			return qualityPlanDocument{}, fmt.Errorf("invalid approved scenario %q", scenario.Name)
		}
		doc.ObjectiveRefs = append(doc.ObjectiveRefs, ref)
		doc.Steps = append(doc.Steps, qualityPlanStep{ID: fmt.Sprintf("scenario-%d", i+1), Stage: "code", Action: scenario.Behavior,
			TestLevel: stepLevel, Oracle: []string{scenario.Oracle}})
		objective, found := coverage[ref]
		feasibility := qualityFeasibility{ObjectiveRef: ref, Strategy: "approved-test-materialization"}
		if found {
			// Only unit scenarios can be materialized; the accepted artifact
			// inventory is bounded to src/test/java *Test.java files.
			if !qualityDocumentTestPath.MatchString(scenario.TestPath) || scenario.TestLevel != "" && scenario.TestLevel != "unit" ||
				coveredPaths[scenario.TestPath] || !slices.Contains(work.ChangedTestPaths, scenario.TestPath) || !qualityScenarioMatches(scenario, objective) {
				return qualityPlanDocument{}, fmt.Errorf("materialized objective %q differs from its reviewed scenario", ref)
			}
			coveredPaths[scenario.TestPath] = true
			for _, id := range objective.TestIDs {
				if coveredTests[id] {
					return qualityPlanDocument{}, fmt.Errorf("materialized test %q belongs to multiple objectives", id)
				}
				coveredTests[id] = true
			}
			delete(coverage, ref)
			objective = quality.Objective{Ref: ref, Disposition: "planned", TestIDs: slices.Clone(objective.TestIDs),
				TargetSymbols: slices.Clone(objective.TargetSymbols), ExpectedOutcomes: slices.Clone(objective.ExpectedOutcomes)}
			feasibility.Status, feasibility.Reason = "available", "The accepted test artifact materializes this approved scenario."
		} else {
			if slices.Contains(work.ChangedTestPaths, scenario.TestPath) {
				return qualityPlanDocument{}, fmt.Errorf("accepted test path has no materialized objective %q", ref)
			}
			// A gap-only scenario never materializes, so its planned path is
			// validated with the same level rules the plan admission applies
			// rather than the unit-only materialization pattern.
			switch scenario.TestLevel {
			case "", "unit":
				if !qualityDocumentTestPath.MatchString(scenario.TestPath) {
					return qualityPlanDocument{}, fmt.Errorf("invalid approved scenario %q", scenario.Name)
				}
			default:
				if len(scenario.TestPath) > 240 || !repositoryPathPattern.MatchString(scenario.TestPath) ||
					slices.ContainsFunc(strings.Split(scenario.TestPath, "/"), func(part string) bool { return part == "." || part == ".." }) {
					return qualityPlanDocument{}, fmt.Errorf("invalid approved scenario %q", scenario.Name)
				}
			}
			reason := "The accepted test artifact does not materialize the reviewed scenario at " + scenario.TestPath + "."
			objective = quality.Objective{Ref: ref, Disposition: "stated_gap", Reason: reason}
			feasibility.Status, feasibility.Reason = "not_evaluable", reason
		}
		doc.Coverage = append(doc.Coverage, objective)
		doc.Feasibility = append(doc.Feasibility, feasibility)
	}
	if len(coverage) != 0 || len(coveredPaths) != len(work.ChangedTestPaths) {
		return qualityPlanDocument{}, fmt.Errorf("retained materialization does not cover the exact approved test paths and objectives")
	}
	return doc, nil
}

type qualityGenerationMetadata struct {
	Model            execution.Identity `json:"model"`
	ModelEndpoint    execution.Identity `json:"model_endpoint"`
	Tool             execution.Identity `json:"tool"`
	Worker           execution.Identity `json:"worker"`
	PromptDigest     string             `json:"prompt_digest"`
	ConfigDigest     string             `json:"config_digest"`
	InvocationDigest string             `json:"invocation_digest"`
}

type qualityGenerationBinding struct {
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

type qualityGenerationArtifactIDs struct {
	PatchArtifactID        string `json:"patch_artifact_id"`
	MaterializedArtifactID string `json:"materialized_artifact_id"`
	BaseArtifactID         string `json:"base_artifact_id"`
}

type qualitySubjectMaterialization struct {
	Subject    execution.Identity `json:"subject"`
	TestDigest string             `json:"test_digest"`
}

type qualityGenerationCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

type qualityGenerationAttempt struct {
	qualityGenerationArtifactIDs
	qualityGenerationMetadata
	Attempt      int                      `json:"attempt"`
	InputDigest  string                   `json:"input_digest"`
	OutputDigest string                   `json:"output_digest"`
	ChangedFiles []string                 `json:"changed_files"`
	Status       string                   `json:"status"`
	Checks       []qualityGenerationCheck `json:"checks"`
}

type qualityGenerationHandoff struct {
	qualityGenerationBinding
	qualityGenerationArtifactIDs
	Subjects     []qualitySubjectMaterialization `json:"subjects"`
	AllowedPaths []string                        `json:"allowed_paths"`
	ChangedFiles []string                        `json:"changed_files"`
	Status       string                          `json:"status"`
}

type qualityGenerationLimitation struct {
	Code        string `json:"code"`
	Description string `json:"description"`
}

type qualityGenerationDocument struct {
	qualityGenerationBinding
	qualityGenerationMetadata
	Contract                string                          `json:"contract"`
	Version                 string                          `json:"version"`
	Base                    execution.Identity              `json:"base"`
	Candidate               execution.Identity              `json:"candidate"`
	SubjectMaterializations []qualitySubjectMaterialization `json:"subject_materializations"`
	ChangedFiles            []string                        `json:"changed_files"`
	Status                  string                          `json:"status"`
	CreatedAt               time.Time                       `json:"created_at"`
	Handoff                 qualityGenerationHandoff        `json:"materialization_handoff"`
	Attempts                []qualityGenerationAttempt      `json:"attempts"`
	Artifacts               []execution.Artifact            `json:"artifacts"`
	Limitations             []qualityGenerationLimitation   `json:"limitations"`
}

// buildQualityGeneration expects metadata verified against codeOp's receipt and
// subjects verified against the source and focused-run receipts. It describes the
// selected materialization, not failed attempts or a quality decision.
func buildQualityGeneration(work testgenflow.WorkRequest, materialization qualityMaterialization, reviews []testgenflow.GenerationReview,
	plan qualityPlanDocument, planDigest string, codeOp, materializeOp testgenflow.Operation,
	base, candidate execution.Identity, metadata qualityGenerationMetadata) (qualityGenerationDocument, error) {
	if err := validateQualityDocumentInputs(work, materialization); err != nil {
		return qualityGenerationDocument{}, err
	}
	if !validQualityDocumentIdentity(base) || !validQualityDocumentIdentity(candidate) || base.Digest == "" || candidate.Digest == "" || base.Digest == candidate.Digest {
		return qualityGenerationDocument{}, fmt.Errorf("quality generation requires distinct immutable subjects")
	}
	planApproval, err := qualityDocumentApproval(work, reviews, "plan", materialization.PlanRef)
	if err != nil {
		return qualityGenerationDocument{}, err
	}
	planBytes, err := json.Marshal(plan)
	if err != nil || planDigest != artifact.Digest(planBytes) || plan.PlanID != planApproval.CheckpointID || plan.Subject != base ||
		plan.Status != "approved" || plan.Version != "1.0" || plan.Contract != "atg.plan" || plan.RunID != work.RunID ||
		plan.PlanRevision != planApproval.PlanRevision || plan.ProvenanceRef != materialization.PlanRef || plan.ApprovedBy != planApproval.ReviewerID ||
		!slices.Equal(plan.AllowedPaths, []string{qualityAllowedPath}) {
		return qualityGenerationDocument{}, fmt.Errorf("canonical Plan does not bind the accepted Plan approval")
	}
	code, err := qualityStageResult(work, "code", codeOp)
	if err != nil {
		return qualityGenerationDocument{}, err
	}
	codeApproval, err := qualityDocumentApproval(work, reviews, "code", code.ArtifactRef)
	if err != nil {
		return qualityGenerationDocument{}, err
	}
	if codeApproval.PlanCheckpointID != planApproval.CheckpointID || codeApproval.PlanRevision != planApproval.PlanRevision {
		return qualityGenerationDocument{}, fmt.Errorf("Code approval does not bind the accepted Plan artifact revision")
	}
	if codeApproval.ApprovedTestArtifactDigest != work.TestArtifactDigest || codeApproval.DecidedAt.Before(planApproval.DecidedAt) || !qualityApprovedTests(codeApproval.ExpectedTestIDs, materialization.Objectives) {
		return qualityGenerationDocument{}, fmt.Errorf("selected Code approval differs from the accepted test inventory")
	}
	var accepted testgenflow.GenerationResult
	if !qualityOperationMatches(work, "materialize", materializeOp) || json.Unmarshal(materializeOp.Result, &accepted) != nil ||
		accepted.TestArtifactDigest != work.TestArtifactDigest || accepted.PatchDigest != work.PatchDigest ||
		!slices.Equal(accepted.ChangedTestPaths, work.ChangedTestPaths) || !qualityDocumentDigest(accepted.QualityMaterializationRef) {
		return qualityGenerationDocument{}, fmt.Errorf("selected materialization operation does not bind the accepted patch and tests")
	}
	retained, err := json.Marshal(materialization)
	if err != nil || artifact.Digest(retained) != accepted.QualityMaterializationRef {
		return qualityGenerationDocument{}, fmt.Errorf("selected materialization reference differs from the retained quality evidence")
	}
	for _, identity := range []execution.Identity{metadata.Model, metadata.ModelEndpoint, metadata.Tool, metadata.Worker} {
		if !validQualityDocumentIdentity(identity) {
			return qualityGenerationDocument{}, fmt.Errorf("Code result lacks attributable worker metadata")
		}
	}
	if !qualityDocumentDigest(metadata.PromptDigest) || !qualityDocumentDigest(metadata.ConfigDigest) || !qualityDocumentDigest(metadata.InvocationDigest) {
		return qualityGenerationDocument{}, fmt.Errorf("Code result lacks retained prompt, configuration, or invocation digests")
	}
	limitations := []qualityGenerationLimitation{{"local-approval-scope", "The retained Plan and Code decisions cover the original worker artifacts, not the bytes of these projected documents."}}
	if work.Attempt > 1 {
		limitations = append(limitations, qualityGenerationLimitation{"selected-attempt-only", "This document covers only the accepted materialization; prior operations remain in the local publication ledger."})
	}
	// The immutable digests double as artifact identifiers in this local store.
	ids := qualityGenerationArtifactIDs{PatchArtifactID: work.PatchDigest, MaterializedArtifactID: work.TestArtifactDigest, BaseArtifactID: materialization.BaselineRef}
	binding := qualityGenerationBinding{
		GenerationID: "generation-" + strings.TrimPrefix(artifact.Digest([]byte(codeApproval.CheckpointID)), "sha256:"), RunID: work.RunID,
		PlanID: plan.PlanID, PlanRevision: plan.PlanRevision, PlanArtifactDigest: planDigest, PlanCheckpointID: planApproval.CheckpointID, PlanDecisionID: planApproval.DecisionID,
		PatchDigest: work.PatchDigest, MaterializedTestDigest: work.TestArtifactDigest,
	}
	subjects := []qualitySubjectMaterialization{{base, work.TestArtifactDigest}, {candidate, work.TestArtifactDigest}}
	paths := slices.Clone(work.ChangedTestPaths)
	return qualityGenerationDocument{
		qualityGenerationBinding: binding, qualityGenerationMetadata: metadata,
		Contract: "atg.generation", Version: "1.0", Base: base, Candidate: candidate, SubjectMaterializations: subjects,
		ChangedFiles: paths, Status: "verified", CreatedAt: materializeOp.UpdatedAt.UTC(),
		Handoff: qualityGenerationHandoff{binding, ids, slices.Clone(subjects), slices.Clone(plan.AllowedPaths), slices.Clone(paths), "ready"},
		Attempts: []qualityGenerationAttempt{{
			qualityGenerationArtifactIDs: ids, qualityGenerationMetadata: metadata, Attempt: work.Attempt,
			InputDigest: codeOp.InputDigest, OutputDigest: work.PatchDigest, ChangedFiles: slices.Clone(paths), Status: "verified",
			Checks: []qualityGenerationCheck{{"approved_path", "pass", "Accepted materialization matches the approved test paths and verified source baseline."}},
		}},
		Artifacts: []execution.Artifact{
			{ArtifactID: ids.PatchArtifactID, MediaType: "text/x-diff", Digest: work.PatchDigest},
			{ArtifactID: ids.MaterializedArtifactID, MediaType: "application/vnd.atg.materialized-tests+json", Digest: work.TestArtifactDigest},
			{ArtifactID: ids.BaseArtifactID, MediaType: "application/vnd.atg.base-files+json", Digest: materialization.BaselineRef},
			{ArtifactID: code.ArtifactRef, MediaType: "application/json", Digest: code.ArtifactRef},
		},
		Limitations: limitations,
	}, nil
}

var (
	qualityDocumentID       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,255}$`)
	qualityDocumentTestPath = regexp.MustCompile(`^src/test/java/(?:[A-Za-z_][A-Za-z0-9_]*/)*[A-Za-z_][A-Za-z0-9_]*Test\.java$`)
	qualityDocumentTestID   = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$.]*#[A-Za-z_$][A-Za-z0-9_$]*$`)
)

func qualityDocumentDigest(digest string) bool {
	return (execution.Artifact{ArtifactID: digest, MediaType: "application/octet-stream", Digest: digest}).Validate() == nil
}

func validQualityDocumentIdentity(identity execution.Identity) bool {
	return strings.TrimSpace(identity.Kind) != "" && qualityDocumentID.MatchString(identity.ID) &&
		(identity.Digest == "" || qualityDocumentDigest(identity.Digest))
}

func validateQualityDocumentInputs(work testgenflow.WorkRequest, materialization qualityMaterialization) error {
	if !qualityDocumentID.MatchString(work.RunID) || work.Attempt < 1 || work.Attempt > 3 || !qualityDocumentDigest(work.RequestDigest) ||
		work.RunID != materialization.RunID || work.Attempt != materialization.Attempt || work.Request.ProfileDigest != materialization.ProfileDigest ||
		work.PatchDigest != materialization.PatchDigest || work.TestArtifactDigest != materialization.TestDigest || len(materialization.Objectives) == 0 {
		return fmt.Errorf("retained quality materialization differs from selected run attempt")
	}
	for _, digest := range []string{materialization.PlanRef, materialization.SourceRef, materialization.ProfileDigest, materialization.BaselineRef, materialization.PatchDigest, materialization.TestDigest} {
		if !qualityDocumentDigest(digest) {
			return fmt.Errorf("retained quality materialization lacks a content address")
		}
	}
	if len(work.ChangedTestPaths) == 0 || len(work.ChangedTestPaths) > qualityGenerationMaxFiles {
		return fmt.Errorf("accepted materialization lacks a bounded test path inventory")
	}
	seen := make(map[string]bool, len(work.ChangedTestPaths))
	for _, path := range work.ChangedTestPaths {
		if !qualityDocumentTestPath.MatchString(path) || seen[path] {
			return fmt.Errorf("invalid or duplicate accepted test path %q", path)
		}
		seen[path] = true
	}
	return nil
}

func qualityOperationMatches(work testgenflow.WorkRequest, phase string, op testgenflow.Operation) bool {
	key := testgenflow.WorkKey(work.RunID, "generate", work.Attempt) + ":" + phase
	if op.RunID != work.RunID || op.Kind != "generation:"+phase || op.State != "completed" || op.UpdatedAt.IsZero() || !qualityDocumentDigest(op.InputDigest) {
		return false
	}
	if op.Key == key {
		return true
	}
	if phase != "materialize" {
		for retry := 1; retry <= testgenflow.MaxProtocolValidationRetries; retry++ {
			if op.Key == fmt.Sprintf("%s:protocol-retry:%d", key, retry) {
				return true
			}
		}
	}
	return false
}

func qualityStageResult(work testgenflow.WorkRequest, phase string, op testgenflow.Operation) (agentworker.StageResult, error) {
	var result agentworker.StageResult
	if !qualityOperationMatches(work, phase, op) || json.Unmarshal(op.Result, &result) != nil || result.Status != "completed" || result.Retryable || !qualityDocumentDigest(result.ArtifactRef) {
		return agentworker.StageResult{}, fmt.Errorf("missing completed %s operation for the accepted attempt", phase)
	}
	return result, nil
}

func qualityDocumentApproval(work testgenflow.WorkRequest, reviews []testgenflow.GenerationReview, phase, ref string) (testgenflow.GenerationReview, error) {
	var approval testgenflow.GenerationReview
	for _, r := range reviews {
		if r.Attempt != work.Attempt || r.Stage != phase || r.Action != "approve" {
			continue
		}
		if approval.DecisionID != "" || r.ArtifactRef != ref || phase == "plan" && r.PlanRevision < 1 || r.CheckpointID != testgenflow.GenerationCheckpointID(work.RunID, work.RequestDigest, work.Attempt, phase, ref, r.CheckpointRevision) ||
			!qualityDocumentID.MatchString(r.DecisionID) || !qualityDocumentID.MatchString(r.ReviewerID) || !qualityDocumentID.MatchString(r.AuthorizationRef) ||
			strings.TrimSpace(r.ReviewerRole) == "" || r.DecidedAt.IsZero() {
			return testgenflow.GenerationReview{}, fmt.Errorf("ambiguous or unbound %s approval", phase)
		}
		approval = r
	}
	if approval.DecisionID == "" {
		return testgenflow.GenerationReview{}, fmt.Errorf("missing retained %s approval for accepted attempt", phase)
	}
	return approval, nil
}

// qualityDocumentTestLevel maps the generation-stage plan vocabulary onto the
// atg.plan step levels. Both source-spelled vocabularies are published
// contracts, so the mapping is explicit at this boundary: functional and
// end_to_end scenarios exercise a deployed service interface and map to the
// e2e step level.
func qualityDocumentTestLevel(level string) (string, bool) {
	switch level {
	case "":
		return "", true
	case "unit":
		return "unit", true
	case "integration":
		return "integration", true
	case "functional", "end_to_end":
		return "e2e", true
	default:
		return "", false
	}
}

func qualityScenarioMatches(scenario Scenario, objective quality.Objective) bool {
	if len(scenario.TestIDs) == 0 || len(scenario.TestIDs) != len(objective.ExpectedOutcomes) || !slices.Equal(scenario.TestIDs, objective.TestIDs) ||
		len(scenario.TargetSymbols) == 0 || !slices.Equal(scenario.TargetSymbols, objective.TargetSymbols) || len(scenario.ExpectedOutcomes) != 2 {
		return false
	}
	base, candidate := scenario.ExpectedOutcomes["base"], scenario.ExpectedOutcomes["candidate"]
	if (base != "pass" && base != "fail") || (candidate != "pass" && candidate != "fail") {
		return false
	}
	for i, id := range scenario.TestIDs {
		if len(id) > 1024 || !qualityDocumentTestID.MatchString(id) || slices.Contains(scenario.TestIDs[:i], id) ||
			objective.ExpectedOutcomes[i] != (quality.ExpectedOutcome{TestID: id, Base: base, Candidate: candidate}) {
			return false
		}
	}
	for i, symbol := range scenario.TargetSymbols {
		if !qualityDocumentTestID.MatchString(symbol) || slices.Contains(scenario.TargetSymbols[:i], symbol) {
			return false
		}
	}
	return true
}

func qualityApprovedTests(approved []string, objectives []quality.Objective) bool {
	seen := make(map[string]bool, len(approved))
	for _, id := range approved {
		if seen[id] {
			return false
		}
		seen[id] = true
	}
	for _, objective := range objectives {
		for _, id := range objective.TestIDs {
			if !seen[id] {
				return false
			}
			delete(seen, id)
		}
	}
	return len(approved) > 0 && len(seen) == 0
}
