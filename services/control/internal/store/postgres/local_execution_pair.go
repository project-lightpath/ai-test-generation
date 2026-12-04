package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/execution"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/testgenflow"
)

// RecordLocalExecutionPair projects two finalized observations from the local
// development flow. It does not authorize execution or create dispatch work.
func (s *Store) RecordLocalExecutionPair(ctx context.Context, input execution.PairInput, base, candidate execution.ExecutionResult, baseRef, candidateRef execution.Artifact) (execution.PairRecord, error) {
	if !executionValidID(input.IdempotencyKey) || strings.TrimSpace(input.IdempotencyKey) != input.IdempotencyKey || input.CreatedAt.IsZero() {
		return execution.PairRecord{}, fmt.Errorf("local pair idempotency key and creation time are required")
	}
	baseSpec, err := execution.DecodeTaskSpec(input.BaseSpec)
	if err != nil {
		return execution.PairRecord{}, err
	}
	candidateSpec, err := execution.DecodeTaskSpec(input.CandidateSpec)
	if err != nil {
		return execution.PairRecord{}, err
	}
	if err := execution.ValidatePair(baseSpec, candidateSpec); err != nil {
		return execution.PairRecord{}, err
	}
	if baseSpec.RetryPolicy.MaxAttempts != 1 || base.AttemptID == candidate.AttemptID || base.ResultID == candidate.ResultID ||
		base.Provider != candidate.Provider || base.ProviderJob.ID == candidate.ProviderJob.ID || candidate.Status != execution.ResultCompleted {
		return execution.PairRecord{}, fmt.Errorf("local pair requires distinct finalized observations from one provider, a completed candidate, and no retries: %w", execution.ErrResultConflict)
	}
	observations := []struct {
		spec   execution.TaskSpec
		body   []byte
		result execution.ExecutionResult
		ref    execution.Artifact
	}{
		{baseSpec, input.BaseSpec, base, baseRef},
		{candidateSpec, input.CandidateSpec, candidate, candidateRef},
	}
	for _, o := range observations {
		if err := validateLocalExecutionResult(o.spec, o.body, o.result, o.ref); err != nil {
			return execution.PairRecord{}, fmt.Errorf("validate local %s observation: %w", o.spec.SubjectRole, err)
		}
	}
	// Domain-separate local observations from queued pairs and bind both exact
	// result documents (by reference digest) to the idempotency key.
	request, err := json.Marshal(struct {
		Kind, Specs     string
		Base, Candidate execution.Artifact
	}{"local_execution_pair_observed", input.RequestDigest(), baseRef, candidateRef})
	if err != nil {
		return execution.PairRecord{}, err
	}
	digest := execution.DigestTaskSpec(request)
	createdAt := input.CreatedAt.UTC().Truncate(time.Microsecond)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return execution.PairRecord{}, fmt.Errorf("begin local execution pair observation: %w", err)
	}
	defer tx.Rollback()

	run, err := scanTestGenerationRun(tx.QueryRowContext(ctx, testGenerationRunSelect+` WHERE run_id = $1 FOR UPDATE`, baseSpec.RunID))
	if errors.Is(err, sql.ErrNoRows) {
		return execution.PairRecord{}, testgenflow.ErrRunNotFound
	}
	if err != nil {
		return execution.PairRecord{}, fmt.Errorf("lock development run for local observation: %w", err)
	}
	if err := matchLocalExecutionRun(ctx, tx, run, baseSpec, candidateSpec, base, candidate); err != nil {
		return execution.PairRecord{}, err
	}

	pair, err := scanPair(tx.QueryRowContext(ctx, `
		INSERT INTO execution_pairs(pair_id, run_id, generation_id, comparison_mode, idempotency_key, request_digest, base_task_id, candidate_task_id, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (run_id, idempotency_key) DO NOTHING
		RETURNING pair_id, run_id, generation_id, base_task_id, candidate_task_id, request_digest, created_at`,
		baseSpec.PairID, run.RunID, baseSpec.GenerationID, baseSpec.ComparisonMode, input.IdempotencyKey, digest,
		baseSpec.TaskSpecID, candidateSpec.TaskSpecID, createdAt))
	if errors.Is(err, sql.ErrNoRows) {
		prior, err := scanPair(tx.QueryRowContext(ctx, `
			SELECT pair_id, run_id, generation_id, base_task_id, candidate_task_id, request_digest, created_at
			FROM execution_pairs WHERE run_id = $1 AND idempotency_key = $2`, run.RunID, input.IdempotencyKey))
		if errors.Is(err, sql.ErrNoRows) || err == nil && prior.RequestDigest != digest {
			return execution.PairRecord{}, execution.ErrIdempotencyConflict
		}
		if err != nil {
			return execution.PairRecord{}, fmt.Errorf("read replayed local execution pair: %w", err)
		}
		return prior, nil
	}
	if err != nil {
		return execution.PairRecord{}, fmt.Errorf("insert local execution pair: %w", err)
	}
	for _, o := range observations {
		if err := insertLocalExecutionObservation(ctx, tx, run, createdAt, o.body, o.result, o.ref); err != nil {
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return execution.PairRecord{}, execution.ErrIdempotencyConflict
			}
			return execution.PairRecord{}, fmt.Errorf("persist local %s observation: %w", o.spec.SubjectRole, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return execution.PairRecord{}, fmt.Errorf("commit local execution pair observation: %w", err)
	}
	return pair, nil
}

func validateLocalExecutionResult(spec execution.TaskSpec, body []byte, result execution.ExecutionResult, ref execution.Artifact) error {
	if err := validateResultReference(result, ref); err != nil {
		return err
	}
	if result.TaskID != spec.TaskSpecID || result.RunID != spec.RunID || result.PairID != spec.PairID || result.SubjectRole != spec.SubjectRole ||
		result.TaskSpecDigest != execution.DigestTaskSpec(body) || result.Source != spec.Subject.Source.Identity || result.Subject != spec.Subject.Identity ||
		result.Profile != (execution.ResultProfile{ProfileID: spec.Profile.ProfileID, ProfileVersion: spec.Profile.ProfileVersion, Digest: spec.Profile.Artifact.Digest}) ||
		!slices.Equal(result.Tests.ExpectedTestIDs, spec.ExpectedTestIDs) {
		return execution.ErrResultConflict
	}
	if result.AttemptNumber != 1 || result.ExpectedTaskRevision != 1 || result.Status != result.ObservedOutcome ||
		(result.Status != execution.ResultCompleted && result.Status != execution.ResultFailed) ||
		result.Cleanup.Status != "succeeded" || !result.Cleanup.TerminationConfirmed || result.Cleanup.FailureCategory != "" {
		return fmt.Errorf("execution must already be observed and finalized with confirmed successful cleanup: %w", execution.ErrResultNotReady)
	}
	started, _ := time.Parse(time.RFC3339Nano, result.StartedAt)
	finalized, _ := time.Parse(time.RFC3339Nano, result.FinalizedAt)
	cleaned, err := time.Parse(time.RFC3339Nano, result.Cleanup.FinishedAt)
	if err != nil || cleaned.Before(started) || cleaned.After(finalized) {
		return fmt.Errorf("cleanup timestamp falls outside the execution observation: %w", execution.ErrResultConflict)
	}
	return nil
}

func matchLocalExecutionRun(ctx context.Context, tx *sql.Tx, run testgenflow.Run, baseSpec, candidateSpec execution.TaskSpec, base, candidate execution.ExecutionResult) error {
	if run.Revision != baseSpec.ExpectedRunRevision {
		return testgenflow.ErrRevisionConflict
	}
	if run.Status != testgenflow.StatusCompleted || run.Request.CompletionMode != testgenflow.CompletionModePatchOnly || run.ResultArtifactRef == "" || run.EvidenceRef == "" {
		return execution.ErrResultNotReady
	}
	// Canonical specs cannot use the development worker's host-local HTTP
	// transport URL. Bind a shared HTTPS locator and the observed source pin.
	locator := baseSpec.Subject.Source.Locator
	if locator != candidateSpec.Subject.Source.Locator || strings.HasPrefix(run.Request.RepositoryURL, "https://") && locator != run.Request.RepositoryURL {
		return execution.ErrResultConflict
	}
	if run.Request.ProfileID != baseSpec.Profile.ProfileID || run.Request.ProfileVersion != baseSpec.Profile.ProfileVersion ||
		run.ResolvedCommit != baseSpec.Subject.Source.Identity.ID || run.PatchDigest != baseSpec.Generation.Patch.Digest {
		return execution.ErrResultConflict
	}
	if approval := baseSpec.CodeApproval; approval.ReviewedTestArtifactDigest != "" {
		found := false
		for _, review := range run.Reviews {
			if review.Stage != "code" || review.Action != "approve" || review.Attempt != run.AttemptCount() {
				continue
			}
			if found || review.DecisionID != approval.DecisionID || review.CheckpointID != approval.CheckpointID ||
				review.ReviewerID != approval.Reviewer.Identity.ID || review.ReviewerRole != approval.Reviewer.Role ||
				review.AuthorizationRef != approval.Reviewer.AuthorizationRef || review.ApprovedTestArtifactDigest != approval.ReviewedTestArtifactDigest ||
				!slices.Equal(review.ExpectedTestIDs, baseSpec.ExpectedTestIDs) {
				return execution.ErrResultConflict
			}
			found = true
		}
		if !found {
			return execution.ErrResultConflict
		}
	}
	for _, result := range []execution.ExecutionResult{base, candidate} {
		if !slices.ContainsFunc(result.Artifacts, func(ref execution.Artifact) bool { return ref.Digest == run.EvidenceRef }) {
			return fmt.Errorf("%s observation does not reference the run's retained final verification: %w", result.SubjectRole, execution.ErrResultConflict)
		}
	}
	// Both operation receipts are written through the fenced local run. A
	// completed run snapshot alone does not prove execution or publication.
	for _, check := range []struct{ step, kind, ref string }{
		{string(testgenflow.ExecutionPhaseFinalVerify), "execution:verify", run.EvidenceRef},
		{"publish-patch", "publish_patch", run.ResultArtifactRef},
	} {
		op, err := scanTestGenerationOperation(tx.QueryRowContext(ctx, testGenerationOperationSelect+` WHERE run_id = $1 AND operation_key = $2`,
			run.RunID, testgenflow.WorkKey(run.RunID, check.step, run.AttemptCount())))
		kindMatches := err == nil && op.Kind == check.kind || check.kind == "execution:verify" && err == nil && op.Kind == "maven:verify"
		if errors.Is(err, sql.ErrNoRows) || err == nil && (op.State != "completed" || !kindMatches) {
			return fmt.Errorf("missing completed local %s receipt: %w", check.kind, execution.ErrResultNotReady)
		}
		if err != nil {
			return fmt.Errorf("read local %s receipt: %w", check.kind, err)
		}
		if check.kind == "execution:verify" {
			var result testgenflow.ExecutionResult
			if json.Unmarshal(op.Result, &result) != nil || !result.Succeeded || result.EvidenceRef != check.ref {
				return execution.ErrResultConflict
			}
		} else {
			var ref string
			if json.Unmarshal(op.Result, &ref) != nil || ref != check.ref {
				return execution.ErrResultConflict
			}
		}
	}
	return nil
}

func insertLocalExecutionObservation(ctx context.Context, tx *sql.Tx, run testgenflow.Run, createdAt time.Time, body []byte, result execution.ExecutionResult, ref execution.Artifact) error {
	refBytes, err := json.Marshal(ref)
	if err != nil {
		return err
	}
	providerBytes, err := json.Marshal(result.Provider)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(map[string]any{
		"attempt_id": result.AttemptID, "task_spec_digest": result.TaskSpecDigest, "result": ref, "result_status": result.Status,
		"run_revision": run.Revision, "publication_ref": run.ResultArtifactRef, "cleanup": result.Cleanup,
	})
	if err != nil {
		return err
	}
	status, reason, err := finalTaskStatus(result)
	if err != nil {
		return err
	}
	started, _ := time.Parse(time.RFC3339Nano, result.StartedAt)
	finalized, _ := time.Parse(time.RFC3339Nano, result.FinalizedAt)

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO execution_tasks(task_id, pair_id, run_id, subject_role, specification_bytes, specification_digest,
			status, revision, attempt_count, active_attempt_id, next_action_at, terminal_reason, execution_result_bytes, created_at, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,1,1,$8,$9,NULLIF($10,''),$11,$12,$12)`,
		result.TaskID, result.PairID, result.RunID, result.SubjectRole, body, result.TaskSpecDigest,
		status, result.AttemptID, createdAt, reason, refBytes, createdAt); err != nil {
		return fmt.Errorf("insert terminal execution task: %w", err)
	}
	// The shared schema requires a submission token and initial fence. This
	// identifier is only a row binding: no submission or lease was issued.
	token := "local-observed:" + execution.DigestTaskSpec([]byte(result.AttemptID))
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO execution_attempts(attempt_id, task_id, attempt_number, task_spec_digest, submission_token, status,
			provider_id, provider_identity_bytes, provider_job_id, fencing_token, next_action_at, failure_category,
			started_at, finished_at, created_at, updated_at, termination_confirmed)
		VALUES ($1,$2,1,$3,$4,$5,$6,$7,$8,1,$9,NULLIF($10,''),$11,$12,$9,$9,TRUE)`,
		result.AttemptID, result.TaskID, result.TaskSpecDigest, token, status, result.Provider.ID, providerBytes,
		result.ProviderJob.ID, createdAt, result.FailureCategory, started.UTC(), finalized.UTC()); err != nil {
		return fmt.Errorf("insert observed execution attempt: %w", err)
	}
	return appendTaskEvent(ctx, tx, result.TaskID, 0, 1, "local_execution_observed", payload, createdAt)
}
