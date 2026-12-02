package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/artifact"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/store/postgres"
)

func TestPostgresQualityControlFlowThroughHTTP(t *testing.T) {
	databaseURL := os.Getenv("ATG_TEST_DATABASE_URL")
	if databaseURL == "" {
		t.Skip("ATG_TEST_DATABASE_URL is not configured; PostgreSQL quality flow skipped")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := postgres.Open(ctx, databaseURL)
	if err != nil {
		t.Fatalf("open quality-flow PostgreSQL store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close quality-flow PostgreSQL store: %v", err)
		}
	})
	db, err := sql.Open("pgx", databaseURL)
	if err != nil {
		t.Fatalf("open quality-flow fixture connection: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close quality-flow fixture connection: %v", err)
		}
	})

	var suffixBytes [8]byte
	if _, err := rand.Read(suffixBytes[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(suffixBytes[:])
	request := CreatePairRequest{
		Contract: "atg.execution_pair_request", Version: "1.0",
		RunID: "quality-flow-run-" + suffix, ExpectedRunRevision: 3,
		GenerationID: "quality-flow-generation-" + suffix,
		ProfileID:    "spring-profile", ProfileVersion: "1.2.3",
		SelectionID: "focused-selection", ComparisonMode: "differential",
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	fixture := &postgresQualityFlowFixture{now: now}
	principal := Principal{
		Identity: execution.Identity{Kind: "person", ID: "quality-flow-user"},
		Role:     "execution-operator", AuthorizationRef: "quality-flow-authz",
	}
	audit := &fakeAuditRecorder{}
	root := t.TempDir()
	files, err := artifact.NewFileStore(root, MaxArtifactBytes)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = files.Close() })
	qualityResolver := &postgresQualityFlowResolver{runRevision: request.ExpectedRunRevision, fixture: fixture, files: files}
	api := &ExecutionAPI{
		Repository: store, QualityRepository: store,
		Authenticator: &fakeAuthenticator{principal: principal}, Authorizer: &fakeAuthorizer{},
		Resolver: postgresQualityFlowPairResolver{t: t, suffix: suffix, fixture: fixture}, QualityResolver: qualityResolver,
		QualityAnalyzer: testQualityAnalyzer{},
		Audit:           audit, Clock: fixedAPITime{now: now},
	}
	handler := NewHandler(Dependencies{Execution: api})

	createResponse := sendJSON(handler, http.MethodPost, "/execution-pairs", marshalJSON(t, request), "quality-flow-create-"+suffix)
	if createResponse.Code != http.StatusCreated {
		t.Fatalf("create pair status=%d body=%s", createResponse.Code, createResponse.Body.String())
	}
	var pair PairResponse
	if err := json.Unmarshal(createResponse.Body.Bytes(), &pair); err != nil {
		t.Fatalf("decode created pair: %v", err)
	}
	defer cleanupPostgresQualityFlow(t, db, pair.PairID)
	for _, content := range [][]byte{fixture.plan.Bytes, fixture.generation.ManifestBytes, fixture.generation.TestsBytes,
		fixture.generation.BaselineBytes, fixture.baseResult, fixture.candidateResult, fixture.baseReports[0].Bytes, fixture.candidateReports[0].Bytes} {
		if _, err := files.Put(ctx, content); err != nil {
			t.Fatal(err)
		}
	}

	// Seed finalized result references from the same complete evidence returned by the resolver.
	for _, task := range []TaskResponse{pair.BaseTask, pair.CandidateTask} {
		resultRef, ok := fixture.resultRefs[task.TaskID]
		if !ok {
			t.Fatalf("missing result reference for %s", task.TaskID)
		}
		resultRefBytes := marshalJSON(t, resultRef)
		status := "completed"
		if task.TaskID == pair.BaseTask.TaskID {
			status = "failed"
		}
		if _, err := db.ExecContext(ctx, `UPDATE execution_tasks SET status = $4, revision = 2, execution_result_bytes = $2, updated_at = $3 WHERE task_id = $1`, task.TaskID, resultRefBytes, now, status); err != nil {
			t.Fatalf("seed finalized quality-flow task %s: %v", task.TaskID, err)
		}
	}
	base, err := store.GetTask(ctx, pair.BaseTask.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := store.GetTask(ctx, pair.CandidateTask.TaskID)
	if err != nil {
		t.Fatal(err)
	}

	qualityRequest := EvaluateQualityRequest{
		Contract: "atg.quality_evaluation_request", Version: "1.0",
		ExpectedRunRevision:      request.ExpectedRunRevision,
		ExpectedBaseTaskRevision: base.Revision, ExpectedCandidateTaskRevision: candidate.Revision,
	}
	qualityPath := "/execution-pairs/" + pair.PairID + "/quality"
	decisionKey := "quality-flow-decision-" + suffix
	firstResponse := sendJSON(handler, http.MethodPost, qualityPath, marshalJSON(t, qualityRequest), decisionKey)
	if firstResponse.Code != http.StatusCreated {
		t.Fatalf("evaluate quality status=%d body=%s", firstResponse.Code, firstResponse.Body.String())
	}
	var first quality.Result
	if err := json.Unmarshal(firstResponse.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode persisted quality result: %v", err)
	}
	if first.PairID != pair.PairID || first.GenerationID != request.GenerationID || first.Analyzer.ID != "test-normalized" ||
		first.EvaluatedRevision != request.ExpectedRunRevision || first.BaseTaskRevision != base.Revision ||
		first.CandidateTaskRevision != candidate.Revision || first.DecisionRevision != 1 || first.Outcome != quality.OutcomeFixedBehavior {
		t.Fatalf("quality flow did not persist the expected positive differential decision: %#v", first)
	}
	if len(first.Checks) != 6 {
		t.Fatalf("positive differential result has %d checks, want all six: %+v", len(first.Checks), first.Checks)
	}
	for _, check := range first.Checks {
		if check.Status != quality.CheckPass {
			t.Fatalf("positive quality flow has non-passing check %q: %+v", check.Name, check)
		}
	}

	replayResponse := sendJSON(handler, http.MethodPost, qualityPath, marshalJSON(t, qualityRequest), decisionKey)
	if replayResponse.Code != http.StatusOK {
		t.Fatalf("quality replay status=%d body=%s", replayResponse.Code, replayResponse.Body.String())
	}
	var replay quality.Result
	if err := json.Unmarshal(replayResponse.Body.Bytes(), &replay); err != nil || replay.QualityID != first.QualityID ||
		replay.DecisionRevision != first.DecisionRevision || replay.InputDigest != first.InputDigest || replay.Outcome != quality.OutcomeFixedBehavior {
		t.Fatalf("quality replay=%#v err=%v; first=%#v", replay, err, first)
	}

	readResponse := httptest.NewRecorder()
	handler.ServeHTTP(readResponse, httptest.NewRequest(http.MethodGet, qualityPath+"/"+first.QualityID, nil))
	var loaded quality.Result
	if readResponse.Code != http.StatusOK || json.Unmarshal(readResponse.Body.Bytes(), &loaded) != nil ||
		loaded.QualityID != first.QualityID || loaded.InputDigest != first.InputDigest || loaded.Outcome != quality.OutcomeFixedBehavior {
		t.Fatalf("read quality status=%d body=%s", readResponse.Code, readResponse.Body.String())
	}

	staleRequest := qualityRequest
	staleRequest.ExpectedBaseTaskRevision--
	staleResponse := sendJSON(handler, http.MethodPost, qualityPath, marshalJSON(t, staleRequest), "quality-flow-stale-"+suffix)
	if staleResponse.Code != http.StatusConflict || qualityResolver.calls != 1 {
		t.Fatalf("stale quality flow status=%d resolver calls=%d body=%s", staleResponse.Code, qualityResolver.calls, staleResponse.Body.String())
	}
	freshKeyResponse := sendJSON(handler, http.MethodPost, qualityPath, marshalJSON(t, qualityRequest), "quality-flow-fresh-key-"+suffix)
	if freshKeyResponse.Code != http.StatusOK || freshKeyResponse.Body.String() != firstResponse.Body.String() {
		t.Fatalf("fresh-key replay status=%d body=%s", freshKeyResponse.Code, freshKeyResponse.Body.String())
	}
	qualityResolver.runRevision++
	staleRunResponse := sendJSON(handler, http.MethodPost, qualityPath, marshalJSON(t, qualityRequest), "quality-flow-stale-run-"+suffix)
	if staleRunResponse.Code != http.StatusConflict || qualityResolver.calls != 3 {
		t.Fatalf("stale-run quality status=%d resolver calls=%d body=%s", staleRunResponse.Code, qualityResolver.calls, staleRunResponse.Body.String())
	}
	qualityResolver.runRevision--
	removeContent := func(ref execution.Artifact) {
		t.Helper()
		hexDigest := strings.TrimPrefix(ref.Digest, "sha256:")
		if err := os.Remove(filepath.Join(root, "sha256", hexDigest[:2], hexDigest[2:])); err != nil {
			t.Fatal(err)
		}
	}
	removeContent(fixture.plan.Artifact)
	missingPlanResponse := sendJSON(handler, http.MethodPost, qualityPath, marshalJSON(t, qualityRequest), "quality-flow-missing-plan-"+suffix)
	if missingPlanResponse.Code != http.StatusCreated {
		t.Fatalf("missing-plan quality status=%d body=%s", missingPlanResponse.Code, missingPlanResponse.Body.String())
	}
	var missingPlan quality.Result
	if err := json.Unmarshal(missingPlanResponse.Body.Bytes(), &missingPlan); err != nil || missingPlan.Outcome != quality.OutcomeInconclusive || missingPlan.PlanID != "" || missingPlan.PlanRevision != 0 {
		t.Fatalf("missing-plan decision=%#v err=%v", missingPlan, err)
	}
	if _, err := files.Put(ctx, fixture.plan.Bytes); err != nil {
		t.Fatal(err)
	}
	removeContent(fixture.baseReports[0].Reference)
	missingReportResponse := sendJSON(handler, http.MethodPost, qualityPath, marshalJSON(t, qualityRequest), "quality-flow-missing-report-"+suffix)
	var missingReport quality.Result
	if missingReportResponse.Code != http.StatusCreated || json.Unmarshal(missingReportResponse.Body.Bytes(), &missingReport) != nil ||
		missingReport.Outcome != quality.OutcomeInconclusive || missingReport.Checks[0].Name != "evidence-completeness" || missingReport.Checks[0].Status != quality.CheckInconclusive {
		t.Fatalf("missing report status=%d body=%s", missingReportResponse.Code, missingReportResponse.Body.String())
	}
	if audit.calls < 4 {
		t.Fatalf("authorization audit calls=%d, want create, evaluate, replay, and stale request", audit.calls)
	}
}

const qualityFlowTestID = "sample.GeneratedTest#detectsTarget"

type postgresQualityFlowFixture struct {
	now              time.Time
	plan             quality.Plan
	generation       quality.Generation
	baseResult       []byte
	candidateResult  []byte
	baseReports      []quality.ReportArtifactEvidence
	candidateReports []quality.ReportArtifactEvidence
	resultRefs       map[string]execution.Artifact
}

type postgresQualityFlowPairResolver struct {
	t       *testing.T
	suffix  string
	fixture *postgresQualityFlowFixture
}

func (r postgresQualityFlowPairResolver) ResolvePair(_ context.Context, _ Principal, request CreatePairRequest) (execution.PairInput, error) {
	r.t.Helper()
	base := sampleTaskSpec(request, "quality-flow-base-"+r.suffix, "base")
	candidate := sampleTaskSpec(request, "quality-flow-candidate-"+r.suffix, "candidate")
	base.PairID = "quality-flow-pair-" + r.suffix
	candidate.PairID = base.PairID
	base.Subject.Identity = execution.Identity{Kind: "git_commit", ID: "base-" + r.suffix, Digest: testDigest("a")}
	candidate.Subject.Identity = execution.Identity{Kind: "git_commit", ID: "candidate-" + r.suffix, Digest: testDigest("b")}
	base.ExpectedTestIDs, candidate.ExpectedTestIDs = []string{qualityFlowTestID}, []string{qualityFlowTestID}

	testsBytes := []byte(`{"src/test/java/sample/GeneratedTest.java":"package sample; import org.junit.jupiter.api.Test; import static org.junit.jupiter.api.Assertions.assertEquals; import com.example.Target; class GeneratedTest { @Test void detectsTarget() { assertEquals(\"ok\", new Target().handle()); } }"}`)
	baselineBytes := []byte(`{}`)
	patchBytes := []byte("diff --git a/src/test/java/sample/GeneratedTest.java b/src/test/java/sample/GeneratedTest.java\n")
	tests := qualityFlowArtifact("tests-"+request.GenerationID, "application/vnd.atg.materialized-tests+json", testsBytes)
	baseline := qualityFlowArtifact("baseline-"+request.GenerationID, "application/vnd.atg.base-files+json", baselineBytes)
	patch := qualityFlowArtifact("patch-"+request.GenerationID, "text/x-diff", patchBytes)
	base.Generation.Patch, candidate.Generation.Patch = patch, patch
	base.Generation.Tests, candidate.Generation.Tests = tests, tests
	worker := execution.Identity{Kind: "generation-worker", ID: "quality-flow-worker", Version: "1.0.0", Digest: testDigest("c")}
	objective := quality.Objective{
		Ref: "objective-" + request.GenerationID, Disposition: "planned",
		TargetSymbols: []string{"com.example.Target#handle"}, TestIDs: []string{qualityFlowTestID},
		ExpectedOutcomes: []quality.ExpectedOutcome{{TestID: qualityFlowTestID, Base: "fail", Candidate: "pass"}},
	}
	plan := quality.Plan{
		ID: "plan-" + request.GenerationID, RunID: request.RunID, Revision: 1, Status: "approved",
		ObjectiveRefs: []string{objective.Ref}, Objectives: []quality.Objective{objective},
	}
	plan.Bytes = qualityFlowPlanBytes(r.t, request.RunID, base.Subject.Source.Identity, plan)
	plan.Artifact = qualityFlowArtifact(plan.ID, "application/vnd.atg.plan+json", plan.Bytes)
	manifestBytes := qualityFlowManifestBytes(r.t, request, plan, worker, base, candidate, patch, tests, baseline, r.fixture.now)
	manifest := qualityFlowArtifact("manifest-"+request.GenerationID, "application/vnd.atg.generation+json", manifestBytes)
	base.Generation.Manifest, candidate.Generation.Manifest = manifest, manifest
	base.CodeApproval.ReviewedGenerationDigest = manifest.Digest
	candidate.CodeApproval.ReviewedGenerationDigest = manifest.Digest
	baseSpecBytes, err := json.Marshal(base)
	if err != nil {
		return execution.PairInput{}, err
	}
	candidateSpecBytes, err := json.Marshal(candidate)
	if err != nil {
		return execution.PairInput{}, err
	}
	baseResult, baseRef, baseReport, err := qualityFlowExecutionResult(base, baseSpecBytes, "base", r.suffix, r.fixture.now)
	if err != nil {
		return execution.PairInput{}, err
	}
	candidateResult, candidateRef, candidateReport, err := qualityFlowExecutionResult(candidate, candidateSpecBytes, "candidate", r.suffix, r.fixture.now)
	if err != nil {
		return execution.PairInput{}, err
	}
	r.fixture.plan = plan
	r.fixture.generation = quality.Generation{
		ID: request.GenerationID, PlanID: plan.ID, PlanRevision: plan.Revision, PlanDigest: plan.Artifact.Digest,
		Status: "verified", Manifest: manifest, ManifestBytes: manifestBytes,
		Tests: tests, TestsBytes: testsBytes, BaselineTests: baseline, BaselineBytes: baselineBytes,
		Worker: worker, ExpectedTestIDs: []string{qualityFlowTestID},
	}
	r.fixture.baseResult, r.fixture.candidateResult = baseResult, candidateResult
	r.fixture.baseReports, r.fixture.candidateReports = []quality.ReportArtifactEvidence{baseReport}, []quality.ReportArtifactEvidence{candidateReport}
	r.fixture.resultRefs = map[string]execution.Artifact{
		base.TaskSpecID: baseRef, candidate.TaskSpecID: candidateRef,
	}
	return execution.PairInput{BaseSpec: baseSpecBytes, CandidateSpec: candidateSpecBytes}, nil
}

type postgresQualityFlowResolver struct {
	runRevision int64
	calls       int
	fixture     *postgresQualityFlowFixture
	files       *artifact.FileStore
}

func (r *postgresQualityFlowResolver) ResolveQualityEvidence(ctx context.Context, _ Principal, _ execution.PairRecord, base, candidate execution.TaskRecord) (quality.Evidence, error) {
	r.calls++
	baseResult, candidateResult := r.fixture.baseResult, r.fixture.candidateResult
	if base.SubjectRole != "base" || candidate.SubjectRole != "candidate" {
		return quality.Evidence{}, fmt.Errorf("quality resolver received an invalid subject pair")
	}
	plan := r.fixture.plan
	if _, err := r.files.Get(ctx, plan.Artifact.Digest, 1<<20); err != nil {
		plan = quality.Plan{}
	}
	loadReports := func(reports []quality.ReportArtifactEvidence) []quality.ReportArtifactEvidence {
		loaded := make([]quality.ReportArtifactEvidence, 0, len(reports))
		for _, report := range reports {
			content, err := r.files.Get(ctx, report.Reference.Digest, report.Reference.SizeBytes)
			if err == nil {
				report.Bytes = content
				loaded = append(loaded, report)
			}
		}
		return loaded
	}
	baseReports, candidateReports := loadReports(r.fixture.baseReports), loadReports(r.fixture.candidateReports)
	baseReportsStatus, baseReportsReason := (testQualityAnalyzer{}).NormalizeReports(baseResult, baseReports)
	candidateReportsStatus, candidateReportsReason := (testQualityAnalyzer{}).NormalizeReports(candidateResult, candidateReports)
	for i := range baseReports {
		baseReports[i].ReconciliationStatus, baseReports[i].ReconciliationReason = baseReportsStatus, baseReportsReason
	}
	for i := range candidateReports {
		candidateReports[i].ReconciliationStatus, candidateReports[i].ReconciliationReason = candidateReportsStatus, candidateReportsReason
	}
	return quality.Evidence{
		CurrentRunRevision: r.runRevision, Plan: plan, Generation: r.fixture.generation,
		BaseResultBytes: baseResult, CandidateResultBytes: candidateResult,
		BaseReports: baseReports, CandidateReports: candidateReports,
		PolicyID: "quality-flow-policy", PolicyDigest: testDigest("quality-flow-policy"),
	}, nil
}

func qualityFlowPlanBytes(t *testing.T, runID string, subject execution.Identity, plan quality.Plan) []byte {
	return marshalFlowJSON(t, map[string]any{
		"contract": "atg.plan", "version": "1.0", "plan_id": plan.ID, "run_id": runID,
		"analysis_id":       "analysis-" + plan.ID,
		"analysis_artifact": map[string]any{"artifact_id": "analysis-artifact-" + plan.ID, "media_type": "application/vnd.atg.analysis+json", "digest": testDigest("d")},
		"analysis_revision": 1, "subject": subject,
		"plan_revision": plan.Revision, "objective_refs": plan.ObjectiveRefs,
		"steps":  []map[string]any{{"step_id": "execute-focused-tests", "stage": "execute", "action": "run the approved test"}},
		"status": plan.Status, "created_at": "2026-12-01T16:00:00Z", "provenance_ref": "approval-" + plan.ID,
		"artifact_refs": []string{"approved-plan"}, "allowed_paths": []string{"src/test/java/"},
		"coverage_matrix": plan.Objectives,
		"feasibility":     []map[string]any{{"objective_ref": plan.Objectives[0].Ref, "strategy": "focused-test", "status": "available"}},
	})
}

func qualityFlowManifestBytes(t *testing.T, request CreatePairRequest, plan quality.Plan, worker execution.Identity, base, candidate execution.TaskSpec, patch, tests, baseline execution.Artifact, now time.Time) []byte {
	changed := []string{"src/test/java/sample/GeneratedTest.java"}
	subjects := []map[string]any{
		{"subject": base.Subject.Identity, "test_digest": tests.Digest},
		{"subject": candidate.Subject.Identity, "test_digest": tests.Digest},
	}
	model := execution.Identity{Kind: "model", ID: "quality-flow-model", Version: "1"}
	endpoint := execution.Identity{Kind: "model-endpoint", ID: "quality-flow-endpoint", Version: "1"}
	tool := execution.Identity{Kind: "generation-tool", ID: "quality-flow-tool", Version: "1"}
	checks := []map[string]string{
		{"name": "approved_path", "status": "pass"}, {"name": "syntax", "status": "pass"},
		{"name": "format", "status": "pass"}, {"name": "compile", "status": "pass"},
		{"name": "collection", "status": "pass"}, {"name": "assertion", "status": "pass"},
		{"name": "target", "status": "pass"},
	}
	return marshalFlowJSON(t, map[string]any{
		"contract": "atg.generation", "version": "1.0", "generation_id": request.GenerationID, "run_id": request.RunID,
		"plan_id": plan.ID, "plan_revision": plan.Revision, "plan_artifact_digest": plan.Artifact.Digest,
		"plan_checkpoint_id": "quality-flow-plan-review", "plan_decision_id": "quality-flow-plan-decision",
		"base": base.Subject.Identity, "candidate": candidate.Subject.Identity,
		"patch_digest": patch.Digest, "materialized_test_digest": tests.Digest,
		"subject_materializations": subjects, "changed_files": changed,
		"materialization_handoff": map[string]any{
			"status": "ready", "generation_id": request.GenerationID, "run_id": request.RunID,
			"plan_id": plan.ID, "plan_revision": plan.Revision, "plan_artifact_digest": plan.Artifact.Digest,
			"plan_checkpoint_id": "quality-flow-plan-review", "plan_decision_id": "quality-flow-plan-decision",
			"subjects": subjects, "allowed_paths": []string{"src/test/java/"}, "changed_files": changed,
			"patch_digest": patch.Digest, "materialized_test_digest": tests.Digest,
			"patch_artifact_id": patch.ArtifactID, "materialized_artifact_id": tests.ArtifactID, "base_artifact_id": baseline.ArtifactID,
		},
		"status": "verified", "created_at": now.UTC().Format(time.RFC3339Nano), "worker": worker,
		"model": model, "model_endpoint": endpoint, "tool": tool,
		"prompt_digest": testDigest("1"), "config_digest": testDigest("2"), "invocation_digest": testDigest("3"),
		"attempts": []map[string]any{{
			"attempt": 1, "input_digest": testDigest("4"), "output_digest": patch.Digest,
			"patch_artifact_id": patch.ArtifactID, "materialized_artifact_id": tests.ArtifactID, "base_artifact_id": baseline.ArtifactID,
			"changed_files": changed, "model": model, "model_endpoint": endpoint, "tool": tool, "worker": worker,
			"prompt_digest": testDigest("1"), "config_digest": testDigest("2"), "invocation_digest": testDigest("3"),
			"status": "verified", "checks": checks,
		}},
		"artifacts": []execution.Artifact{patch, tests, baseline},
	})
}

func qualityFlowExecutionResult(spec execution.TaskSpec, specBytes []byte, role, suffix string, now time.Time) ([]byte, execution.Artifact, quality.ReportArtifactEvidence, error) {
	status, failureCategory, phaseStatus := execution.ResultCompleted, "", "succeeded"
	failedTestIDs := []string{}
	if role == "base" {
		status, failureCategory, phaseStatus = execution.ResultFailed, "test_assertion_failed", "failed"
		failedTestIDs = []string{qualityFlowTestID}
	}
	reportBytes := qualityFlowReportBytes(role == "base")
	reportRef := qualityFlowArtifact("quality-flow-report-"+role+"-"+suffix, "application/xml", reportBytes)
	stamp := now.UTC().Format(time.RFC3339Nano)
	result := execution.ExecutionResult{
		Contract: "atg.execution_result", Version: "1.0", ResultID: "quality-flow-result-" + role + "-" + suffix,
		TaskID: spec.TaskSpecID, RunID: spec.RunID, PairID: spec.PairID,
		AttemptID: "quality-flow-attempt-" + role + "-" + suffix, AttemptNumber: 1,
		ExpectedTaskRevision: 2, TaskSpecDigest: execution.DigestTaskSpec(specBytes), SubjectRole: role,
		Source: spec.Subject.Source.Identity, Subject: spec.Subject.Identity,
		Profile:     execution.ResultProfile{ProfileID: spec.Profile.ProfileID, ProfileVersion: spec.Profile.ProfileVersion, Digest: spec.Profile.Artifact.Digest},
		Provider:    execution.Identity{Kind: "provider", ID: "quality-flow-provider"},
		ProviderJob: execution.Identity{Kind: "job", ID: "quality-flow-job-" + role},
		Worker:      execution.Identity{Kind: "worker", ID: "quality-flow-worker", Version: "1.0.0", Digest: testDigest("c")},
		Environment: execution.Identity{Kind: "environment", ID: "quality-flow-environment", Version: "1.0.0", Digest: testDigest("d")},
		Status:      status, ObservedOutcome: status, FailureCategory: failureCategory,
		Phases: []execution.ExecutionPhase{{Phase: "test", CommandID: "focused-tests", Status: phaseStatus, FailureCategory: failureCategory, StartedAt: stamp, FinishedAt: stamp}},
		Tests: execution.TestExecutionEvidence{
			ExpectedTestIDs: []string{qualityFlowTestID}, DiscoveredTestIDs: []string{qualityFlowTestID},
			SelectedTestIDs: []string{qualityFlowTestID}, ExecutedTestIDs: []string{qualityFlowTestID},
			SkippedTestIDs: []string{}, FailedTestIDs: failedTestIDs,
			ReportArtifacts: []execution.Artifact{reportRef},
		},
		Artifacts: []execution.Artifact{}, Cleanup: execution.CleanupEvidence{Status: "succeeded", TerminationConfirmed: true, FinishedAt: stamp},
		StartedAt: stamp, UpdatedAt: stamp, FinalizedAt: stamp,
	}
	if err := result.Validate(); err != nil {
		return nil, execution.Artifact{}, quality.ReportArtifactEvidence{}, fmt.Errorf("validate %s result fixture: %w", role, err)
	}
	resultBytes, err := json.Marshal(result)
	if err != nil {
		return nil, execution.Artifact{}, quality.ReportArtifactEvidence{}, err
	}
	return resultBytes, qualityFlowArtifact(result.ResultID, execution.ExecutionResultMediaType, resultBytes), quality.ReportArtifactEvidence{Reference: reportRef, Bytes: reportBytes}, nil
}

func qualityFlowReportBytes(failed bool) []byte {
	if failed {
		return []byte(`<testsuite tests="1" failures="1"><testcase classname="sample.GeneratedTest" name="detectsTarget"><failure message="assertion failed"/></testcase></testsuite>`)
	}
	return []byte(`<testsuite tests="1" failures="0"><testcase classname="sample.GeneratedTest" name="detectsTarget"/></testsuite>`)
}

func qualityFlowArtifact(id, mediaType string, content []byte) execution.Artifact {
	digest := sha256.Sum256(content)
	return execution.Artifact{ArtifactID: id, MediaType: mediaType, Digest: "sha256:" + hex.EncodeToString(digest[:]), SizeBytes: int64(len(content))}
}

func marshalFlowJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal quality-flow fixture: %v", err)
	}
	return data
}

func cleanupPostgresQualityFlow(t *testing.T, db *sql.DB, pairID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, statement := range []string{
		`DELETE FROM execution_quality_idempotency WHERE pair_id = $1`,
		`DELETE FROM execution_quality_events WHERE pair_id = $1`,
		`DELETE FROM execution_quality_decisions WHERE pair_id = $1`,
		`DELETE FROM execution_task_events WHERE task_id IN (SELECT task_id FROM execution_tasks WHERE pair_id = $1)`,
		`DELETE FROM execution_tasks WHERE pair_id = $1`,
		`DELETE FROM execution_pairs WHERE pair_id = $1`,
	} {
		if _, err := db.ExecContext(ctx, statement, pairID); err != nil {
			t.Errorf("clean up PostgreSQL quality flow (%s): %v", pairID, err)
			return
		}
	}
}
