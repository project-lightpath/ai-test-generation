package javajunit

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

// qualityMaterialization binds explicit reviewed expectations and the verified
// source baseline before test execution. It is not an execution result.
type qualityMaterialization struct {
	RunID, ProfileDigest, PlanRef, SourceRef, BaselineRef, TestDigest, PatchDigest string
	Attempt                                                                        int
	Objectives                                                                     []quality.Objective
}

func (q *QualityFlow) RetainQualityMaterialization(ctx context.Context, work testgenflow.WorkRequest, reviews []testgenflow.GenerationReview, planRef string, materialized testgenflow.GenerationResult) (string, error) {
	plan, err := q.config.PlanDecoder.ReadApprovedPlan(ctx, q.config.Generation, planRef, work)
	if err != nil {
		return "", err
	}
	if !slices.ContainsFunc(plan.Scenarios, func(s Scenario) bool { return len(s.TestIDs) != 0 }) {
		return "", nil // Legacy plans can execute but cannot support canonical quality claims.
	}
	if materialized.TestArtifactDigest != work.TestArtifactDigest {
		return "", fmt.Errorf("materialized tests differ from approved artifact")
	}
	raw, err := q.config.Artifacts.Get(ctx, materialized.TestArtifactDigest, q.config.MaxTestArtifactBytes)
	if err != nil {
		return "", err
	}
	if artifact.Digest(raw) != materialized.TestArtifactDigest {
		return "", artifact.ErrCorrupt
	}
	tests, err := localworker.DecodeTestArtifact(raw)
	if err != nil {
		return "", err
	}
	objectives, err := approvedQualityCoverage(reviews, work.Attempt, planRef, materialized.TestArtifactDigest, plan, tests)
	if err != nil {
		return "", err
	}
	actualPaths := make([]string, 0, len(tests.Files))
	for _, file := range tests.Files {
		actualPaths = append(actualPaths, file.Path)
	}
	slices.Sort(actualPaths)
	paths := slices.Clone(materialized.ChangedTestPaths)
	slices.Sort(paths)
	if !slices.Equal(paths, actualPaths) {
		return "", fmt.Errorf("materialization paths differ from approved test artifact")
	}
	refs, err := q.config.Worker.RunEvidence(ctx, work.RunID)
	if err != nil {
		return "", err
	}
	var baseline []byte
	var sourceRef string
	for _, ref := range refs {
		data, err := q.config.Artifacts.Get(ctx, ref, 1<<20)
		if err != nil {
			return "", err
		}
		var source localworker.Evidence
		if json.Unmarshal(data, &source) != nil || source.Phase != "source" || source.ProfileDigest != work.Request.ProfileDigest || source.SourceCommit != work.ResolvedCommit {
			continue
		}
		if sourceRef != "" || artifact.Digest(data) != ref {
			return "", fmt.Errorf("ambiguous or corrupt pinned source receipt")
		}
		sourceRef = ref
		baseline, err = localworker.MaterializeSourceBaseline(ctx, q.config.Artifacts, source, work.ResolvedCommit, paths)
		if err != nil {
			return "", err
		}
	}
	if sourceRef == "" {
		return "", fmt.Errorf("approved tests lack a pinned source baseline")
	}
	base, err := q.config.Artifacts.Put(ctx, baseline)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(qualityMaterialization{
		RunID: work.RunID, Attempt: work.Attempt, ProfileDigest: work.Request.ProfileDigest, PlanRef: planRef,
		SourceRef: sourceRef, BaselineRef: base.Digest, TestDigest: materialized.TestArtifactDigest, PatchDigest: materialized.PatchDigest,
		Objectives: objectives,
	})
	if err != nil {
		return "", err
	}
	ref, err := q.config.Artifacts.Put(ctx, data)
	return ref.Digest, err
}

// approvedQualityCoverage only binds observations to a proposal already
// covered by durable approvals. Its caller must load plan from planRef and
// tests from testDigest by content address, never from a request body.
func approvedQualityCoverage(reviews []testgenflow.GenerationReview, attempt int, planRef, testDigest string,
	plan Plan, tests localworker.TestArtifact) ([]quality.Objective, error) {
	if len(tests.Files) == 0 || len(tests.Files) > qualityGenerationMaxFiles {
		return nil, fmt.Errorf("materialized test inventory exceeds the canonical generation file bound")
	}
	var planReview, codeReview *testgenflow.GenerationReview
	for i := range reviews {
		review := &reviews[i]
		if review.Action != "approve" || review.Attempt != attempt {
			continue
		}
		if review.DecisionID == "" || review.CheckpointID == "" || review.ReviewerID == "" || review.ReviewerRole == "" || review.AuthorizationRef == "" || review.DecidedAt.IsZero() {
			return nil, fmt.Errorf("approval lacks attributable identity")
		}
		switch review.Stage {
		case "plan":
			if planReview != nil {
				return nil, fmt.Errorf("ambiguous plan approval")
			}
			planReview = review
		case "code":
			if codeReview != nil {
				return nil, fmt.Errorf("ambiguous code approval")
			}
			codeReview = review
		}
	}
	if planRef == "" || testDigest == "" || planReview == nil || planReview.ArtifactRef != planRef ||
		codeReview == nil || codeReview.ApprovedTestArtifactDigest != testDigest || codeReview.DecidedAt.Before(planReview.DecidedAt) ||
		len(tests.ExpectedTestIDs) == 0 || !slices.Equal(codeReview.ExpectedTestIDs, tests.ExpectedTestIDs) {
		return nil, fmt.Errorf("plan or code approval does not bind this test artifact")
	}
	paths := make(map[string]bool, len(tests.Files))
	sources := make([]SourceFile, 0, len(tests.Files))
	for _, file := range tests.Files {
		if paths[file.Path] {
			return nil, fmt.Errorf("ambiguous materialized source path")
		}
		paths[file.Path] = true
		sources = append(sources, SourceFile{Path: file.Path, Content: []byte(file.Content)})
	}
	// Parse inventory only. Baseline comparison remains the gate's duty.
	analysis := AnalyzeJava(sources, (Adapter{}).Identity(), testDigest, testDigest)
	if analysis.Unsupported != "" {
		return nil, fmt.Errorf("materialized test inventory is unsupported")
	}
	seenPaths := make(map[string]bool, len(paths))
	approved := make(map[string]bool, len(tests.ExpectedTestIDs))
	for _, id := range tests.ExpectedTestIDs {
		approved[id] = true
	}
	var objectives []quality.Objective
	for i, scenario := range plan.Scenarios {
		if !paths[scenario.TestPath] {
			continue // A proposed scenario may be recorded as unimplemented.
		}
		if seenPaths[scenario.TestPath] || len(scenario.TestIDs) == 0 || len(scenario.TargetSymbols) == 0 {
			return nil, fmt.Errorf("materialized test path does not have exactly one explicit plan mapping")
		}
		seenPaths[scenario.TestPath] = true
		base, candidate := scenario.ExpectedOutcomes["base"], scenario.ExpectedOutcomes["candidate"]
		if len(scenario.ExpectedOutcomes) != 2 || (base != "pass" && base != "fail") || (candidate != "pass" && candidate != "fail") {
			return nil, fmt.Errorf("materialized test path lacks an approved per-subject outcome")
		}
		objective := quality.Objective{Ref: fmt.Sprintf("objective-%d", i+1), TestIDs: slices.Clone(scenario.TestIDs), TargetSymbols: slices.Clone(scenario.TargetSymbols)}
		for _, id := range scenario.TestIDs {
			if !approved[id] || !slices.ContainsFunc(analysis.Tests, func(fact quality.TestFact) bool { return fact.Path == scenario.TestPath && fact.ID == id }) {
				return nil, fmt.Errorf("plan test ID is not code-approved at the mapped path")
			}
			delete(approved, id)
			objective.ExpectedOutcomes = append(objective.ExpectedOutcomes, quality.ExpectedOutcome{TestID: id, Base: base, Candidate: candidate})
		}
		objectives = append(objectives, objective)
	}
	if len(approved) != 0 || len(seenPaths) != len(paths) || len(objectives) == 0 ||
		len(analysis.Tests) != len(tests.ExpectedTestIDs) || strings.TrimSpace(plan.Summary) == "" {
		return nil, fmt.Errorf("the reviewed plan and code do not cover the exact materialized test inventory")
	}
	return objectives, nil
}
