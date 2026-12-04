package postgres

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/quality"
)

func (s *Store) PersistQualityDecision(ctx context.Context, pairID, idempotencyKey string, expectedBaseRevision, expectedCandidateRevision int64, result quality.Result, now time.Time) (quality.Result, bool, error) {
	if !executionValidID(pairID) || !executionValidID(idempotencyKey) || strings.TrimSpace(idempotencyKey) != idempotencyKey || now.IsZero() {
		return quality.Result{}, false, fmt.Errorf("quality pair, idempotency key, and persistence time are required")
	}
	if err := result.Validate(); err != nil {
		return quality.Result{}, false, err
	}
	if result.PairID != pairID || result.BaseTaskRevision != expectedBaseRevision || result.CandidateTaskRevision != expectedCandidateRevision {
		return quality.Result{}, false, execution.ErrResultConflict
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return quality.Result{}, false, fmt.Errorf("begin quality decision persistence: %w", err)
	}
	defer tx.Rollback()
	var pair execution.PairRecord
	if err := tx.QueryRowContext(ctx, `
		SELECT pair_id, run_id, generation_id, base_task_id, candidate_task_id, request_digest, created_at
		FROM execution_pairs WHERE pair_id = $1 FOR UPDATE`, pairID).Scan(
		&pair.PairID, &pair.RunID, &pair.GenerationID, &pair.BaseTaskID, &pair.CandidateTaskID, &pair.RequestDigest, &pair.CreatedAt,
	); errors.Is(err, sql.ErrNoRows) {
		return quality.Result{}, false, execution.ErrPairNotFound
	} else if err != nil {
		return quality.Result{}, false, fmt.Errorf("lock execution pair for quality decision: %w", err)
	}
	if pair.RunID != result.RunID || pair.GenerationID != result.GenerationID {
		return quality.Result{}, false, execution.ErrResultConflict
	}

	prior, err := loadQualityByIdempotency(ctx, tx, pairID, idempotencyKey)
	if err == nil {
		if prior.InputDigest != result.InputDigest || !sameQualityDecision(prior, result) {
			return quality.Result{}, false, execution.ErrIdempotencyConflict
		}
		if err := tx.Commit(); err != nil {
			return quality.Result{}, false, fmt.Errorf("commit quality decision replay: %w", err)
		}
		return prior, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return quality.Result{}, false, err
	}

	base, err := scanTask(tx.QueryRowContext(ctx, taskSelect+` WHERE task_id = $1 FOR UPDATE`, pair.BaseTaskID))
	if err != nil {
		return quality.Result{}, false, fmt.Errorf("lock base task for quality decision: %w", err)
	}
	candidate, err := scanTask(tx.QueryRowContext(ctx, taskSelect+` WHERE task_id = $1 FOR UPDATE`, pair.CandidateTaskID))
	if err != nil {
		return quality.Result{}, false, fmt.Errorf("lock candidate task for quality decision: %w", err)
	}
	if base.Revision != expectedBaseRevision || candidate.Revision != expectedCandidateRevision {
		return quality.Result{}, false, execution.ErrStaleRevision
	}
	if !qualityTaskTerminal(base.Status) || !qualityTaskTerminal(candidate.Status) {
		return quality.Result{}, false, execution.ErrResultNotReady
	}
	if positiveQualityOutcome(result.Outcome) && (base.Status == "cancelled" || candidate.Status == "cancelled") {
		return quality.Result{}, false, execution.ErrResultNotReady
	}
	baseResultID, candidateResultID := base.TaskID, candidate.TaskID
	if base.ExecutionResult != nil {
		baseResultID = base.ExecutionResult.ArtifactID
	}
	if candidate.ExecutionResult != nil {
		candidateResultID = candidate.ExecutionResult.ArtifactID
	}
	if (base.ExecutionResult == nil || candidate.ExecutionResult == nil) && result.Outcome != quality.OutcomeFailed && result.Outcome != quality.OutcomeBlocked && result.Outcome != quality.OutcomeInconclusive {
		return quality.Result{}, false, execution.ErrResultNotReady
	}
	if !sameIDs(result.ExecutionRefs, []string{baseResultID, candidateResultID}) {
		return quality.Result{}, false, execution.ErrResultConflict
	}
	baseSpec, err := execution.DecodeTaskSpec(base.Specification)
	if err != nil {
		return quality.Result{}, false, execution.ErrStoredTaskCorrupt
	}
	candidateSpec, err := execution.DecodeTaskSpec(candidate.Specification)
	if err != nil {
		return quality.Result{}, false, execution.ErrStoredTaskCorrupt
	}
	if base.SubjectRole != "base" || candidate.SubjectRole != "candidate" ||
		base.RunID != result.RunID || candidate.RunID != result.RunID ||
		base.PairID != pairID || candidate.PairID != pairID ||
		baseSpec.ExpectedRunRevision != result.EvaluatedRevision || candidateSpec.ExpectedRunRevision != result.EvaluatedRevision ||
		baseSpec.GenerationID != result.GenerationID || candidateSpec.GenerationID != result.GenerationID {
		return quality.Result{}, false, execution.ErrResultConflict
	}
	prior, err = loadQualityByInput(ctx, tx, pairID, result.InputDigest)
	if err == nil {
		if !sameQualityDecision(prior, result) {
			return quality.Result{}, false, execution.ErrIdempotencyConflict
		}
		if err := bindQualityIdempotency(ctx, tx, pairID, idempotencyKey, result.InputDigest, prior.QualityID, now); err != nil {
			return quality.Result{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return quality.Result{}, false, fmt.Errorf("commit quality decision replay mapping: %w", err)
		}
		return prior, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return quality.Result{}, false, err
	}
	var latestDecisionRevision int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(decision_revision), 0) FROM execution_quality_decisions WHERE pair_id = $1`, pairID).Scan(&latestDecisionRevision); err != nil {
		return quality.Result{}, false, fmt.Errorf("load quality decision revision: %w", err)
	}
	result.DecisionRevision = latestDecisionRevision + 1
	if err := result.Validate(); err != nil {
		return quality.Result{}, false, err
	}

	resultBytes, err := json.Marshal(result)
	if err != nil {
		return quality.Result{}, false, fmt.Errorf("encode quality decision: %w", err)
	}
	resultDigest := execution.DigestTaskSpec(resultBytes)
	eventID := "quality-event-" + strings.TrimPrefix(result.InputDigest, "sha256:")
	eventPayload, err := json.Marshal(struct {
		QualityID    string `json:"quality_id"`
		ResultDigest string `json:"result_digest"`
		InputDigest  string `json:"input_digest"`
		Outcome      string `json:"outcome"`
	}{result.QualityID, resultDigest, result.InputDigest, string(result.Outcome)})
	if err != nil {
		return quality.Result{}, false, fmt.Errorf("encode quality event: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO execution_quality_decisions(
			quality_id, pair_id, run_id, evaluated_revision, decision_revision,
			base_task_revision, candidate_task_revision, input_digest, result_digest, result_bytes, created_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`,
		result.QualityID, pairID, result.RunID, result.EvaluatedRevision, result.DecisionRevision,
		base.Revision, candidate.Revision, result.InputDigest, resultDigest, resultBytes, now.UTC()); err != nil {
		return quality.Result{}, false, mapQualityInsertError(err)
	}
	if err := bindQualityIdempotency(ctx, tx, pairID, idempotencyKey, result.InputDigest, result.QualityID, now); err != nil {
		return quality.Result{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO execution_quality_events(event_id, pair_id, evaluated_run_revision, decision_revision, event_type, payload_digest, payload_bytes, occurred_at)
		VALUES ($1,$2,$3,$4,'quality_evaluated',$5,$6,$7)`,
		eventID, pairID, result.EvaluatedRevision, result.DecisionRevision,
		execution.DigestTaskSpec(eventPayload), eventPayload, now.UTC()); err != nil {
		return quality.Result{}, false, mapQualityInsertError(err)
	}
	if err := tx.Commit(); err != nil {
		return quality.Result{}, false, fmt.Errorf("commit quality decision: %w", err)
	}
	return result, true, nil
}

func sameQualityDecision(prior, candidate quality.Result) bool {
	prior.EvaluatedAt, candidate.EvaluatedAt = "", ""
	prior.DecisionRevision, candidate.DecisionRevision = 0, 0
	priorBytes, priorErr := json.Marshal(prior)
	candidateBytes, candidateErr := json.Marshal(candidate)
	return priorErr == nil && candidateErr == nil && bytes.Equal(priorBytes, candidateBytes)
}

func positiveQualityOutcome(outcome quality.Outcome) bool {
	return outcome == quality.OutcomeValidated || outcome == quality.OutcomeFixedBehavior || outcome == quality.OutcomeStatedGap
}

func (s *Store) GetQualityDecision(ctx context.Context, pairID, qualityID string) (quality.Result, error) {
	var resultBytes []byte
	var resultDigest string
	err := s.db.QueryRowContext(ctx, `
		SELECT result_digest, result_bytes FROM execution_quality_decisions
		WHERE pair_id = $1 AND quality_id = $2`, pairID, qualityID).Scan(&resultDigest, &resultBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return quality.Result{}, execution.ErrQualityNotFound
	}
	if err != nil {
		return quality.Result{}, fmt.Errorf("load quality decision: %w", err)
	}
	return decodeQualityResult(resultBytes, resultDigest)
}

func (s *Store) GetQualityDecisionByIdempotency(ctx context.Context, pairID, idempotencyKey string, expectedRunRevision, expectedBaseRevision, expectedCandidateRevision int64) (quality.Result, error) {
	var qualityID, inputDigest string
	err := s.db.QueryRowContext(ctx, `
		SELECT quality_id, input_digest FROM execution_quality_idempotency
		WHERE pair_id = $1 AND idempotency_key = $2`, pairID, idempotencyKey).Scan(&qualityID, &inputDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return quality.Result{}, execution.ErrQualityNotFound
	}
	if err != nil {
		return quality.Result{}, fmt.Errorf("load quality decision idempotency: %w", err)
	}
	result, err := s.GetQualityDecision(ctx, pairID, qualityID)
	if err != nil {
		return quality.Result{}, err
	}
	if result.InputDigest != inputDigest || result.EvaluatedRevision != expectedRunRevision || result.BaseTaskRevision != expectedBaseRevision || result.CandidateTaskRevision != expectedCandidateRevision {
		return quality.Result{}, execution.ErrIdempotencyConflict
	}
	return result, nil
}

func loadQualityByIdempotency(ctx context.Context, tx *sql.Tx, pairID, idempotencyKey string) (quality.Result, error) {
	var qualityID, inputDigest string
	err := tx.QueryRowContext(ctx, `SELECT quality_id, input_digest FROM execution_quality_idempotency WHERE pair_id = $1 AND idempotency_key = $2`, pairID, idempotencyKey).Scan(&qualityID, &inputDigest)
	if err != nil {
		return quality.Result{}, err
	}
	result, err := loadQualityByID(ctx, tx, pairID, qualityID)
	if err != nil {
		return quality.Result{}, err
	}
	if result.InputDigest != inputDigest {
		return quality.Result{}, execution.ErrStoredTaskCorrupt
	}
	return result, nil
}

func loadQualityByInput(ctx context.Context, tx *sql.Tx, pairID, inputDigest string) (quality.Result, error) {
	var qualityID string
	if err := tx.QueryRowContext(ctx, `SELECT quality_id FROM execution_quality_decisions WHERE pair_id = $1 AND input_digest = $2`, pairID, inputDigest).Scan(&qualityID); err != nil {
		return quality.Result{}, err
	}
	return loadQualityByID(ctx, tx, pairID, qualityID)
}

func loadQualityByID(ctx context.Context, tx *sql.Tx, pairID, qualityID string) (quality.Result, error) {
	var resultDigest string
	var resultBytes []byte
	if err := tx.QueryRowContext(ctx, `SELECT result_digest, result_bytes FROM execution_quality_decisions WHERE pair_id = $1 AND quality_id = $2`, pairID, qualityID).Scan(&resultDigest, &resultBytes); err != nil {
		return quality.Result{}, err
	}
	return decodeQualityResult(resultBytes, resultDigest)
}

func decodeQualityResult(data []byte, expectedDigest string) (quality.Result, error) {
	if execution.DigestTaskSpec(data) != expectedDigest {
		return quality.Result{}, execution.ErrStoredTaskCorrupt
	}
	var result quality.Result
	if err := json.Unmarshal(data, &result); err != nil || result.Validate() != nil {
		return quality.Result{}, execution.ErrStoredTaskCorrupt
	}
	return result, nil
}

func bindQualityIdempotency(ctx context.Context, tx *sql.Tx, pairID, key, inputDigest, qualityID string, now time.Time) error {
	var priorDigest, priorID string
	err := tx.QueryRowContext(ctx, `SELECT input_digest, quality_id FROM execution_quality_idempotency WHERE pair_id = $1 AND idempotency_key = $2 FOR UPDATE`, pairID, key).Scan(&priorDigest, &priorID)
	if err == nil {
		if priorDigest != inputDigest || priorID != qualityID {
			return execution.ErrIdempotencyConflict
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("load quality idempotency record: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO execution_quality_idempotency(pair_id, idempotency_key, input_digest, quality_id, created_at) VALUES ($1,$2,$3,$4,$5)`, pairID, key, inputDigest, qualityID, now.UTC()); err != nil {
		return mapQualityInsertError(err)
	}
	return nil
}

func qualityTaskTerminal(status string) bool {
	switch status {
	case "completed", "failed", "blocked", "not_reached", "cancelled", "outcome_unknown":
		return true
	default:
		return false
	}
}

func sameIDs(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	left = append([]string(nil), left...)
	right = append([]string(nil), right...)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func mapQualityInsertError(err error) error {
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "unique constraint") || strings.Contains(message, "duplicate key") {
		return execution.ErrStaleRevision
	}
	return fmt.Errorf("persist quality decision record: %w", err)
}
