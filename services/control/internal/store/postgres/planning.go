package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/project-lightpath/ai-test-generation/services/control/internal/planning"
)

func (s *Store) CreatePlan(ctx context.Context, tenantID, key, requestDigest string, record planning.Record, events []planning.RunEvent) (planning.Record, bool, error) {
	if s == nil || s.db == nil {
		return planning.Record{}, false, fmt.Errorf("canonical planning store is unavailable")
	}
	if err := record.Validate(); err != nil || record.TenantID != tenantID {
		return planning.Record{}, false, planning.ErrConflict
	}
	if prior, found, err := s.GetPlanByIdempotencyKey(ctx, tenantID, key, requestDigest); err != nil || found {
		return prior, false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return planning.Record{}, false, fmt.Errorf("begin canonical plan creation: %w", err)
	}
	defer tx.Rollback()

	var admissionEvent []byte
	err = tx.QueryRowContext(ctx, `
		SELECT event_json::text FROM atg_canonical_admissions
		WHERE run_id = $1 AND request_json ->> 'tenant_id' = $2 AND admission_json ->> 'status' = 'admitted'
		FOR SHARE`, record.Plan.RunID, tenantID).Scan(&admissionEvent)
	if errors.Is(err, sql.ErrNoRows) {
		return planning.Record{}, false, planning.ErrRunNotAdmitted
	}
	if err != nil {
		return planning.Record{}, false, fmt.Errorf("verify admitted canonical run: %w", err)
	}
	var admission struct {
		EventID    string    `json:"event_id"`
		RunID      string    `json:"run_id"`
		EventType  string    `json:"event_type"`
		OccurredAt time.Time `json:"occurred_at"`
	}
	if err := json.Unmarshal(admissionEvent, &admission); err != nil || admission.RunID != record.Plan.RunID || admission.EventType != "admit" || admission.EventID == "" {
		return planning.Record{}, false, fmt.Errorf("admitted run event is corrupt")
	}
	var admissionPayload any
	if err := json.Unmarshal(admissionEvent, &admissionPayload); err != nil {
		return planning.Record{}, false, fmt.Errorf("decode admitted run event: %w", err)
	}
	admissionEvent, err = planning.CanonicalJSON(admissionPayload)
	if err != nil {
		return planning.Record{}, false, fmt.Errorf("canonicalize admitted run event: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO atg_plan_lifecycles(tenant_id, run_id, revision, current_plan_id, created_at, updated_at)
		VALUES ($1, $2, 1, NULL, $3, $3)`, tenantID, record.Plan.RunID, record.Checkpoint.CreatedAt.UTC()); err != nil {
		if isUniqueViolation(err) {
			return replayPlanCreate(ctx, tx, s, tenantID, key, requestDigest)
		}
		return planning.Record{}, false, fmt.Errorf("create canonical plan lifecycle: %w", err)
	}
	if err := insertPlanEvent(ctx, tx, admission.RunID, admission.EventID, 0, 1, "admit", admission.OccurredAt, admissionEvent); err != nil {
		return planning.Record{}, false, err
	}
	revision := int64(1)
	for _, event := range events {
		if event.ExpectedRevision != revision {
			return planning.Record{}, false, planning.ErrConflict
		}
		if err := insertRunEvent(ctx, tx, event); err != nil {
			return planning.Record{}, false, err
		}
		revision++
	}
	if revision != record.LifecycleRevision {
		return planning.Record{}, false, planning.ErrConflict
	}
	recordJSON, err := json.Marshal(record)
	if err != nil {
		return planning.Record{}, false, fmt.Errorf("encode canonical plan record: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE atg_plan_lifecycles SET revision = $3, current_plan_id = $4, updated_at = $5
		WHERE tenant_id = $1 AND run_id = $2`, tenantID, record.Plan.RunID, revision, record.Plan.PlanID, record.Checkpoint.CreatedAt.UTC()); err != nil {
		return planning.Record{}, false, fmt.Errorf("update canonical plan lifecycle: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO atg_canonical_plans(tenant_id, plan_id, run_id, plan_revision, status, lifecycle_revision,
			plan_artifact_digest, idempotency_key, request_digest, record_json, plan_artifact_bytes, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, $11, $12, $12)`,
		tenantID, record.Plan.PlanID, record.Plan.RunID, record.Plan.PlanRevision, record.Plan.Status, revision,
		record.PlanArtifact.Digest, key, requestDigest, string(recordJSON), []byte(record.PlanArtifactContent), record.Checkpoint.CreatedAt.UTC()); err != nil {
		if isUniqueViolation(err) {
			return replayPlanCreate(ctx, tx, s, tenantID, key, requestDigest)
		}
		return planning.Record{}, false, fmt.Errorf("persist canonical plan record: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return planning.Record{}, false, fmt.Errorf("commit canonical plan creation: %w", err)
	}
	return record, true, nil
}

func (s *Store) GetPlan(ctx context.Context, tenantID, planID string) (planning.Record, error) {
	if s == nil || s.db == nil {
		return planning.Record{}, fmt.Errorf("canonical planning store is unavailable")
	}
	var payload, artifactContent []byte
	err := s.db.QueryRowContext(ctx, `SELECT record_json, plan_artifact_bytes FROM atg_canonical_plans WHERE tenant_id = $1 AND plan_id = $2`, tenantID, planID).Scan(&payload, &artifactContent)
	if errors.Is(err, sql.ErrNoRows) {
		return planning.Record{}, planning.ErrNotFound
	}
	if err != nil {
		return planning.Record{}, fmt.Errorf("load canonical plan: %w", err)
	}
	var record planning.Record
	if err := json.Unmarshal(payload, &record); err != nil {
		return planning.Record{}, fmt.Errorf("canonical plan record is corrupt")
	}
	record.PlanArtifactContent = artifactContent
	if record.TenantID != tenantID || record.Plan.PlanID != planID || record.Validate() != nil {
		return planning.Record{}, fmt.Errorf("canonical plan record is corrupt")
	}
	return record, nil
}

func (s *Store) GetPlanByIdempotencyKey(ctx context.Context, tenantID, key, requestDigest string) (planning.Record, bool, error) {
	if s == nil || s.db == nil {
		return planning.Record{}, false, fmt.Errorf("canonical planning store is unavailable")
	}
	var payload, artifactContent []byte
	var priorDigest string
	err := s.db.QueryRowContext(ctx, `SELECT record_json, plan_artifact_bytes, request_digest FROM atg_canonical_plans WHERE tenant_id = $1 AND idempotency_key = $2`, tenantID, key).Scan(&payload, &artifactContent, &priorDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return planning.Record{}, false, nil
	}
	if err != nil {
		return planning.Record{}, false, fmt.Errorf("load idempotent canonical plan: %w", err)
	}
	if priorDigest != requestDigest {
		return planning.Record{}, false, planning.ErrConflict
	}
	var record planning.Record
	if err := json.Unmarshal(payload, &record); err != nil {
		return planning.Record{}, false, fmt.Errorf("decode idempotent canonical plan: %w", err)
	}
	record.PlanArtifactContent = artifactContent
	if record.TenantID != tenantID || record.Validate() != nil {
		return planning.Record{}, false, fmt.Errorf("decode idempotent canonical plan: record is invalid")
	}
	return record, true, nil
}

func (s *Store) GetFeedback(ctx context.Context, tenantID, feedbackID string) (planning.FeedbackReplay, bool, error) {
	if s == nil || s.db == nil {
		return planning.FeedbackReplay{}, false, fmt.Errorf("canonical planning store is unavailable")
	}
	var replay planning.FeedbackReplay
	err := s.db.QueryRowContext(ctx, `SELECT feedback_digest, successor_plan_id FROM atg_canonical_feedback WHERE tenant_id = $1 AND feedback_id = $2`, tenantID, feedbackID).
		Scan(&replay.RequestDigest, &replay.SuccessorPlanID)
	if errors.Is(err, sql.ErrNoRows) {
		return planning.FeedbackReplay{}, false, nil
	}
	if err != nil {
		return planning.FeedbackReplay{}, false, fmt.Errorf("load canonical plan feedback: %w", err)
	}
	return replay, true, nil
}

func (s *Store) DecidePlan(ctx context.Context, tenantID, planID string, expectedRevision int64, checkpointID, decisionID string, next planning.Record, event planning.RunEvent) (planning.Record, error) {
	if s == nil || s.db == nil {
		return planning.Record{}, fmt.Errorf("canonical planning store is unavailable")
	}
	if err := next.Validate(); err != nil || next.TenantID != tenantID {
		return planning.Record{}, planning.ErrConflict
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return planning.Record{}, fmt.Errorf("begin canonical plan decision: %w", err)
	}
	defer tx.Rollback()
	var runID string
	if err := tx.QueryRowContext(ctx, `SELECT run_id FROM atg_canonical_plans WHERE tenant_id = $1 AND plan_id = $2`, tenantID, planID).Scan(&runID); errors.Is(err, sql.ErrNoRows) {
		return planning.Record{}, planning.ErrNotFound
	} else if err != nil {
		return planning.Record{}, fmt.Errorf("load canonical plan lifecycle identity: %w", err)
	}
	var revision int64
	var currentPlanID string
	err = tx.QueryRowContext(ctx, `SELECT revision, current_plan_id FROM atg_plan_lifecycles WHERE tenant_id = $1 AND run_id = $2 FOR UPDATE`, tenantID, runID).Scan(&revision, &currentPlanID)
	if err != nil {
		return planning.Record{}, fmt.Errorf("lock canonical plan lifecycle: %w", err)
	}
	current, err := scanPlanRecord(tx.QueryRowContext(ctx, `SELECT record_json, plan_artifact_bytes FROM atg_canonical_plans WHERE tenant_id = $1 AND plan_id = $2 FOR UPDATE`, tenantID, planID))
	if err != nil {
		return planning.Record{}, err
	}
	if current.Checkpoint.Decision != nil && current.Checkpoint.Decision.DecisionID == decisionID {
		decision := current.Checkpoint.Decision
		requested := next.Checkpoint.Decision
		if requested == nil || current.DecisionExpectedRevision != expectedRevision || current.Checkpoint.CheckpointID != checkpointID || decision.Value != event.Decision ||
			decision.Reviewer.Identity != requested.Reviewer.Identity || decision.Reviewer.Role != requested.Reviewer.Role ||
			decision.Reviewer.AuthorizationRef != requested.Reviewer.AuthorizationRef || decision.Rationale != requested.Rationale {
			return planning.Record{}, planning.ErrConflict
		}
		if err := tx.Commit(); err != nil {
			return planning.Record{}, fmt.Errorf("finish replayed canonical plan decision: %w", err)
		}
		return current, nil
	}
	if revision != expectedRevision || currentPlanID != planID || current.Checkpoint.CheckpointID != checkpointID || current.Checkpoint.State != "pending" {
		return planning.Record{}, planning.ErrConflict
	}
	if err := insertRunEvent(ctx, tx, event); err != nil {
		return planning.Record{}, err
	}
	next.LifecycleRevision = revision + 1
	if err := updatePlanRecord(ctx, tx, next); err != nil {
		return planning.Record{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE atg_plan_lifecycles SET revision = $3, updated_at = $4 WHERE tenant_id = $1 AND run_id = $2`,
		tenantID, current.Plan.RunID, revision+1, event.OccurredAt.UTC()); err != nil {
		return planning.Record{}, fmt.Errorf("advance canonical plan lifecycle: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return planning.Record{}, fmt.Errorf("commit canonical plan decision: %w", err)
	}
	return next, nil
}

func (s *Store) RevisePlanWithFeedback(ctx context.Context, tenantID, planID string, expectedRevision int64, feedbackDigest string, feedback planning.Feedback, successor planning.Record, events []planning.RunEvent) (planning.Record, bool, error) {
	if s == nil || s.db == nil {
		return planning.Record{}, false, fmt.Errorf("canonical planning store is unavailable")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return planning.Record{}, false, fmt.Errorf("begin canonical plan feedback revision: %w", err)
	}
	defer tx.Rollback()
	var priorDigest, successorID string
	err = tx.QueryRowContext(ctx, `SELECT feedback_digest, successor_plan_id FROM atg_canonical_feedback WHERE tenant_id = $1 AND feedback_id = $2`, tenantID, feedback.FeedbackID).
		Scan(&priorDigest, &successorID)
	if err == nil {
		if priorDigest != feedbackDigest {
			return planning.Record{}, false, planning.ErrConflict
		}
		replay, err := scanPlanRecord(tx.QueryRowContext(ctx, `SELECT record_json, plan_artifact_bytes FROM atg_canonical_plans WHERE tenant_id = $1 AND plan_id = $2`, tenantID, successorID))
		if err != nil {
			return planning.Record{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return planning.Record{}, false, fmt.Errorf("commit replayed canonical plan feedback: %w", err)
		}
		return replay, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return planning.Record{}, false, fmt.Errorf("check prior canonical plan feedback: %w", err)
	}
	var runID string
	if err := tx.QueryRowContext(ctx, `SELECT run_id FROM atg_canonical_plans WHERE tenant_id = $1 AND plan_id = $2`, tenantID, planID).Scan(&runID); errors.Is(err, sql.ErrNoRows) {
		return planning.Record{}, false, planning.ErrNotFound
	} else if err != nil {
		return planning.Record{}, false, fmt.Errorf("load canonical plan lifecycle identity: %w", err)
	}
	var revision int64
	var currentPlanID string
	if err := tx.QueryRowContext(ctx, `SELECT revision, current_plan_id FROM atg_plan_lifecycles WHERE tenant_id = $1 AND run_id = $2 FOR UPDATE`, tenantID, runID).Scan(&revision, &currentPlanID); err != nil {
		return planning.Record{}, false, fmt.Errorf("lock canonical plan lifecycle: %w", err)
	}
	current, err := scanPlanRecord(tx.QueryRowContext(ctx, `SELECT record_json, plan_artifact_bytes FROM atg_canonical_plans WHERE tenant_id = $1 AND plan_id = $2 FOR UPDATE`, tenantID, planID))
	if err != nil {
		return planning.Record{}, false, err
	}
	if revision != expectedRevision || currentPlanID != planID || current.Plan.Status != "approved" || current.Checkpoint.State != "approved" || current.Checkpoint.Decision == nil {
		var priorDigest string
		var priorSuccessorID string
		if err := tx.QueryRowContext(ctx, `SELECT feedback_digest, successor_plan_id FROM atg_canonical_feedback WHERE tenant_id = $1 AND feedback_id = $2`, tenantID, feedback.FeedbackID).
			Scan(&priorDigest, &priorSuccessorID); err == nil {
			if priorDigest != feedbackDigest {
				return planning.Record{}, false, planning.ErrConflict
			}
			replay, err := scanPlanRecord(tx.QueryRowContext(ctx, `SELECT record_json, plan_artifact_bytes FROM atg_canonical_plans WHERE tenant_id = $1 AND plan_id = $2`, tenantID, priorSuccessorID))
			if err != nil {
				return planning.Record{}, false, err
			}
			if err := tx.Commit(); err != nil {
				return planning.Record{}, false, fmt.Errorf("commit concurrent canonical plan feedback replay: %w", err)
			}
			return replay, false, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return planning.Record{}, false, fmt.Errorf("check concurrently recorded plan feedback: %w", err)
		}
		return planning.Record{}, false, planning.ErrConflict
	}
	current.Plan.Status = "superseded"
	current.Checkpoint.State = "superseded"
	current.Checkpoint.SupersededBy = successor.Checkpoint.CheckpointID
	current.LifecycleRevision = successor.LifecycleRevision
	if err := current.Validate(); err != nil {
		return planning.Record{}, false, planning.ErrConflict
	}
	feedbackJSON, err := json.Marshal(feedback)
	if err != nil {
		return planning.Record{}, false, err
	}
	currentJSON, err := json.Marshal(current)
	if err != nil {
		return planning.Record{}, false, err
	}
	successorJSON, err := json.Marshal(successor)
	if err != nil {
		return planning.Record{}, false, err
	}
	for _, event := range events {
		if event.ExpectedRevision != revision {
			return planning.Record{}, false, planning.ErrConflict
		}
		if err := insertRunEvent(ctx, tx, event); err != nil {
			return planning.Record{}, false, err
		}
		revision++
	}
	if revision != successor.LifecycleRevision {
		return planning.Record{}, false, planning.ErrConflict
	}
	if _, err := tx.ExecContext(ctx, `UPDATE atg_canonical_plans SET status = 'superseded', lifecycle_revision = $3, record_json = $4::jsonb, updated_at = $5 WHERE tenant_id = $1 AND plan_id = $2`,
		tenantID, planID, revision, string(currentJSON), successor.Checkpoint.CreatedAt.UTC()); err != nil {
		return planning.Record{}, false, fmt.Errorf("supersede prior canonical plan: %w", err)
	}
	feedbackKey := canonicalFeedbackKey(feedback.FeedbackID)
	if _, err := tx.ExecContext(ctx, `INSERT INTO atg_canonical_plans(tenant_id, plan_id, run_id, plan_revision, status, lifecycle_revision, plan_artifact_digest,
		idempotency_key, request_digest, record_json, plan_artifact_bytes, created_at, updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::jsonb,$11,$12,$12)`,
		tenantID, successor.Plan.PlanID, successor.Plan.RunID, successor.Plan.PlanRevision, successor.Plan.Status, revision,
		successor.PlanArtifact.Digest, feedbackKey, feedbackDigest, string(successorJSON), []byte(successor.PlanArtifactContent), successor.Checkpoint.CreatedAt.UTC()); err != nil {
		if isUniqueViolation(err) {
			return replayFeedbackInsertConflict(ctx, tx, s, tenantID, feedback.FeedbackID, feedbackDigest)
		}
		return planning.Record{}, false, fmt.Errorf("persist superseding canonical plan: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO atg_canonical_feedback(tenant_id, feedback_id, run_id, plan_id, feedback_digest, successor_plan_id, feedback_json, created_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7::jsonb,$8)`, tenantID, feedback.FeedbackID, feedback.RunID, planID, feedbackDigest, successor.Plan.PlanID,
		string(feedbackJSON), feedback.CreatedAt.UTC()); err != nil {
		if isUniqueViolation(err) {
			return replayFeedbackInsertConflict(ctx, tx, s, tenantID, feedback.FeedbackID, feedbackDigest)
		}
		return planning.Record{}, false, fmt.Errorf("persist canonical plan feedback: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE atg_plan_lifecycles SET revision = $3, current_plan_id = $4, updated_at = $5 WHERE tenant_id = $1 AND run_id = $2`,
		tenantID, current.Plan.RunID, revision, successor.Plan.PlanID, successor.Checkpoint.CreatedAt.UTC()); err != nil {
		return planning.Record{}, false, fmt.Errorf("advance canonical plan feedback revision: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return planning.Record{}, false, fmt.Errorf("commit canonical plan feedback revision: %w", err)
	}
	return successor, true, nil
}

func scanPlanRecord(row rowScanner) (planning.Record, error) {
	var payload []byte
	var artifactContent []byte
	if err := row.Scan(&payload, &artifactContent); errors.Is(err, sql.ErrNoRows) {
		return planning.Record{}, planning.ErrNotFound
	} else if err != nil {
		return planning.Record{}, fmt.Errorf("load canonical plan record: %w", err)
	}
	var record planning.Record
	if err := json.Unmarshal(payload, &record); err != nil {
		return planning.Record{}, fmt.Errorf("canonical plan record is corrupt")
	}
	record.PlanArtifactContent = artifactContent
	if record.TenantID == "" || record.Plan.PlanID == "" || record.Plan.RunID == "" || record.Validate() != nil {
		return planning.Record{}, fmt.Errorf("canonical plan record is corrupt")
	}
	return record, nil
}

func updatePlanRecord(ctx context.Context, tx *sql.Tx, record planning.Record) error {
	payload, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode updated canonical plan record: %w", err)
	}
	result, err := tx.ExecContext(ctx, `UPDATE atg_canonical_plans SET status = $3, lifecycle_revision = $4, record_json = $5::jsonb,
		plan_artifact_bytes = $6, updated_at = $7 WHERE tenant_id = $1 AND plan_id = $2`, record.TenantID, record.Plan.PlanID,
		record.Plan.Status, record.LifecycleRevision, string(payload), []byte(record.PlanArtifactContent), record.Checkpoint.Decision.DecidedAt.UTC())
	if err != nil {
		return fmt.Errorf("update canonical plan review state: %w", err)
	}
	updated, err := result.RowsAffected()
	if err != nil || updated != 1 {
		return fmt.Errorf("canonical plan review state disappeared")
	}
	return nil
}

func insertRunEvent(ctx context.Context, tx *sql.Tx, event planning.RunEvent) error {
	payload, err := planning.CanonicalJSON(event)
	if err != nil {
		return fmt.Errorf("encode canonical run event: %w", err)
	}
	return insertPlanEvent(ctx, tx, event.RunID, event.EventID, event.ExpectedRevision, event.ExpectedRevision+1, event.EventType, event.OccurredAt, payload)
}

func insertPlanEvent(ctx context.Context, tx *sql.Tx, runID, eventID string, expectedRevision, revision int64, eventType string, occurredAt time.Time, payload []byte) error {
	digest := sha256.Sum256(payload)
	_, err := tx.ExecContext(ctx, `INSERT INTO atg_plan_events(run_id,event_id,expected_revision,revision,event_type,payload_digest,payload_bytes,occurred_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, runID, eventID, expectedRevision, revision, eventType, "sha256:"+hex.EncodeToString(digest[:]), payload, occurredAt.UTC())
	if err != nil {
		return fmt.Errorf("append canonical run event: %w", err)
	}
	return nil
}

func canonicalFeedbackKey(feedbackID string) string {
	value := "feedback-" + feedbackID
	if len(value) <= 256 {
		return value
	}
	sum := sha256.Sum256([]byte(feedbackID))
	return "feedback-" + hex.EncodeToString(sum[:])
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func replayPlanCreate(ctx context.Context, tx *sql.Tx, store *Store, tenantID, key, requestDigest string) (planning.Record, bool, error) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return planning.Record{}, false, fmt.Errorf("rollback conflicting canonical plan creation: %w", err)
	}
	record, found, err := store.GetPlanByIdempotencyKey(ctx, tenantID, key, requestDigest)
	if err != nil || found {
		return record, false, err
	}
	return planning.Record{}, false, planning.ErrConflict
}

func replayFeedbackInsertConflict(ctx context.Context, tx *sql.Tx, store *Store, tenantID, feedbackID, requestDigest string) (planning.Record, bool, error) {
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		return planning.Record{}, false, fmt.Errorf("rollback conflicting canonical plan feedback: %w", err)
	}
	replay, found, err := store.GetFeedback(ctx, tenantID, feedbackID)
	if err != nil {
		return planning.Record{}, false, err
	}
	if !found || replay.RequestDigest != requestDigest {
		return planning.Record{}, false, planning.ErrConflict
	}
	record, err := store.GetPlan(ctx, tenantID, replay.SuccessorPlanID)
	if err != nil {
		return planning.Record{}, false, err
	}
	return record, false, nil
}
