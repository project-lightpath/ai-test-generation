package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
)

func TestPostgresQualityDecisionIsRevisionBoundAndIdempotent(t *testing.T) {
	store := integrationStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	input := pairInput(t, now, "same_subject_control", nil)
	pair, created, err := store.CreatePair(ctx, input)
	if err != nil || !created {
		t.Fatalf("create pair = %#v, created %t, err %v", pair, created, err)
	}
	cleanupPair(t, store, pair.PairID)
	if _, err := store.db.ExecContext(ctx, `UPDATE execution_tasks SET status = 'completed', revision = 5 WHERE pair_id = $1`, pair.PairID); err != nil {
		t.Fatal(err)
	}
	result := persistedQualityResult(pair, now, 5, 5, strings.Repeat("a", 64))
	first, created, err := store.PersistQualityDecision(ctx, pair.PairID, "quality-key-1", 5, 5, result, now)
	if err != nil || !created || first.DecisionRevision != 1 || first.Outcome != quality.OutcomeBlocked {
		t.Fatalf("persist quality = %#v, created %t, err %v", first, created, err)
	}
	changedDecision := result
	changedDecision.Checks = append([]quality.Check(nil), result.Checks...)
	changedDecision.Checks[0].Reason = "different result for unchanged input"
	for _, key := range []string{"quality-key-1", "quality-key-new-decision"} {
		if _, _, err := store.PersistQualityDecision(ctx, pair.PairID, key, 5, 5, changedDecision, now); !errors.Is(err, execution.ErrIdempotencyConflict) {
			t.Fatalf("same-input changed-decision key %q error = %v, want conflict", key, err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE execution_tasks SET revision = 6 WHERE pair_id = $1`, pair.PairID); err != nil {
		t.Fatal(err)
	}
	byKey, err := store.GetQualityDecisionByIdempotency(ctx, pair.PairID, "quality-key-1", 1, 5, 5)
	if err != nil || byKey.QualityID != first.QualityID {
		t.Fatalf("historical quality idempotency lookup = %#v, err %v", byKey, err)
	}
	replayed, created, err := store.PersistQualityDecision(ctx, pair.PairID, "quality-key-1", 5, 5, result, now.Add(time.Second))
	if err != nil || created || replayed.QualityID != first.QualityID || replayed.EvaluatedAt != first.EvaluatedAt {
		t.Fatalf("quality replay = %#v, created %t, err %v", replayed, created, err)
	}
	if _, _, err := store.PersistQualityDecision(ctx, pair.PairID, "quality-key-new-stale", 5, 5, result, now.Add(2*time.Second)); !errors.Is(err, execution.ErrStaleRevision) {
		t.Fatalf("fresh key for stale decision error = %v, want stale revision", err)
	}
	if _, err := store.GetQualityDecisionByIdempotency(ctx, pair.PairID, "quality-key-new-stale", 1, 5, 5); !errors.Is(err, execution.ErrQualityNotFound) {
		t.Fatalf("stale fresh key unexpectedly bound to a decision: %v", err)
	}
	loaded, err := store.GetQualityDecision(ctx, pair.PairID, first.QualityID)
	if err != nil || loaded.InputDigest != first.InputDigest || loaded.Outcome != first.Outcome {
		t.Fatalf("load quality = %#v, err %v", loaded, err)
	}

	conflicting := persistedQualityResult(pair, now, 5, 5, strings.Repeat("b", 64))
	if _, _, err := store.PersistQualityDecision(ctx, pair.PairID, "quality-key-1", 5, 5, conflicting, now); !errors.Is(err, execution.ErrIdempotencyConflict) {
		t.Fatalf("reused idempotency key error = %v, want conflict", err)
	}
	stale := persistedQualityResult(pair, now, 5, 5, strings.Repeat("c", 64))
	if _, _, err := store.PersistQualityDecision(ctx, pair.PairID, "quality-key-stale", 5, 5, stale, now); !errors.Is(err, execution.ErrStaleRevision) {
		t.Fatalf("stale task revision error = %v, want stale revision", err)
	}
	var decisions, events int
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM execution_quality_decisions WHERE pair_id = $1`, pair.PairID).Scan(&decisions); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT count(*) FROM execution_quality_events WHERE pair_id = $1`, pair.PairID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if decisions != 1 || events != 1 {
		t.Fatalf("decision/event counts = %d/%d, want one each", decisions, events)
	}
}

func TestPostgresCancelledTaskCannotSupportPositiveQualityDecision(t *testing.T) {
	store := integrationStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	pair, created, err := store.CreatePair(ctx, pairInput(t, now, "same_subject_control", nil))
	if err != nil || !created {
		t.Fatalf("create pair = %#v, created %t, err %v", pair, created, err)
	}
	cleanupPair(t, store, pair.PairID)
	baseRef := execution.Artifact{ArtifactID: "cancelled-base-result", MediaType: execution.ExecutionResultMediaType, Digest: execution.DigestTaskSpec([]byte("base")), SizeBytes: 4}
	candidateRef := execution.Artifact{ArtifactID: "cancelled-candidate-result", MediaType: execution.ExecutionResultMediaType, Digest: execution.DigestTaskSpec([]byte("candidate")), SizeBytes: 9}
	for _, item := range []struct {
		taskID string
		ref    execution.Artifact
	}{{pair.BaseTaskID, baseRef}, {pair.CandidateTaskID, candidateRef}} {
		refBytes, err := json.Marshal(item.ref)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE execution_tasks SET status = 'cancelled', revision = 5, execution_result_bytes = $2 WHERE task_id = $1`, item.taskID, refBytes); err != nil {
			t.Fatal(err)
		}
	}
	result := persistedQualityResult(pair, now, 5, 5, strings.Repeat("a", 64))
	result.Outcome = quality.OutcomeValidated
	result.ExecutionRefs = []string{baseRef.ArtifactID, candidateRef.ArtifactID}
	for i := range result.Checks {
		result.Checks[i].Status = quality.CheckPass
		result.Checks[i].Reason = ""
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("positive fixture invalid: %v", err)
	}
	if _, _, err := store.PersistQualityDecision(ctx, pair.PairID, "quality-cancelled-positive", 5, 5, result, now); !errors.Is(err, execution.ErrResultNotReady) {
		t.Fatalf("cancelled-task positive decision error = %v, want not ready", err)
	}
}

func TestPostgresPersistsExplicitInconclusiveDecisionWithoutPlan(t *testing.T) {
	store := integrationStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	pair, created, err := store.CreatePair(ctx, pairInput(t, now, "same_subject_control", nil))
	if err != nil || !created {
		t.Fatalf("create pair = %#v, created %t, err %v", pair, created, err)
	}
	cleanupPair(t, store, pair.PairID)
	baseBytes, candidateBytes := []byte("base result"), []byte("candidate result")
	baseRef := execution.Artifact{ArtifactID: "result-base-no-plan", MediaType: execution.ExecutionResultMediaType, Digest: execution.DigestTaskSpec(baseBytes), SizeBytes: int64(len(baseBytes))}
	candidateRef := execution.Artifact{ArtifactID: "result-candidate-no-plan", MediaType: execution.ExecutionResultMediaType, Digest: execution.DigestTaskSpec(candidateBytes), SizeBytes: int64(len(candidateBytes))}
	for _, item := range []struct {
		taskID string
		ref    execution.Artifact
	}{{pair.BaseTaskID, baseRef}, {pair.CandidateTaskID, candidateRef}} {
		refBytes, err := json.Marshal(item.ref)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE execution_tasks SET status = 'completed', revision = 5, execution_result_bytes = $2 WHERE task_id = $1`, item.taskID, refBytes); err != nil {
			t.Fatal(err)
		}
	}
	result := persistedQualityResult(pair, now, 5, 5, strings.Repeat("a", 64))
	result.PlanID, result.PlanRevision, result.Outcome = "", 0, quality.OutcomeInconclusive
	result.InputRefs = append(result.InputRefs[1:], baseRef, candidateRef)
	result.ExecutionRefs = []string{baseRef.ArtifactID, candidateRef.ArtifactID}
	for i := range result.Checks {
		if result.Checks[i].Name == "plan-coverage" {
			result.Checks[i].Status = quality.CheckInconclusive
			result.Checks[i].Reason = "approved plan evidence is unavailable"
		}
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("missing-plan decision did not validate as non-success: %v", err)
	}
	if _, created, err := store.PersistQualityDecision(ctx, pair.PairID, "quality-no-plan", 5, 5, result, now); err != nil || !created {
		t.Fatalf("persist missing-plan result created=%t err=%v", created, err)
	}
}

func TestSameQualityDecisionMatchesPersistedJSON(t *testing.T) {
	prior := quality.Result{
		EvaluatedAt: "2026-12-01T16:00:00Z", DecisionRevision: 2,
		Checks: []quality.Check{{Name: "plan-coverage", Status: quality.CheckInconclusive, Reason: "plan is missing"}},
	}
	candidate := quality.Result{
		EvaluatedAt: "2026-12-01T17:00:00Z", DecisionRevision: 1,
		Checks: []quality.Check{{Name: "plan-coverage", Status: quality.CheckInconclusive, Reason: "plan is missing", EvidenceRefs: []string{}}},
	}
	if !sameQualityDecision(prior, candidate) {
		t.Fatal("equivalent persisted decisions compared unequal")
	}
	candidate.Checks[0].Reason = "plan digest does not match"
	if sameQualityDecision(prior, candidate) {
		t.Fatal("changed check reason was ignored")
	}
}

func TestPostgresPersistsFailedDecisionWhenExecutionResultsAreMissing(t *testing.T) {
	store := integrationStore(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	pair, created, err := store.CreatePair(ctx, pairInput(t, now, "same_subject_control", nil))
	if err != nil || !created {
		t.Fatalf("create pair = %#v, created %t, err %v", pair, created, err)
	}
	cleanupPair(t, store, pair.PairID)
	if _, err := store.db.ExecContext(ctx, `UPDATE execution_tasks SET status = 'failed', revision = 5 WHERE pair_id = $1`, pair.PairID); err != nil {
		t.Fatal(err)
	}
	result := persistedQualityResult(pair, now, 5, 5, strings.Repeat("b", 64))
	result.Outcome = quality.OutcomeFailed
	for i := range result.Checks {
		if result.Checks[i].Name == "evidence-completeness" {
			result.Checks[i].Status = quality.CheckFail
			result.Checks[i].Reason = "approved execution evidence is incomplete"
		}
	}
	if err := result.Validate(); err != nil {
		t.Fatalf("failed result without execution artifacts is invalid: %v", err)
	}
	if _, created, err := store.PersistQualityDecision(ctx, pair.PairID, "quality-failed-no-results", 5, 5, result, now); err != nil || !created {
		t.Fatalf("persist failed result created=%t err=%v", created, err)
	}
}

func persistedQualityResult(pair execution.PairRecord, now time.Time, baseRevision, candidateRevision int64, digestHex string) quality.Result {
	inputDigest := "sha256:" + digestHex
	return quality.Result{
		Contract: "atg.quality", Version: "1.0",
		QualityID: "quality-" + digestHex, RunID: pair.RunID, PairID: pair.PairID,
		GenerationID: pair.GenerationID, PlanID: "plan-" + pair.GenerationID, PlanRevision: 1,
		EvaluatedRevision: 1, DecisionRevision: 1,
		BaseTaskRevision: baseRevision, CandidateTaskRevision: candidateRevision,
		ComparisonMode: "same_subject_control",
		EvaluatedAt:    now.UTC().Format(time.RFC3339Nano), GateVersion: quality.GateVersion,
		PolicyID: "quality-policy", PolicyDigest: "sha256:" + strings.Repeat("d", 64), InputDigest: inputDigest,
		InputRefs: []execution.Artifact{
			{ArtifactID: "plan-" + pair.GenerationID, MediaType: "application/vnd.atg.plan+json", Digest: "sha256:" + strings.Repeat("1", 64)},
			{ArtifactID: "manifest-" + pair.GenerationID, MediaType: "application/vnd.atg.generation+json", Digest: "sha256:" + strings.Repeat("2", 64)},
			{ArtifactID: "tests-" + pair.GenerationID, MediaType: "application/vnd.atg.materialized-tests+json", Digest: "sha256:" + strings.Repeat("3", 64)},
			{ArtifactID: "baseline-" + pair.GenerationID, MediaType: "application/vnd.atg.base-files+json", Digest: "sha256:" + strings.Repeat("4", 64)},
		},
		ExecutionRefs:    []string{pair.BaseTaskID, pair.CandidateTaskID},
		GenerationWorker: execution.Identity{Kind: "generation-worker", ID: "worker", Version: "1.0.0", Digest: "sha256:" + strings.Repeat("e", 64)},
		Analyzer:         execution.Identity{Kind: "quality-analyzer", ID: "java-source", Version: "1.0.0", Digest: "sha256:" + strings.Repeat("f", 64)},
		Checks: []quality.Check{
			{Name: "evidence-completeness", Status: quality.CheckNotRun, Reason: "execution result is unavailable"},
			{Name: "pair-binding", Status: quality.CheckNotRun},
			{Name: "plan-coverage", Status: quality.CheckNotRun},
			{Name: "generated-test-quality", Status: quality.CheckNotRun},
			{Name: "execution-manifest", Status: quality.CheckNotRun},
		},
		Outcome: quality.OutcomeBlocked,
	}
}
