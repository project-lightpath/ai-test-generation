package javajunit

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/agentworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/localworker"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

func mustMarshal(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestQualityDocumentsProjectSelectedMaterialization(t *testing.T) {
	f := newQualityDocumentFixture(t)
	plan, err := f.buildPlan()
	if err != nil {
		t.Fatal(err)
	}
	planJSON := mustMarshal(t, plan)
	if got := qualityRequiredFields(t, "plan", planJSON); len(got) != 0 {
		t.Fatalf("Plan omits fields required by the canonical schema: %v", got)
	}
	if plan.PlanID != f.reviews[0].CheckpointID || plan.PlanRevision != f.reviews[0].PlanRevision || plan.PlanRevision == int64(f.work.Attempt) || plan.ApprovedBy != f.reviews[0].ReviewerID || plan.AnalysisArtifact.Digest != f.analysisRef ||
		plan.AnalysisID != f.analysisRef || plan.AnalysisRevision != f.work.Attempt || plan.ProvenanceRef != f.materialization.PlanRef || plan.Subject != f.base || !plan.CreatedAt.Equal(f.planOp.UpdatedAt) {
		t.Fatalf("Plan evidence links = %+v", plan)
	}
	if !slices.Equal(plan.ArtifactRefs, []string{f.analysisRef, f.materialization.PlanRef, f.materialization.SourceRef}) ||
		!slices.Equal(plan.ObjectiveRefs, []string{"objective-1", "objective-2"}) || !slices.Equal(plan.Gaps, f.approvedPlan.Limitations) {
		t.Fatalf("Plan lost retained references or limitations: %+v", plan)
	}
	wantCoverage := f.materialization.Objectives[0]
	wantCoverage.Disposition = "planned"
	if len(plan.Steps) != 2 || len(plan.Coverage) != 2 || len(plan.Feasibility) != 2 || plan.Steps[0].Action != f.approvedPlan.Scenarios[0].Behavior ||
		!slices.Equal(plan.Steps[0].Oracle, []string{f.approvedPlan.Scenarios[0].Oracle}) || !reflect.DeepEqual(plan.Coverage[0], wantCoverage) ||
		plan.Coverage[1].Disposition != "stated_gap" || !strings.Contains(plan.Coverage[1].Reason, f.approvedPlan.Scenarios[1].TestPath) ||
		plan.Feasibility[0].Status != "available" || plan.Feasibility[1].Status != "not_evaluable" {
		t.Fatalf("Plan flattened approved or unimplemented scenarios: %+v", plan)
	}
	planDigest := artifact.Digest(planJSON)
	manifest, err := f.buildGeneration(plan, planDigest)
	if err != nil {
		t.Fatal(err)
	}
	if got := qualityRequiredFields(t, "generation", mustMarshal(t, manifest)); len(got) != 0 {
		t.Fatalf("generation omits fields required by the canonical schema: %v", got)
	}
	if manifest.PlanArtifactDigest != planDigest || manifest.PlanCheckpointID != f.reviews[0].CheckpointID || manifest.PlanDecisionID != f.reviews[0].DecisionID ||
		manifest.qualityGenerationMetadata != f.metadata || !manifest.CreatedAt.Equal(f.materializeOp.UpdatedAt) || manifest.Status != "verified" {
		t.Fatalf("generation evidence links = %+v", manifest)
	}
	if len(manifest.Attempts) != 1 {
		t.Fatalf("generation did not project exactly the selected attempt: %+v", manifest.Attempts)
	}
	attempt := manifest.Attempts[0]
	if attempt.Attempt != 2 || attempt.InputDigest != f.codeOp.InputDigest || attempt.qualityGenerationMetadata != f.metadata || attempt.Status != "verified" ||
		attempt.OutputDigest != f.work.PatchDigest || !slices.Equal(attempt.ChangedFiles, f.work.ChangedTestPaths) ||
		!slices.Equal(attempt.Checks, []qualityGenerationCheck{{"approved_path", "pass", "Accepted materialization matches the approved test paths and verified source baseline."}}) {
		t.Fatalf("generation attempt claims unsupported checks or lacks retained evidence: %+v", attempt)
	}
	wantSubjects := []qualitySubjectMaterialization{{f.base, f.work.TestArtifactDigest}, {f.candidate, f.work.TestArtifactDigest}}
	if manifest.Handoff.qualityGenerationBinding != manifest.qualityGenerationBinding || manifest.Handoff.qualityGenerationArtifactIDs != attempt.qualityGenerationArtifactIDs ||
		!slices.Equal(manifest.Handoff.Subjects, wantSubjects) || !slices.Equal(manifest.SubjectMaterializations, wantSubjects) || !slices.Equal(manifest.Handoff.AllowedPaths, plan.AllowedPaths) {
		t.Fatalf("ready handoff lost the selected binding: %+v", manifest.Handoff)
	}
	wantArtifacts := []execution.Artifact{
		{ArtifactID: f.work.PatchDigest, Digest: f.work.PatchDigest, MediaType: "text/x-diff"},
		{ArtifactID: f.work.TestArtifactDigest, Digest: f.work.TestArtifactDigest, MediaType: "application/vnd.atg.materialized-tests+json"},
		{ArtifactID: f.materialization.BaselineRef, Digest: f.materialization.BaselineRef, MediaType: "application/vnd.atg.base-files+json"},
		{ArtifactID: f.reviews[1].ArtifactRef, Digest: f.reviews[1].ArtifactRef, MediaType: "application/json"},
	}
	if !slices.Equal(manifest.Artifacts, wantArtifacts) || len(manifest.Limitations) != 2 || manifest.Limitations[0].Code != "local-approval-scope" || manifest.Limitations[1].Code != "selected-attempt-only" {
		t.Fatalf("generation lost artifacts or overstated approval scope: %+v", manifest)
	}
	replay, err := f.buildGeneration(plan, planDigest)
	if err != nil || string(mustMarshal(t, manifest)) != string(mustMarshal(t, replay)) {
		t.Fatalf("replaying accepted evidence changed the retained generation: %v", err)
	}
}

func TestQualityPlanKeepsNonUnitGapsAsStatedGaps(t *testing.T) {
	for _, tc := range []struct {
		name  string
		level string
		path  string
		step  string
		valid bool
	}{
		{"integration gap", "integration", "src/it/java/sample/EmptyCounterIT.java", "integration", true},
		{"functional gap maps to e2e", "functional", "src/test/java/sample/EmptyCounterFT.java", "e2e", true},
		{"end_to_end gap maps to e2e", "end_to_end", "tests/e2e/empty.yaml", "e2e", true},
		{"unit gap keeps unit path", "unit", "src/test/java/sample/EmptyCounterTest.java", "unit", true},
		{"unit gap rejects non-unit path", "unit", "src/it/java/sample/EmptyCounterIT.java", "", false},
		{"non-unit gap rejects traversal", "integration", "src/it/../java/Sample.java", "", false},
		{"non-unit gap rejects absolute path", "functional", "/tmp/Sample.java", "", false},
		{"unknown level", "system", "src/it/java/sample/EmptyCounterIT.java", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQualityDocumentFixture(t)
			f.approvedPlan.Scenarios[1].TestLevel = tc.level
			f.approvedPlan.Scenarios[1].TestPath = tc.path
			plan, err := f.buildPlan()
			if tc.valid {
				if err != nil {
					t.Fatalf("mixed-level plan rejected: %v", err)
				}
				if plan.Coverage[1].Disposition != "stated_gap" || plan.Steps[1].TestLevel != tc.step {
					t.Fatalf("gap scenario was not retained as a stated gap with a mapped level: %+v", plan)
				}
				if _, err := f.buildGeneration(plan, artifact.Digest(mustMarshal(t, plan))); err != nil {
					t.Fatalf("mixed-level plan cannot produce quality evidence: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("invalid gap scenario accepted")
			}
		})
	}
	f := newQualityDocumentFixture(t)
	f.approvedPlan.Scenarios[0].TestLevel = "integration"
	if _, err := f.buildPlan(); err == nil || !strings.Contains(err.Error(), "materialized objective") {
		t.Fatalf("materialized non-unit scenario was not rejected: %v", err)
	}
}

func TestBoundProfileDigestSurvivesBindingCompaction(t *testing.T) {
	// The shipped differential profile is indented on disk.
	raw, err := os.ReadFile("../../../../../workers/java17-maven/profile-quality-pair-online.json")
	if err != nil {
		t.Fatal(err)
	}
	profile, err := localworker.DecodeProfile(raw)
	if err != nil {
		t.Fatal(err)
	}
	// localworker retains the binding as a marshaled document embedding the
	// raw profile bytes; json.Marshal compacts json.RawMessage content.
	binding, err := json.Marshal(qualityProfileBinding{
		SchemaVersion: "1", ProfileDigest: profile.Digest,
		Profile: json.RawMessage(raw), Image: "sha256:" + strings.Repeat("a", 64),
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded qualityProfileBinding
	if err := json.Unmarshal(binding, &decoded); err != nil {
		t.Fatal(err)
	}
	compacted, err := localworker.DecodeProfile(decoded.Profile)
	if err != nil {
		t.Fatal(err)
	}
	if compacted.Digest == profile.Digest {
		t.Fatal("expected the embedded profile bytes to be compacted by marshaling")
	}
	restored, err := decodeBoundProfileQuality(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Digest != profile.Digest || restored.ID != profile.ID || restored.Version != profile.Version ||
		restored.ExecutionPair.BaseCommit != profile.ExecutionPair.BaseCommit || restored.ExecutionPair.CandidateCommit != profile.ExecutionPair.CandidateCommit {
		t.Fatalf("authoritative binding identity was not restored: %s != %s", restored.Digest, profile.Digest)
	}
	if _, err := decodeBoundProfileQuality(qualityProfileBinding{SchemaVersion: "2"}); err == nil {
		t.Fatal("unknown binding schema was accepted")
	}
}

func TestQualityDocumentsRejectUnboundEvidence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*qualityDocumentFixture)
		err    string
	}{
		{"different Plan checkpoint", func(f *qualityDocumentFixture) { f.reviews[0].CheckpointID = "other-checkpoint" }, "Plan approval"},
		{"different Analyze operation", func(f *qualityDocumentFixture) { f.analyzeOp.Key = "other-key" }, "completed analyze operation"},
		{"changed approved oracle", func(f *qualityDocumentFixture) { f.approvedPlan.Scenarios[0].ExpectedOutcomes["base"] = "pass" }, "differs from its reviewed scenario"},
		{"changed Code artifact", func(f *qualityDocumentFixture) { f.reviews[1].ArtifactRef = f.analysisRef }, "code approval"},
		{"different Code test inventory", func(f *qualityDocumentFixture) { f.reviews[1].ExpectedTestIDs = []string{"sample.CounterTest#other"} }, "differs from the accepted test inventory"},
		{"different baseline", func(f *qualityDocumentFixture) { f.materialization.BaselineRef = f.analysisRef }, "reference differs"},
		{"missing invocation digest", func(f *qualityDocumentFixture) { f.metadata.InvocationDigest = "" }, "invocation digests"},
		{"same subjects", func(f *qualityDocumentFixture) { f.candidate = f.base }, "distinct immutable subjects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQualityDocumentFixture(t)
			tc.mutate(&f)
			plan, err := f.buildPlan()
			if err == nil {
				_, err = f.buildGeneration(plan, artifact.Digest(mustMarshal(t, plan)))
			}
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.err)) {
				t.Fatalf("quality document error = %v; want %q", err, tc.err)
			}
		})
	}
	f := newQualityDocumentFixture(t)
	plan, err := f.buildPlan()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.buildGeneration(plan, f.materialization.PlanRef); err == nil || !strings.Contains(err.Error(), "canonical Plan") {
		t.Fatalf("the worker Plan receipt must not replace the canonical Plan digest: %v", err)
	}
}

func TestQualityDocumentFileBoundMatchesPublishedGeneration(t *testing.T) {
	raw, err := os.ReadFile("../../../../../contracts/v1/generation.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties struct {
			ChangedFiles struct {
				MaxItems int `json:"maxItems"`
			} `json:"changed_files"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	if schema.Properties.ChangedFiles.MaxItems != qualityGenerationMaxFiles {
		t.Fatalf("adapter file bound %d differs from published bound %d", qualityGenerationMaxFiles, schema.Properties.ChangedFiles.MaxItems)
	}
	for _, count := range []int{0, 1, 10, 11, 32, 1000} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			f := newQualityDocumentFixture(t)
			f.work.ChangedTestPaths = nil
			for i := 0; i < count; i++ {
				f.work.ChangedTestPaths = append(f.work.ChangedTestPaths, fmt.Sprintf("src/test/java/sample/Counter%dTest.java", i))
			}
			err := validateQualityDocumentInputs(f.work, f.materialization)
			if want := count >= 1 && count <= 10; (err == nil) != want {
				t.Fatalf("%d changed paths: error = %v, want accepted = %v", count, err, want)
			}
		})
	}
}

type qualityDocumentFixture struct {
	work                      testgenflow.WorkRequest
	materialization           qualityMaterialization
	reviews                   []testgenflow.GenerationReview
	approvedPlan              Plan
	analyzeOp, planOp, codeOp testgenflow.Operation
	materializeOp             testgenflow.Operation
	analysisRef               string
	base, candidate           execution.Identity
	metadata                  qualityGenerationMetadata
}

func (f qualityDocumentFixture) buildPlan() (qualityPlanDocument, error) {
	return buildQualityPlan(f.work, f.materialization, f.reviews, f.approvedPlan, f.analyzeOp, f.planOp, f.base)
}

func (f qualityDocumentFixture) buildGeneration(plan qualityPlanDocument, planDigest string) (qualityGenerationDocument, error) {
	return buildQualityGeneration(f.work, f.materialization, f.reviews, plan, planDigest, f.codeOp, f.materializeOp, f.base, f.candidate, f.metadata)
}

func newQualityDocumentFixture(t *testing.T) qualityDocumentFixture {
	t.Helper()
	digest := func(label string) string { return artifact.Digest([]byte(label)) }
	at := time.Date(2026, 12, 1, 2, 3, 4, 0, time.UTC)
	const testPath = "src/test/java/sample/CounterTest.java"
	const testID = "sample.CounterTest#countsItems"
	const symbol = "sample.Counter#size"
	work := testgenflow.WorkRequest{
		RunID: "run-quality-documents", Request: testgenflow.Request{ProfileDigest: digest("profile")}, RequestDigest: digest("request"),
		Attempt: 2, ChangedTestPaths: []string{testPath}, TestArtifactDigest: digest("approved tests"), PatchDigest: digest("unified patch"),
	}
	m := qualityMaterialization{
		RunID: work.RunID, Attempt: work.Attempt, ProfileDigest: work.Request.ProfileDigest, PlanRef: digest("plan receipt"), SourceRef: digest("source receipt"),
		BaselineRef: digest("baseline files"), TestDigest: work.TestArtifactDigest, PatchDigest: work.PatchDigest,
		Objectives: []quality.Objective{{Ref: "objective-1", TestIDs: []string{testID}, TargetSymbols: []string{symbol},
			ExpectedOutcomes: []quality.ExpectedOutcome{{TestID: testID, Base: "fail", Candidate: "pass"}}}},
	}
	op := func(phase string, seconds time.Duration, result any) testgenflow.Operation {
		return testgenflow.Operation{RunID: work.RunID, Key: testgenflow.WorkKey(work.RunID, "generate", work.Attempt) + ":" + phase,
			Kind: "generation:" + phase, State: "completed", InputDigest: digest(phase + " input"), UpdatedAt: at.Add(seconds * time.Second), Result: mustMarshal(t, result)}
	}
	review := func(phase, ref string, seconds time.Duration) testgenflow.GenerationReview {
		return testgenflow.GenerationReview{Stage: phase, Attempt: work.Attempt, Action: "approve", DecisionID: phase + "-decision", CheckpointRevision: 1,
			CheckpointID: testgenflow.GenerationCheckpointID(work.RunID, work.RequestDigest, work.Attempt, phase, ref, 1), ArtifactRef: ref,
			ReviewerID: phase + "-reviewer", ReviewerRole: "reviewer", AuthorizationRef: "local-review-policy", DecidedAt: at.Add(seconds * time.Second)}
	}
	analysisRef, codeRef := digest("analysis receipt"), digest("code receipt")
	planReview := review("plan", m.PlanRef, 3)
	planReview.PlanRevision = 7
	code := review("code", codeRef, 5)
	code.PlanRevision, code.PlanCheckpointID = planReview.PlanRevision, planReview.CheckpointID
	code.ApprovedTestArtifactDigest, code.ExpectedTestIDs = work.TestArtifactDigest, []string{testID}
	codeOp := op("code", 4, agentworker.StageResult{Status: "completed", ArtifactRef: codeRef})
	codeOp.Key += ":protocol-retry:1"
	return qualityDocumentFixture{
		work: work, materialization: m, reviews: []testgenflow.GenerationReview{planReview, code},
		approvedPlan: Plan{Summary: "review item count scenarios", Limitations: []string{"No concurrent counts"}, Scenarios: []Scenario{
			{Name: "count", TestPath: testPath, Behavior: "Count stored items", Oracle: "Count is equal to the number of items", TestLevel: "unit",
				TestIDs: []string{testID}, TargetSymbols: []string{symbol}, ExpectedOutcomes: map[string]string{"base": "fail", "candidate": "pass"}},
			{Name: "empty", TestPath: "src/test/java/sample/EmptyCounterTest.java", Behavior: "Count an empty collection", Oracle: "Count is zero", TestLevel: "unit"},
		}},
		analysisRef: analysisRef, analyzeOp: op("analyze", 1, agentworker.StageResult{Status: "completed", ArtifactRef: analysisRef}),
		planOp: op("plan", 2, agentworker.StageResult{Status: "completed", ArtifactRef: m.PlanRef}), codeOp: codeOp,
		materializeOp: op("materialize", 6, testgenflow.GenerationResult{TestArtifactDigest: work.TestArtifactDigest, PatchDigest: work.PatchDigest,
			ChangedTestPaths: work.ChangedTestPaths, QualityMaterializationRef: artifact.Digest(mustMarshal(t, m))}),
		base:      execution.Identity{Kind: "git-commit", ID: "base", Digest: digest("base identity")},
		candidate: execution.Identity{Kind: "git-commit", ID: "candidate", Digest: digest("candidate identity")},
		metadata: qualityGenerationMetadata{
			Model: execution.Identity{Kind: "model", ID: "test-model"}, ModelEndpoint: execution.Identity{Kind: "model-endpoint", ID: "local-endpoint"},
			Tool: execution.Identity{Kind: "generation-tool", ID: "fixture-tool", Version: "1"}, Worker: execution.Identity{Kind: "worker", ID: "worker-1", Digest: digest("worker image")},
			PromptDigest: digest("prompt"), ConfigDigest: digest("config"), InvocationDigest: digest("invocation"),
		},
	}
}

func qualityRequiredFields(t *testing.T, name string, document []byte) []string {
	t.Helper()
	data, err := os.ReadFile("../../../../../contracts/v1/" + name + ".schema.json")
	if err != nil {
		t.Fatal(err)
	}
	type schema struct {
		Required   []string          `json:"required"`
		Properties map[string]schema `json:"properties"`
		Items      *schema           `json:"items"`
	}
	var shape schema
	if err := json.Unmarshal(data, &shape); err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := json.Unmarshal(document, &doc); err != nil {
		t.Fatal(err)
	}
	var missing []string
	var visit func(string, schema, any)
	visit = func(path string, shape schema, value any) {
		switch node := value.(type) {
		case map[string]any:
			for _, field := range shape.Required {
				if _, ok := node[field]; !ok {
					missing = append(missing, path+"."+field)
				}
			}
			for field, child := range node {
				if nested, ok := shape.Properties[field]; ok {
					visit(path+"."+field, nested, child)
				}
			}
		case []any:
			if shape.Items != nil {
				for _, child := range node {
					visit(path+"[]", *shape.Items, child)
				}
			}
		}
	}
	visit(name, shape, doc)
	slices.Sort(missing)
	return missing
}
