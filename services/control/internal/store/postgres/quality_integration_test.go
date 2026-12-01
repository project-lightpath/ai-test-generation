package postgres

import (
	"context"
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
